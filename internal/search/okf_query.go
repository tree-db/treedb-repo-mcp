package search

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/okf"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const okfDeprecatedScoreMultiplier = 0.55

type okfQueryFilter struct {
	HasQualifiers      bool
	ResidualQuery      string
	Types              []string // lowercased exact matches (OR)
	Tags               []string // lowercased exact matches (AND)
	HasTrust           bool
	MinTrustRank       int
	HasStatus          bool
	StatusAny          bool
	ExplicitDeprecated bool
	Statuses           []string // lowercased exact matches (OR)
	Fresh              bool
	Bundle             string // normalized bundle prefix ("." for root bundle)
}

func containsOKFPrefixASCII(s string) bool {
	if len(s) < 4 {
		return false
	}
	for i := 0; i+3 < len(s); i++ {
		if (s[i] == 'o' || s[i] == 'O') &&
			(s[i+1] == 'k' || s[i+1] == 'K') &&
			(s[i+2] == 'f' || s[i+2] == 'F') &&
			s[i+3] == ':' {
			return true
		}
	}
	return false
}

// parseOKFQuery extracts recognized whitespace-delimited okf:* qualifiers from
// raw while preserving all unrecognized tokens (including code queries such as
// `type: string`, `status: "ok"`, `tag:v1`, or unknown `okf:other`) verbatim in
// ResidualQuery.
func parseOKFQuery(raw string) okfQueryFilter {
	if !containsOKFPrefixASCII(raw) {
		return okfQueryFilter{ResidualQuery: raw}
	}
	tokens := splitOKFQueryTokens(raw)
	if len(tokens) == 0 {
		return okfQueryFilter{ResidualQuery: raw}
	}

	var f okfQueryFilter
	residual := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if parseOneOKFToken(tok, &f) {
			f.HasQualifiers = true
			continue
		}
		residual = append(residual, tok)
	}
	if !f.HasQualifiers {
		return okfQueryFilter{ResidualQuery: raw}
	}
	f.ResidualQuery = strings.Join(residual, " ")
	return f
}

func splitOKFQueryTokens(s string) []string {
	var out []string
	n := len(s)
	i := 0
	for i < n {
		for i < n {
			r, sz := utf8.DecodeRuneInString(s[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += sz
		}
		if i >= n {
			break
		}
		start := i
		inQuotes := false
		for i < n {
			if inQuotes {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					inQuotes = false
					i++
					continue
				}
				_, sz := utf8.DecodeRuneInString(s[i:])
				i += sz
				continue
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				break
			}
			if r == '"' {
				inQuotes = true
			}
			i += sz
		}
		out = append(out, s[start:i])
	}
	return out
}

func parseOneOKFToken(tok string, f *okfQueryFilter) bool {
	if len(tok) < 4 || !strings.EqualFold(tok[:4], "okf:") {
		return false
	}
	rest := tok[4:]
	if strings.EqualFold(rest, "fresh") {
		f.Fresh = true
		return true
	}
	eq := strings.IndexByte(rest, '=')
	if eq <= 0 {
		return false
	}
	key := strings.ToLower(rest[:eq])
	rawVal := rest[eq+1:]
	val, ok := unquoteOKFQualifierValue(rawVal)
	if !ok {
		return false
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return false
	}

	switch key {
	case "type":
		f.Types = append(f.Types, strings.ToLower(val))
		return true
	case "tag":
		f.Tags = append(f.Tags, strings.ToLower(val))
		return true
	case "trust":
		rank := parseOKFTrustMinRank(val)
		if rank == 0 {
			return false
		}
		f.HasTrust = true
		if rank > f.MinTrustRank {
			f.MinTrustRank = rank
		}
		return true
	case "status":
		st := strings.ToLower(val)
		if st == "current" {
			st = "stable"
		}
		f.HasStatus = true
		if st == "any" {
			f.StatusAny = true
			f.ExplicitDeprecated = true
			return true
		}
		if st == "deprecated" {
			f.ExplicitDeprecated = true
		}
		f.Statuses = append(f.Statuses, st)
		return true
	case "bundle":
		f.Bundle = normalizeOKFBundleFilter(val)
		return true
	case "fresh":
		if strings.EqualFold(val, "true") {
			f.Fresh = true
			return true
		}
		return false
	default:
		return false
	}
}

func unquoteOKFQualifierValue(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	if raw[0] != '"' {
		return raw, true
	}
	if len(raw) < 2 || raw[len(raw)-1] != '"' {
		return "", false
	}
	inner := raw[1 : len(raw)-1]
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] == '\\' && i+1 < len(inner) {
			i++
			b.WriteByte(inner[i])
			continue
		}
		b.WriteByte(inner[i])
	}
	return b.String(), true
}

func parseOKFTrustMinRank(val string) int {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "human", string(okf.TrustHumanReviewed):
		return okf.TrustRank(okf.TrustHumanReviewed)
	case "machine", string(okf.TrustMachineConfirmed):
		return okf.TrustRank(okf.TrustMachineConfirmed)
	case string(okf.TrustUnverified):
		return okf.TrustRank(okf.TrustUnverified)
	default:
		return 0
	}
}

func normalizeOKFBundleFilter(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	s = strings.TrimPrefix(s, "./")
	s = strings.Trim(s, "/")
	if s == "" || s == "." {
		return "."
	}
	norm := okf.NormalizeRelPath(s)
	if norm == "" {
		return "."
	}
	return norm
}

func okfStatusRank(status string) int {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "stable":
		return 3
	case "deprecated":
		return 1
	default:
		return 2
	}
}

func (f okfQueryFilter) matchesMetadata(
	isConcept bool,
	bundle, okfType string,
	tags []string,
	trust, status string,
	staleAfter int64,
	hasStaleAfter bool,
	staleMalformed bool,
	nowUnix int64,
) bool {
	if !f.HasQualifiers {
		return true
	}
	if !isConcept {
		return false
	}
	if len(f.Types) > 0 {
		tLower := strings.ToLower(strings.TrimSpace(okfType))
		matched := false
		for _, want := range f.Types {
			if tLower == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(f.Tags) > 0 {
		for _, wantTag := range f.Tags {
			found := false
			for _, haveTag := range tags {
				if strings.ToLower(strings.TrimSpace(haveTag)) == wantTag {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	}
	if f.HasTrust {
		if okf.TrustRank(okf.TrustTier(strings.TrimSpace(trust))) < f.MinTrustRank {
			return false
		}
	}
	if f.HasStatus && !f.StatusAny {
		effStatus := strings.ToLower(strings.TrimSpace(status))
		if effStatus == "" {
			effStatus = "stable"
		}
		matched := false
		for _, want := range f.Statuses {
			if effStatus == want {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if f.Fresh {
		if okf.IsStaleWithPresence(staleAfter, hasStaleAfter || staleAfter != 0, staleMalformed, time.Unix(nowUnix, 0).UTC()) {
			return false
		}
	}
	if f.Bundle != "" {
		b := normalizeOKFBundleFilter(bundle)
		if f.Bundle == "." {
			if b != "." {
				return false
			}
		} else if b != f.Bundle && !strings.HasPrefix(b, f.Bundle+"/") {
			return false
		}
	}
	return true
}

func (f okfQueryFilter) matchesHit(h Hit, nowUnix int64) bool {
	return f.matchesMetadata(
		h.okfIsConcept,
		h.okfBundle,
		h.OKFType,
		h.okfTags,
		h.OKFTrust,
		h.okfRawStatus,
		h.okfStaleAfter,
		h.okfHasStaleAfter,
		h.okfStaleMalformed,
		nowUnix,
	)
}

func populateHitOKFFields(
	h *Hit,
	isConcept bool,
	bundle, okfType string,
	tags []string,
	trust, status string,
	staleAfter int64,
	hasStaleAfter bool,
	staleMalformed bool,
	supersededBy string,
	nowUnix int64,
) {
	if h == nil || !isConcept {
		return
	}
	h.okfIsConcept = true
	h.okfBundle = bundle
	h.okfTags = tags
	h.okfRawStatus = status
	h.okfStaleAfter = staleAfter
	h.okfHasStaleAfter = hasStaleAfter || staleAfter != 0
	h.okfStaleMalformed = staleMalformed

	h.OKFType = okfType
	h.OKFTrust = trust
	if status != "" && !strings.EqualFold(status, "stable") {
		h.OKFStatus = status
	}
	if okf.IsStaleWithPresence(staleAfter, h.okfHasStaleAfter, staleMalformed, time.Unix(nowUnix, 0).UTC()) {
		h.OKFStale = true
	}
	h.OKFSupersededBy = supersededBy
}

func populateRepoHitOKFMeta(h *Hit, d *repoChunkDoc, nowUnix int64) {
	if h == nil || d == nil {
		return
	}
	isConcept := d.Meta.OKFType != "" || d.Meta.OKFStatus != "" || d.Meta.OKFTrust != ""
	if !isConcept {
		return
	}
	populateHitOKFFields(
		h,
		true,
		d.Meta.OKFBundle,
		d.Meta.OKFType,
		d.Meta.OKFTags,
		d.Meta.OKFTrust,
		d.Meta.OKFStatus,
		d.Meta.OKFStaleAfter,
		d.Meta.OKFHasStaleAfter || d.Meta.OKFStaleAfter != 0,
		d.Meta.OKFStaleMalformed,
		d.Meta.OKFSupersededBy,
		nowUnix,
	)
}

func applyOKFDeprecatedDownWeight(hits []Hit, f okfQueryFilter) {
	if f.ExplicitDeprecated {
		return
	}
	for i := range hits {
		if hits[i].okfIsConcept &&
			!hits[i].okfDeprecatedPenalized &&
			strings.EqualFold(strings.TrimSpace(hits[i].okfRawStatus), "deprecated") {
			if hits[i].Score < 0 {
				hits[i].Score /= okfDeprecatedScoreMultiplier
			} else {
				hits[i].Score *= okfDeprecatedScoreMultiplier
			}
			hits[i].okfDeprecatedPenalized = true
		}
	}
}

type okfCandidate struct {
	path       string
	trustRank  int
	statusRank int
	outline    storedDocOutline
	overlay    *overlayFile
}

func okfCandidateBetter(a, b okfCandidate) bool {
	if a.trustRank != b.trustRank {
		return a.trustRank > b.trustRank
	}
	if a.statusRank != b.statusRank {
		return a.statusRank > b.statusRank
	}
	return a.path < b.path
}

// okfWorstFirstHeap is a min-heap ordered with the WORST candidate at index 0
// so searchCodeOKFQualifiersOnly retains strictly O(topK) candidates in heap.
type okfWorstFirstHeap []okfCandidate

func (h okfWorstFirstHeap) Len() int           { return len(h) }
func (h okfWorstFirstHeap) Less(i, j int) bool { return okfCandidateBetter(h[j], h[i]) }
func (h okfWorstFirstHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *okfWorstFirstHeap) Push(x any)        { *h = append(*h, x.(okfCandidate)) }
func (h *okfWorstFirstHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func (e *Engine) searchCodeOKFQualifiersOnly(
	ctx context.Context,
	opts CodeOptions,
	okfQ okfQueryFilter,
	df decodeFormat,
	topK int,
	preResolvedOv *commitOverlay,
	start time.Time,
) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if opts.PageMin < 0 || opts.PageMax < 0 {
		return Response{}, errors.New("page_min and page_max must be >= 0")
	}
	if opts.PageMin > 0 && opts.PageMax > 0 && opts.PageMax < opts.PageMin {
		return Response{}, errors.New("page_max must be >= page_min")
	}

	authorFilter := strings.ToLower(strings.TrimSpace(opts.Author))
	hasPageFilter := opts.PageMin > 0 || opts.PageMax > 0
	hasPDFMetaFilter := authorFilter != "" || hasPageFilter

	hasOverlayReq := preResolvedOv != nil || strings.TrimSpace(opts.Ref) != ""
	maxAttempts := 1
	if hasOverlayReq {
		maxAttempts = 2
	}

	topDirFilter := normalizeTopDirFilter(opts.TopDir)
	subDirFilter := normalizeTopDirFilter(opts.SubDir)
	extFilter := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.Ext), "."))
	langFilter := strings.ToLower(strings.TrimSpace(opts.Lang))
	exactPath := strings.TrimSpace(opts.Path)
	pathPrefix := strings.TrimSpace(opts.PathPrefix)
	pathGlob := strings.TrimSpace(opts.PathGlob)
	if norm, ok := normalizeSafeRelPath(exactPath); ok && exactPath != "" {
		exactPath = norm
	}

	matchesPathFilters := func(relPath, ext, lang string) bool {
		topDir, subDir := overlayTopAndSubDir(relPath)
		if topDirFilter != "" && topDir != topDirFilter {
			return false
		}
		if subDirFilter != "" && subDir != subDirFilter {
			return false
		}
		if extFilter != "" && strings.ToLower(ext) != extFilter {
			return false
		}
		if langFilter != "" && strings.ToLower(lang) != langFilter {
			return false
		}
		if exactPath != "" && relPath != exactPath {
			return false
		}
		if pathPrefix != "" && !strings.HasPrefix(relPath, pathPrefix) {
			return false
		}
		if pathGlob != "" && !matchPathGlob(relPath, pathGlob) {
			return false
		}
		if opts.ExcludeTests && isTestSourcePath(relPath) {
			return false
		}
		return true
	}

	matchesPDFMetaFilters := func(h Hit) bool {
		if authorFilter != "" && !strings.Contains(strings.ToLower(h.Author), authorFilter) {
			return false
		}
		if opts.PageMin > 0 && (h.StartPage <= 0 || max(h.EndPage, h.StartPage) < opts.PageMin) {
			return false
		}
		if opts.PageMax > 0 && (h.StartPage <= 0 || h.StartPage > opts.PageMax) {
			return false
		}
		return true
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		var ov *commitOverlay
		if hasOverlayReq {
			ov = preResolvedOv
			if ov == nil || attempt > 0 {
				var ovErr error
				ov, ovErr = e.resolveCommitOverlay(ctx, opts.Ref)
				if ovErr != nil {
					return Response{}, ovErr
				}
			}
			if ov != nil && !ov.isFastPath() && hasPDFMetaFilter {
				includeHTML := e.store != nil && e.store.Config().EffectiveIndexRichDocs()
				if docPath, hasChangedDoc := ov.firstChangedStructuredDoc(includeHTML); hasChangedDoc {
					refLabel := strings.TrimSpace(opts.Ref)
					if refLabel == "" {
						refLabel = ov.TargetSHA
					}
					return Response{}, fmt.Errorf(
						"commit-pinned ref failed closed: page/author filters cannot be served for ref %q because document %q changed relative to indexed commit %s",
						refLabel, docPath, ov.BaseSHA,
					)
				}
			}
		}

		nowUnix := time.Now().UTC().Unix()
		candHeap := make(okfWorstFirstHeap, 0, max(topK, 1))
		truncated := false
		pushCandidate := func(cand okfCandidate) {
			if topK <= 0 || len(candHeap) < topK {
				heap.Push(&candHeap, cand)
				return
			}
			truncated = true
			if okfCandidateBetter(cand, candHeap[0]) {
				candHeap[0] = cand
				heap.Fix(&candHeap, 0)
			}
		}
		evaluated := 0

		if e.store != nil && e.store.DocOutlines != nil {
			err := doccodec.ForEachJSON(e.store.DocOutlines, 4096, func(_, raw []byte) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				var rec storedDocOutline
				if decodeStoredDocOutline(raw, &rec) != nil || rec.Path == "" {
					return nil
				}
				if rec.OKFRole != string(okf.RoleConcept) {
					return nil
				}
				if ov != nil && !ov.isFastPath() {
					if _, masked := ov.MaskedPaths[rec.Path]; masked {
						return nil
					}
				}
				evaluated++
				ext := strings.TrimPrefix(strings.ToLower(path.Ext(rec.Path)), ".")
				lang := "markdown"
				if !matchesPathFilters(rec.Path, ext, lang) {
					return nil
				}
				if hasPageFilter && rec.PageCount <= 0 {
					return nil
				}
				if authorFilter != "" && !strings.Contains(strings.ToLower(rec.DocAuthor), authorFilter) {
					return nil
				}
				if !okfQ.matchesMetadata(
					true,
					rec.OKFBundle,
					rec.OKFType,
					rec.OKFTags,
					rec.OKFTrust,
					rec.OKFStatus,
					rec.OKFStaleAfter,
					rec.OKFHasStaleAfter || rec.OKFStaleAfter != 0,
					rec.OKFStaleMalformed,
					nowUnix,
				) {
					return nil
				}
				pushCandidate(okfCandidate{
					path:       rec.Path,
					trustRank:  okf.TrustRank(okf.TrustTier(rec.OKFTrust)),
					statusRank: okfStatusRank(rec.OKFStatus),
					outline:    rec,
				})
				return nil
			})
			if err != nil {
				return Response{}, err
			}
		}

		if ov != nil && !ov.isFastPath() && !hasPDFMetaFilter {
			for _, f := range ov.Files {
				if f == nil || f.Status != "indexed" || !f.OKFIsConcept || len(f.Chunks) == 0 {
					continue
				}
				evaluated++
				if !matchesPathFilters(f.Path, f.Ext, f.Lang) {
					continue
				}
				if !okfQ.matchesMetadata(
					true,
					f.OKFBundle,
					f.OKFType,
					f.OKFTags,
					f.OKFTrust,
					f.OKFStatus,
					f.OKFStaleAfter,
					f.OKFHasStaleAfter,
					f.OKFStaleMalformed,
					nowUnix,
				) {
					continue
				}
				pushCandidate(okfCandidate{
					path:       f.Path,
					trustRank:  okf.TrustRank(okf.TrustTier(f.OKFTrust)),
					statusRank: okfStatusRank(f.OKFStatus),
					overlay:    f,
				})
			}
		}

		candidates := []okfCandidate(candHeap)
		sort.Slice(candidates, func(i, j int) bool {
			return okfCandidateBetter(candidates[i], candidates[j])
		})

		repoSpec := e.store.TextAnalyzerFor(e.store.RepoChunks)
		hits := make([]Hit, 0, len(candidates))
		for _, cand := range candidates {
			var h Hit
			if cand.overlay != nil {
				ch := cand.overlay.Chunks[0]
				ord := ch.ChunkOrdinal
				h = Hit{
					ID:           ch.ID,
					Source:       "repo",
					ScoreKind:    "okf_filter",
					Title:        ch.Title,
					Path:         ch.Path,
					Ext:          ch.Ext,
					Lang:         ch.Lang,
					Heading:      ch.Heading,
					StartLine:    ch.StartLine,
					EndLine:      ch.EndLine,
					ChunkOrdinal: &ord,
					ChunkCount:   ch.ChunkCount,
				}
				populateHitOKFFields(
					&h,
					true,
					cand.overlay.OKFBundle,
					cand.overlay.OKFType,
					cand.overlay.OKFTags,
					cand.overlay.OKFTrust,
					cand.overlay.OKFStatus,
					cand.overlay.OKFStaleAfter,
					cand.overlay.OKFHasStaleAfter,
					cand.overlay.OKFStaleMalformed,
					cand.overlay.OKFSupersededBy,
					nowUnix,
				)
				if hasPDFMetaFilter && !matchesPDFMetaFilters(h) {
					continue
				}
				ovDF := df
				ovDF.enclosing = ov.enclosingSpan
				applyHitBodyFormat(&h, ch.Body, ch.StartLine, ch.Path, "", repoSpec, ovDF)
				hits = append(hits, h)
				continue
			}

			parentID := store.EncodeParentID(cand.path)
			chunkID := chunking.ChildDocumentID(parentID, 0)
			var d repoChunkDoc
			var gotChunk bool
			if e.store != nil && e.store.RepoChunks != nil {
				if rawChunk, gErr := doccodec.GetJSON(e.store.RepoChunks, []byte(chunkID)); gErr == nil && len(rawChunk) > 0 {
					if decodeRepoChunkDoc(rawChunk, &d) == nil {
						gotChunk = true
					}
				}
			}

			ord := 0
			h = Hit{
				ID:           chunkID,
				Source:       "repo",
				ScoreKind:    "okf_filter",
				Path:         cand.path,
				Ext:          strings.TrimPrefix(strings.ToLower(path.Ext(cand.path)), "."),
				Lang:         "markdown",
				ChunkOrdinal: &ord,
			}
			if gotChunk {
				h.Title = d.Title
				h.Ext = d.Meta.Ext
				h.Lang = d.Meta.Lang
				h.Heading = d.Heading
				h.StartLine = d.Meta.StartLine
				h.EndLine = d.Meta.EndLine
				h.ChunkCount = d.Meta.ChunkCount
				h.UpdatedAt = formatUnix(d.Meta.UpdatedAt)
				populateRepoHitPDFMeta(&h, &d)
				populateRepoHitOKFMeta(&h, &d, nowUnix)
				if !okfQ.matchesHit(h, nowUnix) {
					continue
				}
				if hasPDFMetaFilter && !matchesPDFMetaFilters(h) {
					continue
				}
				applyHitBodyFormat(&h, d.Body, d.Meta.StartLine, d.Path, "", repoSpec, df)
			} else {
				h.Title = cand.outline.DocTitle
				h.Author = cand.outline.DocAuthor
				h.StartLine = 1
				h.EndLine = 1
				populateHitOKFFields(
					&h,
					true,
					cand.outline.OKFBundle,
					cand.outline.OKFType,
					cand.outline.OKFTags,
					cand.outline.OKFTrust,
					cand.outline.OKFStatus,
					cand.outline.OKFStaleAfter,
					cand.outline.OKFHasStaleAfter || cand.outline.OKFStaleAfter != 0,
					cand.outline.OKFStaleMalformed,
					cand.outline.OKFSupersededBy,
					nowUnix,
				)
				if hasPDFMetaFilter && !matchesPDFMetaFilters(h) {
					continue
				}
			}
			hits = append(hits, h)
		}

		if ov != nil && !e.verifyOverlayBaseStable(ov) {
			if attempt == 0 && preResolvedOv == nil {
				continue
			}
			return Response{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
		}

		for i := range hits {
			hits[i].Rank = i + 1
			hits[i].Score = float64(len(hits) - i)
		}

		snap := e.currentSnapshot()
		if ov != nil {
			snap = ov.stampSnapshot(snap)
		}
		resp := Response{
			Query:     opts.Query,
			Mode:      "lexical",
			ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
			Snapshot:  snap,
			Stats:     buildResultStats(hits, evaluated, 0, max(0, evaluated-len(hits)), truncated, false),
			Hits:      hits,
		}
		projectResponseForMode(&resp, df)
		return resp, nil
	}
	return Response{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
}
