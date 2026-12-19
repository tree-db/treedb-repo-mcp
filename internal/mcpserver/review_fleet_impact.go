package mcpserver

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	maxFleetImpactSymbols = 10
	maxFleetImpactHits    = 25
	maxFleetImpactWorkers = 8
	fleetImpactTimeout    = 45 * time.Millisecond
)

// FleetCallerHit describes one downstream call site in a sibling registered repo
// that references a public API symbol changed in the reviewed repository.
type FleetCallerHit struct {
	Repo             string `json:"repo"`
	Path             string `json:"path"`
	Line             int    `json:"line"`
	CallerName       string `json:"caller_name,omitempty"`
	TargetSymbol     string `json:"target_symbol"`
	TargetSigChanged bool   `json:"target_sig_changed,omitempty"`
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
	path             string
	name             string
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
			path:             s.Path,
			name:             s.Name,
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

	pkgNameCache := make(map[string]string, len(symbols))
	if selfTarget != nil && selfTarget.Engine != nil && selfTarget.Engine.Store() != nil {
		repoDir := strings.TrimSpace(selfTarget.Engine.Store().Config().RepoDir)
		if repoDir != "" {
			for _, sym := range symbols {
				relDir := path.Dir(strings.TrimPrefix(strings.ReplaceAll(sym.path, "\\", "/"), "./"))
				if _, ok := pkgNameCache[relDir]; ok {
					continue
				}
				pkgNameCache[relDir] = readGoPackageClauseName(filepath.Join(repoDir, filepath.FromSlash(relDir)))
			}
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
						relDir := path.Dir(strings.TrimPrefix(strings.ReplaceAll(sym.path, "\\", "/"), "./"))
						if !fleetEdgeMatchesProvider(edge.CalleeQualifiedName, selfNorm, pkgNameCache[relDir], sym) {
							continue
						}
						caller := edge.CallerName
						if caller == "" {
							caller = edge.CallerQualifiedName
						}
						sr.hits = append(sr.hits, FleetCallerHit{
							Repo:             t.Name,
							Path:             edge.Path,
							Line:             edge.Line,
							CallerName:       caller,
							TargetSymbol:     sym.query,
							TargetSigChanged: sym.signatureChanged,
						})
					}
					if len(resp.Callers) >= maxFleetImpactHits {
						sr.truncated = true
					}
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

func readGoPackageClauseName(absDir string) string {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return ""
	}
	fset := token.NewFileSet()
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if f, pErr := parser.ParseFile(fset, filepath.Join(absDir, name), nil, parser.PackageClauseOnly); pErr == nil && f != nil && f.Name != nil {
			if pkg := strings.TrimSpace(f.Name.Name); pkg != "" && pkg != "main" {
				return pkg
			}
		}
	}
	return ""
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
