package search

import (
	"math"
	"sort"
	"strings"

	ingestcontracts "github.com/tree-db/treedb-repo-mcp/internal/ingest/contracts"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// RepoContractStore pairs a logical repository name with its opened TreeDB store
// (and optional commit-pinned overlay) for multi-repo HTTP contract lookup and bridge matching.
type RepoContractStore struct {
	Repo    string
	Store   *store.Store
	Overlay *commitOverlay
}

func (rs RepoContractStore) isMasked(filePath string) bool {
	if rs.Overlay == nil || len(rs.Overlay.MaskedPaths) == 0 {
		return false
	}
	_, masked := rs.Overlay.MaskedPaths[filePath]
	return masked
}

func (rs RepoContractStore) iterOverlayContracts(role ingestcontracts.Role, fn func(store.HTTPContract) (bool, error)) error {
	if rs.Overlay == nil || len(rs.Overlay.Files) == 0 {
		return nil
	}
	paths := make([]string, 0, len(rs.Overlay.Files))
	for p := range rs.Overlay.Files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		of := rs.Overlay.Files[p]
		if of == nil || of.Status != "indexed" || len(of.Contracts) == 0 {
			continue
		}
		for _, c := range of.Contracts {
			if role != "" && c.Role != role {
				continue
			}
			cont, err := fn(c)
			if err != nil {
				return err
			}
			if !cont {
				return nil
			}
		}
	}
	return nil
}

func (rs RepoContractStore) lookupContractsByPath(normPath string, role ingestcontracts.Role) ([]store.HTTPContract, error) {
	if rs.Store == nil {
		return nil, nil
	}
	recs, err := rs.Store.LookupContractsByPath(normPath, role)
	if err != nil {
		return nil, err
	}
	if rs.Overlay == nil {
		return recs, nil
	}
	filtered := recs[:0]
	for _, c := range recs {
		if !rs.isMasked(c.FilePath) {
			filtered = append(filtered, c)
		}
	}
	_ = rs.iterOverlayContracts(role, func(c store.HTTPContract) (bool, error) {
		if c.Path == normPath || (c.WirePath != "" && c.WirePath == normPath) {
			filtered = append(filtered, c)
		}
		return true, nil
	})
	return filtered, nil
}

func (rs RepoContractStore) scanResidualProvidersFunc(fn func(store.HTTPContract) (bool, error)) error {
	if rs.Store == nil {
		return nil
	}
	stopped := false
	err := rs.Store.ScanResidualProvidersFunc(func(c store.HTTPContract) (bool, error) {
		if rs.isMasked(c.FilePath) {
			return true, nil
		}
		cont, cbErr := fn(c)
		if !cont {
			stopped = true
		}
		return cont, cbErr
	})
	if err != nil || stopped || rs.Overlay == nil {
		return err
	}
	return rs.iterOverlayContracts(ingestcontracts.RoleProvider, fn)
}

func (rs RepoContractStore) scanContractsByNormalizedPathPrefixFunc(prefix string, role ingestcontracts.Role, fn func(store.HTTPContract) (bool, error)) error {
	if rs.Store == nil {
		return nil
	}
	stopped := false
	err := rs.Store.ScanContractsByNormalizedPathPrefixFunc(prefix, role, func(c store.HTTPContract) (bool, error) {
		if rs.isMasked(c.FilePath) {
			return true, nil
		}
		cont, cbErr := fn(c)
		if !cont {
			stopped = true
		}
		return cont, cbErr
	})
	if err != nil || stopped || rs.Overlay == nil {
		return err
	}
	return rs.iterOverlayContracts(role, func(c store.HTTPContract) (bool, error) {
		if prefix == "/" || strings.HasPrefix(c.Path, prefix) || (c.WirePath != "" && strings.HasPrefix(c.WirePath, prefix)) {
			return fn(c)
		}
		return true, nil
	})
}

func (rs RepoContractStore) scanContractsByPathPrefixFunc(pathPrefix string, role ingestcontracts.Role, fn func(store.HTTPContract) (bool, error)) error {
	if rs.Store == nil {
		return nil
	}
	stopped := false
	err := rs.Store.ScanContractsByPathPrefixFunc(pathPrefix, role, func(c store.HTTPContract) (bool, error) {
		if rs.isMasked(c.FilePath) {
			return true, nil
		}
		cont, cbErr := fn(c)
		if !cont {
			stopped = true
		}
		return cont, cbErr
	})
	if err != nil || stopped || rs.Overlay == nil {
		return err
	}
	normPrefix, _ := ingestcontracts.NormalizeHTTPPath(pathPrefix)
	return rs.iterOverlayContracts(role, func(c store.HTTPContract) (bool, error) {
		if normPrefix == "" || pathMatchesPrefix(c.Path, normPrefix) {
			return fn(c)
		}
		return true, nil
	})
}

func (rs RepoContractStore) scanContractsFunc(role ingestcontracts.Role, fn func(store.HTTPContract) (bool, error)) error {
	if rs.Store == nil {
		return nil
	}
	stopped := false
	err := rs.Store.ScanContractsFunc(role, func(c store.HTTPContract) (bool, error) {
		if rs.isMasked(c.FilePath) {
			return true, nil
		}
		cont, cbErr := fn(c)
		if !cont {
			stopped = true
		}
		return cont, cbErr
	})
	if err != nil || stopped || rs.Overlay == nil {
		return err
	}
	return rs.iterOverlayContracts(role, fn)
}

// ContractEndpoint tags an extracted HTTPContract with the repository it came from.
type ContractEndpoint struct {
	Repo string `json:"repo,omitempty"`
	ingestcontracts.HTTPContract
}

// ContractBridge represents a matched HTTP provider <-> consumer link, either
// within a single repository or across two repositories.
type ContractBridge struct {
	ContractID string           `json:"contract_id"`
	Method     string           `json:"method"`
	Path       string           `json:"path"`
	MatchKind  string           `json:"match_kind"` // "exact", "any_method", "subtree"
	Confidence float64          `json:"confidence"`
	CrossRepo  bool             `json:"cross_repo"`
	Provider   ContractEndpoint `json:"provider"`
	Consumer   ContractEndpoint `json:"consumer"`
}

// ContractMatchReport summarizes matched provider <-> consumer bridges along
// with any unmatched providers and consumers.
type ContractMatchReport struct {
	Bridges            []ContractBridge   `json:"bridges"`
	UnmatchedProviders []ContractEndpoint `json:"unmatched_providers,omitempty"`
	UnmatchedConsumers []ContractEndpoint `json:"unmatched_consumers,omitempty"`
	TotalProviders     int                `json:"total_providers"`
	TotalConsumers     int                `json:"total_consumers"`
}

// ContractLookupResult is returned by LookupContract for a specific HTTP
// endpoint or canonical ContractID.
type ContractLookupResult struct {
	Query      string             `json:"query"`
	ContractID string             `json:"contract_id,omitempty"`
	Method     string             `json:"method,omitempty"`
	Path       string             `json:"path,omitempty"`
	Providers  []ContractEndpoint `json:"providers,omitempty"`
	Consumers  []ContractEndpoint `json:"consumers,omitempty"`
	Bridges    []ContractBridge   `json:"bridges,omitempty"`
}

// CrossRepoMatchOptions filters CrossRepoContractBridges results.
type CrossRepoMatchOptions struct {
	// CrossRepoOnly restricts emitted bridges to pairs where Provider.Repo != Consumer.Repo.
	CrossRepoOnly bool
	// PathPrefix restricts matching to contracts whose normalized path equals
	// PathPrefix or sits beneath PathPrefix/.
	PathPrefix string
	// Method optionally filters contracts to a specific HTTP verb (or ANY wildcards).
	Method string
	// MinConfidence drops bridges with combined confidence below this threshold.
	MinConfidence float64
}

// MatchContracts matches HTTP providers and consumers stored in a single
// repository's TreeDB store.
func (e *Engine) MatchContracts(repo string) (ContractMatchReport, error) {
	if e == nil || e.store == nil {
		return ContractMatchReport{}, nil
	}
	return MatchContracts(e.store, repo)
}

// MatchContracts matches HTTP providers and consumers within a single store.
func MatchContracts(st *store.Store, repo string) (ContractMatchReport, error) {
	if st == nil {
		return ContractMatchReport{}, nil
	}
	return CrossRepoContractBridges([]RepoContractStore{{Repo: repo, Store: st}}, CrossRepoMatchOptions{})
}

// LookupContract resolves providers, consumers, and bridges for a single
// canonical ContractID (e.g. "http::GET::/users/{param}") or (method, path)
// pair in this Engine's store.
func (e *Engine) LookupContract(repo, method, rawPath string) (ContractLookupResult, error) {
	if e == nil || e.store == nil {
		return ContractLookupResult{}, nil
	}
	return LookupContract([]RepoContractStore{{Repo: repo, Store: e.store}}, method, rawPath)
}

// LookupContract resolves providers, consumers, and bridges for a canonical
// ContractID ("http::METHOD::/path") or (method, rawPath) across one or more
// TreeDB stores using O(1) secondary-index lookups.
func LookupContract(stores []RepoContractStore, method, rawPath string) (ContractLookupResult, error) {
	qMethod := strings.TrimSpace(method)
	qPath := rawPath
	if !strings.HasPrefix(qPath, "http::") {
		qPath = strings.TrimSpace(qPath)
	}
	rawQuery := strings.TrimSpace(qMethod + " " + qPath)

	// Allow callers to pass a canonical "http::METHOD::/path" in rawPath.
	// Canonical IDs already contain a normalized path and must not be
	// normalized a second time (which would double-decode literal `%20`, etc.).
	isCanonicalID := false
	if strings.HasPrefix(qPath, "http::") {
		parts := strings.SplitN(qPath, "::", 3)
		if len(parts) == 3 {
			if qMethod == "" {
				qMethod = parts[1]
			}
			qPath = parts[2]
			isCanonicalID = true
		}
	}

	normPath := qPath
	wireNormPath := ""
	isConcreteURLQuery := false
	if !isCanonicalID {
		if ingestcontracts.HasLeadingHTTPURLScheme(qPath) || strings.HasPrefix(qPath, "//") {
			normPath, _ = ingestcontracts.NormalizeHTTPURL(qPath)
			isConcreteURLQuery = true
		} else {
			normPath, _ = ingestcontracts.NormalizeHTTPLookupPath(qPath)
		}
		if wp, _ := ingestcontracts.NormalizeHTTPWireLookupPath(qPath, isConcreteURLQuery); wp != normPath {
			wireNormPath = wp
		}
	}
	normMethod := ""
	if qMethod != "" {
		normMethod = ingestcontracts.NormalizeHTTPMethod(qMethod)
	}

	cid := ""
	if normMethod != "" {
		cid = ingestcontracts.CanonicalContractID(normMethod, normPath)
	}

	res := ContractLookupResult{
		Query:      rawQuery,
		ContractID: cid,
		Method:     normMethod,
		Path:       normPath,
	}

	var providers []ContractEndpoint
	var consumers []ContractEndpoint
	seenProviders := make(map[endpointIdentity]struct{})
	seenConsumers := make(map[endpointIdentity]struct{})
	hasRawEncodedProvider := false
	addProvider := func(ep ContractEndpoint) {
		id := makeEndpointIdentity(ep)
		if _, dup := seenProviders[id]; dup {
			return
		}
		seenProviders[id] = struct{}{}
		if providerMatchesRawEncodedPath(ep.HTTPContract) {
			hasRawEncodedProvider = true
		}
		providers = append(providers, ep)
	}
	addConsumer := func(ep ContractEndpoint) {
		id := makeEndpointIdentity(ep)
		if _, dup := seenConsumers[id]; dup {
			return
		}
		seenConsumers[id] = struct{}{}
		consumers = append(consumers, ep)
	}

	queryHasParam := strings.Contains(normPath, "{param}")
	hasExactSubtreeProvider := false
	hasCaseInsensitiveSubtreeProvider := false
	hasImplicitHeadProvider := false
	hasCaseInsensitiveProvider := false
	hasTrailingSlashInsensitiveProvider := false
	hasTrimmedSlashInsensitiveProvider := false
	var deferredExactHeadConsumers []ContractEndpoint
	trimmedNormPath := ""
	if len(normPath) > 1 && strings.HasSuffix(normPath, "/") {
		trimmedNormPath = strings.TrimSuffix(normPath, "/")
	}
	type lookupPathPass struct {
		path      string
		usingWire bool
	}
	lookupPasses := []lookupPathPass{{path: normPath, usingWire: false}}
	if wireNormPath != "" && wireNormPath != normPath {
		lookupPasses = append(lookupPasses, lookupPathPass{path: wireNormPath, usingWire: true})
	}
	lookupProviderAcceptsPass := func(r store.HTTPContract, usingWire bool) bool {
		if usingWire {
			return providerMatchesRawEncodedPath(r)
		}
		return !providerMatchesRawEncodedPath(r) || wireNormPath == ""
	}

	for _, rs := range stores {
		if rs.Store == nil {
			continue
		}
		recs, err := rs.lookupContractsByPath(normPath, "")
		if err != nil {
			return res, err
		}
		for _, r := range recs {
			ep := ContractEndpoint{Repo: rs.Repo, HTTPContract: r}
			if !methodMatchesQuery(r, normMethod) {
				if normMethod == "GET" && r.Role == ingestcontracts.RoleConsumer && r.Method == "HEAD" {
					deferredExactHeadConsumers = append(deferredExactHeadConsumers, ep)
				}
				continue
			}
			if r.Role == ingestcontracts.RoleProvider {
				if !lookupProviderAcceptsPass(r, false) {
					continue
				}
				if isConcreteURLQuery && providerRequiresSlashBoundary(r) {
					continue
				}
				if r.Subtree {
					hasExactSubtreeProvider = true
					if providerIsCaseInsensitive(r) {
						hasCaseInsensitiveSubtreeProvider = true
					}
				}
				if providerGetServesHead(r) {
					hasImplicitHeadProvider = true
				}
				if !r.Subtree && providerIsCaseInsensitive(r) {
					hasCaseInsensitiveProvider = true
				}
				if providerIgnoresTrailingSlash(r) {
					hasTrailingSlashInsensitiveProvider = true
				}
				addProvider(ep)
			} else {
				addConsumer(ep)
			}
		}

		for _, pass := range lookupPasses {
			qP := pass.path
			usingWire := pass.usingWire
			qTrimmed := ""
			if len(qP) > 1 && strings.HasSuffix(qP, "/") {
				qTrimmed = strings.TrimSuffix(qP, "/")
			}
			qParamCandidates := wholeSegmentParamCandidates(qP)
			qTrimmedParamCandidates := wholeSegmentParamCandidates(qTrimmed)
			qSubtreeCandidates := wholeSegmentSubtreeAncestorCandidates(qP)

			if usingWire {
				wRecs, wErr := rs.lookupContractsByPath(qP, ingestcontracts.RoleProvider)
				if wErr != nil {
					return res, wErr
				}
				for _, r := range wRecs {
					if !lookupProviderAcceptsPass(r, true) || !methodMatchesQuery(r, normMethod) {
						continue
					}
					if isConcreteURLQuery && providerRequiresSlashBoundary(r) {
						continue
					}
					if r.Subtree {
						hasExactSubtreeProvider = true
						if providerIsCaseInsensitive(r) {
							hasCaseInsensitiveSubtreeProvider = true
						}
					}
					if providerGetServesHead(r) {
						hasImplicitHeadProvider = true
					}
					if !r.Subtree && providerIsCaseInsensitive(r) {
						hasCaseInsensitiveProvider = true
					}
					if providerIgnoresTrailingSlash(r) {
						hasTrailingSlashInsensitiveProvider = true
					}
					addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
				}
			}

			// Trailing-slash-insensitive providers (e.g. Express `app.get('/users', h)`)
			// also serve requests with a trailing slash (`/users/`).
			if qTrimmed != "" {
				trimRecs, tErr := rs.lookupContractsByPath(qTrimmed, ingestcontracts.RoleProvider)
				if tErr != nil {
					return res, tErr
				}
				for _, r := range trimRecs {
					if !lookupProviderAcceptsPass(r, usingWire) || !providerIgnoresTrailingSlash(r) || !methodMatchesQuery(r, normMethod) {
						continue
					}
					if providerGetServesHead(r) {
						hasImplicitHeadProvider = true
					}
					if !r.Subtree && providerIsCaseInsensitive(r) {
						hasCaseInsensitiveProvider = true
					}
					hasTrimmedSlashInsensitiveProvider = true
					addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
				}
				for _, cand := range qTrimmedParamCandidates {
					paramRecs, pErr := rs.lookupContractsByPath(cand, ingestcontracts.RoleProvider)
					if pErr != nil {
						return res, pErr
					}
					for _, r := range paramRecs {
						if !lookupProviderAcceptsPass(r, usingWire) || !providerIgnoresTrailingSlash(r) || !methodMatchesQuery(r, normMethod) {
							continue
						}
						if providerGetServesHead(r) {
							hasImplicitHeadProvider = true
						}
						if !r.Subtree && providerIsCaseInsensitive(r) {
							hasCaseInsensitiveProvider = true
						}
						hasTrimmedSlashInsensitiveProvider = true
						addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
					}
				}
			}

			// Check whole-segment parameterized provider paths (<=6 segments, exhaustive)
			// through the native TreeDB path index.
			for _, cand := range qParamCandidates {
				paramRecs, pErr := rs.lookupContractsByPath(cand, ingestcontracts.RoleProvider)
				if pErr != nil {
					return res, pErr
				}
				for _, r := range paramRecs {
					if !lookupProviderAcceptsPass(r, usingWire) || providerRequiresSlashBoundary(r) || !methodMatchesQuery(r, normMethod) {
						continue
					}
					if providerGetServesHead(r) {
						hasImplicitHeadProvider = true
					}
					if !r.Subtree && providerIsCaseInsensitive(r) {
						hasCaseInsensitiveProvider = true
					}
					if providerIgnoresTrailingSlash(r) {
						hasTrailingSlashInsensitiveProvider = true
					}
					addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
				}
			}

			// Check parent prefixes (including root "/" and <=6-segment whole-segment
			// parameterized ancestors) for Subtree providers via native path index.
			for _, parent := range qSubtreeCandidates {
				parentRecs, pErr := rs.lookupContractsByPath(parent, ingestcontracts.RoleProvider)
				if pErr != nil {
					return res, pErr
				}
				for _, r := range parentRecs {
					if !lookupProviderAcceptsPass(r, usingWire) || !r.Subtree || !isSubtreeMatchForProvider(r, qP) || !methodMatchesQuery(r, normMethod) {
						continue
					}
					if providerGetServesHead(r) {
						hasImplicitHeadProvider = true
					}
					addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
				}
			}

			// Case-insensitive provider lookup for non-lowercase queries against
			// lowercase Express/Koa/NestJS providers (e.g. `GET /Users` -> `app.get('/users', h)`).
			lowerQP := strings.ToLower(qP)
			lowerQTrimmed := strings.ToLower(qTrimmed)
			if lowerQP != qP {
				lRecs, lErr := rs.lookupContractsByPath(lowerQP, ingestcontracts.RoleProvider)
				if lErr != nil {
					return res, lErr
				}
				for _, r := range lRecs {
					if !lookupProviderAcceptsPass(r, usingWire) || r.Subtree || !providerIsCaseInsensitive(r) || !methodMatchesQuery(r, normMethod) {
						continue
					}
					if providerGetServesHead(r) {
						hasImplicitHeadProvider = true
					}
					hasCaseInsensitiveProvider = true
					if providerIgnoresTrailingSlash(r) {
						hasTrailingSlashInsensitiveProvider = true
					}
					addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
				}
				for _, cand := range wholeSegmentParamCandidates(lowerQP) {
					paramRecs, pErr := rs.lookupContractsByPath(cand, ingestcontracts.RoleProvider)
					if pErr != nil {
						return res, pErr
					}
					for _, r := range paramRecs {
						if !lookupProviderAcceptsPass(r, usingWire) || r.Subtree || !providerIsCaseInsensitive(r) || !methodMatchesQuery(r, normMethod) {
							continue
						}
						if providerGetServesHead(r) {
							hasImplicitHeadProvider = true
						}
						hasCaseInsensitiveProvider = true
						if providerIgnoresTrailingSlash(r) {
							hasTrailingSlashInsensitiveProvider = true
						}
						addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
					}
				}
				for _, parent := range wholeSegmentSubtreeAncestorCandidates(lowerQP) {
					parentRecs, pErr := rs.lookupContractsByPath(parent, ingestcontracts.RoleProvider)
					if pErr != nil {
						return res, pErr
					}
					for _, r := range parentRecs {
						if !lookupProviderAcceptsPass(r, usingWire) || !r.Subtree || !providerIsCaseInsensitive(r) || !methodMatchesQuery(r, normMethod) {
							continue
						}
						if providerGetServesHead(r) {
							hasImplicitHeadProvider = true
						}
						addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
					}
				}
			}
			if lowerQTrimmed != "" && lowerQTrimmed != qTrimmed {
				ltRecs, ltErr := rs.lookupContractsByPath(lowerQTrimmed, ingestcontracts.RoleProvider)
				if ltErr != nil {
					return res, ltErr
				}
				for _, r := range ltRecs {
					if !lookupProviderAcceptsPass(r, usingWire) || r.Subtree || !providerIsCaseInsensitive(r) || !providerIgnoresTrailingSlash(r) || !methodMatchesQuery(r, normMethod) {
						continue
					}
					if providerGetServesHead(r) {
						hasImplicitHeadProvider = true
					}
					hasCaseInsensitiveProvider = true
					hasTrimmedSlashInsensitiveProvider = true
					addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
				}
				for _, cand := range wholeSegmentParamCandidates(lowerQTrimmed) {
					paramRecs, pErr := rs.lookupContractsByPath(cand, ingestcontracts.RoleProvider)
					if pErr != nil {
						return res, pErr
					}
					for _, r := range paramRecs {
						if !lookupProviderAcceptsPass(r, usingWire) || r.Subtree || !providerIsCaseInsensitive(r) || !providerIgnoresTrailingSlash(r) || !methodMatchesQuery(r, normMethod) {
							continue
						}
						if providerGetServesHead(r) {
							hasImplicitHeadProvider = true
						}
						hasCaseInsensitiveProvider = true
						hasTrimmedSlashInsensitiveProvider = true
						addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
					}
				}
			}

			// Residual completeness pass: stream directly from TreeDB's native
			// residual-provider secondary index (`r\x1f`) in bounded batches.
			if scanErr := rs.scanResidualProvidersFunc(func(r store.HTTPContract) (bool, error) {
				if !lookupProviderAcceptsPass(r, usingWire) || !methodMatchesQuery(r, normMethod) {
					return true, nil
				}
				foldMatch := !r.Subtree && providerIsCaseInsensitive(r) && (strings.EqualFold(r.Path, qP) ||
					(qTrimmed != "" && providerIgnoresTrailingSlash(r) && strings.EqualFold(r.Path, qTrimmed)) ||
					isParameterizedPathMatchFold(r.Path, qP, true) ||
					(qTrimmed != "" && providerIgnoresTrailingSlash(r) && isParameterizedPathMatchFold(r.Path, qTrimmed, true)))
				if foldMatch || (!r.Subtree && isParameterizedPathMatch(r.Path, qP)) ||
					(qTrimmed != "" && providerIgnoresTrailingSlash(r) && isParameterizedPathMatch(r.Path, qTrimmed)) ||
					(r.Subtree && isSubtreeMatchForProvider(r, qP)) {
					if providerGetServesHead(r) {
						hasImplicitHeadProvider = true
					}
					if !r.Subtree && providerIsCaseInsensitive(r) {
						hasCaseInsensitiveProvider = true
					}
					if providerIgnoresTrailingSlash(r) {
						hasTrailingSlashInsensitiveProvider = true
						if qTrimmed != "" {
							hasTrimmedSlashInsensitiveProvider = true
						}
					}
					addProvider(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
				}
				return true, nil
			}); scanErr != nil {
				return res, scanErr
			}
		}
	}

	if hasImplicitHeadProvider {
		for _, ep := range deferredExactHeadConsumers {
			addConsumer(ep)
		}
	}

	// Reverse trailing-slash consumer lookup: when querying a non-root route
	// served by a trailing-slash-insensitive provider (e.g. Express `/users`),
	// include consumers calling `/users/`, and vice versa when querying `/users/`.
	if hasTrailingSlashInsensitiveProvider && normPath != "/" && !strings.HasSuffix(normPath, "/") {
		slashPath := normPath + "/"
		for _, rs := range stores {
			if rs.Store == nil {
				continue
			}
			cRecs, cErr := rs.lookupContractsByPath(slashPath, ingestcontracts.RoleConsumer)
			if cErr != nil {
				return res, cErr
			}
			for _, r := range cRecs {
				if !methodMatchesQuery(r, normMethod) && !(normMethod == "GET" && hasImplicitHeadProvider && r.Method == "HEAD") {
					continue
				}
				addConsumer(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
			}
		}
	}
	if hasTrimmedSlashInsensitiveProvider && trimmedNormPath != "" {
		for _, rs := range stores {
			if rs.Store == nil {
				continue
			}
			cRecs, cErr := rs.lookupContractsByPath(trimmedNormPath, ingestcontracts.RoleConsumer)
			if cErr != nil {
				return res, cErr
			}
			for _, r := range cRecs {
				if !methodMatchesQuery(r, normMethod) && !(normMethod == "GET" && hasImplicitHeadProvider && r.Method == "HEAD") {
					continue
				}
				addConsumer(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
			}
		}
	}
	if hasCaseInsensitiveProvider || (hasRawEncodedProvider && strings.ContainsRune(normPath, '%')) {
		target := normPath
		if hasTrimmedSlashInsensitiveProvider && trimmedNormPath != "" {
			target = trimmedNormPath
		}
		allowTrim := hasTrailingSlashInsensitiveProvider || hasTrimmedSlashInsensitiveProvider
		for _, rs := range stores {
			if rs.Store == nil {
				continue
			}
			if scanErr := rs.scanContractsByNormalizedPathPrefixFunc("/", ingestcontracts.RoleConsumer, func(r store.HTTPContract) (bool, error) {
				if !methodMatchesQuery(r, normMethod) && !(normMethod == "GET" && hasImplicitHeadProvider && r.Method == "HEAD") {
					return true, nil
				}
				candPaths := []string{r.Path}
				if hasRawEncodedProvider && r.WirePath != "" && r.WirePath != r.Path {
					candPaths = append(candPaths, r.WirePath)
				}
				for _, consPath := range candPaths {
					if allowTrim && len(consPath) > 1 && strings.HasSuffix(consPath, "/") {
						consPath = strings.TrimSuffix(consPath, "/")
					}
					matched := false
					if hasCaseInsensitiveProvider {
						matched = strings.EqualFold(consPath, target) || (queryHasParam && isParameterizedPathMatchFold(target, consPath, true))
					} else {
						matched = consPath == target || (queryHasParam && isParameterizedPathMatch(target, consPath))
					}
					if matched {
						addConsumer(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
						break
					}
				}
				return true, nil
			}); scanErr != nil {
				return res, scanErr
			}
		}
	}

	// Reverse consumer lookup: when querying a parameterized route (e.g.
	// `http::GET::/users/{param}`) or a path with a Subtree provider (e.g.
	// `http::GET::/api`), retrieve matching concrete consumers via bounded
	// native TreeDB path-prefix streaming so LookupContract returns the same
	// bridges as CrossRepoContractBridges.
	if queryHasParam || hasExactSubtreeProvider {
		scanPrefix := staticSegmentPrefixBeforeParam(normPath)
		if hasCaseInsensitiveSubtreeProvider || (hasRawEncodedProvider && strings.ContainsRune(scanPrefix, '%')) {
			scanPrefix = "/"
		}
		for _, rs := range stores {
			if rs.Store == nil {
				continue
			}
			if scanErr := rs.scanContractsByNormalizedPathPrefixFunc(scanPrefix, ingestcontracts.RoleConsumer, func(r store.HTTPContract) (bool, error) {
				if !methodMatchesQuery(r, normMethod) && !(normMethod == "GET" && hasImplicitHeadProvider && r.Method == "HEAD") {
					return true, nil
				}
				candPaths := []string{r.Path}
				if hasRawEncodedProvider && r.WirePath != "" && r.WirePath != r.Path {
					candPaths = append(candPaths, r.WirePath)
				}
				for _, cp := range candPaths {
					paramMatch := queryHasParam && (isParameterizedPathMatch(normPath, cp) ||
						(hasTrailingSlashInsensitiveProvider && len(cp) > 1 && strings.HasSuffix(cp, "/") && isParameterizedPathMatch(normPath, strings.TrimSuffix(cp, "/"))))
					if paramMatch ||
						(hasExactSubtreeProvider && isSubtreeMatchFold(normPath, cp, hasCaseInsensitiveSubtreeProvider)) {
						addConsumer(ContractEndpoint{Repo: rs.Repo, HTTPContract: r})
						break
					}
				}
				return true, nil
			}); scanErr != nil {
				return res, scanErr
			}
		}
	}

	sortEndpoints(providers)
	sortEndpoints(consumers)
	report := matchEndpoints(providers, consumers, CrossRepoMatchOptions{})

	res.Providers = providers
	res.Consumers = consumers
	res.Bridges = report.Bridges
	return res, nil
}

// staticSegmentPrefixBeforeParam returns the longest leading static segment
// prefix of normPath before the first segment containing "{param}".
func staticSegmentPrefixBeforeParam(normPath string) string {
	trimmed := strings.TrimPrefix(normPath, "/")
	if trimmed == "" {
		return "/"
	}
	parts := strings.Split(trimmed, "/")
	var staticParts []string
	for _, seg := range parts {
		if strings.Contains(seg, "{param}") {
			break
		}
		staticParts = append(staticParts, seg)
	}
	if len(staticParts) == 0 {
		return "/"
	}
	return "/" + strings.Join(staticParts, "/")
}

type endpointIdentity struct {
	repo        string
	filePath    string
	line        int
	contractID  string
	framework   string
	handlerName string
	subtree     bool
}

func makeEndpointIdentity(ep ContractEndpoint) endpointIdentity {
	return endpointIdentity{
		repo:        ep.Repo,
		filePath:    ep.FilePath,
		line:        ep.Line,
		contractID:  ep.ContractID,
		framework:   ep.Framework,
		handlerName: ep.HandlerName,
		subtree:     ep.Subtree,
	}
}

// CrossRepoContractBridges streams consumers in bounded batches across the
// supplied stores and seeks provider candidates directly through TreeDB's
// native path secondary index (including ANY wildcards, net/http, Flask,
// Express, and Fastify GET->HEAD, and subtree/root prefix matching) without
// building a Go-heap sidecar index over the provider corpus.
func CrossRepoContractBridges(stores []RepoContractStore, opts CrossRepoMatchOptions) (ContractMatchReport, error) {
	var report ContractMatchReport

	filterMethod := ""
	if strings.TrimSpace(opts.Method) != "" {
		filterMethod = ingestcontracts.NormalizeHTTPMethod(opts.Method)
	}
	pathPrefix := strings.TrimSpace(opts.PathPrefix)
	normPrefix := ""
	if pathPrefix != "" {
		normPrefix, _ = ingestcontracts.NormalizeHTTPPath(pathPrefix)
	}

	matchedProvKeys := make(map[endpointIdentity]struct{})

	streamRole := func(rs RepoContractStore, role ingestcontracts.Role, fn func(store.HTTPContract) (bool, error)) error {
		if pathPrefix != "" {
			return rs.scanContractsByPathPrefixFunc(pathPrefix, role, fn)
		}
		return rs.scanContractsFunc(role, fn)
	}

	// Pass 1: Stream consumers in bounded batches and seek matching providers
	// via TreeDB's native path secondary index (exact path + <=6-segment
	// whole-segment parameterized paths + parent subtree paths), plus TreeDB's
	// native residual-provider secondary index (`r\x1f`) streamed in bounded batches.
	for _, crs := range stores {
		if crs.Store == nil {
			continue
		}
		err := streamRole(crs, ingestcontracts.RoleConsumer, func(c store.HTTPContract) (bool, error) {
			if !methodMatchesQuery(c, filterMethod) {
				return true, nil
			}
			report.TotalConsumers++
			epC := ContractEndpoint{Repo: crs.Repo, HTTPContract: c}
			consumerMatched := false

			type consumerPathPass struct {
				path      string
				usingWire bool
			}
			passes := []consumerPathPass{{path: c.Path, usingWire: false}}
			if c.WirePath != "" && c.WirePath != c.Path {
				passes = append(passes, consumerPathPass{path: c.WirePath, usingWire: true})
			}
			providerAcceptsPass := func(p store.HTTPContract, usingWire bool) bool {
				if usingWire {
					return providerMatchesRawEncodedPath(p)
				}
				return !providerMatchesRawEncodedPath(p) || c.WirePath == "" || c.WirePath == c.Path
			}

			seenParamProvs := make(map[endpointIdentity]struct{})
			seenSubtreeProvs := make(map[endpointIdentity]struct{})
			for _, pass := range passes {
				cPath := pass.path
				usingWire := pass.usingWire

				// 1a. Exact normalized path provider lookup via native path index.
				trimmedCPath := ""
				if len(cPath) > 1 && strings.HasSuffix(cPath, "/") {
					trimmedCPath = strings.TrimSuffix(cPath, "/")
				}
				for _, prs := range stores {
					if prs.Store == nil {
						continue
					}
					provs, lErr := prs.lookupContractsByPath(cPath, ingestcontracts.RoleProvider)
					if lErr != nil {
						return false, lErr
					}
					for _, p := range provs {
						if !providerAcceptsPass(p, usingWire) || providerRequiresSlashBoundary(p) {
							continue
						}
						if !methodMatchesQuery(p, filterMethod) {
							continue
						}
						if normPrefix != "" && !pathMatchesPrefix(p.Path, normPrefix) {
							continue
						}
						matchKind, factor, ok := exactMethodMatch(p, c)
						if !ok {
							continue
						}
						epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
						id := makeEndpointIdentity(epP)
						if _, dup := seenParamProvs[id]; dup {
							continue
						}
						seenParamProvs[id] = struct{}{}
						if bridge, linked := buildContractBridge(epP, epC, matchKind, factor, opts); linked {
							report.Bridges = append(report.Bridges, bridge)
							matchedProvKeys[id] = struct{}{}
							consumerMatched = true
						}
					}
					if trimmedCPath != "" {
						trimProvs, tErr := prs.lookupContractsByPath(trimmedCPath, ingestcontracts.RoleProvider)
						if tErr != nil {
							return false, tErr
						}
						for _, p := range trimProvs {
							if !providerAcceptsPass(p, usingWire) || !providerIgnoresTrailingSlash(p) || !methodMatchesQuery(p, filterMethod) {
								continue
							}
							if normPrefix != "" && !pathMatchesPrefix(p.Path, normPrefix) {
								continue
							}
							matchKind, factor, ok := exactMethodMatch(p, c)
							if !ok {
								continue
							}
							epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
							id := makeEndpointIdentity(epP)
							if _, dup := seenParamProvs[id]; dup {
								continue
							}
							seenParamProvs[id] = struct{}{}
							if bridge, linked := buildContractBridge(epP, epC, matchKind, factor, opts); linked {
								report.Bridges = append(report.Bridges, bridge)
								matchedProvKeys[id] = struct{}{}
								consumerMatched = true
							}
						}
					}
					// Case-insensitive exact lookup for non-lowercase consumer paths against
					// lowercase Express/Koa/NestJS providers.
					type lowerProbe struct {
						path    string
						trimmed bool
					}
					lowerC := strings.ToLower(cPath)
					lowerTrim := strings.ToLower(trimmedCPath)
					for _, probe := range []lowerProbe{{path: lowerC, trimmed: false}, {path: lowerTrim, trimmed: true}} {
						if probe.path == "" || probe.path == cPath || probe.path == trimmedCPath || (probe.trimmed && probe.path == lowerC) {
							continue
						}
						lProvs, lErr := prs.lookupContractsByPath(probe.path, ingestcontracts.RoleProvider)
						if lErr != nil {
							return false, lErr
						}
						for _, p := range lProvs {
							if !providerAcceptsPass(p, usingWire) || p.Subtree || !providerIsCaseInsensitive(p) || (probe.trimmed && !providerIgnoresTrailingSlash(p)) || !methodMatchesQuery(p, filterMethod) {
								continue
							}
							if normPrefix != "" && !pathMatchesPrefix(p.Path, normPrefix) {
								continue
							}
							matchKind, factor, ok := exactMethodMatch(p, c)
							if !ok {
								continue
							}
							epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
							id := makeEndpointIdentity(epP)
							if _, dup := seenParamProvs[id]; dup {
								continue
							}
							seenParamProvs[id] = struct{}{}
							if bridge, linked := buildContractBridge(epP, epC, matchKind, factor, opts); linked {
								report.Bridges = append(report.Bridges, bridge)
								matchedProvKeys[id] = struct{}{}
								consumerMatched = true
							}
						}
					}
				}

				// 1a-param. Whole-segment parameterized provider lookup via native path index
				// (exhaustive for all <=6-segment whole-segment parameterized providers).
				for _, cand := range wholeSegmentParamCandidates(cPath) {
					if normPrefix != "" && !pathMatchesPrefix(cand, normPrefix) {
						continue
					}
					for _, prs := range stores {
						if prs.Store == nil {
							continue
						}
						provs, lErr := prs.lookupContractsByPath(cand, ingestcontracts.RoleProvider)
						if lErr != nil {
							return false, lErr
						}
						for _, p := range provs {
							if !providerAcceptsPass(p, usingWire) || providerRequiresSlashBoundary(p) {
								continue
							}
							if !methodMatchesQuery(p, filterMethod) {
								continue
							}
							_, factor, ok := exactMethodMatch(p, c)
							if !ok {
								continue
							}
							epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
							id := makeEndpointIdentity(epP)
							if _, dup := seenParamProvs[id]; dup {
								continue
							}
							seenParamProvs[id] = struct{}{}
							if bridge, linked := buildContractBridge(epP, epC, "param", factor*0.95, opts); linked {
								report.Bridges = append(report.Bridges, bridge)
								matchedProvKeys[id] = struct{}{}
								consumerMatched = true
							}
						}
					}
				}
				if trimmedCPath != "" {
					for _, cand := range wholeSegmentParamCandidates(trimmedCPath) {
						if normPrefix != "" && !pathMatchesPrefix(cand, normPrefix) {
							continue
						}
						for _, prs := range stores {
							if prs.Store == nil {
								continue
							}
							provs, lErr := prs.lookupContractsByPath(cand, ingestcontracts.RoleProvider)
							if lErr != nil {
								return false, lErr
							}
							for _, p := range provs {
								if !providerAcceptsPass(p, usingWire) || providerRequiresSlashBoundary(p) || !providerIgnoresTrailingSlash(p) || !methodMatchesQuery(p, filterMethod) {
									continue
								}
								_, factor, ok := exactMethodMatch(p, c)
								if !ok {
									continue
								}
								epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
								id := makeEndpointIdentity(epP)
								if _, dup := seenParamProvs[id]; dup {
									continue
								}
								seenParamProvs[id] = struct{}{}
								if bridge, linked := buildContractBridge(epP, epC, "param", factor*0.95, opts); linked {
									report.Bridges = append(report.Bridges, bridge)
									matchedProvKeys[id] = struct{}{}
									consumerMatched = true
								}
							}
						}
					}
				}
				// Case-insensitive parameterized lookup for non-lowercase consumer paths
				// against lowercase Express/Koa/NestJS parameterized providers
				// (e.g. `fetch('/Users/42')` -> `app.get('/users/:id', h)`).
				type lowerParamProbe struct {
					base    string
					trimmed bool
				}
				lowerParamC := strings.ToLower(cPath)
				lowerParamTrim := strings.ToLower(trimmedCPath)
				for _, probe := range []lowerParamProbe{{base: lowerParamC, trimmed: false}, {base: lowerParamTrim, trimmed: true}} {
					if probe.base == "" || probe.base == cPath || probe.base == trimmedCPath || (probe.trimmed && probe.base == lowerParamC) {
						continue
					}
					for _, cand := range wholeSegmentParamCandidates(probe.base) {
						if normPrefix != "" && !pathMatchesPrefix(cand, normPrefix) {
							continue
						}
						for _, prs := range stores {
							if prs.Store == nil {
								continue
							}
							provs, lErr := prs.lookupContractsByPath(cand, ingestcontracts.RoleProvider)
							if lErr != nil {
								return false, lErr
							}
							for _, p := range provs {
								if !providerAcceptsPass(p, usingWire) || p.Subtree || !providerIsCaseInsensitive(p) || (probe.trimmed && !providerIgnoresTrailingSlash(p)) || !methodMatchesQuery(p, filterMethod) {
									continue
								}
								_, factor, ok := exactMethodMatch(p, c)
								if !ok {
									continue
								}
								epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
								id := makeEndpointIdentity(epP)
								if _, dup := seenParamProvs[id]; dup {
									continue
								}
								seenParamProvs[id] = struct{}{}
								if bridge, linked := buildContractBridge(epP, epC, "param", factor*0.95, opts); linked {
									report.Bridges = append(report.Bridges, bridge)
									matchedProvKeys[id] = struct{}{}
									consumerMatched = true
								}
							}
						}
					}
				}

				// 1b. Parent subtree provider lookup via native path index (including
				// root "/" and <=6-segment whole-segment parameterized ancestors).
				for _, parent := range wholeSegmentSubtreeAncestorCandidates(cPath) {
					if normPrefix != "" && !pathMatchesPrefix(parent, normPrefix) {
						continue
					}
					for _, prs := range stores {
						if prs.Store == nil {
							continue
						}
						provs, lErr := prs.lookupContractsByPath(parent, ingestcontracts.RoleProvider)
						if lErr != nil {
							return false, lErr
						}
						for _, p := range provs {
							if !providerAcceptsPass(p, usingWire) || !p.Subtree || !isSubtreeMatchForProvider(p, cPath) || !methodMatchesQuery(p, filterMethod) {
								continue
							}
							if !subtreeMethodMatch(p, c) {
								continue
							}
							epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
							id := makeEndpointIdentity(epP)
							if _, dup := seenSubtreeProvs[id]; dup {
								continue
							}
							seenSubtreeProvs[id] = struct{}{}
							if bridge, linked := buildContractBridge(epP, epC, "subtree", 0.85, opts); linked {
								report.Bridges = append(report.Bridges, bridge)
								matchedProvKeys[id] = struct{}{}
								consumerMatched = true
							}
						}
					}
				}
				if lowerSubC := strings.ToLower(cPath); lowerSubC != cPath {
					for _, parent := range wholeSegmentSubtreeAncestorCandidates(lowerSubC) {
						if normPrefix != "" && !pathMatchesPrefix(parent, normPrefix) {
							continue
						}
						for _, prs := range stores {
							if prs.Store == nil {
								continue
							}
							provs, lErr := prs.lookupContractsByPath(parent, ingestcontracts.RoleProvider)
							if lErr != nil {
								return false, lErr
							}
							for _, p := range provs {
								if !providerAcceptsPass(p, usingWire) || !p.Subtree || !providerIsCaseInsensitive(p) || !methodMatchesQuery(p, filterMethod) {
									continue
								}
								if !subtreeMethodMatch(p, c) {
									continue
								}
								epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
								id := makeEndpointIdentity(epP)
								if _, dup := seenSubtreeProvs[id]; dup {
									continue
								}
								seenSubtreeProvs[id] = struct{}{}
								if bridge, linked := buildContractBridge(epP, epC, "subtree", 0.85, opts); linked {
									report.Bridges = append(report.Bridges, bridge)
									matchedProvKeys[id] = struct{}{}
									consumerMatched = true
								}
							}
						}
					}
				}

				// 1c. Residual completeness pass: stream embedded-param and >6-segment
				// parameterized/subtree providers directly from TreeDB's native `r\x1f`
				// secondary index in bounded batches (zero Go-heap sidecar index).
				for _, prs := range stores {
					if prs.Store == nil {
						continue
					}
					if rErr := prs.scanResidualProvidersFunc(func(p store.HTTPContract) (bool, error) {
						if !providerAcceptsPass(p, usingWire) || !methodMatchesQuery(p, filterMethod) {
							return true, nil
						}
						if normPrefix != "" && !pathMatchesPrefix(p.Path, normPrefix) {
							return true, nil
						}
						epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
						if !p.Subtree && providerIsCaseInsensitive(p) && ((strings.EqualFold(p.Path, cPath) && p.Path != cPath) || (trimmedCPath != "" && providerIgnoresTrailingSlash(p) && strings.EqualFold(p.Path, trimmedCPath) && p.Path != trimmedCPath)) {
							if matchKind, factor, ok := exactMethodMatch(p, c); ok {
								id := makeEndpointIdentity(epP)
								if _, dup := seenParamProvs[id]; !dup {
									seenParamProvs[id] = struct{}{}
									if bridge, linked := buildContractBridge(epP, epC, matchKind, factor, opts); linked {
										report.Bridges = append(report.Bridges, bridge)
										matchedProvKeys[id] = struct{}{}
										consumerMatched = true
									}
								}
							}
						} else if !providerRequiresSlashBoundary(p) && (isParameterizedPathMatch(p.Path, cPath) ||
							(trimmedCPath != "" && providerIgnoresTrailingSlash(p) && isParameterizedPathMatch(p.Path, trimmedCPath)) ||
							(!p.Subtree && providerIsCaseInsensitive(p) && (isParameterizedPathMatchFold(p.Path, cPath, true) || (trimmedCPath != "" && providerIgnoresTrailingSlash(p) && isParameterizedPathMatchFold(p.Path, trimmedCPath, true))))) {
							if _, factor, ok := exactMethodMatch(p, c); ok {
								id := makeEndpointIdentity(epP)
								if _, dup := seenParamProvs[id]; !dup {
									seenParamProvs[id] = struct{}{}
									if bridge, linked := buildContractBridge(epP, epC, "param", factor*0.95, opts); linked {
										report.Bridges = append(report.Bridges, bridge)
										matchedProvKeys[id] = struct{}{}
										consumerMatched = true
									}
								}
							}
						} else if p.Subtree && isSubtreeMatchForProvider(p, cPath) && subtreeMethodMatch(p, c) {
							id := makeEndpointIdentity(epP)
							if _, dup := seenSubtreeProvs[id]; !dup {
								seenSubtreeProvs[id] = struct{}{}
								if bridge, linked := buildContractBridge(epP, epC, "subtree", 0.85, opts); linked {
									report.Bridges = append(report.Bridges, bridge)
									matchedProvKeys[id] = struct{}{}
									consumerMatched = true
								}
							}
						}
						return true, nil
					}); rErr != nil {
						return false, rErr
					}
				}
			}

			if !consumerMatched {
				report.UnmatchedConsumers = append(report.UnmatchedConsumers, epC)
			}
			return true, nil
		})
		if err != nil {
			return ContractMatchReport{}, err
		}
	}

	// Pass 2: Stream providers in bounded batches to tally TotalProviders and
	// collect UnmatchedProviders without retaining a full provider index in RAM.
	for _, prs := range stores {
		if prs.Store == nil {
			continue
		}
		err := streamRole(prs, ingestcontracts.RoleProvider, func(p store.HTTPContract) (bool, error) {
			if !methodMatchesQuery(p, filterMethod) {
				return true, nil
			}
			report.TotalProviders++
			epP := ContractEndpoint{Repo: prs.Repo, HTTPContract: p}
			if _, matched := matchedProvKeys[makeEndpointIdentity(epP)]; !matched {
				report.UnmatchedProviders = append(report.UnmatchedProviders, epP)
			}
			return true, nil
		})
		if err != nil {
			return ContractMatchReport{}, err
		}
	}

	sortEndpoints(report.UnmatchedProviders)
	sortEndpoints(report.UnmatchedConsumers)
	sortBridges(report.Bridges)
	return report, nil
}

func matchEndpoints(providers, consumers []ContractEndpoint, opts CrossRepoMatchOptions) ContractMatchReport {
	report := ContractMatchReport{
		TotalProviders: len(providers),
		TotalConsumers: len(consumers),
	}

	matchedProv := make([]bool, len(providers))
	matchedCons := make([]bool, len(consumers))

	for ci, c := range consumers {
		for pi, p := range providers {
			rawConsPath := consumerPathForProvider(c.HTTPContract, p.HTTPContract)
			consumerPath := rawConsPath
			if providerIgnoresTrailingSlash(p.HTTPContract) && len(consumerPath) > 1 && strings.HasSuffix(consumerPath, "/") {
				consumerPath = strings.TrimSuffix(consumerPath, "/")
			}
			exactPathMatch := p.Path == consumerPath || (providerIsCaseInsensitive(p.HTTPContract) && strings.EqualFold(p.Path, consumerPath))
			if !providerRequiresSlashBoundary(p.HTTPContract) && exactPathMatch {
				if matchKind, factor, ok := exactMethodMatch(p.HTTPContract, c.HTTPContract); ok {
					if bridge, linked := buildContractBridge(p, c, matchKind, factor, opts); linked {
						report.Bridges = append(report.Bridges, bridge)
						matchedProv[pi] = true
						matchedCons[ci] = true
					}
				}
				continue
			}
			paramPathMatch := isParameterizedPathMatch(p.Path, consumerPath) || (providerIsCaseInsensitive(p.HTTPContract) && isParameterizedPathMatchFold(p.Path, consumerPath, true))
			if !providerRequiresSlashBoundary(p.HTTPContract) && paramPathMatch {
				if _, factor, ok := exactMethodMatch(p.HTTPContract, c.HTTPContract); ok {
					if bridge, linked := buildContractBridge(p, c, "param", factor*0.95, opts); linked {
						report.Bridges = append(report.Bridges, bridge)
						matchedProv[pi] = true
						matchedCons[ci] = true
					}
				}
				continue
			}
			if p.Subtree && isSubtreeMatchForProvider(p.HTTPContract, rawConsPath) && subtreeMethodMatch(p.HTTPContract, c.HTTPContract) {
				if bridge, linked := buildContractBridge(p, c, "subtree", 0.85, opts); linked {
					report.Bridges = append(report.Bridges, bridge)
					matchedProv[pi] = true
					matchedCons[ci] = true
				}
			}
		}
	}

	for i, p := range providers {
		if !matchedProv[i] {
			report.UnmatchedProviders = append(report.UnmatchedProviders, p)
		}
	}
	for i, c := range consumers {
		if !matchedCons[i] {
			report.UnmatchedConsumers = append(report.UnmatchedConsumers, c)
		}
	}

	sortBridges(report.Bridges)
	return report
}

// providerGetServesHead reports whether a GET provider implicitly serves HEAD
// requests (Go net/http ServeMux, Python Flask, Express, and Fastify v4+ default
// `exposeHeadRoutes: true` all do this automatically).
// providerRequiresSlashBoundary reports whether a non-root subtree/catch-all
// provider (e.g. ServeMux `/files/` or `/files/{path...}`, Fastify/Express
// `/files/*`, Gin `/files/*p`, FastAPI `/files/{rest:path}`, Flask `/files/<path:rest>`)
// requires a trailing slash boundary and therefore does not directly serve unslashed `/files`.
func providerRequiresSlashBoundary(p store.HTTPContract) bool {
	if p.Role != ingestcontracts.RoleProvider || !p.Subtree {
		return false
	}
	return p.Path != "/" || providerSubtreeRequiresNonEmptyRemainder(p)
}

// providerIsCaseInsensitive reports whether a provider framework matches route
// paths (including catch-all/subtree prefixes) case-insensitively by default
// (Express, Koa, NestJS), honoring explicit `CaseSensitive` opt-ins
// (e.g. `express.Router({ caseSensitive: true })`).
func providerIsCaseInsensitive(p store.HTTPContract) bool {
	if p.Role != ingestcontracts.RoleProvider || p.CaseSensitive {
		return false
	}
	switch p.Framework {
	case "express", "koa", "nestjs":
		return true
	default:
		return false
	}
}

// providerIgnoresTrailingSlash reports whether a non-subtree provider framework
// accepts an optional trailing slash on non-root routes by default (Express, Koa, NestJS),
// honoring explicit `StrictTrailingSlash` opt-ins.
func providerIgnoresTrailingSlash(p store.HTTPContract) bool {
	if p.Role != ingestcontracts.RoleProvider || p.Subtree || p.StrictTrailingSlash {
		return false
	}
	switch p.Framework {
	case "express", "koa", "nestjs":
		return true
	default:
		return false
	}
}

func providerGetServesHead(p store.HTTPContract) bool {
	if p.NoImplicitHead || p.Method != "GET" {
		return false
	}
	return p.Framework == "net/http" || p.Framework == "flask" || p.Framework == "express" || p.Framework == "fastify" || p.Framework == "nestjs"
}

func exactMethodMatch(p, c store.HTTPContract) (matchKind string, factor float64, ok bool) {
	switch {
	case p.Method == c.Method:
		return "exact", 1.0, true
	case providerGetServesHead(p) && c.Method == "HEAD":
		return "exact", 1.0, true
	case p.Method == "ANY" || c.Method == "ANY":
		return "any_method", 0.95, true
	default:
		return "", 0, false
	}
}

func subtreeMethodMatch(p, c store.HTTPContract) bool {
	if p.Method == c.Method || p.Method == "ANY" || c.Method == "ANY" {
		return true
	}
	return providerGetServesHead(p) && c.Method == "HEAD"
}

func providerSubtreeRequiresNonEmptyRemainder(p store.HTTPContract) bool {
	return p.Role == ingestcontracts.RoleProvider && p.Subtree && (p.Framework == "flask" || p.Framework == "django")
}

func isSubtreeMatchForProvider(p store.HTTPContract, consumerPath string) bool {
	if !isSubtreeMatchFold(p.Path, consumerPath, providerIsCaseInsensitive(p)) {
		return false
	}
	if providerSubtreeRequiresNonEmptyRemainder(p) {
		if p.Path == "/" {
			return len(consumerPath) > 1
		}
		pSegs := strings.Split(strings.TrimPrefix(p.Path, "/"), "/")
		cSegs := strings.Split(strings.TrimPrefix(consumerPath, "/"), "/")
		if len(cSegs) == len(pSegs)+1 && cSegs[len(pSegs)] == "" {
			return false
		}
	}
	return true
}

func isSubtreeMatch(providerPath, consumerPath string) bool {
	return isSubtreeMatchFold(providerPath, consumerPath, false)
}

func isSubtreeMatchFold(providerPath, consumerPath string, fold bool) bool {
	if providerPath == "/" {
		return consumerPath != "/" && strings.HasPrefix(consumerPath, "/")
	}
	if consumerPath == "/" || providerPath == "" || consumerPath == "" {
		return false
	}
	pSegs := strings.Split(strings.TrimPrefix(providerPath, "/"), "/")
	cSegs := strings.Split(strings.TrimPrefix(consumerPath, "/"), "/")
	if len(pSegs) >= len(cSegs) {
		return false
	}
	for i := range pSegs {
		if !segmentMatchesParamFold(pSegs[i], cSegs[i], fold) {
			return false
		}
	}
	return true
}

// segmentMatchesParam reports whether a provider segment matches a concrete
// consumer segment, supporting both whole-segment `{param}` and embedded
// placeholders with literal prefixes/suffixes (e.g. `{param}.json`, `v{param}.json`).
func segmentMatchesParam(provSeg, consSeg string) bool {
	return segmentMatchesParamFold(provSeg, consSeg, false)
}

func segmentMatchesParamFold(provSeg, consSeg string, fold bool) bool {
	if provSeg == consSeg || (fold && strings.EqualFold(provSeg, consSeg)) {
		return true
	}
	if consSeg == "" {
		return false
	}
	if provSeg == "{param}" {
		return true
	}
	if !strings.Contains(provSeg, "{param}") {
		return false
	}
	parts := strings.Split(provSeg, "{param}")
	rem := consSeg
	if fold {
		rem = strings.ToLower(consSeg)
		for i := range parts {
			parts[i] = strings.ToLower(parts[i])
		}
	}
	if !strings.HasPrefix(rem, parts[0]) {
		return false
	}
	rem = rem[len(parts[0]):]
	last := parts[len(parts)-1]
	if !strings.HasSuffix(rem, last) {
		return false
	}
	rem = rem[:len(rem)-len(last)]
	if len(parts) == 2 {
		return len(rem) > 0
	}
	pos := 0
	for _, mid := range parts[1 : len(parts)-1] {
		if pos >= len(rem) {
			return false
		}
		idx := strings.Index(rem[pos+1:], mid)
		if idx < 0 {
			return false
		}
		pos = pos + 1 + idx + len(mid)
	}
	return pos < len(rem)
}

// wholeSegmentParamCandidates returns the complete set of whole-segment
// `{param}` substitutions for paths with <=6 concrete segments (at most 63
// point probes against TreeDB's native path secondary index). Paths with >6
// segments are covered completely by TreeDB's native residual-provider index.
func wholeSegmentParamCandidates(normPath string) []string {
	if normPath == "" || normPath == "/" {
		return nil
	}
	segs := strings.Split(strings.TrimPrefix(normPath, "/"), "/")
	if len(segs) > store.MaxExactWholeParamSegments {
		return nil
	}
	var concreteIdxs []int
	for i, s := range segs {
		if s != "" && s != "{param}" {
			concreteIdxs = append(concreteIdxs, i)
		}
	}
	k := len(concreteIdxs)
	if k == 0 {
		return nil
	}
	limit := 1 << k
	buf := make([]string, len(segs))
	out := make([]string, 0, limit-1)
	for mask := 1; mask < limit; mask++ {
		copy(buf, segs)
		for bit := 0; bit < k; bit++ {
			if mask&(1<<bit) != 0 {
				buf[concreteIdxs[bit]] = "{param}"
			}
		}
		out = append(out, "/"+strings.Join(buf, "/"))
	}
	return out
}

// wholeSegmentSubtreeAncestorCandidates returns literal parent prefixes of
// normPath plus complete whole-segment `{param}` variants for each parent with
// <=6 segments. Deeper or embedded-parameter subtree providers are covered by
// the residual provider pass.
func wholeSegmentSubtreeAncestorCandidates(normPath string) []string {
	parents := parentPaths(normPath)
	if len(parents) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(parents)*2)
	out := make([]string, 0, len(parents)*2)
	for _, parent := range parents {
		if _, dup := seen[parent]; !dup {
			seen[parent] = struct{}{}
			out = append(out, parent)
		}
		for _, cand := range wholeSegmentParamCandidates(parent) {
			if _, dup := seen[cand]; !dup {
				seen[cand] = struct{}{}
				out = append(out, cand)
			}
		}
	}
	return out
}

// isParameterizedPathMatch reports whether providerPath matches consumerPath by
// substituting one or more concrete consumer segments with `{param}` placeholders
// in providerPath (same segment count, strictly different paths).
func isParameterizedPathMatch(providerPath, consumerPath string) bool {
	return isParameterizedPathMatchFold(providerPath, consumerPath, false)
}

func isParameterizedPathMatchFold(providerPath, consumerPath string, fold bool) bool {
	if providerPath == consumerPath || (fold && strings.EqualFold(providerPath, consumerPath)) || providerPath == "/" || consumerPath == "/" {
		return false
	}
	pSegs := strings.Split(strings.TrimPrefix(providerPath, "/"), "/")
	cSegs := strings.Split(strings.TrimPrefix(consumerPath, "/"), "/")
	if len(pSegs) != len(cSegs) {
		return false
	}
	matchedParam := false
	for i := range pSegs {
		if pSegs[i] == cSegs[i] || (fold && strings.EqualFold(pSegs[i], cSegs[i])) {
			continue
		}
		if segmentMatchesParamFold(pSegs[i], cSegs[i], fold) {
			matchedParam = true
			continue
		}
		return false
	}
	return matchedParam
}

func providerMatchesRawEncodedPath(p store.HTTPContract) bool {
	return p.Role == ingestcontracts.RoleProvider && (p.Framework == "express" || p.Framework == "nestjs")
}

func consumerPathForProvider(c, p store.HTTPContract) string {
	if providerMatchesRawEncodedPath(p) && c.WirePath != "" {
		return c.WirePath
	}
	return c.Path
}

func pathHasUnencodedNonWireChars(path string) bool {
	for i := 0; i < len(path); i++ {
		if path[i] <= 0x20 || path[i] >= 0x7f {
			return true
		}
	}
	return false
}

func buildContractBridge(p, c ContractEndpoint, matchKind string, factor float64, opts CrossRepoMatchOptions) (ContractBridge, bool) {
	if providerMatchesRawEncodedPath(p.HTTPContract) && pathHasUnencodedNonWireChars(p.Path) {
		return ContractBridge{}, false
	}
	crossRepo := p.Repo != c.Repo
	if opts.CrossRepoOnly && !crossRepo {
		return ContractBridge{}, false
	}
	conf := roundConfidence(minFloat(p.Confidence, c.Confidence) * factor)
	if opts.MinConfidence > 0 && conf < opts.MinConfidence {
		return ContractBridge{}, false
	}
	bridgeMethod := p.Method
	if (bridgeMethod == "ANY" || (providerGetServesHead(p.HTTPContract) && c.Method == "HEAD")) && c.Method != "" {
		bridgeMethod = c.Method
	}
	bridgePath := c.Path
	if matchKind != "subtree" {
		bridgePath = p.Path
	}
	return ContractBridge{
		ContractID: ingestcontracts.CanonicalContractID(bridgeMethod, bridgePath),
		Method:     bridgeMethod,
		Path:       bridgePath,
		MatchKind:  matchKind,
		Confidence: conf,
		CrossRepo:  crossRepo,
		Provider:   p,
		Consumer:   c,
	}, true
}

func sortBridges(bridges []ContractBridge) {
	sort.Slice(bridges, func(i, j int) bool {
		a, b := bridges[i], bridges[j]
		if a.ContractID != b.ContractID {
			return a.ContractID < b.ContractID
		}
		if a.Provider.Repo != b.Provider.Repo {
			return a.Provider.Repo < b.Provider.Repo
		}
		if a.Provider.FilePath != b.Provider.FilePath {
			return a.Provider.FilePath < b.Provider.FilePath
		}
		if a.Provider.Line != b.Provider.Line {
			return a.Provider.Line < b.Provider.Line
		}
		if a.Consumer.Repo != b.Consumer.Repo {
			return a.Consumer.Repo < b.Consumer.Repo
		}
		if a.Consumer.FilePath != b.Consumer.FilePath {
			return a.Consumer.FilePath < b.Consumer.FilePath
		}
		return a.Consumer.Line < b.Consumer.Line
	})
}

func methodMatchesQuery(contract store.HTTPContract, queryMethod string) bool {
	if queryMethod == "" || queryMethod == "ANY" {
		return true
	}
	if contract.Method == queryMethod || contract.Method == "ANY" {
		return true
	}
	// Go net/http ServeMux, Python Flask, Express, and Fastify GET routes also serve HEAD requests.
	if queryMethod == "HEAD" && contract.Role == ingestcontracts.RoleProvider && providerGetServesHead(contract) {
		return true
	}
	return false
}

func pathMatchesPrefix(path, normPrefix string) bool {
	if normPrefix == "" || normPrefix == "/" {
		return true
	}
	return path == normPrefix || strings.HasPrefix(path, normPrefix+"/")
}

func parentPaths(normPath string) []string {
	if normPath == "" || normPath == "/" {
		return nil
	}
	var out []string
	cur := normPath
	for {
		idx := strings.LastIndexByte(cur, '/')
		if idx < 0 {
			break
		}
		if idx == 0 {
			out = append(out, "/")
			break
		}
		cur = cur[:idx]
		out = append(out, cur)
	}
	return out
}

func sortEndpoints(eps []ContractEndpoint) {
	sort.Slice(eps, func(i, j int) bool {
		if eps[i].ContractID != eps[j].ContractID {
			return eps[i].ContractID < eps[j].ContractID
		}
		if eps[i].Repo != eps[j].Repo {
			return eps[i].Repo < eps[j].Repo
		}
		if eps[i].FilePath != eps[j].FilePath {
			return eps[i].FilePath < eps[j].FilePath
		}
		if eps[i].Line != eps[j].Line {
			return eps[i].Line < eps[j].Line
		}
		return eps[i].Role < eps[j].Role
	})
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func roundConfidence(v float64) float64 {
	return math.Round(v*1000) / 1000
}
