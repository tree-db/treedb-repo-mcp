package search

import (
	"bytes"
	"context"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	defaultSemanticCloneMinLines   = 8
	defaultSemanticCloneMaxQueries = 5
	defaultSemanticCloneTopK       = 3
	defaultSemanticCloneMinScore   = 0.88
	defaultSemanticCloneTimeout    = 2 * time.Second
	maxSemanticCloneQueryBytes     = 4096
	maxSemanticCloneSnippetRunes   = 160
)

// SemanticCloneHint reports a newly added helper function or method whose query
// embedding closely matches an existing indexed chunk outside changed_files.
type SemanticCloneHint struct {
	AddedSymbol    string  `json:"added_symbol"`
	AddedQualName  string  `json:"added_qualified_name,omitempty"`
	AddedPath      string  `json:"added_path"`
	AddedStartLine int     `json:"added_start_line"`
	AddedEndLine   int     `json:"added_end_line"`
	MatchPath      string  `json:"match_path"`
	MatchStartLine int     `json:"match_start_line,omitempty"`
	MatchEndLine   int     `json:"match_end_line,omitempty"`
	MatchSymbol    string  `json:"match_symbol,omitempty"`
	MatchSnippet   string  `json:"match_snippet,omitempty"`
	Score          float64 `json:"score"`
}

type semanticCloneCandidate struct {
	sym    ChangedSymbolDelta
	path   string
	dstOID string
	text   string
}

type semanticCloneRawMatch struct {
	candIdx int
	id      string
	score   float64
}

func isSemanticCloneCallableKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "func", "function", "method":
		return true
	default:
		return false
	}
}

func hasUsableRepoVectorIndex(col *collections.Collection, wantDims int) bool {
	if col == nil {
		return false
	}
	meta := col.Meta()
	foundIndex := false
	for _, vi := range meta.VectorIndexes {
		if vi.Name == store.VectorIndexName && (wantDims <= 0 || vi.Dimensions == wantDims) {
			foundIndex = true
			break
		}
	}
	if !foundIndex {
		return false
	}
	if ts, err := col.TextIndexStatus(store.TextIndexName); err == nil && ts.Ready && !ts.FailClosed && ts.LiveDocuments == 0 {
		return false
	}
	vs, err := col.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		return false
	}
	if !vs.Loaded && vs.Stats.LiveDocs == 0 && !vs.OnlineDeltaActive && vs.OnlineDeltaVectors == 0 && vs.BaseGraphGeneration == 0 {
		return false
	}
	if vs.RebuildNeeded && !vs.Loaded && !vs.OnlineDeltaActive {
		return false
	}
	return true
}

func selectSemanticCloneCandidates(changedSymbols []ChangedSymbolDelta, maxQueries int) []ChangedSymbolDelta {
	if maxQueries <= 0 || len(changedSymbols) == 0 {
		return nil
	}
	type dedupKey struct {
		path      string
		startLine int
		endLine   int
		name      string
	}
	seen := make(map[dedupKey]struct{}, maxQueries)
	out := make([]ChangedSymbolDelta, 0, min(maxQueries, len(changedSymbols)))
	for _, sym := range changedSymbols {
		if sym.ChangeKind != "added" {
			continue
		}
		if !isSemanticCloneCallableKind(sym.Kind) {
			continue
		}
		normPath := normalizeReviewPath(sym.Path)
		if normPath == "" || isTestSourcePath(normPath) {
			continue
		}
		if sym.StartLine <= 0 || sym.EndLine < sym.StartLine {
			continue
		}
		if sym.EndLine-sym.StartLine+1 < defaultSemanticCloneMinLines {
			continue
		}
		sym.Path = normPath
		dk := dedupKey{
			path:      normPath,
			startLine: sym.StartLine,
			endLine:   sym.EndLine,
			name:      sym.Name,
		}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}
		out = append(out, sym)
		if len(out) >= maxQueries {
			break
		}
	}
	return out
}

func extractSymbolLineSpan(raw []byte, startLine, endLine int) string {
	if len(raw) == 0 || startLine <= 0 || endLine < startLine {
		return ""
	}
	lines := bytes.Split(raw, []byte("\n"))
	if startLine > len(lines) {
		return ""
	}
	endIdx := endLine
	if endIdx > len(lines) {
		endIdx = len(lines)
	}
	snippet := bytes.Join(lines[startLine-1:endIdx], []byte("\n"))
	trimmed := strings.TrimSpace(string(snippet))
	if trimmed == "" {
		return ""
	}
	if len(trimmed) > maxSemanticCloneQueryBytes {
		cut := maxSemanticCloneQueryBytes
		for cut > 0 && !utf8.RuneStart(trimmed[cut]) {
			cut--
		}
		trimmed = strings.TrimSpace(trimmed[:cut])
	}
	return trimmed
}

func compactCloneSnippet(body string) string {
	if body == "" {
		return ""
	}
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return ""
	}
	collapsed := strings.Join(fields, " ")
	if utf8.RuneCountInString(collapsed) <= maxSemanticCloneSnippetRunes {
		return collapsed
	}
	var b strings.Builder
	b.Grow(maxSemanticCloneSnippetRunes + 3)
	n := 0
	for _, r := range collapsed {
		if n >= maxSemanticCloneSnippetRunes-1 {
			break
		}
		b.WriteRune(r)
		n++
	}
	b.WriteRune('…')
	return b.String()
}

// detectReviewSemanticClones queries TreeDB's existing RepoChunks vector index
// for up to 5 newly added non-test functions/methods (>= 8 lines) and emits
// hints for matches outside changed_files with cosine similarity >= minScore.
// It skips silently with zero overhead when no embedder or vector index is
// available, never re-indexes the repo, and fails open on any error or timeout.
func (e *Engine) detectReviewSemanticClones(
	ctx context.Context,
	repoDir string,
	entries []reviewDiffEntry,
	blobsByOID map[string][]byte,
	changedSymbols []ChangedSymbolDelta,
	changedFilesSet map[string]struct{},
	maskedPaths map[string]struct{},
	minScore float64,
) []SemanticCloneHint {
	if e == nil || e.store == nil || !e.store.HasEmbedder() || e.store.RepoChunks == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}
	selected := selectSemanticCloneCandidates(changedSymbols, defaultSemanticCloneMaxQueries)
	if len(selected) == 0 {
		return nil
	}
	if !hasUsableRepoVectorIndex(e.store.RepoChunks, e.store.Config().Embedding.Dimensions) {
		return nil
	}
	if minScore <= 0 {
		minScore = defaultSemanticCloneMinScore
	}

	cloneCtx, cancel := context.WithTimeout(ctx, defaultSemanticCloneTimeout)
	defer cancel()

	dstOIDByPath := make(map[string]string, len(entries))
	for _, ent := range entries {
		if ent.status == "D" || !isRegularGitMode(ent.dstMode) || !isValidBlobOID(ent.dstOID) {
			continue
		}
		if p := normalizeReviewPath(ent.path); p != "" {
			dstOIDByPath[p] = ent.dstOID
		}
	}

	// Collect any head blobs not already fetched (e.g. reused from overlay cache).
	var missingOIDs []string
	seenMissing := make(map[string]struct{})
	for _, sym := range selected {
		oid := dstOIDByPath[sym.Path]
		if oid == "" {
			continue
		}
		if _, ok := blobsByOID[oid]; ok {
			continue
		}
		if _, dup := seenMissing[oid]; dup {
			continue
		}
		seenMissing[oid] = struct{}{}
		missingOIDs = append(missingOIDs, oid)
	}
	var extraBlobs map[string][]byte
	if len(missingOIDs) > 0 {
		fetched, err := gitBatchReadBlobsByOIDScrubbed(cloneCtx, repoDir, missingOIDs)
		if err == nil {
			extraBlobs = fetched
		}
	}

	cands := make([]semanticCloneCandidate, 0, len(selected))
	queryTexts := make([]string, 0, len(selected))
	for _, sym := range selected {
		oid := dstOIDByPath[sym.Path]
		if oid == "" {
			continue
		}
		raw, ok := blobsByOID[oid]
		if !ok && extraBlobs != nil {
			raw, ok = extraBlobs[oid]
		}
		if !ok || len(raw) == 0 || isLikelyBinaryBlob(raw) {
			continue
		}
		text := extractSymbolLineSpan(raw, sym.StartLine, sym.EndLine)
		if text == "" {
			continue
		}
		cands = append(cands, semanticCloneCandidate{
			sym:    sym,
			path:   sym.Path,
			dstOID: oid,
			text:   text,
		})
		queryTexts = append(queryTexts, text)
	}
	if len(cands) == 0 {
		return nil
	}

	qVecs, err := e.embedQueryBatch(cloneCtx, queryTexts)
	if err != nil || len(qVecs) != len(cands) {
		return nil
	}

	vectorMode, vmErr := e.resolveVectorMode("")
	if vmErr != nil {
		vectorMode = config.VectorModeQuantizedRerank
	}
	candLimit, efSearch, rerankCands := defaultVectorCandidateBudget(defaultSemanticCloneTopK, false)

	var matches []semanticCloneRawMatch
	uniqueIDs := make(map[string]struct{})
	var fetchIDs [][]byte

	for idx, qVec := range qVecs {
		if cloneCtx.Err() != nil {
			break
		}
		if len(qVec) == 0 {
			continue
		}
		vOpts := buildVectorSearchOptions(qVec, candLimit, efSearch, rerankCands, vectorMode)
		var kept []ownedVectorCandidate
		const maxVectorAttempts = 2
		for attempt := 0; attempt < maxVectorAttempts; attempt++ {
			if cloneCtx.Err() != nil {
				break
			}
			type vecSearchResult struct {
				kept  []ownedVectorCandidate
				stats collections.VectorIndexSearchStats
				err   error
			}
			doneCh := make(chan vecSearchResult, 1)
			go func() {
				buf := vectorSearchBufPool.Get().(*collections.VectorIndexSearchBuffer)
				buf.Reset()
				defer func() {
					buf.Reset()
					vectorSearchBufPool.Put(buf)
				}()
				vResp, searchErr := e.store.RepoChunks.SearchVectorIndexWithBuffer(vOpts, buf)
				if searchErr != nil {
					doneCh <- vecSearchResult{stats: vResp.Stats, err: searchErr}
					return
				}
				var out []ownedVectorCandidate
				for _, r := range vResp.Results {
					if r.Score < minScore {
						continue
					}
					id := string(r.ID)
					parent := normalizeReviewPath(chunkParentFromID(id))
					if _, changed := changedFilesSet[parent]; changed {
						continue
					}
					if _, masked := maskedPaths[parent]; masked {
						continue
					}
					out = append(out, ownedVectorCandidate{
						id:    id,
						score: r.Score,
					})
				}
				doneCh <- vecSearchResult{kept: out, stats: vResp.Stats}
			}()
			var res vecSearchResult
			select {
			case res = <-doneCh:
			case <-cloneCtx.Done():
				kept = nil
				attempt = maxVectorAttempts
				continue
			}
			if res.err == nil {
				kept = res.kept
				break
			}
			if !isRetryablePreparedVectorErr(res.err, res.stats) {
				kept = nil
				break
			}
		}
		if len(kept) == 0 {
			continue
		}
		sort.Slice(kept, func(i, j int) bool {
			if kept[i].score != kept[j].score {
				return kept[i].score > kept[j].score
			}
			return kept[i].id < kept[j].id
		})
		if len(kept) > defaultSemanticCloneTopK {
			kept = kept[:defaultSemanticCloneTopK]
		}
		for _, k := range kept {
			matches = append(matches, semanticCloneRawMatch{
				candIdx: idx,
				id:      k.id,
				score:   k.score,
			})
			if _, seen := uniqueIDs[k.id]; !seen {
				uniqueIDs[k.id] = struct{}{}
				fetchIDs = append(fetchIDs, []byte(k.id))
			}
		}
	}
	if len(matches) == 0 || len(fetchIDs) == 0 {
		return nil
	}

	fetched, _, err := fetchProjectedDocs(cloneCtx, e.store.RepoChunks, fetchIDs)
	if err != nil {
		return nil
	}
	docsByID := make(map[string]repoChunkDoc, len(fetched))
	for i, r := range fetched {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		var doc repoChunkDoc
		if decodeRepoChunkDoc(r.Document, &doc) != nil {
			continue
		}
		docsByID[string(fetchIDs[i])] = doc
	}

	hints := make([]SemanticCloneHint, 0, len(matches))
	for _, m := range matches {
		doc, ok := docsByID[m.id]
		if !ok {
			continue
		}
		matchPath := normalizeReviewPath(doc.Path)
		if matchPath == "" {
			matchPath = normalizeReviewPath(chunkParentFromID(m.id))
		}
		if _, changed := changedFilesSet[matchPath]; changed {
			continue
		}
		cand := cands[m.candIdx]
		hint := SemanticCloneHint{
			AddedSymbol:    cand.sym.Name,
			AddedQualName:  cand.sym.QualifiedName,
			AddedPath:      cand.path,
			AddedStartLine: cand.sym.StartLine,
			AddedEndLine:   cand.sym.EndLine,
			MatchPath:      matchPath,
			MatchStartLine: doc.Meta.StartLine,
			MatchEndLine:   doc.Meta.EndLine,
			MatchSymbol:    strings.TrimSpace(doc.Heading),
			MatchSnippet:   compactCloneSnippet(doc.Body),
			Score:          m.score,
		}
		hints = append(hints, hint)
	}
	if len(hints) == 0 {
		return nil
	}

	sort.Slice(hints, func(i, j int) bool {
		if hints[i].Score != hints[j].Score {
			return hints[i].Score > hints[j].Score
		}
		if hints[i].AddedPath != hints[j].AddedPath {
			return hints[i].AddedPath < hints[j].AddedPath
		}
		if hints[i].AddedStartLine != hints[j].AddedStartLine {
			return hints[i].AddedStartLine < hints[j].AddedStartLine
		}
		if hints[i].AddedSymbol != hints[j].AddedSymbol {
			return hints[i].AddedSymbol < hints[j].AddedSymbol
		}
		if hints[i].MatchPath != hints[j].MatchPath {
			return hints[i].MatchPath < hints[j].MatchPath
		}
		return hints[i].MatchStartLine < hints[j].MatchStartLine
	})
	return hints
}
