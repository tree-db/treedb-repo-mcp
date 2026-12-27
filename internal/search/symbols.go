package search

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// SymbolOptions filters repo_symbols lookups via Engine.SearchSymbols / find_symbol.
type SymbolOptions struct {
	Name        string   `json:"name,omitempty"`
	Names       []string `json:"names,omitempty"`       // batch symbol names (up to 10) resolved in one call
	Query       string   `json:"query,omitempty"`       // alias for name
	Path        string   `json:"path,omitempty"`        // exact file path filter or single-file outline mode when name/query is empty
	Paths       []string `json:"paths,omitempty"`       // batch file paths filter or multi-file outline mode when name/query is empty
	PathPrefix  string   `json:"path_prefix,omitempty"` // optional directory/path prefix filter
	Ref         string   `json:"ref,omitempty"`         // optional git commit SHA/ref for commit-exact fail-closed symbol search
	Kind        string   `json:"kind,omitempty"`        // func, method, struct, interface, class, trait, enum, type, const, var, macro
	Lang        string   `json:"lang,omitempty"`        // go, c, cpp, rust, python, typescript, javascript, java
	TopDir      string   `json:"top_dir,omitempty"`
	DefsOnly    bool     `json:"defs_only,omitempty"`
	IncludeBody bool     `json:"include_body,omitempty"` // attach source body (capped at 80 lines) for single-hop edit prep
	TopK        int      `json:"top_k,omitempty"`
}

// SymbolHit is one symbol definition or declaration returned by SearchSymbols.
type SymbolHit struct {
	Rank          int      `json:"rank,omitempty"`
	Repo          string   `json:"repo,omitempty"`
	Score         float64  `json:"score,omitempty"`
	MatchKind     string   `json:"match_kind,omitempty"` // "exact", "qualified", "exact_ci", "lexical", "outline"
	Name          string   `json:"name"`
	QualifiedName string   `json:"qualified_name,omitempty"`
	Kind          string   `json:"kind"`
	Lang          string   `json:"lang,omitempty"`
	Path          string   `json:"path"`
	TopDir        string   `json:"top_dir,omitempty"`
	StartLine     int      `json:"start_line"`
	EndLine       int      `json:"end_line"`
	Sig           string   `json:"sig,omitempty"`
	Body          string   `json:"body,omitempty"`
	CallerFiles   []string `json:"caller_files,omitempty"`
	IsDef         bool     `json:"is_def,omitempty"`
	IsExported    bool     `json:"is_exported,omitempty"`
}

// SymbolResponse is returned by Engine.SearchSymbols.
type SymbolResponse struct {
	Query     string         `json:"query"`
	ElapsedMs float64        `json:"elapsed_ms"`
	Snapshot  *SnapshotInfo  `json:"snapshot,omitempty"`
	Snapshots []SnapshotInfo `json:"snapshots,omitempty"`
	Hits      []SymbolHit    `json:"hits"`
	Notes     []string       `json:"notes,omitempty"`
}

type storedSymbolDoc struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	NameLower     string `json:"name_lower"`
	QualifiedName string `json:"qualified_name"`
	Kind          string `json:"kind"`
	Lang          string `json:"lang"`
	Path          string `json:"path"`
	TopDir        string `json:"top_dir"`
	StartLine     int    `json:"start_line"`
	EndLine       int    `json:"end_line"`
	Sig           string `json:"sig"`
	IsDef         bool   `json:"is_def"`
	IsExported    bool   `json:"is_exported"`
}

const (
	symbolFetchBatchSize = 256
	maxSingleIdentBoost  = 3
)

func forEachSymbolDoc(ctx context.Context, col *collections.Collection, ids [][]byte, fn func(storedSymbolDoc)) error {
	if len(ids) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return err
	}
	defer view.Close()
	fetchOpts := excludeEmbeddingFetchOpts(ctx, col)
	for start := 0; start < len(ids); start += symbolFetchBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+symbolFetchBatchSize, len(ids))
		resp, err := view.FetchDocumentsByID(ids[start:end], fetchOpts)
		if err != nil {
			return err
		}
		if err := doccodec.MaterializeFetchResults(col, resp.Results); err != nil {
			return err
		}
		for _, r := range resp.Results {
			if !r.Found || len(r.Document) == 0 {
				continue
			}
			var doc storedSymbolDoc
			if decodeStoredSymbolDoc(r.Document, &doc) != nil {
				continue
			}
			if doc.ID == "" {
				doc.ID = string(r.ID)
			}
			fn(doc)
		}
	}
	return nil
}

// SearchSymbols looks up AST-extracted symbols in repo_symbols using a 3-tier
// strategy: exact scalar index ("name" / "qualified_name") -> case-insensitive
// scalar index ("name_lower") -> lexical BM25 fallback, ranking definitions
// (is_def=true) above prototypes and implementation files above headers/tests.
func (e *Engine) SearchSymbols(ctx context.Context, opts SymbolOptions) (SymbolResponse, error) {
	return e.searchSymbolsWithMask(ctx, opts, nil)
}

func normalizeSymbolOutlinePaths(opts SymbolOptions) []string {
	seen := make(map[string]struct{}, len(opts.Paths)+1)
	out := make([]string, 0, len(opts.Paths)+1)
	add := func(raw string) {
		p := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "./")
		p = strings.TrimPrefix(p, "/")
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if opts.Path != "" {
		add(opts.Path)
	}
	for _, p := range opts.Paths {
		add(p)
		if len(out) >= 24 {
			break
		}
	}
	return out
}

func matchesSymbolPathOpts(docPath string, exactSet map[string]struct{}, pathPrefix string) bool {
	if len(exactSet) > 0 {
		p := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(docPath)), "./")
		if _, ok := exactSet[p]; !ok {
			return false
		}
	}
	if pathPrefix != "" {
		p := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(docPath)), "./")
		if !strings.HasPrefix(p, pathPrefix) {
			return false
		}
	}
	return true
}

func (e *Engine) outlineSymbolsByPaths(ctx context.Context, opts SymbolOptions, paths []string, start time.Time) (SymbolResponse, error) {
	resp := SymbolResponse{
		Query:    "",
		Snapshot: e.currentSnapshot(),
		Hits:     []SymbolHit{},
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return resp, err
	}
	topK := opts.TopK
	if topK <= 0 {
		topK = 60
	}
	if topK > 250 {
		topK = 250
	}
	maxPerFile := topK
	if len(paths) > 1 {
		maxPerFile = 25
	}

	if strings.TrimSpace(opts.Ref) != "" {
		for attempt := 0; attempt < 2; attempt++ {
			ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
			if ovErr != nil {
				return SymbolResponse{}, ovErr
			}
			outResp, err := e.outlineSymbolsByPathsWithOverlay(ctx, opts, paths, topK, maxPerFile, ov, start)
			if err != nil {
				return SymbolResponse{}, err
			}
			if !e.verifyOverlayBaseStable(ov) {
				if attempt == 0 {
					continue
				}
				return SymbolResponse{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
			}
			outResp.Snapshot = ov.stampSnapshot(outResp.Snapshot)
			outResp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			return outResp, nil
		}
	}
	return e.outlineSymbolsByPathsWithOverlay(ctx, opts, paths, topK, maxPerFile, nil, start)
}

func (e *Engine) outlineSymbolsByPathsWithOverlay(
	ctx context.Context,
	opts SymbolOptions,
	paths []string,
	topK, maxPerFile int,
	ov *commitOverlay,
	start time.Time,
) (SymbolResponse, error) {
	resp := SymbolResponse{
		Snapshot: e.currentSnapshot(),
	}
	kindFilter := strings.ToLower(strings.TrimSpace(opts.Kind))
	langFilter := strings.ToLower(strings.TrimSpace(opts.Lang))
	collectForPath := func(p string) ([]SymbolHit, error) {
		var docs []storedSymbolDoc
		if ov != nil && !ov.isFastPath() {
			if f, ok := ov.Files[p]; ok {
				if f != nil && f.Status == "indexed" {
					docs = append(docs, f.Symbols...)
				}
			} else if _, masked := ov.MaskedPaths[p]; !masked && e.store != nil && e.store.RepoSymbols != nil {
				ids, err := e.store.RepoSymbols.FindByIndexValue("chunk_parent", store.EncodeParentID(p))
				if err != nil {
					return nil, err
				}
				if err := forEachSymbolDoc(ctx, e.store.RepoSymbols, ids, func(doc storedSymbolDoc) {
					docs = append(docs, doc)
				}); err != nil {
					return nil, err
				}
			}
		} else if e.store != nil && e.store.RepoSymbols != nil {
			ids, err := e.store.RepoSymbols.FindByIndexValue("chunk_parent", store.EncodeParentID(p))
			if err != nil {
				return nil, err
			}
			if err := forEachSymbolDoc(ctx, e.store.RepoSymbols, ids, func(doc storedSymbolDoc) {
				docs = append(docs, doc)
			}); err != nil {
				return nil, err
			}
		}
		defKeys := make(map[string]struct{}, len(docs))
		symOutlineKey := func(d storedSymbolDoc) string {
			qn := strings.ToLower(strings.TrimSpace(d.QualifiedName))
			if qn == "" {
				qn = strings.ToLower(strings.TrimSpace(d.Name))
			}
			return qn + "|" + strings.ToLower(strings.TrimSpace(d.Kind))
		}
		for _, d := range docs {
			if d.IsDef {
				defKeys[symOutlineKey(d)] = struct{}{}
			}
		}
		fileHits := make([]SymbolHit, 0, len(docs))
		for _, d := range docs {
			if kindFilter != "" && strings.ToLower(d.Kind) != kindFilter {
				continue
			}
			if langFilter != "" && strings.ToLower(d.Lang) != langFilter {
				continue
			}
			if opts.DefsOnly && !d.IsDef {
				continue
			}
			if !opts.DefsOnly && !d.IsDef {
				if _, hasMatchingDef := defKeys[symOutlineKey(d)]; hasMatchingDef {
					continue
				}
			}
			fileHits = append(fileHits, SymbolHit{
				MatchKind:     "outline",
				Name:          d.Name,
				QualifiedName: d.QualifiedName,
				Kind:          d.Kind,
				Lang:          d.Lang,
				Path:          d.Path,
				TopDir:        d.TopDir,
				StartLine:     d.StartLine,
				EndLine:       d.EndLine,
				Sig:           d.Sig,
				IsDef:         d.IsDef,
				IsExported:    d.IsExported,
			})
		}
		sort.SliceStable(fileHits, func(i, j int) bool {
			if fileHits[i].StartLine != fileHits[j].StartLine {
				return fileHits[i].StartLine < fileHits[j].StartLine
			}
			return fileHits[i].Name < fileHits[j].Name
		})
		if len(fileHits) > maxPerFile {
			// Prefer exported/functions/methods/types over unexported vars when capping.
			sort.SliceStable(fileHits, func(i, j int) bool {
				iPri := outlineSymbolPriority(fileHits[i])
				jPri := outlineSymbolPriority(fileHits[j])
				if iPri != jPri {
					return iPri > jPri
				}
				return fileHits[i].StartLine < fileHits[j].StartLine
			})
			fileHits = fileHits[:maxPerFile]
			sort.SliceStable(fileHits, func(i, j int) bool {
				return fileHits[i].StartLine < fileHits[j].StartLine
			})
		}
		return fileHits, nil
	}

	all := make([]SymbolHit, 0, min(topK, len(paths)*12))
	for _, p := range paths {
		fh, err := collectForPath(p)
		if err != nil {
			return resp, err
		}
		all = append(all, fh...)
		if len(all) >= topK {
			all = all[:topK]
			break
		}
	}
	if opts.IncludeBody && len(all) > 0 {
		if len(paths) == 1 && len(all) <= 3 {
			e.attachSymbolBodies(ctx, all, opts.Ref)
		} else {
			resp.Notes = append(resp.Notes, "include_body skipped in multi-symbol outline mode; use get_file_context for targeted line spans")
		}
	}
	resp.Hits = all
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

func outlineSymbolPriority(h SymbolHit) int {
	pri := 0
	if h.IsExported {
		pri += 10
	}
	switch strings.ToLower(h.Kind) {
	case "func", "method", "class", "struct", "interface", "trait", "enum", "type":
		pri += 5
	}
	return pri
}

func (e *Engine) searchSymbolsWithMask(ctx context.Context, opts SymbolOptions, excludePaths map[string]struct{}) (SymbolResponse, error) {
	start := time.Now()
	if len(opts.Names) > 0 {
		seenNames := make(map[string]struct{}, len(opts.Names)+1)
		uniqueNames := make([]string, 0, len(opts.Names)+1)
		addN := func(raw string) {
			n := strings.TrimSpace(raw)
			if n == "" {
				return
			}
			if _, ok := seenNames[n]; ok {
				return
			}
			seenNames[n] = struct{}{}
			uniqueNames = append(uniqueNames, n)
		}
		if opts.Name != "" {
			addN(opts.Name)
		} else if opts.Query != "" {
			addN(opts.Query)
		}
		for _, n := range opts.Names {
			addN(n)
			if len(uniqueNames) >= 10 {
				break
			}
		}
		if len(uniqueNames) > 0 {
			perNameTopK := 4
			if opts.TopK > 0 && opts.TopK/len(uniqueNames) > perNameTopK {
				perNameTopK = min(opts.TopK/len(uniqueNames), 10)
			}
			maxTotal := opts.TopK
			if maxTotal <= 0 {
				maxTotal = min(max(len(uniqueNames)*4, 12), 50)
			}
			if maxTotal > 100 {
				maxTotal = 100
			}
			if ctx == nil {
				ctx = context.Background()
			}
			pinnedRef := opts.Ref
			if strings.TrimSpace(opts.Ref) != "" {
				ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
				if ovErr != nil {
					return SymbolResponse{}, ovErr
				}
				if ov != nil && ov.TargetSHA != "" {
					pinnedRef = ov.TargetSHA
				}
			}
			subResponses := make([]SymbolResponse, len(uniqueNames))
			subErrs := make([]error, len(uniqueNames))
			if len(uniqueNames) == 1 {
				sub := opts
				sub.Ref = pinnedRef
				sub.Name = uniqueNames[0]
				sub.Names = nil
				sub.Query = ""
				sub.TopK = perNameTopK
				subResponses[0], subErrs[0] = e.searchSymbolsWithMask(ctx, sub, excludePaths)
			} else {
				subCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				sem := make(chan struct{}, min(len(uniqueNames), 6))
				var wg sync.WaitGroup
				for i, n := range uniqueNames {
					wg.Add(1)
					go func(idx int, name string) {
						defer wg.Done()
						select {
						case sem <- struct{}{}:
							defer func() { <-sem }()
						case <-subCtx.Done():
							subErrs[idx] = subCtx.Err()
							return
						}
						sub := opts
						sub.Ref = pinnedRef
						sub.Name = name
						sub.Names = nil
						sub.Query = ""
						sub.TopK = perNameTopK
						res, err := e.searchSymbolsWithMask(subCtx, sub, excludePaths)
						subResponses[idx] = res
						subErrs[idx] = err
						if err != nil {
							cancel()
						}
					}(i, n)
				}
				wg.Wait()
			}
			var firstErr error
			for _, subErr := range subErrs {
				if subErr == nil {
					continue
				}
				if firstErr == nil || (errors.Is(firstErr, context.Canceled) && !errors.Is(subErr, context.Canceled)) {
					firstErr = subErr
				}
			}
			if firstErr != nil {
				return SymbolResponse{}, firstErr
			}
			merged := make([]SymbolHit, 0, maxTotal)
			seenHit := make(map[string]struct{}, maxTotal)
			var snap *SnapshotInfo
			var notes []string
			for _, subRes := range subResponses {
				if snap == nil {
					snap = subRes.Snapshot
				}
				notes = appendUniqueNotes(notes, subRes.Notes...)
				for _, h := range subRes.Hits {
					hk := h.Path + "#" + h.QualifiedName + "#" + h.Name + "#" + strconv.Itoa(h.StartLine)
					if _, dup := seenHit[hk]; dup {
						continue
					}
					seenHit[hk] = struct{}{}
					merged = append(merged, h)
					if len(merged) >= maxTotal {
						break
					}
				}
				if len(merged) >= maxTotal {
					break
				}
			}
			for i := range merged {
				merged[i].Rank = i + 1
			}
			return SymbolResponse{
				Query:     strings.Join(uniqueNames, ", "),
				ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
				Snapshot:  snap,
				Notes:     notes,
				Hits:      merged,
			}, nil
		}
	}
	query := strings.TrimSpace(opts.Name)
	if query == "" {
		query = strings.TrimSpace(opts.Query)
	}
	outlinePaths := normalizeSymbolOutlinePaths(opts)
	if query == "" {
		if len(outlinePaths) > 0 {
			return e.outlineSymbolsByPaths(ctx, opts, outlinePaths, start)
		}
		return SymbolResponse{}, errors.New("name is required")
	}
	opts.Name = query
	resp := SymbolResponse{
		Query:    query,
		Snapshot: e.currentSnapshot(),
		Hits:     []SymbolHit{},
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return resp, err
	}

	topK := normalizeTopK(opts.TopK)
	if strings.TrimSpace(opts.Ref) != "" {
		for attempt := 0; attempt < 2; attempt++ {
			ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
			if ovErr != nil {
				return SymbolResponse{}, ovErr
			}
			if e == nil || e.store == nil || e.store.RepoSymbols == nil {
				ovHits := e.searchOverlaySymbols(ov, opts)
				sort.SliceStable(ovHits, func(i, j int) bool {
					if ovHits[i].Score != ovHits[j].Score {
						return ovHits[i].Score > ovHits[j].Score
					}
					if ovHits[i].Path != ovHits[j].Path {
						return ovHits[i].Path < ovHits[j].Path
					}
					return ovHits[i].StartLine < ovHits[j].StartLine
				})
				if len(ovHits) > topK {
					ovHits = ovHits[:topK]
				}
				for i := range ovHits {
					ovHits[i].Rank = i + 1
				}
				resp.Hits = ovHits
				resp.Snapshot = ov.stampSnapshot(resp.Snapshot)
				resp.Notes = append(resp.Notes, "repo_symbols collection unavailable (legacy read-only store); returned overlay symbols only")
				resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
				return resp, nil
			}
			if ov.isFastPath() {
				baseOpts := opts
				baseOpts.Ref = ""
				res, err := e.searchSymbolsWithMask(ctx, baseOpts, nil)
				if err != nil {
					return SymbolResponse{}, err
				}
				if !e.verifyOverlayBaseStable(ov) {
					if attempt == 0 {
						continue
					}
					return SymbolResponse{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
				}
				res.Snapshot = ov.stampSnapshot(res.Snapshot)
				return res, nil
			}
			baseOpts := opts
			baseOpts.Ref = ""
			baseRes, err := e.searchSymbolsWithMask(ctx, baseOpts, ov.MaskedPaths)
			if err != nil {
				return SymbolResponse{}, err
			}
			if !e.verifyOverlayBaseStable(ov) {
				if attempt == 0 {
					continue
				}
				return SymbolResponse{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
			}
			ovHits := e.searchOverlaySymbols(ov, opts)
			merged := append(baseRes.Hits, ovHits...)
			sort.SliceStable(merged, func(i, j int) bool {
				if merged[i].Score != merged[j].Score {
					return merged[i].Score > merged[j].Score
				}
				if merged[i].Path != merged[j].Path {
					return merged[i].Path < merged[j].Path
				}
				return merged[i].StartLine < merged[j].StartLine
			})
			if len(merged) > topK {
				merged = merged[:topK]
			}
			for i := range merged {
				merged[i].Rank = i + 1
			}
			baseRes.Hits = merged
			if opts.IncludeBody && len(baseRes.Hits) > 0 {
				e.attachSymbolBodies(ctx, baseRes.Hits, opts.Ref)
			}
			baseRes.Snapshot = ov.stampSnapshot(baseRes.Snapshot)
			baseRes.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			return baseRes, nil
		}
		return SymbolResponse{}, errors.New("commit-pinned ref failed closed: unable to obtain stable base snapshot")
	}

	if e == nil || e.store == nil || e.store.RepoSymbols == nil {
		resp.Notes = append(resp.Notes, "repo_symbols collection unavailable (legacy read-only store); run sync to populate AST symbol index")
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}
	kindFilter := strings.ToLower(strings.TrimSpace(opts.Kind))
	langFilter := strings.ToLower(strings.TrimSpace(opts.Lang))
	topDirFilter := normalizeTopDirFilter(opts.TopDir)
	pathPrefixFilter := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(opts.PathPrefix)), "./")
	var exactPathSet map[string]struct{}
	if len(outlinePaths) > 0 {
		exactPathSet = make(map[string]struct{}, len(outlinePaths))
		for _, p := range outlinePaths {
			exactPathSet[p] = struct{}{}
		}
	}

	type scoredCand struct {
		doc       storedSymbolDoc
		matchKind string
		score     float64
	}
	byID := make(map[string]scoredCand, 32)
	addCand := func(doc storedSymbolDoc, matchKind string, baseScore float64) {
		if len(excludePaths) > 0 {
			if _, masked := excludePaths[doc.Path]; masked {
				return
			}
		}
		if !matchesSymbolPathOpts(doc.Path, exactPathSet, pathPrefixFilter) {
			return
		}
		if kindFilter != "" && strings.ToLower(doc.Kind) != kindFilter {
			return
		}
		if langFilter != "" && strings.ToLower(doc.Lang) != langFilter {
			return
		}
		if topDirFilter != "" && doc.TopDir != topDirFilter {
			return
		}
		if opts.DefsOnly && !doc.IsDef {
			return
		}
		sc := scoreSymbolCandidate(doc, baseScore)
		key := doc.ID
		if key == "" {
			key = doc.Path + "#" + doc.QualifiedName + "#" + doc.Kind
		}
		if prev, ok := byID[key]; !ok || sc > prev.score {
			byID[key] = scoredCand{doc: doc, matchKind: matchKind, score: sc}
		}
	}

	fetchScalar := func(indexName, val, matchKind string, baseScore float64) error {
		ids, err := e.store.RepoSymbols.FindByIndexValue(indexName, val)
		if err != nil || len(ids) == 0 {
			return err
		}
		return forEachSymbolDoc(ctx, e.store.RepoSymbols, ids, func(doc storedSymbolDoc) {
			addCand(doc, matchKind, baseScore)
		})
	}

	// Tier 1: Exact scalar lookups on name (and qualified_name when scoped).
	if err := fetchScalar("name", query, "exact", 100.0); err != nil {
		return resp, err
	}
	if _, _, hasQual := store.SplitQualifiedSymbolName(query); hasQual {
		if err := fetchScalar("qualified_name", query, "qualified", 105.0); err != nil {
			return resp, err
		}
	}

	// Tier 2: Case-insensitive exact lookup when Tier 1 found no exact match.
	// Already-lowercase symbols omit name_lower to avoid duplicate index entries,
	// so probe both "name" (for lower(query)) and "name_lower".
	if len(byID) == 0 {
		lowerQ := strings.ToLower(query)
		if lowerQ != query {
			if err := fetchScalar("name", lowerQ, "exact_ci", 80.0); err != nil {
				return resp, err
			}
		}
		if err := fetchScalar("name_lower", lowerQ, "exact_ci", 80.0); err != nil {
			return resp, err
		}
	}

	// Tier 3: Lexical BM25 fallback over name/qualified_name/sig/path when
	// exact lookup missed OR only matched generated protobuf/gRPC stubs.
	allGen := len(byID) > 0
	for _, c := range byID {
		if !isGeneratedCodePath(c.doc.Path) {
			allGen = false
			break
		}
	}
	if len(byID) == 0 || allGen {
		candLimit, maxPostings := defaultDirectTextCandidateBudget(max(topK*4, 40))
		tResp, _, err := searchTextWithBudgetRetry(e.store.RepoSymbols, collections.TextSearchOptions{
			IndexName:          store.TextIndexName,
			Query:              expandSymbolLexicalQuery(query),
			QueryMode:          collections.TextSearchQueryModeLiteral,
			Operator:           collections.TextSearchOperatorOR,
			TopK:               max(topK*4, 40),
			CandidateLimit:     candLimit,
			MaxPostingsScanned: maxPostings,
			IncludeDocuments:   true,
		})
		if err != nil {
			if len(byID) == 0 {
				return resp, err
			}
		} else {
			for _, r := range tResp.Results {
				if len(r.Document) == 0 {
					continue
				}
				var doc storedSymbolDoc
				if decodeStoredSymbolDoc(r.Document, &doc) != nil {
					continue
				}
				if doc.ID == "" {
					doc.ID = string(r.DocumentID)
				}
				bm25 := r.Score
				if bm25 > 50.0 {
					bm25 = 50.0
				}
				addCand(doc, "lexical", bm25)
			}
		}
	}

	cands := make([]scoredCand, 0, len(byID))
	for _, c := range byID {
		cands = append(cands, c)
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		if cands[i].doc.IsDef != cands[j].doc.IsDef {
			return cands[i].doc.IsDef
		}
		if cands[i].doc.Path != cands[j].doc.Path {
			return cands[i].doc.Path < cands[j].doc.Path
		}
		if cands[i].doc.StartLine != cands[j].doc.StartLine {
			return cands[i].doc.StartLine < cands[j].doc.StartLine
		}
		if cands[i].doc.Kind != cands[j].doc.Kind {
			return cands[i].doc.Kind < cands[j].doc.Kind
		}
		return cands[i].doc.QualifiedName < cands[j].doc.QualifiedName
	})

	if len(cands) > topK {
		cands = cands[:topK]
	}
	hits := make([]SymbolHit, 0, len(cands))
	for i, c := range cands {
		hits = append(hits, SymbolHit{
			Rank:          i + 1,
			Score:         c.score,
			MatchKind:     c.matchKind,
			Name:          c.doc.Name,
			QualifiedName: c.doc.QualifiedName,
			Kind:          c.doc.Kind,
			Lang:          c.doc.Lang,
			Path:          c.doc.Path,
			TopDir:        c.doc.TopDir,
			StartLine:     c.doc.StartLine,
			EndLine:       c.doc.EndLine,
			Sig:           c.doc.Sig,
			IsDef:         c.doc.IsDef,
			IsExported:    c.doc.IsExported,
		})
	}
	resp.Hits = hits
	if opts.IncludeBody && len(resp.Hits) > 0 {
		e.attachSymbolBodies(ctx, resp.Hits, opts.Ref)
	}
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

const maxSymbolBodyLines = 80

func (e *Engine) attachSymbolBodies(ctx context.Context, hits []SymbolHit, ref string) {
	if e == nil || len(hits) == 0 {
		return
	}
	for i := range hits {
		h := &hits[i]
		if h.Path == "" || h.StartLine <= 0 {
			continue
		}
		endLine := h.EndLine
		if endLine < h.StartLine {
			endLine = h.StartLine
		}
		if endLine-h.StartLine+1 > maxSymbolBodyLines {
			endLine = h.StartLine + maxSymbolBodyLines - 1
		}
		fc, err := e.GetFileContextAtRef(ctx, h.Path, ref, -1, h.StartLine, endLine)
		if err != nil || len(fc.Chunks) == 0 {
			continue
		}
		var outLines []string
		for _, ch := range fc.Chunks {
			lines := strings.Split(ch.Body, "\n")
			chStart := ch.StartLine
			if chStart <= 0 {
				chStart = 1
			}
			for idx, line := range lines {
				ln := chStart + idx
				if ln >= h.StartLine && ln <= endLine {
					outLines = append(outLines, line)
				}
			}
		}
		if len(outLines) > 0 {
			h.Body = strings.TrimRight(strings.Join(outLines, "\n"), "\n")
		}
	}
}

func scoreSymbolCandidate(doc storedSymbolDoc, base float64) float64 {
	sc := base
	if doc.IsDef {
		sc += 30.0
	}
	switch {
	case isGeneratedCodePath(doc.Path):
		sc -= 15.0
	case isTestPath(doc.Path):
		// Demote test files below implementation and header files.
	case isHeaderPath(doc.Path):
		sc += 2.0
	default:
		sc += 10.0
	}
	switch doc.Kind {
	case "func", "method", "class", "struct", "interface", "trait":
		sc += 4.0
	case "enum", "type":
		sc += 2.0
	default:
		sc += 1.0
	}
	if doc.IsExported {
		sc += 1.5
	}
	return sc
}

func isGeneratedCodePath(p string) bool {
	lower := strings.ToLower(filepath.ToSlash(p))
	return strings.HasSuffix(lower, ".pb.go") ||
		strings.HasSuffix(lower, "_pb2.py") ||
		strings.HasSuffix(lower, ".pb.cc") ||
		strings.HasSuffix(lower, ".pb.h") ||
		strings.HasSuffix(lower, ".gen.go") ||
		strings.Contains(lower, "/proto/")
}

func expandSymbolLexicalQuery(q string) string {
	q = strings.TrimSpace(q)
	if q == "" {
		return ""
	}
	seen := map[string]struct{}{strings.ToLower(q): {}}
	parts := []string{q}
	var cur []rune
	runes := []rune(q)
	flush := func() {
		if len(cur) >= 2 {
			w := string(cur)
			lw := strings.ToLower(w)
			if _, ok := seen[lw]; !ok {
				seen[lw] = struct{}{}
				parts = append(parts, w)
			}
		}
		cur = cur[:0]
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && len(cur) > 0 && unicode.IsUpper(r) && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
			flush()
		}
		cur = append(cur, r)
	}
	flush()
	return strings.Join(parts, " ")
}

func isHeaderPath(p string) bool {
	lower := strings.ToLower(p)
	if strings.HasSuffix(lower, ".d.ts") {
		return true
	}
	switch strings.ToLower(filepath.Ext(lower)) {
	case ".h", ".hpp", ".hh", ".hxx":
		return true
	default:
		return false
	}
}

func isTestPath(p string) bool {
	norm := filepath.ToSlash(p)
	origBase := filepath.Base(norm)
	lower := strings.ToLower(norm)
	base := filepath.Base(lower)
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.c") ||
		strings.HasSuffix(base, "_test.cc") ||
		strings.HasSuffix(base, "_test.cpp") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasPrefix(base, "test_") ||
		base == "conftest.py" ||
		strings.HasSuffix(origBase, "Test.java") ||
		strings.HasSuffix(origBase, "Tests.java") ||
		strings.HasSuffix(origBase, "TestCase.java") ||
		(len(origBase) > len("Tests.cs") && strings.HasSuffix(origBase, "Tests.cs")) ||
		(len(origBase) > len("Test.cs") && strings.HasSuffix(origBase, "Test.cs")) ||
		(len(origBase) > len("Test.kt") && strings.HasSuffix(origBase, "Test.kt")) ||
		(len(origBase) > len("Tests.kt") && strings.HasSuffix(origBase, "Tests.kt")) ||
		(len(origBase) > len("Test.swift") && strings.HasSuffix(origBase, "Test.swift")) ||
		(len(origBase) > len("Tests.swift") && strings.HasSuffix(origBase, "Tests.swift")) ||
		strings.HasSuffix(base, "_spec.rb") ||
		strings.HasSuffix(base, "_test.rb") ||
		(len(origBase) > len("Test.php") && strings.HasSuffix(origBase, "Test.php")) ||
		(len(origBase) > len("Test.scala") && strings.HasSuffix(origBase, "Test.scala")) ||
		(len(origBase) > len("Tests.scala") && strings.HasSuffix(origBase, "Tests.scala")) ||
		(len(origBase) > len("Spec.scala") && strings.HasSuffix(origBase, "Spec.scala")) ||
		(len(origBase) > len("Suite.scala") && strings.HasSuffix(origBase, "Suite.scala")) ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") {
		return true
	}
	isRuby := strings.HasSuffix(base, ".rb") || strings.HasSuffix(base, ".rake") || strings.HasSuffix(base, ".gemspec")
	isKotlinOrJava := strings.HasSuffix(base, ".kt") || strings.HasSuffix(base, ".kts") || strings.HasSuffix(base, ".java")
	for _, seg := range strings.Split(lower, "/") {
		switch seg {
		case "test", "tests", "testdata", "__tests__":
			return true
		case "spec":
			if isRuby {
				return true
			}
		case "androidtest", "commontest", "jvmtest", "iostest":
			if isKotlinOrJava {
				return true
			}
		}
	}
	return false
}

// isSingleCodeIdentifier reports whether raw is a single whitespace-free ASCII
// code identifier matching [A-Za-z_][A-Za-z0-9_]* (length >= 2, excluding
// boolean keywords). Multi-word natural-language queries always return false.
func isSingleCodeIdentifier(raw string) bool {
	q := strings.TrimSpace(raw)
	if len(q) < 2 {
		return false
	}
	switch strings.ToUpper(q) {
	case "AND", "OR", "NOT":
		return false
	}
	for i := 0; i < len(q); i++ {
		b := q[i]
		isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
		isDigit := b >= '0' && b <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
		} else if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func symbolMatchesCodeOpts(doc storedSymbolDoc, opts CodeOptions) bool {
	if strings.TrimSpace(opts.Author) != "" || opts.PageMin > 0 || opts.PageMax > 0 {
		return false
	}
	if opts.ExcludeTests && isTestSourcePath(doc.Path) {
		return false
	}
	if v := normalizeTopDirFilter(opts.TopDir); v != "" && doc.TopDir != v {
		return false
	}
	if v := normalizeTopDirFilter(opts.SubDir); v != "" {
		// Mirror ingest.splitDirHierarchy so sub_dir matches exactly for root,
		// 2-segment, and 3+-segment repository paths.
		parts := strings.Split(filepath.ToSlash(doc.Path), "/")
		var subDir string
		switch {
		case len(parts) <= 1:
			subDir = "(root)"
		case len(parts) == 2:
			subDir = parts[0]
		default:
			subDir = parts[0] + "/" + parts[1]
		}
		if subDir != v {
			return false
		}
	}
	if v := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(opts.Ext, "."))); v != "" {
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(doc.Path), "."))
		if ext != v {
			return false
		}
	}
	if v := strings.ToLower(strings.TrimSpace(opts.Lang)); v != "" && strings.ToLower(doc.Lang) != v {
		return false
	}
	if v := strings.TrimSpace(opts.Path); v != "" && doc.Path != v {
		return false
	}
	if v := strings.TrimSpace(opts.PathPrefix); v != "" && !strings.HasPrefix(doc.Path, v) {
		return false
	}
	if v := strings.TrimSpace(opts.PathGlob); v != "" && !matchPathGlob(doc.Path, v) {
		return false
	}
	return true
}

// boostSingleIdentifierDefs promotes up to 3 AST symbol definitions matching an
// exact single-identifier query ahead of caller/header hits in SearchCode.
// Multi-word queries, vector-only searches, and legacy stores without
// repo_symbols return hits untouched.
func (e *Engine) boostSingleIdentifierDefs(
	ctx context.Context,
	opts CodeOptions,
	hits []Hit,
	topK int,
	maxPerFile int,
	repoSpec store.TextAnalyzerSpec,
	df decodeFormat,
) []Hit {
	if e == nil || e.store == nil || e.store.RepoSymbols == nil || !isSingleCodeIdentifier(opts.Query) {
		return hits
	}
	q := strings.TrimSpace(opts.Query)
	ids, err := e.store.RepoSymbols.FindByIndexValue("name", q)
	if err != nil || len(ids) == 0 {
		return hits
	}
	type rankedDef struct {
		doc   storedSymbolDoc
		score float64
	}
	defs := make([]rankedDef, 0, 8)
	if err := forEachSymbolDoc(ctx, e.store.RepoSymbols, ids, func(doc storedSymbolDoc) {
		if !doc.IsDef || !symbolMatchesCodeOpts(doc, opts) {
			return
		}
		defs = append(defs, rankedDef{doc: doc, score: scoreSymbolCandidate(doc, 100.0)})
	}); err != nil {
		return hits
	}
	if len(defs) == 0 {
		return hits
	}
	sort.Slice(defs, func(i, j int) bool {
		iArch := isArchiveOrMirrorPath(defs[i].doc.Path)
		jArch := isArchiveOrMirrorPath(defs[j].doc.Path)
		if iArch != jArch {
			return !iArch
		}
		if defs[i].score != defs[j].score {
			return defs[i].score > defs[j].score
		}
		if defs[i].doc.Path != defs[j].doc.Path {
			return defs[i].doc.Path < defs[j].doc.Path
		}
		return defs[i].doc.StartLine < defs[j].doc.StartLine
	})
	if len(defs) > maxSingleIdentBoost {
		defs = defs[:maxSingleIdentBoost]
	}

	maxScore := 1.0
	for _, h := range hits {
		if h.Score > maxScore {
			maxScore = h.Score
		}
	}

	var promoted []Hit
	promotedIDs := make(map[string]struct{}, len(defs))
	perPathCount := make(map[string]int, len(defs))

	for idx, rd := range defs {
		def := rd.doc
		if perPathCount[def.Path] >= maxPerFile {
			continue
		}
		boostScore := maxScore + float64(len(defs)-idx)*0.25 + 1.0

		// 1. Prefer an existing decoded hit whose line range contains the symbol definition's start line.
		matchedIdx := -1
		for i, h := range hits {
			if h.Path != def.Path {
				continue
			}
			if _, used := promotedIDs[h.ID]; used {
				continue
			}
			if h.StartLine <= def.StartLine && def.StartLine <= h.EndLine {
				matchedIdx = i
				break
			}
		}
		if matchedIdx >= 0 {
			h := hits[matchedIdx]
			h.Score = boostScore
			if h.Symbol == "" {
				h.Symbol = def.QualifiedName
			}
			promoted = append(promoted, h)
			promotedIDs[h.ID] = struct{}{}
			perPathCount[def.Path]++
			continue
		}

		// 2. Otherwise fetch the exact chunk covering def.StartLine via chunk_parent index.
		if chunkHit, ok := e.fetchRepoChunkForLine(ctx, def.Path, def.StartLine, def.EndLine, def.QualifiedName, boostScore, opts.Query, repoSpec, df); ok {
			if _, used := promotedIDs[chunkHit.ID]; !used {
				promoted = append(promoted, chunkHit)
				promotedIDs[chunkHit.ID] = struct{}{}
				perPathCount[def.Path]++
			}
		}
	}

	if len(promoted) == 0 {
		return hits
	}

	merged := make([]Hit, 0, min(topK, len(promoted)+len(hits)))
	for _, h := range promoted {
		if len(merged) >= topK {
			break
		}
		merged = append(merged, h)
	}
	for _, h := range hits {
		if len(merged) >= topK {
			break
		}
		if _, used := promotedIDs[h.ID]; used {
			continue
		}
		if perPathCount[h.Path] >= maxPerFile {
			continue
		}
		perPathCount[h.Path]++
		merged = append(merged, h)
	}
	for i := range merged {
		merged[i].Rank = i + 1
	}
	return merged
}

func (e *Engine) fetchRepoChunkForLine(
	ctx context.Context,
	path string,
	startLine, endLine int,
	symName string,
	score float64,
	query string,
	repoSpec store.TextAnalyzerSpec,
	df decodeFormat,
) (Hit, bool) {
	chunkIDs, err := e.store.RepoChunks.FindByIndexValue("chunk_parent", store.EncodeParentID(path))
	if err != nil || len(chunkIDs) == 0 {
		return Hit{}, false
	}
	fetched, _, err := fetchProjectedDocs(ctx, e.store.RepoChunks, chunkIDs)
	if err != nil {
		return Hit{}, false
	}
	var bestDoc repoChunkDoc
	var bestID string
	bestFound := false
	bestDist := 1 << 30
	for _, r := range fetched {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		var doc repoChunkDoc
		if decodeRepoChunkDoc(r.Document, &doc) != nil {
			continue
		}
		docID := string(r.ID)
		if doc.Meta.StartLine <= startLine && startLine <= doc.Meta.EndLine {
			bestDoc = doc
			bestID = docID
			bestFound = true
			break
		}
		if doc.Meta.StartLine <= endLine && doc.Meta.EndLine >= startLine {
			bestDoc = doc
			bestID = docID
			bestFound = true
			bestDist = 0
			continue
		}
		dist := absInt(doc.Meta.StartLine - startLine)
		if !bestFound || dist < bestDist {
			bestDoc = doc
			bestID = docID
			bestFound = true
			bestDist = dist
		}
	}
	if !bestFound {
		return Hit{}, false
	}
	ord := bestDoc.ChunkOrdinal
	h := Hit{
		ID:           bestID,
		Source:       "repo",
		Score:        score,
		ScoreKind:    "symbol_def_boost",
		Title:        bestDoc.Title,
		Path:         bestDoc.Path,
		Ext:          bestDoc.Meta.Ext,
		Lang:         bestDoc.Meta.Lang,
		Heading:      bestDoc.Heading,
		StartLine:    bestDoc.Meta.StartLine,
		EndLine:      bestDoc.Meta.EndLine,
		ChunkOrdinal: &ord,
		ChunkCount:   bestDoc.Meta.ChunkCount,
		UpdatedAt:    formatUnix(bestDoc.Meta.UpdatedAt),
	}
	if strings.TrimSpace(bestDoc.Body) != "" {
		h.contentHash = contentBodyHash(bestDoc.Body)
	}
	applyHitBodyFormat(&h, bestDoc.Body, bestDoc.Meta.StartLine, bestDoc.Path, query, repoSpec, df)
	if h.Symbol == "" {
		h.Symbol = symName
	}
	return h, true
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// defaultEnclosingSpan resolves the narrowest AST symbol definition enclosing
// (path, line) from repo_symbols, powering AST-clamped response_mode="passage".
func (e *Engine) defaultEnclosingSpan(path string, line int) (int, int, string, bool) {
	if e == nil || e.store == nil || e.store.RepoSymbols == nil || path == "" || line <= 0 {
		return 0, 0, "", false
	}
	ids, err := e.store.RepoSymbols.FindByIndexValue("chunk_parent", store.EncodeParentID(path))
	if err != nil || len(ids) == 0 {
		return 0, 0, "", false
	}
	var best storedSymbolDoc
	bestFound := false
	bestSpan := 1 << 30
	if err := forEachSymbolDoc(context.Background(), e.store.RepoSymbols, ids, func(doc storedSymbolDoc) {
		if !doc.IsDef || doc.StartLine <= 0 || doc.StartLine > line || line > doc.EndLine {
			return
		}
		span := doc.EndLine - doc.StartLine
		if !bestFound || span < bestSpan || (span == bestSpan && doc.StartLine > best.StartLine) {
			best = doc
			bestFound = true
			bestSpan = span
		}
	}); err != nil {
		return 0, 0, "", false
	}
	if !bestFound {
		return 0, 0, "", false
	}
	name := best.QualifiedName
	if name == "" {
		name = best.Name
	}
	return best.StartLine, best.EndLine, name, true
}

// expandReceiverMethodsInPackage resolves receiver methods (Type.Method or
// Type::Method) for a struct/class/interface/trait/enum/type definition across
// all sibling files in the same package directory, retaining each method's
// actual definition path.
func (e *Engine) expandReceiverMethodsInPackage(
	ctx context.Context,
	typeHit SymbolHit,
	ref string,
	includeTests bool,
	maxMethods int,
	start time.Time,
) []SymbolHit {
	if e == nil || typeHit.Name == "" || typeHit.Path == "" || maxMethods <= 0 {
		return nil
	}
	normTypePath := filepath.ToSlash(typeHit.Path)
	pkgDir := path.Dir(normTypePath)
	pkgPaths := []string{normTypePath}
	seenPaths := map[string]struct{}{normTypePath: {}}

	listOpts := CodeOptions{
		ExcludeTests: !includeTests,
		Ref:          ref,
		TopK:         32,
	}
	if pkgDir == "." {
		listOpts.TopDir = "(root)"
	} else {
		listOpts.PathPrefix = pkgDir + "/"
	}
	if flRes, err := e.listCodeFiles(ctx, listOpts, start); err == nil {
		for _, fh := range flRes.Hits {
			p := filepath.ToSlash(fh.Path)
			if p == "" || path.Dir(p) != pkgDir {
				continue
			}
			if _, dup := seenPaths[p]; dup {
				continue
			}
			seenPaths[p] = struct{}{}
			pkgPaths = append(pkgPaths, p)
			if len(pkgPaths) >= 24 {
				break
			}
		}
	}

	recvName := strings.TrimSpace(typeHit.QualifiedName)
	if recvName == "" {
		recvName = typeHit.Name
	}
	prefixDot := recvName + "."
	prefixColon := recvName + "::"
	wantDefsOnly := !strings.EqualFold(typeHit.Kind, "interface") && !strings.EqualFold(typeHit.Kind, "trait")
	found := make([]SymbolHit, 0, min(maxMethods, 12))
	seenMethod := make(map[string]struct{}, maxMethods)
	addMethod := func(m SymbolHit) bool {
		qn := strings.TrimSpace(m.QualifiedName)
		if qn == "" || (!strings.HasPrefix(qn, prefixDot) && !strings.HasPrefix(qn, prefixColon)) {
			return false
		}
		mk := qn + "|" + m.Path
		if _, dup := seenMethod[mk]; dup {
			return false
		}
		seenMethod[mk] = struct{}{}
		found = append(found, m)
		return len(found) >= maxMethods
	}

	if outRes, err := e.outlineSymbolsByPaths(ctx, SymbolOptions{
		Paths:    pkgPaths,
		DefsOnly: wantDefsOnly,
		Ref:      ref,
		TopK:     200,
	}, pkgPaths, start); err == nil {
		for _, m := range outRes.Hits {
			if addMethod(m) {
				return found
			}
		}
	}

	// Fallback for large packages (>24 files): lexical lookup on RepoSymbols for the receiver type name.
	if len(found) < maxMethods && strings.TrimSpace(ref) == "" && e.store != nil && e.store.RepoSymbols != nil {
		candLimit, maxPostings := defaultDirectTextCandidateBudget(40)
		if tResp, _, err := searchTextWithBudgetRetry(e.store.RepoSymbols, collections.TextSearchOptions{
			IndexName:          store.TextIndexName,
			Query:              recvName,
			QueryMode:          collections.TextSearchQueryModeLiteral,
			Operator:           collections.TextSearchOperatorOR,
			TopK:               40,
			CandidateLimit:     candLimit,
			MaxPostingsScanned: maxPostings,
			IncludeDocuments:   true,
		}); err == nil {
			for _, r := range tResp.Results {
				if len(r.Document) == 0 {
					continue
				}
				var doc storedSymbolDoc
				if decodeStoredSymbolDoc(r.Document, &doc) != nil || (wantDefsOnly && !doc.IsDef) {
					continue
				}
				if path.Dir(filepath.ToSlash(doc.Path)) != pkgDir {
					continue
				}
				if !includeTests && isTestSourcePath(doc.Path) {
					continue
				}
				if addMethod(SymbolHit{
					Name:          doc.Name,
					QualifiedName: doc.QualifiedName,
					Kind:          doc.Kind,
					Lang:          doc.Lang,
					Path:          doc.Path,
					TopDir:        doc.TopDir,
					StartLine:     doc.StartLine,
					EndLine:       doc.EndLine,
					Sig:           doc.Sig,
					IsDef:         doc.IsDef,
					IsExported:    doc.IsExported,
				}) {
					break
				}
			}
		}
	}
	return found
}

// AttachSymbolCallerFiles enriches the top maxHits symbol hits with up to
// maxFiles distinct non-test production caller file paths via the in-memory
// CSR call graph (or RepoEdges view). Callers must invoke this only at the
// top-level MCP boundary (never recursively from SearchSymbols).
func (e *Engine) AttachSymbolCallerFiles(ctx context.Context, hits []SymbolHit, maxHits, maxFiles int) {
	if e == nil || e.store == nil || len(hits) == 0 || maxHits <= 0 || maxFiles <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	eqc := &edgeQueryCtx{}
	if nv, nvErr := e.store.AcquireNativeGraphSnapshot(); nvErr == nil && nv != nil {
		if nv.HasNativeData() {
			eqc.nativeView = nv
			defer func() { _ = nv.Close() }()
		} else {
			_ = nv.Close()
		}
	}
	if eqc.nativeView == nil {
		if e.store.RepoEdges == nil {
			return
		}
		eqc.packedV2 = isPackedEdgesV2(e.store.RepoEdges)
		if eqc.packedV2 {
			eqc.docCache = make(map[string]*storedCallerEdgesDoc, 32)
		}
		view, err := e.store.RepoEdges.OpenCollectionReadView()
		if err != nil {
			return
		}
		defer view.Close()
		eqc.view = view
	}

	limit := min(len(hits), maxHits)
	now := time.Now()
	for i := 0; i < limit; i++ {
		h := &hits[i]
		targets := make([]string, 0, 9)
		seenT := make(map[string]struct{}, 9)
		addTarget := func(s string) {
			s = strings.TrimSpace(s)
			if s == "" {
				return
			}
			if _, ok := seenT[s]; ok {
				return
			}
			seenT[s] = struct{}{}
			targets = append(targets, s)
		}
		if h.QualifiedName != "" {
			addTarget(h.QualifiedName)
		}
		addTarget(h.Name)

		switch strings.ToLower(h.Kind) {
		case "struct", "class", "interface", "trait", "enum", "type":
			if h.Path != "" {
				for _, m := range e.expandReceiverMethodsInPackage(ctx, *h, "", false, 8, now) {
					addTarget(m.QualifiedName)
				}
			}
		}

		seenFiles := make(map[string]struct{}, maxFiles)
		files := make([]string, 0, maxFiles)
		for _, tgt := range targets {
			if len(files) >= maxFiles {
				break
			}
			callers, err := e.lookupCallers(ctx, tgt, false, 16, eqc)
			if err != nil {
				continue
			}
			for _, c := range callers {
				if c.Path == "" || c.Path == h.Path {
					continue
				}
				if _, ok := seenFiles[c.Path]; ok {
					continue
				}
				seenFiles[c.Path] = struct{}{}
				files = append(files, c.Path)
				if len(files) >= maxFiles {
					break
				}
			}
		}
		if len(files) > 0 {
			h.CallerFiles = files
		}
	}
}
