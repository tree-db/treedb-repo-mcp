package search

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// HasSearchScope reports whether a code search supplies a term or file filter.
// A repository or revision alone selects a snapshot, not a subset of its files.
func (opts CodeOptions) HasSearchScope() bool {
	if strings.TrimSpace(opts.Query) != "" {
		return true
	}
	for _, q := range opts.Queries {
		if strings.TrimSpace(q) != "" {
			return true
		}
	}
	// Apply the same normalization as listCodeFilesWithOverlay to a copy.
	// Keep the full profile's raw listing dispatch unchanged.
	opts.Path = normalizeListingPath(opts.Path)
	opts.PathPrefix = normalizeListingPath(opts.PathPrefix)
	opts.Ext = normalizeListingExt(opts.Ext)
	opts.TopDir = normalizeTopDirFilter(opts.TopDir)
	opts.SubDir = normalizeTopDirFilter(opts.SubDir)
	return hasFileListFilter(opts)
}

func normalizeListingPath(raw string) string {
	return strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "/")
}

func normalizeListingExt(raw string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "."))
}

func hasFileListFilter(opts CodeOptions) bool {
	return strings.TrimSpace(opts.PathPrefix) != "" ||
		strings.TrimSpace(opts.PathGlob) != "" ||
		strings.TrimSpace(opts.TopDir) != "" ||
		strings.TrimSpace(opts.SubDir) != "" ||
		strings.TrimSpace(opts.Ext) != "" ||
		strings.TrimSpace(opts.Lang) != "" ||
		strings.TrimSpace(opts.Path) != "" ||
		strings.TrimSpace(opts.Author) != "" ||
		opts.PageMin > 0 ||
		opts.PageMax > 0
}

// matchPathGlob matches relPath against one or more comma- or pipe-separated
// glob/substring patterns (case-insensitive, slash-normalized).
func matchPathGlob(relPath, pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return true
	}
	p := strings.ToLower(filepath.ToSlash(relPath))
	base := path.Base(p)
	for _, raw := range strings.FieldsFunc(pattern, func(r rune) bool { return r == ',' || r == '|' }) {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if !strings.ContainsAny(pat, "*?") {
			if strings.Contains(p, pat) {
				return true
			}
			continue
		}
		// Collapse "**" to "*" so single wildcard matcher handles cross-directory globs cleanly.
		for strings.Contains(pat, "**") {
			pat = strings.ReplaceAll(pat, "**", "*")
		}
		if !strings.Contains(pat, "/") {
			if wildcardMatch(pat, base) || wildcardMatch(pat, p) {
				return true
			}
		} else if wildcardMatch(pat, p) {
			return true
		}
	}
	return false
}

func wildcardMatch(pat, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pat) && (pat[pi] == '?' || pat[pi] == s[si]) {
			pi++
			si++
		} else if pi < len(pat) && pat[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pat) && pat[pi] == '*' {
		pi++
	}
	return pi == len(pat)
}

func filterHitsByPathGlob(hits []Hit, pattern string, limit int) []Hit {
	if strings.TrimSpace(pattern) == "" {
		return hits
	}
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if matchPathGlob(h.Path, pattern) {
			out = append(out, h)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	for i := range out {
		out[i].Rank = i + 1
	}
	return out
}

func (e *Engine) listCodeFiles(ctx context.Context, opts CodeOptions, start time.Time) (Response, error) {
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
		return Response{}, fmt.Errorf("page_max (%d) must be >= page_min (%d)", opts.PageMax, opts.PageMin)
	}
	topK := opts.TopK
	if topK <= 0 {
		topK = 50
	}
	if topK > 100 {
		topK = 100
	}

	hasPDFMetaFilter := strings.TrimSpace(opts.Author) != "" || opts.PageMin > 0 || opts.PageMax > 0
	if strings.TrimSpace(opts.Ref) != "" {
		for attempt := 0; attempt < 2; attempt++ {
			ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
			if ovErr != nil {
				return Response{}, ovErr
			}
			if hasPDFMetaFilter && !ov.isFastPath() {
				includeHTML := e.store != nil && e.store.Config().EffectiveIndexRichDocs()
				if docPath, hasChangedDoc := ov.firstChangedStructuredDoc(includeHTML); hasChangedDoc {
					return Response{}, fmt.Errorf(
						"commit-pinned ref failed closed: page/author filters cannot be served for ref %q because document %q changed relative to indexed commit %s",
						strings.TrimSpace(opts.Ref), docPath, ov.BaseSHA,
					)
				}
			}
			res, err := e.listCodeFilesWithOverlay(ctx, opts, topK, ov, start)
			if err != nil {
				return Response{}, err
			}
			if !e.verifyOverlayBaseStable(ov) {
				if attempt == 0 {
					continue
				}
				return Response{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
			}
			res.Snapshot = ov.stampSnapshot(res.Snapshot)
			res.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			return res, nil
		}
	}
	return e.listCodeFilesWithOverlay(ctx, opts, topK, nil, start)
}

type fileListMaxHeap struct {
	items      []string
	globFilter string
}

func fileListBetter(a, b, globFilter string) bool {
	ti, tj := isTestSourcePath(a), isTestSourcePath(b)
	if ti != tj {
		return !ti
	}
	gi, gj := isGeneratedCodePath(a), isGeneratedCodePath(b)
	if gi != gj {
		return !gi
	}
	if globFilter != "" {
		bi, bj := len(path.Base(a)), len(path.Base(b))
		if bi != bj {
			return bi < bj
		}
	} else {
		di, dj := strings.Count(a, "/"), strings.Count(b, "/")
		if di != dj {
			return di < dj
		}
	}
	return a < b
}

func (h *fileListMaxHeap) Len() int { return len(h.items) }
func (h *fileListMaxHeap) Less(i, j int) bool {
	return fileListBetter(h.items[j], h.items[i], h.globFilter)
}
func (h *fileListMaxHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *fileListMaxHeap) Push(x any)    { h.items = append(h.items, x.(string)) }
func (h *fileListMaxHeap) Pop() any {
	n := len(h.items)
	v := h.items[n-1]
	h.items = h.items[:n-1]
	return v
}

func (e *Engine) listCodeFilesWithOverlay(ctx context.Context, opts CodeOptions, topK int, ov *commitOverlay, start time.Time) (Response, error) {

	exactPath := normalizeListingPath(opts.Path)
	pathPrefix := normalizeListingPath(opts.PathPrefix)
	topDir := normalizeTopDirFilter(opts.TopDir)
	subDir := normalizeTopDirFilter(opts.SubDir)
	extFilter := normalizeListingExt(opts.Ext)
	langFilter := strings.ToLower(strings.TrimSpace(opts.Lang))
	globFilter := strings.TrimSpace(opts.PathGlob)
	authorFilter := strings.ToLower(strings.TrimSpace(opts.Author))
	hasPageFilter := opts.PageMin > 0 || opts.PageMax > 0
	hasPDFMetaFilter := authorFilter != "" || hasPageFilter

	seekPrefix := ""
	switch {
	case exactPath != "":
		seekPrefix = exactPath
	case pathPrefix != "":
		seekPrefix = pathPrefix
	case subDir != "" && subDir != "." && subDir != "(root)":
		seekPrefix = subDir + "/"
	case topDir != "" && topDir != "." && topDir != "(root)":
		seekPrefix = topDir + "/"
	}

	var afterID []byte
	canSeekStop := false
	if seekPrefix != "" && !strings.ContainsAny(seekPrefix, "%#") && seekPrefix[len(seekPrefix)-1] > 0 {
		afterID = make([]byte, len(seekPrefix)+4)
		copy(afterID, seekPrefix)
		afterID[len(seekPrefix)-1] = seekPrefix[len(seekPrefix)-1] - 1
		afterID[len(seekPrefix)] = 0xff
		afterID[len(seekPrefix)+1] = 0xff
		afterID[len(seekPrefix)+2] = 0xff
		afterID[len(seekPrefix)+3] = 0xff
		canSeekStop = true
	}

	matchesPathFilters := func(p string) bool {
		if exactPath != "" && p != exactPath {
			return false
		}
		if pathPrefix != "" && !strings.HasPrefix(p, pathPrefix) {
			return false
		}
		if opts.ExcludeTests && isTestSourcePath(p) {
			return false
		}
		if globFilter != "" && !matchPathGlob(p, globFilter) {
			return false
		}
		return true
	}

	matchesMetaFilters := func(ext, lang, td, sd string) bool {
		if extFilter != "" && strings.ToLower(strings.TrimPrefix(ext, ".")) != extFilter {
			return false
		}
		if langFilter != "" && strings.ToLower(lang) != langFilter {
			return false
		}
		if topDir != "" && td != topDir {
			return false
		}
		if subDir != "" && sd != subDir {
			return false
		}
		return true
	}

	topHeap := &fileListMaxHeap{
		items:      make([]string, 0, topK+1),
		globFilter: globFilter,
	}
	var seenOverlay map[string]struct{}
	if ov != nil && !ov.isFastPath() && len(ov.Files) > 0 {
		seenOverlay = make(map[string]struct{}, len(ov.Files))
	}
	totalMatched := 0
	addPath := func(p string, fromOverlay bool) {
		if fromOverlay && seenOverlay != nil {
			if _, dup := seenOverlay[p]; dup {
				return
			}
			seenOverlay[p] = struct{}{}
		}
		totalMatched++
		if topHeap.Len() < topK {
			heap.Push(topHeap, p)
			return
		}
		if topK > 0 && fileListBetter(p, topHeap.items[0], globFilter) {
			topHeap.items[0] = p
			heap.Fix(topHeap, 0)
		}
	}

	if e != nil && e.store != nil && e.store.RepoFilesMeta != nil {
		const pageSize = 4096
		metaReader, rErr := doccodec.NewReader(e.store.RepoFilesMeta)
		if rErr != nil {
			return Response{}, rErr
		}
		defer metaReader.Close()

		curAfter := afterID
		stopEarly := false
		for !stopEarly {
			if err := ctx.Err(); err != nil {
				return Response{}, err
			}
			var lastID []byte
			more, err := e.store.RepoFilesMeta.ScanDocumentsAfterFunc(curAfter, pageSize, func(rec collections.DocumentRecord) (bool, error) {
				lastID = append(lastID[:0], rec.ID...)
				rawID := string(rec.ID)
				if canSeekStop && !strings.ContainsAny(rawID, "%") && !strings.HasPrefix(rawID, seekPrefix) && rawID > seekPrefix {
					stopEarly = true
					return false, nil
				}
				p := decodeParentID(rawID)
				if ov != nil && !ov.isFastPath() {
					if _, masked := ov.MaskedPaths[p]; masked {
						return true, nil
					}
				}
				if !matchesPathFilters(p) {
					return true, nil
				}
				docBytes, mErr := metaReader.JSON(rec.Document)
				if mErr != nil {
					return false, mErr
				}
				var meta struct {
					SkippedReason string
					Ext           string
					Lang          string
					TopDir        string
					SubDir        string
					DocAuthor     string
					PageCount     int
				}
				var scratch []byte
				if err := jsoncodec.DecodeObject(docBytes, func(key, val []byte, dt jsonparser.ValueType) error {
					var fErr error
					switch string(key) {
					case "skipped_reason":
						meta.SkippedReason, fErr = jsoncodec.String(val, dt, &scratch)
					case "ext":
						meta.Ext, fErr = jsoncodec.String(val, dt, &scratch)
					case "lang":
						meta.Lang, fErr = jsoncodec.String(val, dt, &scratch)
					case "top_dir":
						meta.TopDir, fErr = jsoncodec.String(val, dt, &scratch)
					case "sub_dir":
						meta.SubDir, fErr = jsoncodec.String(val, dt, &scratch)
					case "doc_author":
						meta.DocAuthor, fErr = jsoncodec.String(val, dt, &scratch)
					case "page_count":
						meta.PageCount, fErr = jsoncodec.Int(val, dt)
					}
					return fErr
				}); err != nil {
					return true, nil
				}
				if meta.SkippedReason != "" {
					return true, nil
				}
				if !matchesMetaFilters(meta.Ext, meta.Lang, meta.TopDir, meta.SubDir) {
					return true, nil
				}
				if authorFilter != "" {
					if meta.DocAuthor == "" || !strings.Contains(strings.ToLower(meta.DocAuthor), authorFilter) {
						return true, nil
					}
				}
				if hasPageFilter {
					// Non-PDFs have PageCount == 0 and are excluded; PDFs span [1, PageCount].
					if meta.PageCount <= 0 {
						return true, nil
					}
					if opts.PageMin > 0 && meta.PageCount < opts.PageMin {
						return true, nil
					}
				}
				addPath(p, false)
				return true, nil
			})
			if err != nil {
				return Response{}, err
			}
			if !more || len(lastID) == 0 {
				break
			}
			curAfter = append(curAfter[:0], lastID...)
		}
	}

	if ov != nil && !ov.isFastPath() && !hasPDFMetaFilter {
		for p, f := range ov.Files {
			if f == nil || f.Status != "indexed" {
				continue
			}
			if !matchesPathFilters(p) {
				continue
			}
			if !matchesMetaFilters(f.Ext, f.Lang, f.TopDir, f.SubDir) {
				continue
			}
			addPath(p, true)
		}
	}

	matched := make([]string, topHeap.Len())
	for i := len(matched) - 1; i >= 0; i-- {
		matched[i] = heap.Pop(topHeap).(string)
	}

	hits := make([]Hit, len(matched))
	for i, p := range matched {
		hits[i] = Hit{
			Rank:   i + 1,
			Source: "repo",
			Path:   p,
		}
	}
	return Response{
		Query:     globFilter,
		Mode:      "files",
		ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		Snapshot:  e.currentSnapshot(),
		Stats:     buildResultStats(hits, totalMatched, 0, 0, totalMatched > len(hits), false),
		Hits:      hits,
	}, nil
}
