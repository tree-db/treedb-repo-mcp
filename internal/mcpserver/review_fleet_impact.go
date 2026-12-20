package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	maxFleetImpactSymbols     = 10
	maxFleetImpactHits        = 25
	maxFleetImpactWorkers     = 8
	maxConsumerGoFileBytes    = 512 << 10 // 512 KiB per consumer Go file parsed for receiver resolution
	maxConsumerPkgEntries     = 256       // max directory entries scanned per consumer Go package
	maxConsumerPkgFiles       = 64        // max sibling Go files parsed per consumer Go package
	maxProviderPkgClauseBytes = 64 << 10  // 64 KiB prefix read for provider package clause
	maxProviderGoModBytes     = 1 << 20   // 1 MiB cap when reading provider go.mod
	maxProviderGitListBytes   = 256 << 10 // 256 KiB cap when listing provider package files from git
)

// fleetImpactTimeout bounds interactive cross-repo fan-out (<50ms SLA in
// production); tests may override it via t.Cleanup to avoid -race CI jitter.
var fleetImpactTimeout = 45 * time.Millisecond

// FleetCallerHit describes one downstream call site in a sibling registered repo
// that references a public API symbol changed in the reviewed repository.
type FleetCallerHit struct {
	Repo               string `json:"repo"`
	Path               string `json:"path"`
	Line               int    `json:"line"`
	CallerName         string `json:"caller_name,omitempty"`
	TargetSymbol       string `json:"target_symbol"`
	TargetSigChanged   bool   `json:"target_sig_changed,omitempty"`
	UnresolvedReceiver bool   `json:"unresolved_receiver,omitempty"`
}

// FleetImpactSummary aggregates bounded cross-repo caller hits across sibling
// repositories registered in multi-repo mode.
type FleetImpactSummary struct {
	Hits      []FleetCallerHit `json:"hits,omitempty"`
	Notes     []string         `json:"notes,omitempty"`
	Truncated bool             `json:"truncated,omitempty"`
}

type reviewContextWithFleetResponse struct {
	search.ReviewContextResponse
	FleetImpact *FleetImpactSummary `json:"fleet_impact,omitempty"`
}

// decodeIncludeFleetImpact reads the optional boolean include_fleet_impact arg
// without modifying shared reviewContextParams pagination fingerprints.
func decodeIncludeFleetImpact(args jsoncodec.RawMessage) (bool, error) {
	if len(args) == 0 {
		return true, nil
	}
	var ptr *bool
	err := jsoncodec.DecodeObjectStrict(args, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "include_fleet_impact" {
			return nil
		}
		var parseErr error
		ptr, parseErr = jsoncodec.BoolPtr(val, dt)
		return parseErr
	})
	if err != nil {
		return false, err
	}
	if ptr == nil {
		return true, nil
	}
	return *ptr, nil
}

type fleetTargetSymbol struct {
	query            string
	priority         int
	signatureChanged bool
	changeKind       string
	path             string
	name             string
	kind             string
}

func fleetSymbolPriority(s search.ChangedSymbolDelta) int {
	switch {
	case s.ChangeKind == "removed":
		return 0
	case s.SignatureChanged:
		return 1
	default:
		return 2
	}
}

func fleetSymbolQuery(s search.ChangedSymbolDelta) string {
	if q := strings.TrimSpace(s.QualifiedName); q != "" {
		return q
	}
	return strings.TrimSpace(s.Name)
}

func selectFleetImpactSymbols(changed []search.ChangedSymbolDelta, limit int) ([]fleetTargetSymbol, bool) {
	if len(changed) == 0 || limit <= 0 {
		return nil, false
	}
	candidates := make([]fleetTargetSymbol, 0, len(changed))
	for _, s := range changed {
		if !s.IsPublicAPI {
			continue
		}
		q := fleetSymbolQuery(s)
		if q == "" {
			continue
		}
		candidates = append(candidates, fleetTargetSymbol{
			query:            q,
			priority:         fleetSymbolPriority(s),
			signatureChanged: s.SignatureChanged,
			changeKind:       s.ChangeKind,
			path:             s.Path,
			name:             s.Name,
			kind:             s.Kind,
		})
	}
	if len(candidates) == 0 {
		return nil, false
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		if a.path != b.path {
			return a.path < b.path
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.query < b.query
	})

	seen := make(map[string]struct{}, len(candidates))
	selected := make([]fleetTargetSymbol, 0, min(len(candidates), limit))
	truncated := false
	for _, c := range candidates {
		pkgDir := path.Dir(strings.TrimPrefix(strings.ReplaceAll(c.path, "\\", "/"), "./"))
		key := strings.ToLower(pkgDir + "\x00" + c.query)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if len(selected) >= limit {
			truncated = true
			break
		}
		selected = append(selected, c)
	}
	return selected, truncated
}

// computeFleetImpact queries registered sibling repos (excluding selfRepo) for
// callers of changed public API symbols. It is strictly bounded (<= 10 symbols,
// <= 25 hits, < 50ms fan-out deadline) and fail-open per sibling repo.
func computeFleetImpact(
	ctx context.Context,
	targets []RepoTarget,
	selfRepo string,
	changed []search.ChangedSymbolDelta,
	snapshot *search.ReviewSnapshot,
) *FleetImpactSummary {
	if len(targets) == 0 || len(changed) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}

	symbols, symbolsTruncated := selectFleetImpactSymbols(changed, maxFleetImpactSymbols)
	if len(symbols) == 0 {
		return nil
	}

	selfNorm := strings.TrimSpace(selfRepo)
	siblings := make([]RepoTarget, 0, len(targets))
	seenRepos := make(map[string]struct{}, len(targets))
	var selfTarget *RepoTarget
	for i := range targets {
		t := targets[i]
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		if strings.EqualFold(name, selfNorm) {
			cp := t
			selfTarget = &cp
			continue
		}
		low := strings.ToLower(name)
		if _, dup := seenRepos[low]; dup {
			continue
		}
		seenRepos[low] = struct{}{}
		t.Name = name
		siblings = append(siblings, t)
	}
	if len(siblings) == 0 {
		return nil
	}

	qCtx, cancel := context.WithTimeout(ctx, fleetImpactTimeout)
	defer cancel()

	// Prepare provider identity inside the 45ms deadline context so large
	// provider files or git metadata lookups cannot stall before fan-out.
	provReady := make(chan fleetProviderIdentity, 1)
	go func() {
		defer close(provReady)
		provReady <- buildFleetProviderIdentity(qCtx, selfTarget, selfNorm, symbols, snapshot)
	}()
	var prov fleetProviderIdentity
	select {
	case p := <-provReady:
		prov = p
	case <-qCtx.Done():
		notes := make([]string, len(siblings))
		for i, t := range siblings {
			notes[i] = fleetSkipNote(t.Name, qCtx.Err())
		}
		sort.Strings(notes)
		return &FleetImpactSummary{
			Notes:     notes,
			Truncated: symbolsTruncated,
		}
	}
	if qCtx.Err() != nil {
		notes := make([]string, len(siblings))
		for i, t := range siblings {
			notes[i] = fleetSkipNote(t.Name, qCtx.Err())
		}
		sort.Strings(notes)
		return &FleetImpactSummary{
			Notes:     notes,
			Truncated: symbolsTruncated,
		}
	}

	type siblingResult struct {
		idx       int
		hits      []FleetCallerHit
		note      string
		truncated bool
	}
	results := make([]siblingResult, len(siblings))
	completed := make([]bool, len(siblings))

	workers := len(siblings)
	if workers > maxFleetImpactWorkers {
		workers = maxFleetImpactWorkers
	}
	work := make(chan int, len(siblings))
	for i := range siblings {
		work <- i
	}
	close(work)
	doneCh := make(chan siblingResult, len(siblings))

	for w := 0; w < workers; w++ {
		go func() {
			for idx := range work {
				t := siblings[idx]
				sr := siblingResult{idx: idx}
				if qCtx.Err() != nil {
					sr.note = fleetSkipNote(t.Name, qCtx.Err())
					doneCh <- sr
					continue
				}
				if t.Engine == nil || t.Engine.Store() == nil {
					sr.note = "skipped " + t.Name + ": unavailable"
					doneCh <- sr
					continue
				}
				if t.Engine.Store().RepoEdges == nil {
					sr.note = "skipped " + t.Name + ": call graph unavailable"
					doneCh <- sr
					continue
				}
				var consumerRoot *os.Root
				if consumerRepoDir := strings.TrimSpace(t.Engine.Store().Config().RepoDir); consumerRepoDir != "" {
					if r, rErr := os.OpenRoot(consumerRepoDir); rErr == nil {
						consumerRoot = r
					}
				}
				consumerFset := token.NewFileSet()
				consumerFiles := make(map[string]*parsedGoConsumerFile)
				consumerPkgs := make(map[goPkgCacheKey]*parsedGoConsumerPkg)
				for _, sym := range symbols {
					if qCtx.Err() != nil {
						sr.note = fleetSkipNote(t.Name, qCtx.Err())
						break
					}
					resp, err := t.Engine.CodeGraph(qCtx, search.CodeGraphOptions{
						Symbol: sym.query,
						Mode:   "callers",
						TopK:   maxFleetImpactHits,
					})
					if err != nil {
						sr.note = fleetSkipNote(t.Name, err)
						break
					}
					for _, edge := range resp.Callers {
						match := classifyFleetEdgeWithFset(qCtx, edge, prov, sym, consumerRoot, consumerFset, consumerFiles, consumerPkgs)
						if match == fleetEdgeNoMatch {
							continue
						}
						caller := edge.CallerName
						if caller == "" {
							caller = edge.CallerQualifiedName
						}
						sr.hits = append(sr.hits, FleetCallerHit{
							Repo:               t.Name,
							Path:               edge.Path,
							Line:               edge.Line,
							CallerName:         caller,
							TargetSymbol:       sym.query,
							TargetSigChanged:   sym.signatureChanged,
							UnresolvedReceiver: match == fleetEdgeUnresolvedReceiver,
						})
					}
					if len(resp.Callers) >= maxFleetImpactHits {
						sr.truncated = true
					}
				}
				if consumerRoot != nil {
					_ = consumerRoot.Close()
				}
				doneCh <- sr
			}
		}()
	}

	remaining := len(siblings)
	timedOut := false
	for remaining > 0 && !timedOut {
		select {
		case sr := <-doneCh:
			results[sr.idx] = sr
			completed[sr.idx] = true
			remaining--
		case <-qCtx.Done():
			timedOut = true
		}
	}
	if timedOut {
		for i, t := range siblings {
			if !completed[i] {
				results[i].note = fleetSkipNote(t.Name, qCtx.Err())
			}
		}
	}

	symPriority := make(map[string]int, len(symbols))
	for _, sym := range symbols {
		symPriority[sym.query] = sym.priority
	}

	type hitDedupKey struct {
		repo         string
		path         string
		line         int
		callerName   string
		targetSymbol string
	}
	seenHits := make(map[hitDedupKey]struct{}, maxFleetImpactHits)
	var hits []FleetCallerHit
	var notes []string
	truncated := symbolsTruncated
	for _, sr := range results {
		if sr.note != "" {
			notes = append(notes, sr.note)
		}
		if sr.truncated {
			truncated = true
		}
		for _, h := range sr.hits {
			dk := hitDedupKey{
				repo:         h.Repo,
				path:         h.Path,
				line:         h.Line,
				callerName:   h.CallerName,
				targetSymbol: h.TargetSymbol,
			}
			if _, dup := seenHits[dk]; dup {
				continue
			}
			seenHits[dk] = struct{}{}
			hits = append(hits, h)
		}
	}

	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		pa, pb := symPriority[a.TargetSymbol], symPriority[b.TargetSymbol]
		if pa != pb {
			return pa < pb
		}
		if a.TargetSigChanged != b.TargetSigChanged {
			return a.TargetSigChanged
		}
		if a.TargetSymbol != b.TargetSymbol {
			return a.TargetSymbol < b.TargetSymbol
		}
		if a.UnresolvedReceiver != b.UnresolvedReceiver {
			return !a.UnresolvedReceiver
		}
		if a.Repo != b.Repo {
			return a.Repo < b.Repo
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.CallerName < b.CallerName
	})
	if len(hits) > maxFleetImpactHits {
		hits = hits[:maxFleetImpactHits]
		truncated = true
	}
	sort.Strings(notes)

	if len(hits) == 0 && len(notes) == 0 && !truncated {
		return nil
	}
	return &FleetImpactSummary{
		Hits:      hits,
		Notes:     notes,
		Truncated: truncated,
	}
}

type fleetProviderIdentity struct {
	selfRepo          string
	repoBase          string
	modulePath        string
	pkgImportPath     map[string]string
	declaredPkg       map[string]string
	basePkgImportPath map[string]string
	baseDeclaredPkg   map[string]string
}

type providerPkgIdentity struct {
	importPath  string
	declaredPkg string
}

func (p fleetProviderIdentity) expectedImportPath(relDir string) string {
	if p.pkgImportPath != nil {
		if imp, ok := p.pkgImportPath[relDir]; ok {
			return imp
		}
	}
	if p.modulePath == "" {
		return ""
	}
	if relDir == "" || relDir == "." || relDir == "/" {
		return p.modulePath
	}
	return p.modulePath + "/" + relDir
}

func (p fleetProviderIdentity) expectedImportPathFor(relDir string, useBase bool) string {
	if useBase && p.basePkgImportPath != nil {
		if imp, ok := p.basePkgImportPath[relDir]; ok {
			return imp
		}
	}
	return p.expectedImportPath(relDir)
}

func (p fleetProviderIdentity) declaredPkgFor(relDir string, useBase bool) string {
	if useBase && p.baseDeclaredPkg != nil {
		if pkg, ok := p.baseDeclaredPkg[relDir]; ok {
			return pkg
		}
	}
	return p.declaredPkg[relDir]
}

// identitiesFor returns the provider package identities to match for relDir
// given a symbol's changeKind:
//   - "removed": base identity only (falling back to head if base is absent)
//   - "modified": head identity, plus base identity when distinct (so callers
//     still on the pre-rename module path or package name are retained)
//   - otherwise (e.g. "added"): head identity only
func (p fleetProviderIdentity) identitiesFor(relDir, changeKind string) []providerPkgIdentity {
	if changeKind == "removed" {
		return []providerPkgIdentity{{
			importPath:  p.expectedImportPathFor(relDir, true),
			declaredPkg: p.declaredPkgFor(relDir, true),
		}}
	}
	head := providerPkgIdentity{
		importPath:  p.expectedImportPath(relDir),
		declaredPkg: p.declaredPkg[relDir],
	}
	if changeKind != "modified" {
		return []providerPkgIdentity{head}
	}
	baseImp, hasBaseImp := p.basePkgImportPath[relDir]
	basePkg, hasBasePkg := p.baseDeclaredPkg[relDir]
	if !hasBaseImp && !hasBasePkg {
		return []providerPkgIdentity{head}
	}
	if baseImp == "" {
		baseImp = head.importPath
	}
	if basePkg == "" {
		basePkg = head.declaredPkg
	}
	base := providerPkgIdentity{
		importPath:  baseImp,
		declaredPkg: basePkg,
	}
	if base == head {
		return []providerPkgIdentity{head}
	}
	return []providerPkgIdentity{head, base}
}

func resolveProviderDirIdentity(
	ctx context.Context,
	repoDir string,
	root *os.Root,
	rev string,
	relDir string,
	hintPath string,
	useGit bool,
	allowRootFallback bool,
	modCache map[string]goModLookupResult,
	gitModCache map[gitModCacheKey]goModLookupResult,
	commitAvail map[string]bool,
) (resolvedImp, resolvedPkg string, gotAny bool) {
	var gotImpFromGit, gotPkgFromGit bool
	if useGit && rev != "" {
		if avail, checked := commitAvail[rev]; !checked || avail {
			// Run go.mod import-path lookup and package-clause lookup in parallel
			// so both fit comfortably inside the 45ms fleet-impact budget.
			var (
				impOK  bool
				pkgOK  bool
				impVal string
				pkgVal string
				wg     sync.WaitGroup
			)
			impAvail := make(map[string]bool, 1)
			wg.Add(2)
			go func() {
				defer wg.Done()
				impVal, impOK = resolveGoPackageImportPathFromGit(ctx, repoDir, rev, relDir, gitModCache, impAvail)
			}()
			go func() {
				defer wg.Done()
				pkgVal, pkgOK = readGoPackageClauseNameFromGitWithHint(ctx, repoDir, rev, relDir, hintPath)
			}()
			wg.Wait()
			if impOK {
				resolvedImp = impVal
				gotImpFromGit = true
			}
			if pkgOK {
				resolvedPkg = pkgVal
				gotPkgFromGit = true
			}
			if commitAvail != nil && (ctx == nil || ctx.Err() == nil) {
				if gotImpFromGit || gotPkgFromGit {
					commitAvail[rev] = true
				} else {
					commitAvail[rev] = false
				}
			}
		}
	}
	if ctx != nil && ctx.Err() != nil {
		return resolvedImp, resolvedPkg, gotImpFromGit || gotPkgFromGit
	}
	if allowRootFallback {
		if !gotImpFromGit && root != nil {
			resolvedImp = resolveGoPackageImportPath(root, relDir, modCache)
			gotAny = true
		}
		if !gotPkgFromGit && root != nil {
			resolvedPkg = readGoPackageClauseNameFromRoot(ctx, root, relDir)
			gotAny = true
		}
	}
	return resolvedImp, resolvedPkg, gotAny || gotImpFromGit || gotPkgFromGit
}

func buildFleetProviderIdentity(
	ctx context.Context,
	selfTarget *RepoTarget,
	selfNorm string,
	symbols []fleetTargetSymbol,
	snapshot *search.ReviewSnapshot,
) fleetProviderIdentity {
	prov := fleetProviderIdentity{
		selfRepo:          selfNorm,
		repoBase:          path.Base(selfNorm),
		pkgImportPath:     make(map[string]string, len(symbols)),
		declaredPkg:       make(map[string]string, len(symbols)),
		basePkgImportPath: make(map[string]string, len(symbols)),
		baseDeclaredPkg:   make(map[string]string, len(symbols)),
	}
	if ctx != nil && ctx.Err() != nil {
		return prov
	}
	if selfTarget == nil || selfTarget.Engine == nil || selfTarget.Engine.Store() == nil {
		return prov
	}
	repoDir := strings.TrimSpace(selfTarget.Engine.Store().Config().RepoDir)
	if repoDir == "" {
		return prov
	}

	var baseSHA, headSHA string
	if snapshot != nil {
		if s := strings.TrimSpace(snapshot.BaseCommit); isSafeFleetGitRef(s) {
			baseSHA = s
		}
		if s := strings.TrimSpace(snapshot.VerifiedCommit); isSafeFleetGitRef(s) {
			headSHA = s
		}
	}

	var root *os.Root
	var modCache map[string]goModLookupResult
	if r, rErr := os.OpenRoot(repoDir); rErr == nil {
		root = r
		modCache = make(map[string]goModLookupResult, len(symbols)*2)
		defer func() { _ = root.Close() }()
	}

	gitModCache := make(map[gitModCacheKey]goModLookupResult, len(symbols)*2)
	commitAvail := make(map[string]bool, 2)
	headMatchesWorktree := false
	if headSHA != "" && root != nil {
		if localHEAD, ok := ingest.ResolveGitHeadFast(ctx, repoDir); ok && strings.EqualFold(localHEAD, headSHA) {
			headMatchesWorktree = isFleetGoWorktreeClean(ctx, repoDir, symbols)
		}
	}

	baseChecked := make(map[string]bool, len(symbols))
	for _, sym := range symbols {
		if ctx != nil && ctx.Err() != nil {
			return prov
		}
		relDir := normalizeFleetRelDir(sym.path)
		if sym.changeKind == "removed" {
			if _, ok := prov.baseDeclaredPkg[relDir]; !ok {
				imp, pkg, _ := resolveProviderDirIdentity(ctx, repoDir, root, baseSHA, relDir, sym.path, baseSHA != "", true, modCache, gitModCache, commitAvail)
				if ctx != nil && ctx.Err() != nil {
					return prov
				}
				prov.basePkgImportPath[relDir] = imp
				prov.baseDeclaredPkg[relDir] = pkg
			}
			continue
		}

		if _, ok := prov.declaredPkg[relDir]; !ok {
			useGit := headSHA != "" && !headMatchesWorktree
			imp, pkg, _ := resolveProviderDirIdentity(ctx, repoDir, root, headSHA, relDir, sym.path, useGit, true, modCache, gitModCache, commitAvail)
			if ctx != nil && ctx.Err() != nil {
				return prov
			}
			prov.pkgImportPath[relDir] = imp
			prov.declaredPkg[relDir] = pkg
		}

		// For modified APIs, also retain the base identity so consumers still
		// importing the old module path or declared package name remain matched.
		if sym.changeKind == "modified" && baseSHA != "" && !baseChecked[relDir] {
			baseChecked[relDir] = true
			if _, ok := prov.baseDeclaredPkg[relDir]; !ok {
				if headSHA != "" && strings.EqualFold(baseSHA, headSHA) {
					prov.basePkgImportPath[relDir] = prov.pkgImportPath[relDir]
					prov.baseDeclaredPkg[relDir] = prov.declaredPkg[relDir]
				} else {
					imp, pkg, gotAny := resolveProviderDirIdentity(ctx, repoDir, root, baseSHA, relDir, sym.path, true, false, modCache, gitModCache, commitAvail)
					if ctx != nil && ctx.Err() != nil {
						return prov
					}
					if gotAny {
						prov.basePkgImportPath[relDir] = imp
						prov.baseDeclaredPkg[relDir] = pkg
					}
				}
			}
		}
	}
	return prov
}

type fleetEdgeMatch int

const (
	fleetEdgeNoMatch fleetEdgeMatch = iota
	fleetEdgeVerified
	fleetEdgeUnresolvedReceiver
)

type receiverOrigin int

const (
	receiverOriginUnknown receiverOrigin = iota
	receiverOriginProvider
	receiverOriginOther
)

type parsedGoConsumerImport struct {
	alias string // explicit alias, ".", "_", or ""
	path  string
}

type parsedGoConsumerFile struct {
	fset            *token.FileSet
	file            *ast.File
	pkgName         string
	imports         []parsedGoConsumerImport
	importNames     map[string]struct{} // all non-blank, non-dot local import identifiers
	localTypes      map[string]struct{}
	localInterfaces map[string]struct{}
	typeAliases     map[string]ast.Expr            // type alias name (`type A = T`) -> target type expr
	definedTypes    map[string]ast.Expr            // defined non-struct, non-interface-literal type (`type D T`) -> underlying type expr
	typeEmbeds      map[string][]ast.Expr          // struct/interface name -> anonymous embedded type exprs
	typeMethods     map[string]map[string]bool     // local type name -> declared method names
	localValueDecls map[string]struct{}            // top-level non-method func, type, var, const names
	structFlds      map[string]map[string]ast.Expr // struct type name -> field name -> type expr
	pkgVars         []goVarDeclEntry
	typesChecked    bool
	typesInfo       *types.Info
}

type parsedGoPkgField struct {
	typ  ast.Expr
	file *parsedGoConsumerFile
}

type parsedGoPkgVar struct {
	entry goVarDeclEntry
	file  *parsedGoConsumerFile
}

type goPkgCacheKey struct {
	dir          string
	pkg          string
	includeTests bool
}

type parsedGoConsumerPkg struct {
	files           []*parsedGoConsumerFile
	truncated       bool
	localTypes      map[string]struct{}
	localInterfaces map[string]struct{}
	typeAliases     map[string]parsedGoPkgField
	definedTypes    map[string]parsedGoPkgField
	typeEmbeds      map[string][]parsedGoPkgField
	typeMethods     map[string]map[string]bool
	localValueDecls map[string]struct{}
	structFlds      map[string]map[string]parsedGoPkgField
	pkgVars         []parsedGoPkgVar
	typesChecked    bool
	typesFullPkg    bool
	typesInfo       *types.Info
}

type fleetStubImporter struct {
	pkgs map[string]*types.Package
}

func (s *fleetStubImporter) Import(impPath string) (*types.Package, error) {
	if s.pkgs == nil {
		s.pkgs = make(map[string]*types.Package)
	}
	if p, ok := s.pkgs[impPath]; ok {
		return p, nil
	}
	name := goImportDefaultName(impPath)
	if name == "" {
		name = path.Base(impPath)
	}
	p := types.NewPackage(impPath, name)
	p.MarkComplete()
	s.pkgs[impPath] = p
	return p, nil
}

func newFleetTypesInfo() *types.Info {
	return &types.Info{
		Defs:   make(map[*ast.Ident]types.Object),
		Uses:   make(map[*ast.Ident]types.Object),
		Scopes: make(map[ast.Node]*types.Scope),
	}
}

// fleetIdentObject returns the lexical types.Object for id, preferring
// info.ObjectOf(id) and falling back to go/types' lexical scope tree
// (Scope.Innermost + LookupParent) when an unrelated unresolved import causes
// go/types to omit an entry from info.Uses (e.g. `for _, c = range closers`
// where closers has element type []io.Closer).
func fleetIdentObject(info *types.Info, file *ast.File, id *ast.Ident) types.Object {
	if info == nil || id == nil {
		return nil
	}
	if obj := info.ObjectOf(id); obj != nil {
		return obj
	}
	if file == nil || !id.Pos().IsValid() {
		return nil
	}
	fileScope := info.Scopes[file]
	if fileScope == nil {
		return nil
	}
	s := fileScope.Innermost(id.Pos())
	if s == nil {
		s = fileScope
	}
	if _, obj := s.LookupParent(id.Name, id.Pos()); obj != nil && obj.Parent() != types.Universe {
		return obj
	}
	return nil
}

// ensureConsumerTypesInfo runs stdlib go/types (with a zero-subprocess stub
// importer and ignored type errors) to populate exact Go lexical scope and
// binding resolution in info.Defs / info.Uses. When pkg has multiple files that
// share cf.fset, all files are checked together so package-level declarations
// in sibling files are included.
func ensureConsumerTypesInfo(cf *parsedGoConsumerFile, pkg *parsedGoConsumerPkg) (*types.Info, bool) {
	if cf == nil || cf.file == nil || cf.fset == nil {
		return nil, false
	}
	if pkg != nil && len(pkg.files) > 1 {
		if pkg.typesChecked {
			return pkg.typesInfo, pkg.typesFullPkg
		}
		sameFset := true
		astFiles := make([]*ast.File, 0, len(pkg.files))
		for _, sf := range pkg.files {
			if sf == nil || sf.file == nil {
				continue
			}
			if sf.fset != cf.fset {
				sameFset = false
				break
			}
			astFiles = append(astFiles, sf.file)
		}
		if sameFset && len(astFiles) > 0 {
			info := newFleetTypesInfo()
			cfg := types.Config{
				Importer:                 &fleetStubImporter{},
				Error:                    func(error) {},
				FakeImportC:              true,
				DisableUnusedImportCheck: true,
			}
			_, _ = cfg.Check(cf.pkgName, cf.fset, astFiles, info)
			pkg.typesInfo = info
			pkg.typesFullPkg = true
			pkg.typesChecked = true
			return info, true
		}
		pkg.typesChecked = true
		pkg.typesFullPkg = false
		info, _ := ensureConsumerTypesInfo(cf, nil)
		pkg.typesInfo = info
		return info, false
	}
	if cf.typesChecked {
		return cf.typesInfo, true
	}
	info := newFleetTypesInfo()
	cfg := types.Config{
		Importer:                 &fleetStubImporter{},
		Error:                    func(error) {},
		FakeImportC:              true,
		DisableUnusedImportCheck: true,
	}
	_, _ = cfg.Check(cf.pkgName, cf.fset, []*ast.File{cf.file}, info)
	cf.typesInfo = info
	cf.typesChecked = true
	return info, true
}

func (p *parsedGoConsumerPkg) anyImportsProvider(prov fleetProviderIdentity, relDir string, sym fleetTargetSymbol) bool {
	if p == nil {
		return false
	}
	for _, sf := range p.files {
		ln, dot := matchProviderImports(sf, prov, relDir, sym)
		if len(ln) > 0 || dot {
			return true
		}
	}
	return false
}

func (p *parsedGoConsumerPkg) mergeFile(cf *parsedGoConsumerFile) {
	if cf == nil {
		return
	}
	p.files = append(p.files, cf)
	for name := range cf.localTypes {
		p.localTypes[name] = struct{}{}
	}
	for name := range cf.localInterfaces {
		p.localInterfaces[name] = struct{}{}
	}
	for name, typ := range cf.typeAliases {
		if _, exists := p.typeAliases[name]; !exists {
			p.typeAliases[name] = parsedGoPkgField{typ: typ, file: cf}
		}
	}
	for name, typ := range cf.definedTypes {
		if _, exists := p.definedTypes[name]; !exists {
			p.definedTypes[name] = parsedGoPkgField{typ: typ, file: cf}
		}
	}
	for name, embeds := range cf.typeEmbeds {
		if _, exists := p.typeEmbeds[name]; !exists {
			dst := make([]parsedGoPkgField, 0, len(embeds))
			for _, e := range embeds {
				dst = append(dst, parsedGoPkgField{typ: e, file: cf})
			}
			p.typeEmbeds[name] = dst
		}
	}
	for tName, methods := range cf.typeMethods {
		dst, ok := p.typeMethods[tName]
		if !ok {
			dst = make(map[string]bool, len(methods))
			p.typeMethods[tName] = dst
		}
		for mName, hasMethod := range methods {
			if hasMethod {
				dst[mName] = true
			}
		}
	}
	for name := range cf.localValueDecls {
		p.localValueDecls[name] = struct{}{}
	}
	for sName, flds := range cf.structFlds {
		dst, ok := p.structFlds[sName]
		if !ok {
			dst = make(map[string]parsedGoPkgField, len(flds))
			p.structFlds[sName] = dst
		}
		for fName, fTyp := range flds {
			if _, exists := dst[fName]; !exists {
				dst[fName] = parsedGoPkgField{typ: fTyp, file: cf}
			}
		}
	}
	for _, v := range cf.pkgVars {
		p.pkgVars = append(p.pkgVars, parsedGoPkgVar{entry: v, file: cf})
	}
}

func loadGoConsumerPkg(
	ctx context.Context,
	root *os.Root,
	relFilePath string,
	cf *parsedGoConsumerFile,
	consumerFiles map[string]*parsedGoConsumerFile,
	consumerPkgs map[goPkgCacheKey]*parsedGoConsumerPkg,
) *parsedGoConsumerPkg {
	if cf == nil {
		return nil
	}
	normFile := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relFilePath, "\\", "/")), "./")
	pkgDir := path.Dir(normFile)
	if pkgDir == "" {
		pkgDir = "."
	}
	isTestFile := strings.HasSuffix(strings.ToLower(normFile), "_test.go")
	key := goPkgCacheKey{dir: pkgDir, pkg: cf.pkgName, includeTests: isTestFile}
	if consumerPkgs != nil {
		if cached, ok := consumerPkgs[key]; ok {
			return cached
		}
	}
	pkg := &parsedGoConsumerPkg{
		localTypes:      make(map[string]struct{}),
		localInterfaces: make(map[string]struct{}),
		typeAliases:     make(map[string]parsedGoPkgField),
		definedTypes:    make(map[string]parsedGoPkgField),
		typeEmbeds:      make(map[string][]parsedGoPkgField),
		typeMethods:     make(map[string]map[string]bool),
		localValueDecls: make(map[string]struct{}),
		structFlds:      make(map[string]map[string]parsedGoPkgField),
	}
	pkg.mergeFile(cf)
	if root == nil || cf.pkgName == "" || (ctx != nil && ctx.Err() != nil) {
		pkg.truncated = true
		return pkg
	}
	dirFile, err := root.Open(filepath.FromSlash(pkgDir))
	if err != nil {
		pkg.truncated = true
		if consumerPkgs != nil {
			consumerPkgs[key] = pkg
		}
		return pkg
	}
	defer func() { _ = dirFile.Close() }()

	seenEntries := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			pkg.truncated = true
			return pkg
		}
		entries, rErr := dirFile.ReadDir(64)
		for _, ent := range entries {
			seenEntries++
			if seenEntries > maxConsumerPkgEntries {
				pkg.truncated = true
				break
			}
			if ctx != nil && ctx.Err() != nil {
				pkg.truncated = true
				return pkg
			}
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, ".go") {
				continue
			}
			if !isTestFile && strings.HasSuffix(name, "_test.go") {
				continue
			}
			childRel := name
			if pkgDir != "." {
				childRel = pkgDir + "/" + name
			}
			if childRel == normFile {
				continue
			}
			if len(pkg.files) >= maxConsumerPkgFiles {
				pkg.truncated = true
				break
			}
			sf, ok := consumerFiles[childRel]
			if !ok {
				sf = parseGoConsumerFileWithFset(root, childRel, cf.fset)
				if consumerFiles != nil {
					consumerFiles[childRel] = sf
				}
			}
			if sf == nil {
				pkg.truncated = true
				continue
			}
			if sf.pkgName != cf.pkgName {
				continue
			}
			pkg.mergeFile(sf)
		}
		if pkg.truncated || rErr != nil {
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				pkg.truncated = true
			}
			break
		}
	}
	if consumerPkgs != nil && (ctx == nil || ctx.Err() == nil) {
		consumerPkgs[key] = pkg
	}
	return pkg
}

type goVarDeclEntry struct {
	name  string
	ident *ast.Ident
	typ   ast.Expr
	val   ast.Expr
}

type goModLookupResult struct {
	modulePath string
	found      bool
}

func parseGoModulePath(raw []byte) string {
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			mod := fields[1]
			if unq, uErr := strconv.Unquote(mod); uErr == nil {
				mod = unq
			}
			return strings.TrimSpace(mod)
		}
	}
	return ""
}

func readGoModulePathFromRoot(root *os.Root, relDir string) (string, bool) {
	if root == nil {
		return "", false
	}
	goModRel := "go.mod"
	if relDir != "" && relDir != "." {
		goModRel = relDir + "/go.mod"
	}
	f, err := root.Open(filepath.FromSlash(goModRel))
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxProviderGoModBytes))
	if err != nil {
		return "", true
	}
	return parseGoModulePath(raw), true
}

type gitModCacheKey struct {
	commitSHA string
	dir       string
}

func normalizeFleetRelDir(symPath string) string {
	norm := path.Dir(strings.TrimPrefix(strings.ReplaceAll(symPath, "\\", "/"), "./"))
	norm = path.Clean(norm)
	norm = strings.TrimPrefix(norm, "./")
	if norm == "" || norm == "/" {
		return "."
	}
	return norm
}

func isSafeFleetGitRef(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsRune(ref, ':') {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func scrubbedFleetGitEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		switch strings.ToUpper(kv[:eq]) {
		case "GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR",
			"GIT_SUPER_PREFIX",
			"GIT_PREFIX",
			"GIT_NAMESPACE",
			"GIT_CONFIG",
			"GIT_CONFIG_PARAMETERS",
			"GIT_CONFIG_COUNT",
			"GIT_TERMINAL_PROMPT":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0")
	return out
}

func readGitBlobPrefixScrubbed(ctx context.Context, repoDir, commitSHA, relPath string, maxBytes int64) (data []byte, found bool, err error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if !isSafeFleetGitRef(commitSHA) || maxBytes <= 0 {
		return nil, false, errors.New("invalid git ref or size limit")
	}
	norm := path.Clean(strings.ReplaceAll(relPath, "\\", "/"))
	norm = strings.TrimPrefix(norm, "./")
	if norm == "" || norm == "." || strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "..") {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "--no-replace-objects", "-C", repoDir, "show", commitSHA+":./"+norm)
	cmd.Env = scrubbedFleetGitEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	buf, readErr := io.ReadAll(io.LimitReader(stdout, maxBytes+1))
	truncated := int64(len(buf)) > maxBytes
	if truncated {
		buf = buf[:maxBytes]
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if truncated {
		return buf, true, nil
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "does not exist in") || strings.Contains(msg, "exists on disk, but not in") {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: %s", waitErr, msg)
	}
	if readErr != nil {
		return nil, false, readErr
	}
	return buf, true, nil
}

func isFleetGoWorktreeClean(ctx context.Context, repoDir string, symbols []fleetTargetSymbol) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	seen := make(map[string]struct{}, len(symbols)*2+1)
	paths := make([]string, 0, len(symbols)*2+1)
	add := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	add("go.mod")
	for _, sym := range symbols {
		if sym.changeKind == "removed" {
			continue
		}
		relDir := normalizeFleetRelDir(sym.path)
		if relDir == "." {
			add(":(glob)*.go")
			continue
		}
		add(relDir)
		cur := relDir
		for cur != "." && cur != "/" && cur != "" && !strings.HasPrefix(cur, "..") {
			add(path.Join(cur, "go.mod"))
			parent := path.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if len(paths) == 0 {
		return false
	}
	args := make([]string, 0, len(paths)+7)
	args = append(args, "--no-replace-objects", "-C", repoDir, "status", "--porcelain=v1", "--untracked-files=normal", "--")
	args = append(args, paths...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = scrubbedFleetGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return len(bytes.TrimSpace(out)) == 0
}

func gitCommitExistsScrubbed(ctx context.Context, repoDir, commitSHA string) bool {
	if (ctx != nil && ctx.Err() != nil) || !isSafeFleetGitRef(commitSHA) {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", "--no-replace-objects", "-C", repoDir, "cat-file", "-e", commitSHA+"^{commit}")
	cmd.Env = scrubbedFleetGitEnv()
	return cmd.Run() == nil
}

func resolveGoPackageImportPathFromGit(
	ctx context.Context,
	repoDir, commitSHA, relDir string,
	cache map[gitModCacheKey]goModLookupResult,
	commitAvail map[string]bool,
) (string, bool) {
	if repoDir == "" || !isSafeFleetGitRef(commitSHA) || (ctx != nil && ctx.Err() != nil) {
		return "", false
	}
	norm := path.Clean(strings.ReplaceAll(relDir, "\\", "/"))
	norm = strings.TrimPrefix(norm, "./")
	if norm == "" || norm == "/" {
		norm = "."
	}
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "..") {
		return "", true
	}
	cur := norm
	for {
		if ctx != nil && ctx.Err() != nil {
			return "", false
		}
		key := gitModCacheKey{commitSHA: commitSHA, dir: cur}
		res, ok := cache[key]
		if !ok {
			goModRel := "go.mod"
			if cur != "." {
				goModRel = cur + "/go.mod"
			}
			raw, found, err := readGitBlobPrefixScrubbed(ctx, repoDir, commitSHA, goModRel, maxProviderGoModBytes)
			if err != nil {
				if commitAvail != nil && (ctx == nil || ctx.Err() == nil) {
					commitAvail[commitSHA] = false
				}
				return "", false
			}
			var mod string
			if found {
				mod = parseGoModulePath(raw)
			}
			res = goModLookupResult{modulePath: mod, found: found}
			if cache != nil {
				cache[key] = res
			}
		}
		if res.found {
			if commitAvail != nil {
				commitAvail[commitSHA] = true
			}
			if res.modulePath == "" {
				return "", true
			}
			if cur == "." {
				if norm == "." {
					return res.modulePath, true
				}
				return res.modulePath + "/" + norm, true
			}
			if norm == cur {
				return res.modulePath, true
			}
			sub := strings.TrimPrefix(norm, cur+"/")
			if sub == "" || sub == "." {
				return res.modulePath, true
			}
			return res.modulePath + "/" + sub, true
		}
		if cur == "." {
			if commitAvail != nil {
				avail, checked := commitAvail[commitSHA]
				if !checked {
					avail = gitCommitExistsScrubbed(ctx, repoDir, commitSHA)
					commitAvail[commitSHA] = avail
				}
				if !avail {
					return "", false
				}
			}
			return "", true
		}
		parent := path.Dir(cur)
		if parent == cur || parent == "" || parent == "/" || strings.HasPrefix(parent, "..") {
			return "", true
		}
		cur = parent
	}
}

func readGoPackageClauseNameFromGit(ctx context.Context, repoDir, commitSHA, relDir string) (string, bool) {
	return readGoPackageClauseNameFromGitWithHint(ctx, repoDir, commitSHA, relDir, "")
}

func readGoPackageClauseNameFromGitWithHint(ctx context.Context, repoDir, commitSHA, relDir, hintPath string) (string, bool) {
	if repoDir == "" || !isSafeFleetGitRef(commitSHA) || (ctx != nil && ctx.Err() != nil) {
		return "", false
	}
	norm := path.Clean(strings.ReplaceAll(relDir, "\\", "/"))
	norm = strings.TrimPrefix(norm, "./")
	if norm == "" || norm == "/" {
		norm = "."
	}
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "..") {
		return "", true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Fast path: when the changed symbol's own Go file path is known and lies
	// inside relDir, read its package clause directly in a single git show call
	// instead of running ls-tree + show sequentially.
	if hint := strings.TrimPrefix(path.Clean(strings.ReplaceAll(hintPath, "\\", "/")), "./"); hint != "" &&
		strings.HasSuffix(hint, ".go") && !strings.HasSuffix(hint, "_test.go") &&
		!strings.HasPrefix(hint, "/") && !strings.HasPrefix(hint, "..") {
		hintDir := path.Dir(hint)
		if hintDir == "" || hintDir == "/" {
			hintDir = "."
		}
		if hintDir == norm {
			if raw, found, err := readGitBlobPrefixScrubbed(ctx, repoDir, commitSHA, hint, maxProviderPkgClauseBytes); err == nil && found && len(raw) > 0 {
				fset := token.NewFileSet()
				if f, pErr := parser.ParseFile(fset, hint, raw, parser.PackageClauseOnly); pErr == nil && f != nil && f.Name != nil {
					if name := strings.TrimSpace(f.Name.Name); name != "" && name != "_" {
						return name, true
					}
				}
			}
			if ctx.Err() != nil {
				return "", false
			}
		}
	}
	dirSpec := "./"
	if norm != "." {
		dirSpec = "./" + norm + "/"
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "--no-replace-objects", "-C", repoDir, "ls-tree", "-z", commitSHA, "--", dirSpec)
	cmd.Env = scrubbedFleetGitEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", false
	}
	raw, _ := io.ReadAll(io.LimitReader(stdout, maxProviderGitListBytes+1))
	truncated := int64(len(raw)) > maxProviderGitListBytes
	if truncated {
		raw = raw[:maxProviderGitListBytes]
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if waitErr != nil && !truncated {
		return "", false
	}
	if len(raw) == 0 {
		return "", true
	}

	fset := token.NewFileSet()
	seen := 0
	for _, rec := range bytes.Split(raw, []byte{0}) {
		if ctx.Err() != nil {
			return "", false
		}
		if len(rec) == 0 {
			continue
		}
		seen++
		if seen > maxConsumerPkgEntries {
			break
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab <= 0 || tab+1 >= len(rec) {
			continue
		}
		meta := strings.Fields(string(rec[:tab]))
		if len(meta) < 2 || meta[1] != "blob" || meta[0] == "120000" {
			continue
		}
		base := path.Base(string(rec[tab+1:]))
		if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") {
			continue
		}
		childRel := base
		if norm != "." {
			childRel = norm + "/" + base
		}
		src, found, rErr := readGitBlobPrefixScrubbed(ctx, repoDir, commitSHA, childRel, maxProviderPkgClauseBytes)
		if rErr != nil {
			return "", false
		}
		if !found || len(src) == 0 {
			continue
		}
		if f, pErr := parser.ParseFile(fset, childRel, src, parser.PackageClauseOnly); pErr == nil && f != nil && f.Name != nil {
			if pkg := strings.TrimSpace(f.Name.Name); pkg != "" && pkg != "main" {
				return pkg, true
			}
		}
	}
	return "", true
}

func resolveGoPackageImportPath(root *os.Root, relDir string, cache map[string]goModLookupResult) string {
	if root == nil {
		return ""
	}
	norm := path.Clean(strings.ReplaceAll(relDir, "\\", "/"))
	norm = strings.TrimPrefix(norm, "./")
	if norm == "" || norm == "/" {
		norm = "."
	}
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "..") {
		return ""
	}
	cur := norm
	for {
		res, ok := cache[cur]
		if !ok {
			mod, found := readGoModulePathFromRoot(root, cur)
			res = goModLookupResult{modulePath: mod, found: found}
			if cache != nil {
				cache[cur] = res
			}
		}
		if res.found {
			if res.modulePath == "" {
				return ""
			}
			if cur == "." {
				if norm == "." {
					return res.modulePath
				}
				return res.modulePath + "/" + norm
			}
			if norm == cur {
				return res.modulePath
			}
			sub := strings.TrimPrefix(norm, cur+"/")
			if sub == "" || sub == "." {
				return res.modulePath
			}
			return res.modulePath + "/" + sub
		}
		if cur == "." {
			return ""
		}
		parent := path.Dir(cur)
		if parent == cur || parent == "" || parent == "/" || strings.HasPrefix(parent, "..") {
			return ""
		}
		cur = parent
	}
}

func readGoPackageClauseNameFromRoot(ctx context.Context, root *os.Root, relDir string) string {
	if root == nil || (ctx != nil && ctx.Err() != nil) {
		return ""
	}
	norm := path.Clean(strings.ReplaceAll(relDir, "\\", "/"))
	norm = strings.TrimPrefix(norm, "./")
	if norm == "" || norm == "/" {
		norm = "."
	}
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "..") {
		return ""
	}
	dirFile, err := root.Open(filepath.FromSlash(norm))
	if err != nil {
		return ""
	}
	defer func() { _ = dirFile.Close() }()

	fset := token.NewFileSet()
	seenEntries := 0
	for {
		if ctx != nil && ctx.Err() != nil {
			return ""
		}
		entries, rErr := dirFile.ReadDir(64)
		for _, ent := range entries {
			if ctx != nil && ctx.Err() != nil {
				return ""
			}
			seenEntries++
			if seenEntries > maxConsumerPkgEntries {
				return ""
			}
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			childRel := name
			if norm != "." {
				childRel = norm + "/" + name
			}
			src, ok := readBoundedFilePrefixFromRoot(root, childRel, maxProviderPkgClauseBytes)
			if !ok || len(src) == 0 {
				continue
			}
			if f, pErr := parser.ParseFile(fset, childRel, src, parser.PackageClauseOnly); pErr == nil && f != nil && f.Name != nil {
				if pkg := strings.TrimSpace(f.Name.Name); pkg != "" && pkg != "main" {
					return pkg
				}
			}
		}
		if rErr != nil {
			break
		}
	}
	return ""
}

func readBoundedFilePrefixFromRoot(root *os.Root, relPath string, maxBytes int64) ([]byte, bool) {
	if root == nil || maxBytes <= 0 {
		return nil, false
	}
	f, err := root.Open(filepath.FromSlash(relPath))
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	src, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false
	}
	return src, true
}

func parseGoConsumerFile(root *os.Root, relPath string) *parsedGoConsumerFile {
	return parseGoConsumerFileWithFset(root, relPath, token.NewFileSet())
}

func parseGoConsumerFileWithFset(root *os.Root, relPath string, fset *token.FileSet) *parsedGoConsumerFile {
	if root == nil {
		return nil
	}
	if fset == nil {
		fset = token.NewFileSet()
	}
	norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(relPath, "\\", "/")), "./")
	if norm == "" || norm == "." || strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "..") {
		return nil
	}
	f, err := root.Open(filepath.FromSlash(norm))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxConsumerGoFileBytes {
		return nil
	}
	src, err := io.ReadAll(io.LimitReader(f, maxConsumerGoFileBytes+1))
	if err != nil || int64(len(src)) > maxConsumerGoFileBytes {
		return nil
	}
	file, _ := parser.ParseFile(fset, norm, src, 0)
	if file == nil {
		return nil
	}
	pkgName := ""
	if file.Name != nil {
		pkgName = strings.TrimSpace(file.Name.Name)
	}
	cf := &parsedGoConsumerFile{
		fset:            fset,
		file:            file,
		pkgName:         pkgName,
		importNames:     make(map[string]struct{}, len(file.Imports)),
		localTypes:      make(map[string]struct{}),
		localInterfaces: make(map[string]struct{}),
		typeAliases:     make(map[string]ast.Expr),
		definedTypes:    make(map[string]ast.Expr),
		typeEmbeds:      make(map[string][]ast.Expr),
		typeMethods:     make(map[string]map[string]bool),
		localValueDecls: make(map[string]struct{}),
		structFlds:      make(map[string]map[string]ast.Expr),
	}
	for _, imp := range file.Imports {
		if imp == nil || imp.Path == nil {
			continue
		}
		impPath, uErr := strconv.Unquote(imp.Path.Value)
		if uErr != nil {
			impPath = strings.Trim(imp.Path.Value, `"`)
		}
		if impPath == "" {
			continue
		}
		alias := ""
		if imp.Name != nil {
			alias = strings.TrimSpace(imp.Name.Name)
		}
		cf.imports = append(cf.imports, parsedGoConsumerImport{alias: alias, path: impPath})
		if alias == "_" || alias == "." {
			continue
		}
		if alias != "" {
			cf.importNames[alias] = struct{}{}
		} else if def := goImportDefaultName(impPath); def != "" {
			cf.importNames[def] = struct{}{}
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				if d.Name != nil && d.Name.Name != "" && d.Name.Name != "_" {
					cf.localValueDecls[d.Name.Name] = struct{}{}
				}
			} else if d.Name != nil && d.Name.Name != "" && d.Name.Name != "_" && len(d.Recv.List) > 0 {
				if recvName := unwrapGoTypeIdent(d.Recv.List[0].Type); recvName != "" {
					methods, ok := cf.typeMethods[recvName]
					if !ok {
						methods = make(map[string]bool)
						cf.typeMethods[recvName] = methods
					}
					methods[d.Name.Name] = true
				}
			}
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name == nil || ts.Name.Name == "" {
						continue
					}
					cf.localTypes[ts.Name.Name] = struct{}{}
					cf.localValueDecls[ts.Name.Name] = struct{}{}
					if ts.Assign.IsValid() && ts.Type != nil {
						cf.typeAliases[ts.Name.Name] = ts.Type
					}
					if st, ok := ts.Type.(*ast.StructType); ok && st.Fields != nil {
						flds := make(map[string]ast.Expr, len(st.Fields.List))
						var embeds []ast.Expr
						for _, fld := range st.Fields.List {
							if len(fld.Names) == 0 {
								if fld.Type != nil {
									embeds = append(embeds, fld.Type)
								}
								continue
							}
							for _, id := range fld.Names {
								if id != nil && id.Name != "" && id.Name != "_" {
									flds[id.Name] = fld.Type
								}
							}
						}
						cf.structFlds[ts.Name.Name] = flds
						if len(embeds) > 0 {
							cf.typeEmbeds[ts.Name.Name] = embeds
						}
					} else if it, ok := ts.Type.(*ast.InterfaceType); ok {
						cf.localInterfaces[ts.Name.Name] = struct{}{}
						if it.Methods != nil {
							var embeds []ast.Expr
							for _, fld := range it.Methods.List {
								if len(fld.Names) == 0 && fld.Type != nil {
									embeds = append(embeds, fld.Type)
								}
							}
							if len(embeds) > 0 {
								cf.typeEmbeds[ts.Name.Name] = embeds
							}
						}
					} else if !ts.Assign.IsValid() && ts.Type != nil {
						cf.definedTypes[ts.Name.Name] = ts.Type
					}
				}
			case token.CONST:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, id := range vs.Names {
						if id != nil && id.Name != "" && id.Name != "_" {
							cf.localValueDecls[id.Name] = struct{}{}
						}
					}
				}
			case token.VAR:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, id := range vs.Names {
						if id == nil || id.Name == "" || id.Name == "_" {
							continue
						}
						cf.localValueDecls[id.Name] = struct{}{}
						var val ast.Expr
						if len(vs.Values) == len(vs.Names) {
							val = vs.Values[i]
						} else if len(vs.Values) == 1 && i == 0 {
							val = vs.Values[0]
						}
						cf.pkgVars = append(cf.pkgVars, goVarDeclEntry{
							name:  id.Name,
							ident: id,
							typ:   vs.Type,
							val:   val,
						})
					}
				}
			}
		}
	}
	return cf
}

func goImportDefaultName(impPath string) string {
	base := path.Base(impPath)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	if len(base) >= 2 && base[0] == 'v' && isAllDigits(base[1:]) {
		parent := path.Base(path.Dir(impPath))
		if parent != "" && parent != "." && parent != "/" {
			return parent
		}
	}
	return base
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func matchSingleProviderImportPath(impPath string, id providerPkgIdentity, prov fleetProviderIdentity, relDir string) bool {
	if id.importPath != "" {
		return impPath == id.importPath
	}
	declaredPkg := id.declaredPkg
	dirBase := ""
	if d := path.Base(relDir); d != "" && d != "." && d != "/" {
		dirBase = d
	}
	repoBase := ""
	repoStripped := ""
	if prov.repoBase != "" && prov.repoBase != "." && prov.repoBase != "/" {
		repoBase = prov.repoBase
		if s := strings.TrimPrefix(repoBase, "go-"); s != repoBase && s != "" {
			repoStripped = s
		}
	}
	def := goImportDefaultName(impPath)
	if def == "" {
		return false
	}
	if declaredPkg != "" && strings.EqualFold(def, declaredPkg) {
		return true
	}
	if dirBase != "" && strings.EqualFold(def, dirBase) {
		return true
	}
	if repoBase != "" && strings.EqualFold(def, repoBase) {
		return true
	}
	if repoStripped != "" && strings.EqualFold(def, repoStripped) {
		return true
	}
	return false
}

func matchProviderImportPath(impPath string, prov fleetProviderIdentity, relDir, changeKind string) bool {
	for _, id := range prov.identitiesFor(relDir, changeKind) {
		if matchSingleProviderImportPath(impPath, id, prov, relDir) {
			return true
		}
	}
	return false
}

func matchProviderImports(cf *parsedGoConsumerFile, prov fleetProviderIdentity, relDir string, sym fleetTargetSymbol) (localNames map[string]struct{}, hasDotImport bool) {
	ids := prov.identitiesFor(relDir, sym.changeKind)
	var otherNames map[string]struct{}
	matched := make([][]int, len(cf.imports))
	for i, imp := range cf.imports {
		if imp.alias == "_" {
			continue
		}
		var hits []int
		for j, id := range ids {
			if matchSingleProviderImportPath(imp.path, id, prov, relDir) {
				hits = append(hits, j)
			}
		}
		if len(hits) > 0 {
			matched[i] = hits
			continue
		}
		if len(ids) > 1 && imp.alias != "." {
			if otherNames == nil {
				otherNames = make(map[string]struct{}, len(cf.imports))
			}
			if imp.alias != "" {
				otherNames[imp.alias] = struct{}{}
			} else if def := goImportDefaultName(imp.path); def != "" {
				otherNames[def] = struct{}{}
			}
		}
	}

	for i, imp := range cf.imports {
		hits := matched[i]
		if len(hits) == 0 {
			continue
		}
		if imp.alias == "." {
			hasDotImport = true
			continue
		}
		if localNames == nil {
			localNames = make(map[string]struct{}, 2)
		}
		if imp.alias != "" {
			localNames[imp.alias] = struct{}{}
			continue
		}
		for _, j := range hits {
			id := ids[j]
			name := id.declaredPkg
			if name == "" {
				name = goImportDefaultName(imp.path)
			}
			if name == "" {
				continue
			}
			// Guard inferred declared package names (both head and base) against
			// colliding with another non-matching import in the same file.
			if otherNames != nil {
				if _, claimed := otherNames[name]; claimed {
					continue
				}
			}
			localNames[name] = struct{}{}
		}
	}
	return localNames, hasDotImport
}

func hasOtherDotImport(cf *parsedGoConsumerFile, prov fleetProviderIdentity, relDir, changeKind string) bool {
	for _, imp := range cf.imports {
		if imp.alias != "." {
			continue
		}
		if !matchProviderImportPath(imp.path, prov, relDir, changeKind) {
			return true
		}
	}
	return false
}

func findEnclosingGoFunc(cf *parsedGoConsumerFile, edge search.CodeGraphEdgeHit) *ast.FuncDecl {
	var enclosing *ast.FuncDecl
	for _, decl := range cf.file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		start := cf.fset.PositionFor(fn.Pos(), false).Line
		end := cf.fset.PositionFor(fn.End(), false).Line
		if edge.Line >= start && edge.Line <= end {
			return fn
		}
		if enclosing == nil && edge.CallerName != "" && fn.Name != nil && fn.Name.Name == edge.CallerName {
			enclosing = fn
		}
	}
	return enclosing
}

func fieldListContainsIdent(fl *ast.FieldList, name string) bool {
	if fl == nil {
		return false
	}
	for _, fld := range fl.List {
		for _, id := range fld.Names {
			if id != nil && id.Name == name {
				return true
			}
		}
	}
	return false
}

func unwrapCallFun(expr ast.Expr) ast.Expr {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return expr
		}
	}
	return nil
}

func findUnqualifiedCallIdentsAtLine(cf *parsedGoConsumerFile, edge search.CodeGraphEdgeHit, name string) []*ast.Ident {
	if cf == nil || cf.file == nil || name == "" || edge.Line <= 0 {
		return nil
	}
	var root ast.Node = cf.file
	if enclosing := findEnclosingGoFunc(cf, edge); enclosing != nil && enclosing.Body != nil {
		root = enclosing.Body
	}
	var out []*ast.Ident
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		startLine := cf.fset.PositionFor(n.Pos(), false).Line
		endLine := cf.fset.PositionFor(n.End(), false).Line
		if startLine > edge.Line || endLine < edge.Line {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || call == nil {
			return true
		}
		fun := unwrapCallFun(call.Fun)
		id, ok := fun.(*ast.Ident)
		if !ok || id == nil || id.Name != name {
			return true
		}
		if cf.fset.PositionFor(id.Pos(), false).Line == edge.Line || cf.fset.PositionFor(call.Pos(), false).Line == edge.Line {
			out = append(out, id)
		}
		return true
	})
	return out
}

func findQualifiedCallPrefixesAtLine(cf *parsedGoConsumerFile, edge search.CodeGraphEdgeHit, prefix, calleeName string) []*ast.Ident {
	if cf == nil || cf.file == nil || prefix == "" || edge.Line <= 0 {
		return nil
	}
	var root ast.Node = cf.file
	if enclosing := findEnclosingGoFunc(cf, edge); enclosing != nil && enclosing.Body != nil {
		root = enclosing.Body
	}
	var out []*ast.Ident
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		startLine := cf.fset.PositionFor(n.Pos(), false).Line
		endLine := cf.fset.PositionFor(n.End(), false).Line
		if startLine > edge.Line || endLine < edge.Line {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || call == nil {
			return true
		}
		sel, ok := unwrapCallFun(call.Fun).(*ast.SelectorExpr)
		if !ok || sel == nil || sel.Sel == nil {
			return true
		}
		if calleeName != "" && sel.Sel.Name != calleeName {
			return true
		}
		rx := sel.X
		for {
			p, ok := rx.(*ast.ParenExpr)
			if !ok || p == nil {
				break
			}
			rx = p.X
		}
		id, ok := rx.(*ast.Ident)
		if !ok || id == nil || id.Name != prefix {
			return true
		}
		callLine := cf.fset.PositionFor(call.Pos(), false).Line
		selLine := cf.fset.PositionFor(sel.Sel.Pos(), false).Line
		if callLine == edge.Line || selLine == edge.Line {
			out = append(out, id)
		}
		return true
	})
	return out
}

func isGoLocalSymbolShadowed(cf *parsedGoConsumerFile, pkg *parsedGoConsumerPkg, edge search.CodeGraphEdgeHit, name string) bool {
	if info, fullPkg := ensureConsumerTypesInfo(cf, pkg); info != nil && edge.Line > 0 {
		if callIdents := findUnqualifiedCallIdentsAtLine(cf, edge, name); len(callIdents) > 0 {
			for _, id := range callIdents {
				if fleetIdentObject(info, cf.file, id) != nil {
					continue
				}
				if !fullPkg && pkg != nil {
					if _, inPkg := pkg.localValueDecls[name]; inPkg {
						continue
					}
				}
				return false
			}
			return true
		}
	}
	if _, ok := cf.localValueDecls[name]; ok {
		return true
	}
	if pkg != nil {
		if _, ok := pkg.localValueDecls[name]; ok {
			return true
		}
	}
	enclosing := findEnclosingGoFunc(cf, edge)
	if enclosing == nil {
		return false
	}
	if fieldListContainsIdent(enclosing.Recv, name) ||
		fieldListContainsIdent(enclosing.Type.Params, name) ||
		fieldListContainsIdent(enclosing.Type.Results, name) {
		return true
	}
	shadowed := false
	ast.Inspect(enclosing.Body, func(n ast.Node) bool {
		if n == nil || shadowed {
			return false
		}
		startLine := cf.fset.PositionFor(n.Pos(), false).Line
		if edge.Line > 0 && startLine > edge.Line {
			return false
		}
		switch s := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.BlockStmt:
			endLine := cf.fset.PositionFor(n.End(), false).Line
			if edge.Line > 0 && endLine < edge.Line {
				return false
			}
		case *ast.FuncLit:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line >= startLine && edge.Line <= endLine {
				if fieldListContainsIdent(s.Type.Params, name) || fieldListContainsIdent(s.Type.Results, name) {
					shadowed = true
					return false
				}
				return true
			}
			return false
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE {
				for _, l := range s.Lhs {
					if id, ok := l.(*ast.Ident); ok && id != nil && id.Name == name {
						endLine := cf.fset.PositionFor(s.End(), false).Line
						if edge.Line == 0 || endLine < edge.Line || !exprsContainUnqualifiedCall(s.Rhs, name) {
							shadowed = true
							return false
						}
					}
				}
			}
		case *ast.DeclStmt:
			gd, ok := s.Decl.(*ast.GenDecl)
			if !ok {
				return true
			}
			switch gd.Tok {
			case token.VAR, token.CONST:
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, id := range vs.Names {
						if id != nil && id.Name == name {
							endLine := cf.fset.PositionFor(vs.End(), false).Line
							if edge.Line == 0 || endLine < edge.Line || !exprsContainUnqualifiedCall(vs.Values, name) {
								shadowed = true
								return false
							}
						}
					}
				}
			case token.TYPE:
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name == nil {
						continue
					}
					if ts.Name.Name == name {
						shadowed = true
						return false
					}
				}
			}
		}
		return true
	})
	return shadowed
}

func exprsContainUnqualifiedCall(exprs []ast.Expr, calleeName string) bool {
	if calleeName == "" {
		return false
	}
	found := false
	for _, expr := range exprs {
		if expr == nil || found {
			continue
		}
		ast.Inspect(expr, func(n ast.Node) bool {
			if n == nil || found {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok || call == nil {
				return true
			}
			if id, ok := unwrapCallFun(call.Fun).(*ast.Ident); ok && id != nil && id.Name == calleeName {
				found = true
				return false
			}
			return true
		})
	}
	return found
}

func exprsContainQualifiedCall(exprs []ast.Expr, prefix, calleeName string) bool {
	if prefix == "" || calleeName == "" {
		return false
	}
	found := false
	for _, expr := range exprs {
		if expr == nil || found {
			continue
		}
		ast.Inspect(expr, func(n ast.Node) bool {
			if n == nil || found {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok || call == nil {
				return true
			}
			fun := call.Fun
			switch g := fun.(type) {
			case *ast.IndexExpr:
				fun = g.X
			case *ast.IndexListExpr:
				fun = g.X
			}
			sel, ok := fun.(*ast.SelectorExpr)
			if !ok || sel == nil || sel.Sel == nil || sel.Sel.Name != calleeName {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id != nil && id.Name == prefix {
				found = true
				return false
			}
			return true
		})
	}
	return found
}

// isGoImportShadowed reports whether a lexical binding in the enclosing function
// (receiver, parameter, named result, FuncLit parameter/result, or local
// declaration) shadows the given file-local import identifier at edge.Line.
func isGoImportShadowed(cf *parsedGoConsumerFile, edge search.CodeGraphEdgeHit, name string) bool {
	if cf == nil || name == "" {
		return false
	}
	calleeName := strings.TrimSpace(edge.CalleeName)
	if info, _ := ensureConsumerTypesInfo(cf, nil); info != nil && edge.Line > 0 {
		if callPrefixes := findQualifiedCallPrefixesAtLine(cf, edge, name, calleeName); len(callPrefixes) > 0 {
			for _, id := range callPrefixes {
				obj := fleetIdentObject(info, cf.file, id)
				if obj == nil {
					return false
				}
				if _, isPkg := obj.(*types.PkgName); isPkg {
					return false
				}
			}
			return true
		}
	}
	enclosing := findEnclosingGoFunc(cf, edge)
	if enclosing == nil {
		return false
	}
	if fieldListContainsIdent(enclosing.Recv, name) ||
		fieldListContainsIdent(enclosing.Type.Params, name) ||
		fieldListContainsIdent(enclosing.Type.Results, name) {
		return true
	}
	shadowed := false
	ast.Inspect(enclosing.Body, func(n ast.Node) bool {
		if n == nil || shadowed {
			return false
		}
		startLine := cf.fset.PositionFor(n.Pos(), false).Line
		if edge.Line > 0 && startLine > edge.Line {
			return false
		}
		switch s := n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			endLine := cf.fset.PositionFor(n.End(), false).Line
			if edge.Line > 0 && endLine < edge.Line {
				return false
			}
		case *ast.RangeStmt:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line > 0 && endLine < edge.Line {
				return false
			}
			if s.Tok == token.DEFINE && s.Body != nil {
				bodyStart := cf.fset.PositionFor(s.Body.Pos(), false).Line
				if edge.Line == 0 || edge.Line >= bodyStart {
					for _, expr := range []ast.Expr{s.Key, s.Value} {
						if id, ok := expr.(*ast.Ident); ok && id != nil && id.Name == name {
							shadowed = true
							return false
						}
					}
				}
			}
		case *ast.FuncLit:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line >= startLine && edge.Line <= endLine {
				if fieldListContainsIdent(s.Type.Params, name) || fieldListContainsIdent(s.Type.Results, name) {
					shadowed = true
					return false
				}
				return true
			}
			return false
		case *ast.AssignStmt:
			if s.Tok == token.DEFINE {
				for _, l := range s.Lhs {
					if id, ok := l.(*ast.Ident); ok && id != nil && id.Name == name {
						endLine := cf.fset.PositionFor(s.End(), false).Line
						if edge.Line == 0 || endLine < edge.Line || !exprsContainQualifiedCall(s.Rhs, name, calleeName) {
							shadowed = true
							return false
						}
					}
				}
			}
		case *ast.DeclStmt:
			gd, ok := s.Decl.(*ast.GenDecl)
			if !ok {
				return true
			}
			switch gd.Tok {
			case token.VAR, token.CONST:
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, id := range vs.Names {
						if id != nil && id.Name == name {
							endLine := cf.fset.PositionFor(vs.End(), false).Line
							if edge.Line == 0 || endLine < edge.Line || !exprsContainQualifiedCall(vs.Values, name, calleeName) {
								shadowed = true
								return false
							}
						}
					}
				}
			case token.TYPE:
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name == nil {
						continue
					}
					if ts.Name.Name == name {
						shadowed = true
						return false
					}
				}
			}
		}
		return true
	})
	return shadowed
}

func classifyFleetEdge(
	ctx context.Context,
	edge search.CodeGraphEdgeHit,
	prov fleetProviderIdentity,
	sym fleetTargetSymbol,
	consumerRoot *os.Root,
	consumerFiles map[string]*parsedGoConsumerFile,
	consumerPkgs map[goPkgCacheKey]*parsedGoConsumerPkg,
) fleetEdgeMatch {
	return classifyFleetEdgeWithFset(ctx, edge, prov, sym, consumerRoot, nil, consumerFiles, consumerPkgs)
}

func classifyFleetEdgeWithFset(
	ctx context.Context,
	edge search.CodeGraphEdgeHit,
	prov fleetProviderIdentity,
	sym fleetTargetSymbol,
	consumerRoot *os.Root,
	consumerFset *token.FileSet,
	consumerFiles map[string]*parsedGoConsumerFile,
	consumerPkgs map[goPkgCacheKey]*parsedGoConsumerPkg,
) fleetEdgeMatch {
	q := strings.TrimSpace(edge.CalleeQualifiedName)
	if q == "" {
		return fleetEdgeNoMatch
	}
	var prefix string
	qualified := false
	if idx := strings.Index(q, "::"); idx > 0 {
		prefix = q[:idx]
		qualified = true
	} else if idx := strings.IndexByte(q, '.'); idx > 0 {
		prefix = q[:idx]
		qualified = true
	}

	relDir := normalizeFleetRelDir(sym.path)
	isGo := strings.EqualFold(edge.Lang, "go") || strings.HasSuffix(strings.ToLower(edge.Path), ".go")

	recvType := ""
	if dot := strings.IndexByte(sym.query, '.'); dot > 0 {
		recvType = strings.TrimSpace(sym.query[:dot])
	}
	isMethod := strings.EqualFold(sym.kind, "method") || recvType != ""

	if !qualified {
		// Unqualified bare call:
		// - For functions, only accept Go calls resolved via an exact dot import
		//   of the provider package without local or package-level shadowing.
		// - For methods, goCallTarget emits the bare method name when the receiver
		//   is a non-identifier/non-selector expression (e.g. provider.NewClient().Close()).
		if !isGo || consumerRoot == nil || (ctx != nil && ctx.Err() != nil) {
			return fleetEdgeNoMatch
		}
		targetName := strings.TrimSpace(sym.name)
		if targetName == "" {
			if dot := strings.LastIndexByte(sym.query, '.'); dot >= 0 {
				targetName = strings.TrimSpace(sym.query[dot+1:])
			} else {
				targetName = strings.TrimSpace(sym.query)
			}
		}
		if targetName != "" && q != targetName {
			return fleetEdgeNoMatch
		}
		cf, cached := consumerFiles[edge.Path]
		if !cached {
			cf = parseGoConsumerFileWithFset(consumerRoot, edge.Path, consumerFset)
			consumerFiles[edge.Path] = cf
		}
		if cf == nil {
			return fleetEdgeNoMatch
		}
		if isMethod {
			exprRecvs := findGoExprReceiversAtLine(cf, edge, q)
			if len(exprRecvs) == 0 {
				return fleetEdgeNoMatch
			}
			localNames, hasDotImport := matchProviderImports(cf, prov, relDir, sym)
			var pkg *parsedGoConsumerPkg
			if len(localNames) == 0 && !hasDotImport {
				pkg = loadGoConsumerPkg(ctx, consumerRoot, edge.Path, cf, consumerFiles, consumerPkgs)
				if !pkg.anyImportsProvider(prov, relDir, sym) && !pkg.truncated {
					return fleetEdgeNoMatch
				}
			}
			res := resolveGoCallTargetWithPkg(cf, pkg, prov, relDir, sym, edge, "", exprRecvs, localNames, hasDotImport, recvType)
			if pkg == nil && (res == receiverOriginUnknown || (res == receiverOriginProvider && len(cf.typeEmbeds) > 0)) {
				pkg = loadGoConsumerPkg(ctx, consumerRoot, edge.Path, cf, consumerFiles, consumerPkgs)
				if pkg != nil && len(pkg.files) > 1 {
					res = resolveGoCallTargetWithPkg(cf, pkg, prov, relDir, sym, edge, "", exprRecvs, localNames, hasDotImport, recvType)
				}
			}
			switch res {
			case receiverOriginProvider:
				return fleetEdgeVerified
			case receiverOriginOther:
				return fleetEdgeNoMatch
			default:
				return fleetEdgeUnresolvedReceiver
			}
		}
		_, hasDotImport := matchProviderImports(cf, prov, relDir, sym)
		if !hasDotImport {
			return fleetEdgeNoMatch
		}
		pkg := loadGoConsumerPkg(ctx, consumerRoot, edge.Path, cf, consumerFiles, consumerPkgs)
		if isGoLocalSymbolShadowed(cf, pkg, edge, q) {
			return fleetEdgeNoMatch
		}
		if hasOtherDotImport(cf, prov, relDir, sym.changeKind) {
			return fleetEdgeUnresolvedReceiver
		}
		return fleetEdgeVerified
	}

	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return fleetEdgeNoMatch
	}

	if !isGo || consumerRoot == nil || (ctx != nil && ctx.Err() != nil) {
		if fleetEdgeMatchesProviderIdentities(q, prov, relDir, sym) {
			return fleetEdgeVerified
		}
		return fleetEdgeNoMatch
	}

	cf, cached := consumerFiles[edge.Path]
	if !cached {
		cf = parseGoConsumerFileWithFset(consumerRoot, edge.Path, consumerFset)
		consumerFiles[edge.Path] = cf
	}
	if cf == nil {
		if fleetEdgeMatchesProviderIdentities(q, prov, relDir, sym) {
			return fleetEdgeVerified
		}
		return fleetEdgeNoMatch
	}

	localNames, hasDotImport := matchProviderImports(cf, prov, relDir, sym)
	if len(localNames) == 0 && !hasDotImport {
		if !isMethod {
			// Package-level qualified function call requires a file-local import.
			return fleetEdgeNoMatch
		}
		// Method receivers may be typed via structs/vars declared in sibling files
		// of the same Go package without this file importing the provider directly.
		pkg := loadGoConsumerPkg(ctx, consumerRoot, edge.Path, cf, consumerFiles, consumerPkgs)
		if !pkg.anyImportsProvider(prov, relDir, sym) && !pkg.truncated {
			return fleetEdgeNoMatch
		}
		switch resolveGoReceiverOriginWithPkg(cf, pkg, prov, relDir, sym, edge, prefix, localNames, hasDotImport, recvType) {
		case receiverOriginProvider:
			return fleetEdgeVerified
		case receiverOriginOther:
			return fleetEdgeNoMatch
		default:
			return fleetEdgeUnresolvedReceiver
		}
	}
	if _, ok := localNames[prefix]; ok {
		if !isGoImportShadowed(cf, edge, prefix) {
			if recvType != "" || isMethod {
				// Unshadowed package import call (e.g. provider.Close()) cannot
				// match a changed receiver method (e.g. (*Client).Close).
				return fleetEdgeNoMatch
			}
			return fleetEdgeVerified
		}
		if !isMethod {
			return fleetEdgeNoMatch
		}
		// Shadowed import identifier: resolve strictly as a method receiver.
	} else if !isMethod {
		return fleetEdgeNoMatch
	} else if recvType != "" && prefix == recvType {
		pkg := loadGoConsumerPkg(ctx, consumerRoot, edge.Path, cf, consumerFiles, consumerPkgs)
		localTypes := cf.localTypes
		if pkg != nil {
			localTypes = pkg.localTypes
		}
		if enclosing := findEnclosingGoFunc(cf, edge); enclosing != nil && enclosing.Recv != nil && len(enclosing.Recv.List) > 0 {
			fld := enclosing.Recv.List[0]
			if len(fld.Names) > 0 && fld.Names[0] != nil && unwrapGoTypeIdent(fld.Type) == recvType {
				// goCallTarget normalizes calls on the enclosing method receiver to recvType.Method.
				switch resolveGoReceiverOriginWithPkg(cf, pkg, prov, relDir, sym, edge, fld.Names[0].Name, localNames, hasDotImport, recvType) {
				case receiverOriginProvider:
					return fleetEdgeVerified
				case receiverOriginOther:
					return fleetEdgeNoMatch
				default:
					return fleetEdgeUnresolvedReceiver
				}
			}
		}
		switch resolveGoReceiverOriginWithPkg(cf, pkg, prov, relDir, sym, edge, prefix, localNames, hasDotImport, recvType) {
		case receiverOriginProvider:
			return fleetEdgeVerified
		case receiverOriginOther:
			return fleetEdgeNoMatch
		}
		if _, hasLocal := localTypes[recvType]; hasLocal || pkg == nil || pkg.truncated {
			return fleetEdgeUnresolvedReceiver
		}
		if hasDotImport {
			return fleetEdgeVerified
		}
		return fleetEdgeUnresolvedReceiver
	}

	res := resolveGoReceiverOriginWithPkg(cf, nil, prov, relDir, sym, edge, prefix, localNames, hasDotImport, recvType)
	if res == receiverOriginUnknown || (res == receiverOriginProvider && (len(cf.typeEmbeds) > 0 || len(cf.definedTypes) > 0)) {
		// If file-local resolution was inconclusive, or if an embedded wrapper
		// might be overridden by a method declared in a sibling file, retry with
		// sibling package declarations.
		pkg := loadGoConsumerPkg(ctx, consumerRoot, edge.Path, cf, consumerFiles, consumerPkgs)
		if pkg != nil && len(pkg.files) > 1 {
			res = resolveGoReceiverOriginWithPkg(cf, pkg, prov, relDir, sym, edge, prefix, localNames, hasDotImport, recvType)
		}
	}
	switch res {
	case receiverOriginProvider:
		return fleetEdgeVerified
	case receiverOriginOther:
		return fleetEdgeNoMatch
	default:
		return fleetEdgeUnresolvedReceiver
	}
}

type fileImportCtx struct {
	localNames     map[string]struct{}
	allImportNames map[string]struct{}
	hasDotImport   bool
}

func buildFileImportCtx(cf *parsedGoConsumerFile, localNames map[string]struct{}, hasDotImport bool) fileImportCtx {
	allImportNames := cf.importNames
	// Ensure provider aliases are always recognized as import names even if declaredPkg differed from path.Base.
	if len(localNames) > 0 {
		allImportNames = make(map[string]struct{}, len(cf.importNames)+len(localNames))
		for k := range cf.importNames {
			allImportNames[k] = struct{}{}
		}
		for k := range localNames {
			allImportNames[k] = struct{}{}
		}
	}
	return fileImportCtx{
		localNames:     localNames,
		allImportNames: allImportNames,
		hasDotImport:   hasDotImport,
	}
}

func findGoExprReceiversAtLine(cf *parsedGoConsumerFile, edge search.CodeGraphEdgeHit, calleeName string) []ast.Expr {
	if cf == nil || cf.file == nil || calleeName == "" {
		return nil
	}
	var root ast.Node
	if enclosing := findEnclosingGoFunc(cf, edge); enclosing != nil && enclosing.Body != nil {
		root = enclosing.Body
	} else if edge.Line > 0 {
		root = cf.file
	} else {
		return nil
	}
	var out []ast.Expr
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if edge.Line > 0 {
			startLine := cf.fset.PositionFor(n.Pos(), false).Line
			if startLine > edge.Line {
				return false
			}
			endLine := cf.fset.PositionFor(n.End(), false).Line
			if endLine < edge.Line {
				return false
			}
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || call == nil {
			return true
		}
		if edge.Line > 0 && cf.fset.PositionFor(call.Pos(), false).Line != edge.Line {
			return true
		}
		fun := call.Fun
		switch g := fun.(type) {
		case *ast.IndexExpr:
			fun = g.X
		case *ast.IndexListExpr:
			fun = g.X
		}
		sel, ok := fun.(*ast.SelectorExpr)
		if !ok || sel == nil || sel.Sel == nil || sel.Sel.Name != calleeName {
			return true
		}
		switch sel.X.(type) {
		case *ast.Ident, *ast.SelectorExpr:
			// goCallTarget emits qualified names for plain identifier and selector receivers.
			return true
		default:
			if sel.X != nil {
				out = append(out, sel.X)
			}
		}
		return true
	})
	return out
}

func resolveGoReceiverOriginWithPkg(
	cf *parsedGoConsumerFile,
	pkg *parsedGoConsumerPkg,
	prov fleetProviderIdentity,
	relDir string,
	sym fleetTargetSymbol,
	edge search.CodeGraphEdgeHit,
	prefix string,
	localNames map[string]struct{},
	hasDotImport bool,
	recvType string,
) receiverOrigin {
	return resolveGoCallTargetWithPkg(cf, pkg, prov, relDir, sym, edge, prefix, nil, localNames, hasDotImport, recvType)
}

type goBindingKey struct {
	obj  types.Object
	name string
}

func resolveGoCallTargetWithPkg(
	cf *parsedGoConsumerFile,
	pkg *parsedGoConsumerPkg,
	prov fleetProviderIdentity,
	relDir string,
	sym fleetTargetSymbol,
	edge search.CodeGraphEdgeHit,
	prefix string,
	exprRecvs []ast.Expr,
	localNames map[string]struct{},
	hasDotImport bool,
	recvType string,
) receiverOrigin {
	typesInfo, _ := ensureConsumerTypesInfo(cf, pkg)
	identKey := func(id *ast.Ident) goBindingKey {
		if id == nil {
			return goBindingKey{}
		}
		if obj := fleetIdentObject(typesInfo, cf.file, id); obj != nil {
			return goBindingKey{obj: obj}
		}
		return goBindingKey{name: id.Name}
	}
	bindings := make(map[goBindingKey]receiverOrigin)
	// pinned marks bindings whose declared static type already resolves to a
	// concrete provider or non-provider origin, so an ordinary '=' cannot swap
	// them to an unknown factory result in valid Go. Interface/inferred/unknown
	// bindings (e.g. `var c io.Closer = &Local{}`) are not pinned and are
	// invalidated whenever '=' assigns an unknown or multi-result RHS.
	pinned := make(map[goBindingKey]bool)
	fileCtxs := map[*parsedGoConsumerFile]fileImportCtx{
		cf: buildFileImportCtx(cf, localNames, hasDotImport),
	}
	getFileCtx := func(f *parsedGoConsumerFile) fileImportCtx {
		if fctx, ok := fileCtxs[f]; ok {
			return fctx
		}
		ln, dot := matchProviderImports(f, prov, relDir, sym)
		fctx := buildFileImportCtx(f, ln, dot)
		fileCtxs[f] = fctx
		return fctx
	}
	localTypes := cf.localTypes
	localInterfaces := cf.localInterfaces
	typeMethods := cf.typeMethods
	if pkg != nil {
		localTypes = pkg.localTypes
		localInterfaces = pkg.localInterfaces
		typeMethods = pkg.typeMethods
	}
	targetMethod := strings.TrimSpace(sym.name)
	if dot := strings.LastIndexByte(targetMethod, '.'); dot >= 0 {
		targetMethod = strings.TrimSpace(targetMethod[dot+1:])
	}
	if targetMethod == "" {
		if dot := strings.LastIndexByte(sym.query, '.'); dot >= 0 {
			targetMethod = strings.TrimSpace(sym.query[dot+1:])
		} else {
			targetMethod = strings.TrimSpace(sym.query)
		}
	}
	if targetMethod == "" {
		targetMethod = strings.TrimSpace(edge.CalleeName)
	}

	visitedTypes := make(map[string]struct{})
	visitedEmbeds := make(map[string]struct{})
	embedVisits := 0
	var evalTypeIn func(expr ast.Expr, f *parsedGoConsumerFile) receiverOrigin
	evalAlias := func(name string) (receiverOrigin, bool) {
		var target ast.Expr
		var declFile *parsedGoConsumerFile
		if pkg != nil {
			if pa, ok := pkg.typeAliases[name]; ok {
				target, declFile = pa.typ, pa.file
			}
		} else if t, ok := cf.typeAliases[name]; ok {
			target, declFile = t, cf
		}
		if target == nil || declFile == nil {
			return receiverOriginUnknown, false
		}
		if _, seen := visitedTypes[name]; seen {
			return receiverOriginUnknown, true
		}
		visitedTypes[name] = struct{}{}
		defer delete(visitedTypes, name)
		return evalTypeIn(target, declFile), true
	}
	evalDefined := func(name string) (receiverOrigin, bool) {
		var target ast.Expr
		var declFile *parsedGoConsumerFile
		if pkg != nil {
			if pd, ok := pkg.definedTypes[name]; ok {
				target, declFile = pd.typ, pd.file
			}
		} else if t, ok := cf.definedTypes[name]; ok {
			target, declFile = t, cf
		}
		if target == nil || declFile == nil {
			return receiverOriginUnknown, false
		}
		if targetMethod != "" && typeMethods[name][targetMethod] {
			return receiverOriginOther, true
		}
		if _, seen := visitedTypes[name]; seen {
			return receiverOriginUnknown, true
		}
		visitedTypes[name] = struct{}{}
		defer delete(visitedTypes, name)
		return evalTypeIn(target, declFile), true
	}
	evalEmbeds := func(name string) (receiverOrigin, bool) {
		var pkgEmbeds []parsedGoPkgField
		var fileEmbeds []ast.Expr
		if pkg != nil {
			pkgEmbeds = pkg.typeEmbeds[name]
			if len(pkgEmbeds) == 0 {
				return receiverOriginUnknown, false
			}
		} else {
			fileEmbeds = cf.typeEmbeds[name]
			if len(fileEmbeds) == 0 {
				return receiverOriginUnknown, false
			}
		}
		if targetMethod != "" && typeMethods[name][targetMethod] {
			return receiverOriginOther, true
		}
		if _, seen := visitedEmbeds[name]; seen {
			return receiverOriginUnknown, true
		}
		if embedVisits >= 256 {
			return receiverOriginUnknown, true
		}
		embedVisits++
		visitedEmbeds[name] = struct{}{}
		defer delete(visitedEmbeds, name)

		sawUnknown := false
		if pkg != nil {
			for _, emb := range pkgEmbeds {
				switch evalTypeIn(emb.typ, emb.file) {
				case receiverOriginProvider:
					return receiverOriginProvider, true
				case receiverOriginUnknown:
					sawUnknown = true
				}
			}
		} else {
			for _, emb := range fileEmbeds {
				switch evalTypeIn(emb, cf) {
				case receiverOriginProvider:
					return receiverOriginProvider, true
				case receiverOriginUnknown:
					sawUnknown = true
				}
			}
		}
		if _, isIface := localInterfaces[name]; isIface {
			return receiverOriginUnknown, true
		}
		if sawUnknown {
			return receiverOriginUnknown, true
		}
		return receiverOriginOther, true
	}
	evalTypeIn = func(expr ast.Expr, f *parsedGoConsumerFile) receiverOrigin {
		fctx := getFileCtx(f)
		return classifyGoTypeExpr(expr, fctx.localNames, fctx.allImportNames, fctx.hasDotImport, recvType, localTypes, localInterfaces, evalAlias, evalDefined, evalEmbeds)
	}
	evalType := func(expr ast.Expr) receiverOrigin {
		return evalTypeIn(expr, cf)
	}
	evalStructField := func(structName, fieldName string) receiverOrigin {
		if pkg != nil {
			if flds, ok := pkg.structFlds[structName]; ok {
				if pf, ok := flds[fieldName]; ok {
					return evalTypeIn(pf.typ, pf.file)
				}
			}
		} else if flds, ok := cf.structFlds[structName]; ok {
			if fType, ok := flds[fieldName]; ok {
				return evalType(fType)
			}
		}
		return receiverOriginUnknown
	}
	hasStruct := func(structName string) bool {
		if pkg != nil {
			_, ok := pkg.structFlds[structName]
			return ok
		}
		_, ok := cf.structFlds[structName]
		return ok
	}

	cfCtx := fileCtxs[cf]
	evalExpr := func(expr ast.Expr, recvIdent, recvStructName string) receiverOrigin {
		return classifyGoValueExpr(expr, bindings, identKey, cfCtx.localNames, cfCtx.allImportNames, cfCtx.hasDotImport, recvType, localTypes, localInterfaces, recvIdent, recvStructName, cf.structFlds, evalStructField, evalAlias, evalDefined, evalEmbeds)
	}
	lookupPrefix := func() receiverOrigin {
		if typesInfo != nil && edge.Line > 0 && prefix != "" {
			if callPrefixes := findQualifiedCallPrefixesAtLine(cf, edge, prefix, targetMethod); len(callPrefixes) > 0 {
				sawUnknown := false
				for _, id := range callPrefixes {
					if o, ok := bindings[identKey(id)]; ok {
						switch o {
						case receiverOriginProvider:
							return receiverOriginProvider
						case receiverOriginUnknown:
							sawUnknown = true
						}
					} else {
						sawUnknown = true
					}
				}
				if sawUnknown {
					return receiverOriginUnknown
				}
				return receiverOriginOther
			}
		}
		if o, ok := bindings[goBindingKey{name: prefix}]; ok {
			return o
		}
		return receiverOriginUnknown
	}
	setPkgVar := func(entry goVarDeclEntry, o receiverOrigin) {
		var k goBindingKey
		if entry.ident != nil {
			k = identKey(entry.ident)
		} else {
			k = goBindingKey{name: entry.name}
		}
		pinned[k] = o != receiverOriginUnknown
		// Do not seed mutable package-level interface/untyped vars from their
		// initializer; another function in the package may reassign them before
		// this call site executes.
		if o != receiverOriginUnknown {
			bindings[k] = o
		}
		if k.obj != nil {
			// Also store under bare name when no object-keyed lookup is available.
			if o != receiverOriginUnknown {
				bindings[goBindingKey{name: entry.name}] = o
			}
		}
	}

	if pkg != nil {
		for _, pv := range pkg.pkgVars {
			if pv.file == cf {
				continue
			}
			var o receiverOrigin
			if pv.entry.typ != nil {
				o = evalTypeIn(pv.entry.typ, pv.file)
			}
			setPkgVar(pv.entry, o)
		}
	}
	for _, v := range cf.pkgVars {
		var o receiverOrigin
		if v.typ != nil {
			o = evalType(v.typ)
		}
		setPkgVar(v, o)
	}

	evalExprRecvs := func(recvIdent, recvStructName string) receiverOrigin {
		sawUnknown := false
		for _, rExpr := range exprRecvs {
			switch evalExpr(rExpr, recvIdent, recvStructName) {
			case receiverOriginProvider:
				return receiverOriginProvider
			case receiverOriginUnknown:
				sawUnknown = true
			}
		}
		if sawUnknown {
			return receiverOriginUnknown
		}
		return receiverOriginOther
	}

	enclosing := findEnclosingGoFunc(cf, edge)
	if enclosing == nil {
		if len(exprRecvs) > 0 {
			return evalExprRecvs("", "")
		}
		return lookupPrefix()
	}

	recvIdent := ""
	recvStructName := ""
	if enclosing.Recv != nil && len(enclosing.Recv.List) > 0 {
		fld := enclosing.Recv.List[0]
		if len(fld.Names) > 0 && fld.Names[0] != nil {
			recvIdent = fld.Names[0].Name
			o := evalType(fld.Type)
			k := identKey(fld.Names[0])
			bindings[k] = o
			pinned[k] = o != receiverOriginUnknown
		}
		if rt := unwrapGoTypeIdent(fld.Type); rt != "" && hasStruct(rt) {
			recvStructName = rt
		}
	}

	recordFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, fld := range fl.List {
			o := evalType(fld.Type)
			for _, id := range fld.Names {
				if id != nil && id.Name != "" && id.Name != "_" {
					k := identKey(id)
					bindings[k] = o
					pinned[k] = o != receiverOriginUnknown
				}
			}
		}
	}
	recordFields(enclosing.Type.Params)
	recordFields(enclosing.Type.Results)

	recordAssign := func(tok token.Token, lhs, rhs []ast.Expr) {
		if tok != token.DEFINE && tok != token.ASSIGN {
			return
		}
		isDefine := tok == token.DEFINE
		if len(lhs) == len(rhs) {
			rhsOrigins := make([]receiverOrigin, len(rhs))
			for i, r := range rhs {
				rhsOrigins[i] = evalExpr(r, recvIdent, recvStructName)
			}
			for i, l := range lhs {
				id, ok := l.(*ast.Ident)
				if !ok || id == nil || id.Name == "" || id.Name == "_" {
					continue
				}
				o := rhsOrigins[i]
				k := identKey(id)
				if isDefine {
					delete(pinned, k)
					bindings[k] = o
				} else if !pinned[k] || o != receiverOriginUnknown {
					bindings[k] = o
				}
			}
			return
		}
		for _, l := range lhs {
			id, ok := l.(*ast.Ident)
			if !ok || id == nil || id.Name == "" || id.Name == "_" {
				continue
			}
			k := identKey(id)
			if isDefine {
				delete(pinned, k)
				bindings[k] = receiverOriginUnknown
			} else if !pinned[k] {
				bindings[k] = receiverOriginUnknown
			}
		}
	}

	// invalidateOuterWrites walks a completed nested block/stmt and marks any
	// unpinned outer binding overwritten by '=' or 'for ... = range' as
	// receiverOriginUnknown while respecting lexical shadowing. When go/types
	// info is available, bindings are keyed by types.Object so shadowed inner
	// variables never collide with outer ones.
	var invalidateOuterWrites func(root ast.Node, shadowed map[string]bool)
	invalidateOuterWrites = func(root ast.Node, shadowed map[string]bool) {
		if root == nil {
			return
		}
		var undo []string
		addShadow := func(name string) {
			if name == "" || name == "_" || shadowed[name] {
				return
			}
			shadowed[name] = true
			undo = append(undo, name)
		}
		defer func() {
			for _, name := range undo {
				delete(shadowed, name)
			}
		}()

		invalidateIdent := func(id *ast.Ident) {
			if id == nil || id.Name == "" || id.Name == "_" {
				return
			}
			k := identKey(id)
			if k.obj == nil && shadowed[id.Name] {
				return
			}
			if pinned[k] {
				return
			}
			if _, ok := bindings[k]; ok {
				bindings[k] = receiverOriginUnknown
			}
		}
		addFieldsShadow := func(fl *ast.FieldList) {
			if fl == nil {
				return
			}
			for _, fld := range fl.List {
				for _, id := range fld.Names {
					if id != nil {
						addShadow(id.Name)
					}
				}
			}
		}

		var walk func(n ast.Node)
		visit := func(n ast.Node) bool {
			if n == nil {
				return false
			}
			switch s := n.(type) {
			case *ast.BlockStmt, *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.CaseClause, *ast.CommClause, *ast.FuncLit:
				invalidateOuterWrites(s, shadowed)
				return false
			case *ast.AssignStmt:
				for _, r := range s.Rhs {
					walk(r)
				}
				for _, l := range s.Lhs {
					if id, ok := l.(*ast.Ident); ok && id != nil {
						if s.Tok == token.DEFINE {
							addShadow(id.Name)
						} else if s.Tok == token.ASSIGN {
							invalidateIdent(id)
						}
					} else {
						walk(l)
					}
				}
				return false
			case *ast.DeclStmt:
				gd, ok := s.Decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.VAR {
					return false
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, val := range vs.Values {
						walk(val)
					}
					for _, id := range vs.Names {
						if id != nil {
							addShadow(id.Name)
						}
					}
				}
				return false
			}
			return true
		}
		walk = func(n ast.Node) {
			if n == nil {
				return
			}
			ast.Inspect(n, visit)
		}

		switch s := root.(type) {
		case *ast.BlockStmt:
			if s == nil {
				return
			}
			for _, st := range s.List {
				walk(st)
			}
		case *ast.IfStmt:
			if s == nil {
				return
			}
			walk(s.Init)
			walk(s.Cond)
			if s.Body != nil {
				walk(s.Body)
			}
			walk(s.Else)
		case *ast.ForStmt:
			if s == nil {
				return
			}
			walk(s.Init)
			walk(s.Cond)
			walk(s.Post)
			if s.Body != nil {
				walk(s.Body)
			}
		case *ast.RangeStmt:
			if s == nil {
				return
			}
			walk(s.X)
			for _, expr := range []ast.Expr{s.Key, s.Value} {
				if id, ok := expr.(*ast.Ident); ok && id != nil {
					if s.Tok == token.DEFINE {
						addShadow(id.Name)
					} else if s.Tok == token.ASSIGN {
						invalidateIdent(id)
					}
				} else {
					walk(expr)
				}
			}
			if s.Body != nil {
				walk(s.Body)
			}
		case *ast.SwitchStmt:
			if s == nil {
				return
			}
			walk(s.Init)
			walk(s.Tag)
			if s.Body != nil {
				walk(s.Body)
			}
		case *ast.TypeSwitchStmt:
			if s == nil {
				return
			}
			walk(s.Init)
			walk(s.Assign)
			if s.Body != nil {
				walk(s.Body)
			}
		case *ast.CaseClause:
			if s == nil {
				return
			}
			for _, expr := range s.List {
				walk(expr)
			}
			for _, st := range s.Body {
				walk(st)
			}
		case *ast.CommClause:
			if s == nil {
				return
			}
			walk(s.Comm)
			for _, st := range s.Body {
				walk(st)
			}
		case *ast.FuncLit:
			if s == nil {
				return
			}
			if s.Type != nil {
				addFieldsShadow(s.Type.Params)
				addFieldsShadow(s.Type.Results)
			}
			if s.Body != nil {
				walk(s.Body)
			}
		default:
			walk(root)
		}
	}

	findTargetCallPos := func(node ast.Node) token.Pos {
		if node == nil || edge.Line <= 0 {
			return token.NoPos
		}
		if len(exprRecvs) > 0 {
			rPos, rEnd := node.Pos(), node.End()
			earliest := token.NoPos
			for _, er := range exprRecvs {
				if er != nil && er.Pos() >= rPos && er.End() <= rEnd {
					if !earliest.IsValid() || er.Pos() < earliest {
						earliest = er.Pos()
					}
				}
			}
			return earliest
		}
		targetPos := token.NoPos
		ast.Inspect(node, func(n ast.Node) bool {
			if n == nil || targetPos.IsValid() {
				return false
			}
			if cf.fset.PositionFor(n.Pos(), false).Line > edge.Line || cf.fset.PositionFor(n.End(), false).Line < edge.Line {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok || call == nil {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel == nil || sel.Sel == nil {
				return true
			}
			if targetMethod != "" && sel.Sel.Name != targetMethod {
				return true
			}
			callLine := cf.fset.PositionFor(call.Pos(), false).Line
			selLine := cf.fset.PositionFor(sel.Sel.Pos(), false).Line
			if callLine != edge.Line && selLine != edge.Line {
				return true
			}
			if prefix != "" {
				rx := sel.X
				for {
					p, ok := rx.(*ast.ParenExpr)
					if !ok || p == nil {
						break
					}
					rx = p.X
				}
				switch r := rx.(type) {
				case *ast.Ident:
					if r.Name != prefix {
						return true
					}
				case *ast.SelectorExpr:
					if r.Sel == nil || r.Sel.Name != prefix {
						return true
					}
				default:
					return true
				}
			}
			targetPos = call.Pos()
			return false
		})
		return targetPos
	}
	nodeHasTargetCall := func(node ast.Node) bool {
		return findTargetCallPos(node).IsValid()
	}

	captureCallOrigins := true
	var capturedCallOrigins []receiverOrigin
	recordTargetCallOrigin := func(call *ast.CallExpr) {
		if !captureCallOrigins || call == nil || edge.Line <= 0 {
			return
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel == nil || sel.Sel == nil {
			return
		}
		if targetMethod != "" && sel.Sel.Name != targetMethod {
			return
		}
		callLine := cf.fset.PositionFor(call.Pos(), false).Line
		selLine := cf.fset.PositionFor(sel.Sel.Pos(), false).Line
		if callLine != edge.Line && selLine != edge.Line {
			return
		}
		if len(exprRecvs) > 0 {
			for _, er := range exprRecvs {
				if er != nil && er.Pos() >= sel.X.Pos() && er.End() <= sel.X.End() {
					capturedCallOrigins = append(capturedCallOrigins, evalExpr(er, recvIdent, recvStructName))
					return
				}
			}
			return
		}
		if prefix == "" {
			return
		}
		rx := sel.X
		for {
			p, ok := rx.(*ast.ParenExpr)
			if !ok || p == nil {
				break
			}
			rx = p.X
		}
		id, ok := rx.(*ast.Ident)
		if !ok || id == nil || id.Name != prefix {
			return
		}
		if o, ok := bindings[identKey(id)]; ok {
			capturedCallOrigins = append(capturedCallOrigins, o)
		} else {
			capturedCallOrigins = append(capturedCallOrigins, receiverOriginUnknown)
		}
	}

	var walkNode func(n ast.Node) bool
	walkNode = func(n ast.Node) bool {
		if n == nil {
			return false
		}
		startLine := cf.fset.PositionFor(n.Pos(), false).Line
		if edge.Line > 0 && startLine > edge.Line {
			return false
		}
		switch s := n.(type) {
		case *ast.CallExpr:
			recordTargetCallOrigin(s)
			return true
		case *ast.ForStmt:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line > 0 && endLine < edge.Line {
				invalidateOuterWrites(s, make(map[string]bool))
				return false
			}
			// Walk ForStmt in Go execution order rather than AST field order:
			// Init runs once, Cond before each iteration, Body before Post.
			// When a matching call also appears in Body on the same line, keep
			// walking so subsequent calls in Body are captured too.
			bodyHasTarget := s.Body != nil && nodeHasTargetCall(s.Body)
			if s.Init != nil && nodeHasTargetCall(s.Init) {
				ast.Inspect(s.Init, walkNode)
				if !bodyHasTarget && (s.Cond == nil || !nodeHasTargetCall(s.Cond)) && (s.Post == nil || !nodeHasTargetCall(s.Post)) {
					return false
				}
			} else if s.Init != nil {
				ast.Inspect(s.Init, walkNode)
			}
			if s.Cond != nil && nodeHasTargetCall(s.Cond) {
				// On iteration 2+, Cond may observe writes from Body or Post;
				// retain uncertain origins as unresolved instead of discarding.
				invalidateOuterWrites(s.Body, make(map[string]bool))
				invalidateOuterWrites(s.Post, make(map[string]bool))
				ast.Inspect(s.Cond, walkNode)
				if !bodyHasTarget && (s.Post == nil || !nodeHasTargetCall(s.Post)) {
					return false
				}
			} else if s.Cond != nil {
				ast.Inspect(s.Cond, walkNode)
			}
			if s.Post != nil && nodeHasTargetCall(s.Post) {
				invalidateOuterWrites(s.Body, make(map[string]bool))
				invalidateOuterWrites(s.Post, make(map[string]bool))
				ast.Inspect(s.Post, walkNode)
				if !bodyHasTarget {
					return false
				}
			} else if s.Post != nil {
				// Defer Post assignments when resolving Body calls: on the
				// first iteration Body runs before Post, while on subsequent
				// iterations Post writes may apply. Mark modified unpinned
				// bindings as unresolved instead of overwriting them eagerly.
				invalidateOuterWrites(s.Post, make(map[string]bool))
			}
			if s.Body != nil {
				// Invalidate loop-carried writes from Body itself (e.g. an
				// assignment after the target call) before walking Body in
				// order so iteration 2+ writes are never ignored. Target call
				// origins are captured across the full walk in execution order.
				invalidateOuterWrites(s.Body, make(map[string]bool))
				ast.Inspect(s.Body, walkNode)
			}
			return false
		case *ast.IfStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			endLine := cf.fset.PositionFor(n.End(), false).Line
			if edge.Line > 0 && endLine < edge.Line {
				invalidateOuterWrites(s, make(map[string]bool))
				return false
			}
		case *ast.RangeStmt:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line > 0 && endLine < edge.Line {
				invalidateOuterWrites(s, make(map[string]bool))
				return false
			}
			if s.Body != nil {
				bodyStart := cf.fset.PositionFor(s.Body.Pos(), false).Line
				if edge.Line == 0 || edge.Line >= bodyStart {
					for _, expr := range []ast.Expr{s.Key, s.Value} {
						if id, ok := expr.(*ast.Ident); ok && id != nil && id.Name != "" && id.Name != "_" {
							k := identKey(id)
							if s.Tok == token.DEFINE {
								delete(pinned, k)
								bindings[k] = receiverOriginUnknown
							} else if s.Tok == token.ASSIGN && !pinned[k] {
								if _, exists := bindings[k]; exists {
									bindings[k] = receiverOriginUnknown
								}
							}
						}
					}
				}
			}
		case *ast.FuncLit:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line >= startLine && edge.Line <= endLine {
				recordFields(s.Type.Params)
				recordFields(s.Type.Results)
				return true
			}
			if edge.Line > 0 && endLine < edge.Line {
				invalidateOuterWrites(s, make(map[string]bool))
			}
			return false
		case *ast.AssignStmt:
			endLine := cf.fset.PositionFor(s.End(), false).Line
			if edge.Line > 0 && endLine >= edge.Line {
				inRhs := false
				for _, r := range s.Rhs {
					if nodeHasTargetCall(r) {
						inRhs = true
						break
					}
				}
				if inRhs {
					for _, r := range s.Rhs {
						rStart := cf.fset.PositionFor(r.Pos(), false).Line
						rEnd := cf.fset.PositionFor(r.End(), false).Line
						if rEnd < edge.Line || (rStart <= edge.Line && rEnd >= edge.Line) {
							ast.Inspect(r, walkNode)
						}
					}
					return false
				}
			}
			recordAssign(s.Tok, s.Lhs, s.Rhs)
		case *ast.DeclStmt:
			gd, ok := s.Decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				return true
			}
			type varUpdate struct {
				key    goBindingKey
				origin receiverOrigin
				pin    bool
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				endLine := cf.fset.PositionFor(vs.End(), false).Line
				if edge.Line > 0 && endLine >= edge.Line {
					inInit := false
					for _, val := range vs.Values {
						if nodeHasTargetCall(val) {
							inInit = true
							break
						}
					}
					if inInit {
						for _, val := range vs.Values {
							vStart := cf.fset.PositionFor(val.Pos(), false).Line
							vEnd := cf.fset.PositionFor(val.End(), false).Line
							if vEnd < edge.Line || (vStart <= edge.Line && vEnd >= edge.Line) {
								ast.Inspect(val, walkNode)
							}
						}
						return false
					}
				}
				// Evaluate all initializer expressions against pre-declaration
				// bindings before installing any of this ValueSpec's bindings.
				updates := make([]varUpdate, 0, len(vs.Names))
				for i, id := range vs.Names {
					if id == nil || id.Name == "" || id.Name == "_" {
						continue
					}
					var o receiverOrigin
					if vs.Type != nil {
						o = evalType(vs.Type)
					}
					pin := o != receiverOriginUnknown
					if !pin {
						if len(vs.Values) == len(vs.Names) {
							o = evalExpr(vs.Values[i], recvIdent, recvStructName)
						} else if len(vs.Values) == 1 && i == 0 {
							o = evalExpr(vs.Values[0], recvIdent, recvStructName)
						}
					}
					updates = append(updates, varUpdate{
						key:    identKey(id),
						origin: o,
						pin:    pin,
					})
				}
				for _, val := range vs.Values {
					ast.Inspect(val, walkNode)
				}
				for _, u := range updates {
					if u.pin {
						pinned[u.key] = true
					} else {
						delete(pinned, u.key)
					}
					bindings[u.key] = u.origin
				}
			}
			return false
		}
		return true
	}
	ast.Inspect(enclosing.Body, walkNode)

	if len(capturedCallOrigins) > 0 {
		sawUnknown := false
		for _, o := range capturedCallOrigins {
			switch o {
			case receiverOriginProvider:
				return receiverOriginProvider
			case receiverOriginUnknown:
				sawUnknown = true
			}
		}
		if sawUnknown {
			return receiverOriginUnknown
		}
		return receiverOriginOther
	}

	if len(exprRecvs) > 0 {
		return evalExprRecvs(recvIdent, recvStructName)
	}

	// If the call on edge.Line is a field selector `recv.prefix.Method(...)`, prefer the struct field type.
	if edge.Line > 0 && recvIdent != "" && recvStructName != "" {
		foundField := receiverOriginUnknown
		ast.Inspect(enclosing.Body, func(n ast.Node) bool {
			if n == nil || foundField != receiverOriginUnknown {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if cf.fset.PositionFor(call.Pos(), false).Line != edge.Line {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel == nil || sel.Sel.Name != edge.CalleeName {
				return true
			}
			if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel != nil && inner.Sel.Name == prefix {
				if id, ok := inner.X.(*ast.Ident); ok && id.Name == recvIdent {
					foundField = evalStructField(recvStructName, prefix)
				}
			}
			return false
		})
		if foundField != receiverOriginUnknown {
			return foundField
		}
	}

	return lookupPrefix()
}

func unwrapGoTypeIdent(expr ast.Expr) string {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return strings.TrimSpace(e.Name)
		default:
			return ""
		}
	}
	return ""
}

func classifyGoTypeExpr(
	expr ast.Expr,
	localNames map[string]struct{},
	allImportNames map[string]struct{},
	hasDotImport bool,
	recvType string,
	localTypes map[string]struct{},
	localInterfaces map[string]struct{},
	evalAlias func(name string) (receiverOrigin, bool),
	evalDefined func(name string) (receiverOrigin, bool),
	evalEmbeds func(name string) (receiverOrigin, bool),
) receiverOrigin {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.SelectorExpr:
			if id, ok := e.X.(*ast.Ident); ok && id != nil && e.Sel != nil {
				if _, isProv := localNames[id.Name]; isProv {
					if recvType == "" || e.Sel.Name == recvType {
						return receiverOriginProvider
					}
					return receiverOriginUnknown
				}
				if _, isImp := allImportNames[id.Name]; isImp {
					// An imported type may be an interface (e.g. io.Closer) or an
					// alias holding *provider.Client, so do not classify it as
					// another provider without cross-package type information.
					return receiverOriginUnknown
				}
			}
			return receiverOriginUnknown
		case *ast.Ident:
			name := e.Name
			if evalAlias != nil {
				if o, isAlias := evalAlias(name); isAlias {
					return o
				}
			}
			if evalEmbeds != nil {
				if o, hasEmbeds := evalEmbeds(name); hasEmbeds {
					return o
				}
			}
			if _, isIface := localInterfaces[name]; isIface {
				return receiverOriginUnknown
			}
			if hasDotImport && recvType != "" && name == recvType {
				if _, local := localTypes[name]; local {
					return receiverOriginUnknown
				}
				return receiverOriginProvider
			}
			if _, local := localTypes[name]; local {
				if evalDefined != nil {
					if o, isDef := evalDefined(name); isDef {
						return o
					}
				}
				return receiverOriginOther
			}
			if name == "error" || name == "any" {
				return receiverOriginUnknown
			}
			if isGoBuiltinType(name) {
				return receiverOriginOther
			}
			return receiverOriginUnknown
		case *ast.StructType:
			if e.Fields == nil {
				return receiverOriginOther
			}
			sawUnknown := false
			for _, fld := range e.Fields.List {
				if len(fld.Names) == 0 && fld.Type != nil {
					switch classifyGoTypeExpr(fld.Type, localNames, allImportNames, hasDotImport, recvType, localTypes, localInterfaces, evalAlias, evalDefined, evalEmbeds) {
					case receiverOriginProvider:
						return receiverOriginProvider
					case receiverOriginUnknown:
						sawUnknown = true
					}
				}
			}
			if sawUnknown {
				return receiverOriginUnknown
			}
			return receiverOriginOther
		case *ast.InterfaceType:
			// An interface's method declarations do not establish its concrete
			// receiver origin (e.g. a *provider.Client may satisfy it), so keep
			// it unresolved unless an embedded type resolves directly to provider.
			if e.Methods == nil {
				return receiverOriginUnknown
			}
			for _, fld := range e.Methods.List {
				if len(fld.Names) == 0 && fld.Type != nil {
					if classifyGoTypeExpr(fld.Type, localNames, allImportNames, hasDotImport, recvType, localTypes, localInterfaces, evalAlias, evalDefined, evalEmbeds) == receiverOriginProvider {
						return receiverOriginProvider
					}
				}
			}
			return receiverOriginUnknown
		case *ast.MapType, *ast.ChanType, *ast.ArrayType, *ast.FuncType:
			return receiverOriginOther
		default:
			return receiverOriginUnknown
		}
	}
	return receiverOriginUnknown
}

func classifyGoValueExpr(
	expr ast.Expr,
	bindings map[goBindingKey]receiverOrigin,
	identKey func(*ast.Ident) goBindingKey,
	localNames map[string]struct{},
	allImportNames map[string]struct{},
	hasDotImport bool,
	recvType string,
	localTypes map[string]struct{},
	localInterfaces map[string]struct{},
	recvIdent, recvStructName string,
	structFlds map[string]map[string]ast.Expr,
	evalStructField func(structName, fieldName string) receiverOrigin,
	evalAlias func(name string) (receiverOrigin, bool),
	evalDefined func(name string) (receiverOrigin, bool),
	evalEmbeds func(name string) (receiverOrigin, bool),
) receiverOrigin {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.UnaryExpr:
			if e.Op == token.AND {
				expr = e.X
				continue
			}
			return receiverOriginUnknown
		case *ast.CompositeLit:
			return classifyGoTypeExpr(e.Type, localNames, allImportNames, hasDotImport, recvType, localTypes, localInterfaces, evalAlias, evalDefined, evalEmbeds)
		case *ast.CallExpr:
			switch fn := e.Fun.(type) {
			case *ast.SelectorExpr:
				// A function call into another package (including the provider itself)
				// does not establish its return type without return-type evidence
				// (e.g. provider.OpenLog() may return *os.File, and factory.NewClient()
				// may return *provider.Client).
				return receiverOriginUnknown
			case *ast.Ident:
				if fn.Name == "new" && len(e.Args) == 1 {
					return classifyGoTypeExpr(e.Args[0], localNames, allImportNames, hasDotImport, recvType, localTypes, localInterfaces, evalAlias, evalDefined, evalEmbeds)
				}
			}
			return receiverOriginUnknown
		case *ast.TypeAssertExpr:
			return classifyGoTypeExpr(e.Type, localNames, allImportNames, hasDotImport, recvType, localTypes, localInterfaces, evalAlias, evalDefined, evalEmbeds)
		case *ast.Ident:
			if identKey != nil {
				if o, ok := bindings[identKey(e)]; ok {
					return o
				}
			}
			if o, ok := bindings[goBindingKey{name: e.Name}]; ok {
				return o
			}
			return receiverOriginUnknown
		case *ast.SelectorExpr:
			if id, ok := e.X.(*ast.Ident); ok && id != nil && e.Sel != nil {
				if recvIdent != "" && recvStructName != "" && id.Name == recvIdent {
					if evalStructField != nil {
						return evalStructField(recvStructName, e.Sel.Name)
					}
					if flds, ok := structFlds[recvStructName]; ok {
						if fType, ok := flds[e.Sel.Name]; ok {
							return classifyGoTypeExpr(fType, localNames, allImportNames, hasDotImport, recvType, localTypes, localInterfaces, evalAlias, evalDefined, evalEmbeds)
						}
					}
				}
			}
			return receiverOriginUnknown
		default:
			return receiverOriginUnknown
		}
	}
	return receiverOriginUnknown
}

func isGoBuiltinType(name string) bool {
	switch name {
	case "bool", "byte", "complex64", "complex128", "error", "float32", "float64",
		"int", "int8", "int16", "int32", "int64", "rune", "string",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "any":
		return true
	default:
		return false
	}
}

func fleetEdgeMatchesProviderIdentities(calleeQual string, prov fleetProviderIdentity, relDir string, sym fleetTargetSymbol) bool {
	for _, id := range prov.identitiesFor(relDir, sym.changeKind) {
		if fleetEdgeMatchesProvider(calleeQual, prov.selfRepo, id.declaredPkg, sym) {
			return true
		}
	}
	return false
}

func fleetEdgeMatchesProvider(calleeQual, selfRepo, declaredPkg string, sym fleetTargetSymbol) bool {
	q := strings.TrimSpace(calleeQual)
	if q == "" {
		return false
	}
	var prefix string
	if idx := strings.Index(q, "::"); idx > 0 {
		prefix = q[:idx]
	} else if idx := strings.IndexByte(q, '.'); idx > 0 {
		prefix = q[:idx]
	} else {
		// Reject bare unqualified name collisions (e.g. local Close()).
		return false
	}
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if prefix == "" {
		return false
	}
	if declaredPkg != "" && strings.EqualFold(prefix, declaredPkg) {
		return true
	}
	if dir := path.Base(path.Dir(strings.TrimPrefix(sym.path, "./"))); dir != "" && dir != "." && dir != "/" {
		if strings.EqualFold(prefix, dir) {
			return true
		}
	}
	if repoBase := path.Base(strings.TrimSpace(selfRepo)); repoBase != "" && repoBase != "." && repoBase != "/" {
		if strings.EqualFold(prefix, repoBase) {
			return true
		}
		if stripped := strings.TrimPrefix(repoBase, "go-"); stripped != repoBase && stripped != "" && strings.EqualFold(prefix, stripped) {
			return true
		}
	}
	return false
}

func fleetSkipNote(repo string, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "skipped " + repo + ": timeout"
	case errors.Is(err, context.Canceled):
		return "skipped " + repo + ": canceled"
	default:
		msg := strings.TrimSpace(err.Error())
		if len(msg) > 80 {
			msg = msg[:80] + "..."
		}
		return "skipped " + repo + ": " + msg
	}
}
