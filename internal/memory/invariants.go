package memory

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
)

const (
	// InvariantClassFailureContainment marks invariants ensuring faults remain
	// contained to a bounded component or request blast radius.
	InvariantClassFailureContainment = "failure_containment"
	// InvariantClassLiveness marks invariants governing lock/wait/retry/fence
	// termination and shutdown progress.
	InvariantClassLiveness = "liveness"
	// InvariantClassLockOrder marks invariants defining required lock or fence
	// acquisition ordering.
	InvariantClassLockOrder = "lock_order"
	// InvariantClassTrustBoundary marks invariants guarding validation,
	// sanitization, or authority checks across trust boundaries.
	InvariantClassTrustBoundary = "trust_boundary"
	// InvariantClassDurability marks invariants governing WAL sync, crash
	// recovery, replay, or idempotent persistence.
	InvariantClassDurability = "durability"

	// StaleCodePrefix labels git code-drift warnings surfaced by the Living
	// Invariant Twin when anchored files changed after memory retention.
	StaleCodePrefix = "[STALE CODE]"

	defaultInvariantMaxTokens  = 1200
	minInvariantMaxTokens      = 200
	maxInvariantMaxTokens      = 12000
	defaultInvariantMaxResults = 20
	maxInvariantMaxResults     = 50
	maxInvariantProbePaths     = 64
	maxInvariantProbeSymbols   = 64
	maxInvariantProbeCallers   = 64
	maxInvariantBodyTokens     = 320
)

var validInvariantClasses = map[string]bool{
	InvariantClassFailureContainment: true,
	InvariantClassLiveness:           true,
	InvariantClassLockOrder:          true,
	InvariantClassTrustBoundary:      true,
	InvariantClassDurability:         true,
}

// ValidInvariantClasses returns the canonical list of supported invariant_class values.
func ValidInvariantClasses() []string {
	return []string{
		InvariantClassFailureContainment,
		InvariantClassLiveness,
		InvariantClassLockOrder,
		InvariantClassTrustBoundary,
		InvariantClassDurability,
	}
}

// NormalizeInvariantClass trims and lowercases raw, validating it against the
// supported invariant classes when non-empty.
func NormalizeInvariantClass(raw string) (string, error) {
	cls := strings.ToLower(strings.TrimSpace(raw))
	if cls == "" {
		return "", nil
	}
	if !validInvariantClasses[cls] {
		return "", fmt.Errorf("unsupported invariant_class %q (want %s)", raw, strings.Join(ValidInvariantClasses(), ", "))
	}
	return cls, nil
}

// TouchedInvariantOptions configures MatchTouchedInvariants.
type TouchedInvariantOptions struct {
	Namespace               string
	ChangedPaths            []string
	ChangedSymbols          []string
	CallerSymbols           []string
	Ref                     string
	MaxTokens               int
	MaxResults              int
	ExcludeInjectionFlagged *bool
}

// TouchedInvariantMatch is an active invariant matched against a PR's changed
// files, changed symbols, or 1-hop untouched callers via native TreeDB indexes.
type TouchedInvariantMatch struct {
	Memory         MemoryView `json:"memory"`
	MatchKind      string     `json:"match_kind"` // "path" | "symbol" | "caller"
	MatchedPaths   []string   `json:"matched_paths,omitempty"`
	MatchedSymbols []string   `json:"matched_symbols,omitempty"`
	MatchedCallers []string   `json:"matched_callers,omitempty"`
	Score          int        `json:"score,omitempty"`
}

// MatchTouchedInvariants intersects active kind="invariant" memories with
// changed file paths, changed symbols, and 1-hop untouched caller symbols using
// TreeDB's native ColAgentMemories and ColMemoryEdges secondary indexes (zero
// sidecar stores and zero full-collection scans). Drifted invariants retain
// [STALE CODE] warnings against opts.Ref (or git HEAD). Results are ranked
// deterministically and strictly bounded by MaxResults and MaxTokens.
func (s *Service) MatchTouchedInvariants(ctx context.Context, opts TouchedInvariantOptions) ([]TouchedInvariantMatch, error) {
	if s == nil || s.store == nil || s.store.AgentMemories == nil {
		return nil, errors.New("memory store is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	changedPaths := normalizeProbePaths(opts.ChangedPaths, maxInvariantProbePaths)
	changedSyms := normalizeProbeSymbols(opts.ChangedSymbols, maxInvariantProbeSymbols)
	callerSyms := normalizeProbeSymbols(opts.CallerSymbols, maxInvariantProbeCallers)
	if len(changedPaths) == 0 && len(changedSyms) == 0 && len(callerSyms) == 0 {
		return nil, nil
	}

	maxTokens := opts.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultInvariantMaxTokens
	}
	if maxTokens < minInvariantMaxTokens {
		maxTokens = minInvariantMaxTokens
	}
	if maxTokens > maxInvariantMaxTokens {
		maxTokens = maxInvariantMaxTokens
	}
	maxResults := opts.MaxResults
	if maxResults <= 0 {
		maxResults = defaultInvariantMaxResults
	}
	if maxResults > maxInvariantMaxResults {
		maxResults = maxInvariantMaxResults
	}
	excludeInj := true
	if opts.ExcludeInjectionFlagged != nil {
		excludeInj = *opts.ExcludeInjectionFlagged
	}
	nsFilter := strings.ToLower(strings.TrimSpace(opts.Namespace))

	repoDir := strings.TrimSpace(s.store.Config().RepoDir)
	explicitGitRef := strings.TrimSpace(opts.Ref) != ""
	targetSHA := ""
	if explicitGitRef {
		if err := validateGitRefToken(opts.Ref); err != nil {
			return nil, err
		}
		if repoDir == "" {
			return nil, errors.New("MatchTouchedInvariants ref requires a configured repository directory")
		}
		sha, err := gitResolveCommit(ctx, repoDir, opts.Ref)
		if err != nil {
			return nil, fmt.Errorf("MatchTouchedInvariants ref failed closed: %w", err)
		}
		targetSHA = sha
	} else if repoDir != "" {
		if sha, ok := ingest.ResolveGitHeadFast(ctx, repoDir); ok {
			targetSHA = sha
		}
	}

	changedPathSet := make(map[string]string, len(changedPaths))
	for _, p := range changedPaths {
		changedPathSet[strings.ToLower(p)] = p
	}
	changedSymSet := make(map[string]string, len(changedSyms))
	for _, sym := range changedSyms {
		changedSymSet[strings.ToLower(sym)] = sym
	}
	callerSymSet := make(map[string]string, len(callerSyms))
	for _, sym := range callerSyms {
		callerSymSet[strings.ToLower(sym)] = sym
	}

	candidateIDs := make(map[string]struct{}, len(changedPaths)+len(changedSyms)+len(callerSyms))
	addCandidate := func(id string) {
		if id != "" {
			candidateIDs[id] = struct{}{}
		}
	}

	// 1. Direct path index lookups in ColAgentMemories.
	if len(changedPaths) > 0 && hasCollectionIndex(s.store.AgentMemories, "linked_paths") {
		for _, p := range changedPaths {
			ids, err := s.store.AgentMemories.FindByIndexValue("linked_paths", p)
			if err != nil {
				return nil, fmt.Errorf("query invariant linked_paths index: %w", err)
			}
			for _, id := range ids {
				addCandidate(string(id))
			}
		}
	}

	// 2. Native edge lookups in ColMemoryEdges (dst_entity index) for paths,
	//    changed symbols, and 1-hop untouched callers.
	if s.store.MemoryEdges != nil && hasCollectionIndex(s.store.MemoryEdges, "dst_entity") {
		edgeReader, err := doccodec.NewReader(s.store.MemoryEdges)
		if err != nil {
			return nil, fmt.Errorf("open memory_edges reader: %w", err)
		}
		defer edgeReader.Close()

		var edgeBuf []byte
		lookupDst := func(dstEntity string) error {
			eids, fErr := s.store.MemoryEdges.FindByIndexValue("dst_entity", dstEntity)
			if fErr != nil {
				return fmt.Errorf("query memory_edges dst_entity index: %w", fErr)
			}
			for _, eid := range eids {
				raw, nextBuf, found, gErr := edgeReader.GetIntoJSON(eid, edgeBuf)
				edgeBuf = nextBuf
				if gErr != nil || !found || len(raw) == 0 {
					continue
				}
				var edge EdgeRecord
				if DecodeEdgeRecord(raw, &edge) != nil {
					continue
				}
				if !edge.Active || edge.MemoryID == "" {
					continue
				}
				if nsFilter != "" && strings.ToLower(edge.Namespace) != nsFilter {
					continue
				}
				addCandidate(edge.MemoryID)
			}
			return nil
		}

		seenDst := make(map[string]struct{}, len(changedPaths)+len(changedSyms)+len(callerSyms))
		probeDst := func(dst string) error {
			if _, dup := seenDst[dst]; dup {
				return nil
			}
			seenDst[dst] = struct{}{}
			return lookupDst(dst)
		}

		for _, p := range changedPaths {
			if err := probeDst("path:" + strings.ToLower(p)); err != nil {
				return nil, err
			}
		}
		for _, sym := range changedSyms {
			if err := probeDst("symbol:" + strings.ToLower(sym)); err != nil {
				return nil, err
			}
		}
		for _, sym := range callerSyms {
			if err := probeDst("symbol:" + strings.ToLower(sym)); err != nil {
				return nil, err
			}
		}
	}

	if len(candidateIDs) == 0 {
		return nil, nil
	}

	// Deterministic candidate read order.
	sortedIDs := make([]string, 0, len(candidateIDs))
	for id := range candidateIDs {
		sortedIDs = append(sortedIDs, id)
	}
	sort.Strings(sortedIDs)

	memReader, err := doccodec.NewReader(s.store.AgentMemories)
	if err != nil {
		return nil, fmt.Errorf("open agent_memories reader: %w", err)
	}
	defer memReader.Close()

	nowUnix := time.Now().UTC().Unix()
	diffCache := make(map[string]commitDriftCheck)
	fileHashCache := make(map[string]string)

	type rankedInvariant struct {
		match     TouchedInvariantMatch
		updatedAt int64
	}
	ranked := make([]rankedInvariant, 0, len(sortedIDs))
	var rawBuf []byte

	for _, id := range sortedIDs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, nextBuf, found, gErr := memReader.GetIntoJSON([]byte(id), rawBuf)
		rawBuf = nextBuf
		if gErr != nil || !found || len(raw) == 0 {
			continue
		}
		var rec MemoryRecord
		if DecodeMemoryRecord(raw, &rec) != nil {
			continue
		}
		if !rec.Active {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(rec.Kind), "invariant") {
			continue
		}
		if nsFilter != "" && strings.ToLower(rec.Namespace) != nsFilter {
			continue
		}
		if rec.ExpiresAt > 0 && rec.ExpiresAt <= nowUnix {
			continue
		}
		if rec.ValidFrom > 0 && rec.ValidFrom > nowUnix {
			continue
		}
		if rec.ValidUntil > 0 && rec.ValidUntil < nowUnix {
			continue
		}

		injSigs := ScanPromptInjection(rec.Title, rec.Body)
		if excludeInj && len(injSigs) > 0 {
			continue
		}

		matchedPaths, matchedSymbols, matchedCallers := intersectInvariantAnchors(rec, changedPathSet, changedSymSet, callerSymSet)
		if len(matchedPaths) == 0 && len(matchedSymbols) == 0 && len(matchedCallers) == 0 {
			continue
		}

		v := recordToView(rec, 0)
		if len(injSigs) > 0 {
			v.InjectionWarning = true
			v.InjectionSignals = injSigs
		}
		if err := s.applyDriftCheck(ctx, repoDir, targetSHA, explicitGitRef, rec, &v, diffCache, fileHashCache); err != nil {
			return nil, err
		}
		if v.StaleCodeWarning && !strings.HasPrefix(v.StaleCodeReason, StaleCodePrefix) && !strings.Contains(v.StaleCodeReason, "[STALE_DOC_DRIFT]") {
			if strings.TrimSpace(v.StaleCodeReason) == "" {
				v.StaleCodeReason = StaleCodePrefix + " linked code changed since memory retention"
			} else {
				v.StaleCodeReason = StaleCodePrefix + " " + v.StaleCodeReason
			}
		}

		matchKind := "caller"
		score := 0
		if len(matchedPaths) > 0 {
			matchKind = "path"
			score += 100
		}
		if len(matchedSymbols) > 0 {
			if matchKind != "path" {
				matchKind = "symbol"
			}
			score += 70
		}
		if len(matchedCallers) > 0 {
			score += 40
		}
		if v.StaleCodeWarning {
			score += 15
		}
		score += verificationRank(v.VerificationStatus) * 4
		score += int(v.Confidence * 10)
		v.Score = float64(score)

		ranked = append(ranked, rankedInvariant{
			match: TouchedInvariantMatch{
				Memory:         v,
				MatchKind:      matchKind,
				MatchedPaths:   matchedPaths,
				MatchedSymbols: matchedSymbols,
				MatchedCallers: matchedCallers,
				Score:          score,
			},
			updatedAt: rec.UpdatedAt,
		})
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].match.Score != ranked[j].match.Score {
			return ranked[i].match.Score > ranked[j].match.Score
		}
		if ranked[i].updatedAt != ranked[j].updatedAt {
			return ranked[i].updatedAt > ranked[j].updatedAt
		}
		return ranked[i].match.Memory.ID < ranked[j].match.Memory.ID
	})

	out := make([]TouchedInvariantMatch, 0, min(len(ranked), maxResults))
	usedTokens := 0
	for _, item := range ranked {
		if len(out) >= maxResults || usedTokens >= maxTokens {
			break
		}
		mv := item.match.Memory
		headerCost := EstimateTokens(mv.Title) + 24
		remaining := maxTokens - usedTokens - headerCost
		if remaining <= 24 {
			break
		}
		body := strings.TrimSpace(mv.Body)
		perInvCap := min(remaining, maxInvariantBodyTokens)
		if EstimateTokens(body) > perInvCap {
			body = truncateToTokens(body, perInvCap)
		}
		cost := headerCost + EstimateTokens(body)
		if usedTokens+cost > maxTokens && len(out) > 0 {
			break
		}
		if usedTokens+cost > maxTokens {
			break
		}
		usedTokens += cost
		item.match.Memory.Body = body
		out = append(out, item.match)
	}
	return out, nil
}

func intersectInvariantAnchors(
	rec MemoryRecord,
	changedPathSet map[string]string,
	changedSymSet map[string]string,
	callerSymSet map[string]string,
) (matchedPaths, matchedSymbols, matchedCallers []string) {
	seenPath := make(map[string]struct{})
	for _, lp := range rec.displayLinkedPaths() {
		base, _ := SplitPathPageAnchor(lp)
		key := strings.ToLower(base)
		if _, ok := changedPathSet[key]; ok {
			if _, dup := seenPath[base]; !dup {
				seenPath[base] = struct{}{}
				matchedPaths = append(matchedPaths, base)
			}
		}
	}
	seenSym := make(map[string]struct{})
	seenCaller := make(map[string]struct{})
	for _, sym := range rec.LinkedSymbols {
		sym = strings.TrimSpace(sym)
		if sym == "" {
			continue
		}
		key := strings.ToLower(sym)
		if _, ok := changedSymSet[key]; ok {
			if _, dup := seenSym[sym]; !dup {
				seenSym[sym] = struct{}{}
				matchedSymbols = append(matchedSymbols, sym)
			}
		}
		if _, ok := callerSymSet[key]; ok {
			if _, dup := seenCaller[sym]; !dup {
				seenCaller[sym] = struct{}{}
				matchedCallers = append(matchedCallers, sym)
			}
		}
	}
	sort.Strings(matchedPaths)
	sort.Strings(matchedSymbols)
	sort.Strings(matchedCallers)
	return matchedPaths, matchedSymbols, matchedCallers
}

func normalizeProbePaths(paths []string, limit int) []string {
	if len(paths) == 0 || limit <= 0 {
		return nil
	}
	seen := make(map[string]struct{}, min(len(paths), limit))
	out := make([]string, 0, min(len(paths), limit))
	for _, raw := range paths {
		if len(out) >= limit {
			break
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		norm, err := normalizeOnePathStrict(raw)
		if err != nil {
			continue
		}
		base, _ := SplitPathPageAnchor(norm)
		if base == "" {
			continue
		}
		if _, dup := seen[base]; dup {
			continue
		}
		seen[base] = struct{}{}
		out = append(out, base)
	}
	return out
}

func normalizeProbeSymbols(symbols []string, limit int) []string {
	if len(symbols) == 0 || limit <= 0 {
		return nil
	}
	seen := make(map[string]struct{}, min(len(symbols), limit))
	out := make([]string, 0, min(len(symbols), limit))
	for _, raw := range symbols {
		if len(out) >= limit {
			break
		}
		sym := strings.TrimSpace(raw)
		if sym == "" {
			continue
		}
		key := strings.ToLower(sym)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, sym)
	}
	return out
}
