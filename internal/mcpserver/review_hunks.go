package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"sort"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	hunkContextLines      = 5
	hunkCoalesceGapLines  = 15
	hunkMaxWindowLines    = 120
)

type reviewHunkWindow struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	IsTest    bool   `json:"is_test,omitempty"`
}

type reviewHunksPage struct {
	Repo             string                `json:"repo,omitempty"`
	View             string                `json:"view"`
	BaseRef          string                `json:"base_ref"`
	HeadRef          string                `json:"head_ref"`
	Snapshot         *search.ReviewSnapshot `json:"snapshot"`
	Offset           int                   `json:"offset"`
	NextOffset       int                   `json:"next_offset,omitempty"`
	PageToken        string                `json:"page_token,omitempty"`
	Truncated        bool                  `json:"truncated,omitempty"`
	TruncationReason string                `json:"truncation_reason,omitempty"`
	TotalWindows     int                   `json:"total_windows"`
	Files            []reviewEvidenceFile  `json:"files"`
}

func isReviewTestPath(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, "_test.go") ||
		strings.Contains(lower, "/test/") ||
		strings.Contains(lower, "/tests/") ||
		strings.HasSuffix(lower, ".test.ts") ||
		strings.HasSuffix(lower, ".spec.ts") ||
		strings.HasSuffix(lower, ".test.js") ||
		strings.HasSuffix(lower, ".spec.js") ||
		strings.HasPrefix(lower, "test_") ||
		strings.Contains(lower, "/test_")
}

func isCanonicalExactSourcePath(p string) bool {
	if p == "" || strings.TrimSpace(p) != p {
		return false
	}
	if strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return false
	}
	clean := path.Clean(p)
	if clean != p || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	return true
}

func buildReviewHunkWindows(changed []search.ChangedFileSummary) []reviewHunkWindow {
	var windows []reviewHunkWindow
	for _, f := range changed {
		if f.Status == "D" || f.Binary || len(f.Hunks) == 0 || strings.TrimSpace(f.Path) == "" {
			continue
		}
		if isSourcePageDocExt(f.Path) {
			continue
		}
		hunks := append([]search.DiffHunkRange(nil), f.Hunks...)
		sort.Slice(hunks, func(i, j int) bool {
			if hunks[i].StartLine != hunks[j].StartLine {
				return hunks[i].StartLine < hunks[j].StartLine
			}
			return hunks[i].EndLine < hunks[j].EndLine
		})
		isTest := isReviewTestPath(f.Path)
		var fileWins []reviewHunkWindow
		for _, h := range hunks {
			if h.StartLine <= 0 {
				continue
			}
			sl := h.StartLine - hunkContextLines
			if sl < 1 {
				sl = 1
			}
			el := h.EndLine
			if el < h.StartLine {
				el = h.StartLine
			}
			el += hunkContextLines
			for curStart := sl; curStart <= el; {
				if len(fileWins) > 0 {
					prev := &fileWins[len(fileWins)-1]
					if curStart <= prev.EndLine {
						curStart = prev.EndLine + 1
						if curStart > el {
							break
						}
					}
				}
				curEnd := curStart + hunkMaxWindowLines - 1
				if curEnd > el {
					curEnd = el
				}
				if len(fileWins) > 0 {
					prev := &fileWins[len(fileWins)-1]
					if curStart <= prev.EndLine+hunkCoalesceGapLines && curEnd-prev.StartLine+1 <= hunkMaxWindowLines {
						if curEnd > prev.EndLine {
							prev.EndLine = curEnd
						}
						curStart = curEnd + 1
						continue
					}
				}
				fileWins = append(fileWins, reviewHunkWindow{
					Path:      f.Path,
					StartLine: curStart,
					EndLine:   curEnd,
					IsTest:    isTest,
				})
				curStart = curEnd + 1
			}
		}
		windows = append(windows, fileWins...)
	}
	sort.SliceStable(windows, func(i, j int) bool {
		if windows[i].IsTest != windows[j].IsTest {
			return !windows[i].IsTest
		}
		if windows[i].Path != windows[j].Path {
			return windows[i].Path < windows[j].Path
		}
		return windows[i].StartLine < windows[j].StartLine
	})
	return windows
}

func (s *Server) buildReviewHunksPage(
	ctx context.Context,
	target RepoTarget,
	res search.ReviewContextResponse,
	params reviewContextParams,
) toolCallResult {
	if res.Snapshot == nil || res.Snapshot.Drift ||
		!strings.EqualFold(res.Snapshot.VerifiedCommit, params.Ref) ||
		!strings.EqualFold(res.Snapshot.BaseCommit, params.BaseRef) {
		return errToolResult("review_context: snapshot does not match requested commits")
	}

	windows := buildReviewHunkWindows(res.ChangedFiles)
	total := len(windows)
	start := params.Offset
	if start < 0 || (start >= total && start != 0) {
		return errToolResult("review_context: offset outside view, restart at zero")
	}

	token := params.PageToken
	fpParams := params
	fpParams.Offset, fpParams.PageToken = 0, ""
	hasher := sha256.New()
	if err := jsoncodec.NewEncoder(hasher).Encode(struct {
		Query   reviewContextParams
		Base    string
		Head    string
		Windows []reviewHunkWindow
	}{fpParams, res.Snapshot.BaseCommit, res.Snapshot.VerifiedCommit, windows}); err != nil {
		return errToolResult("review_context: cannot fingerprint hunks view")
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	if start > 0 && digest != token {
		return errToolResult("review_context: result or query changed, restart at zero")
	}

	if total == 0 {
		return jsonToolResult(reviewHunksPage{
			Repo:         res.Repo,
			View:         "hunks",
			BaseRef:      res.Snapshot.BaseCommit,
			HeadRef:      res.Snapshot.VerifiedCommit,
			Snapshot:     res.Snapshot,
			Offset:       0,
			TotalWindows: 0,
			Files:        []reviewEvidenceFile{},
		})
	}

	batchEnd := min(total, start+search.MaxFileContextBatch)
	slice := windows[start:batchEnd]
	validReqs := make([]search.FileContextRequest, 0, len(slice))
	reqIdxBySlice := make([]int, len(slice))
	for i, w := range slice {
		if !isCanonicalExactSourcePath(w.Path) {
			reqIdxBySlice[i] = -1
			continue
		}
		reqIdxBySlice[i] = len(validReqs)
		validReqs = append(validReqs, search.FileContextRequest{
			Path:        w.Path,
			StartLine:   w.StartLine,
			EndLine:     w.EndLine,
			ExactSource: true,
		})
	}
	var batch search.BatchFileContextResponse
	if len(validReqs) > 0 {
		var err error
		batch, err = fetchExactSourceBatch(ctx, target.Engine, params.Ref, validReqs)
		if err != nil {
			return errToolResult("review_context: hunks fetch failed: " + err.Error())
		}
	}

	files := make([]reviewEvidenceFile, 0, len(slice))
	var lastGood toolCallResult
	for i, w := range slice {
		var ef reviewEvidenceFile
		reqIdx := reqIdxBySlice[i]
		if reqIdx < 0 {
			ef = reviewEvidenceFile{
				Path:      w.Path,
				Ref:       res.Snapshot.VerifiedCommit,
				StartLine: w.StartLine,
				EndLine:   w.EndLine,
				Status:    "unavailable",
				Reason:    "unsupported exact-source path",
			}
		} else if reqIdx < len(batch.Files) {
			item := batch.Files[reqIdx]
			if item.Status == "indexed" && item.Error == "" && verifyExactSourceItem(validReqs[reqIdx], item) {
				ef = reviewEvidenceFile{
					Path:       item.Path,
					Ref:        res.Snapshot.VerifiedCommit,
					StartLine:  item.StartLine,
					EndLine:    item.EndLine,
					TotalLines: item.TotalLines,
					Content:    item.Content,
					Status:     "indexed",
				}
			} else {
				reason := item.Error
				if reason == "" {
					reason = item.SkipReason
				}
				if reason == "" {
					reason = "source unavailable"
				}
				ef = reviewEvidenceFile{
					Path:      w.Path,
					Ref:       res.Snapshot.VerifiedCommit,
					StartLine: w.StartLine,
					EndLine:   w.EndLine,
					Status:    "unavailable",
					Reason:    reason,
				}
			}
		} else {
			ef = reviewEvidenceFile{
				Path:      w.Path,
				Ref:       res.Snapshot.VerifiedCommit,
				StartLine: w.StartLine,
				EndLine:   w.EndLine,
				Status:    "unavailable",
				Reason:    "source unavailable",
			}
		}

		candidateFiles := append(files, ef)
		nextOff := start + len(candidateFiles)
		page := reviewHunksPage{
			Repo:         res.Repo,
			View:         "hunks",
			BaseRef:      res.Snapshot.BaseCommit,
			HeadRef:      res.Snapshot.VerifiedCommit,
			Snapshot:     res.Snapshot,
			Offset:       start,
			TotalWindows: total,
			Files:        candidateFiles,
		}
		if nextOff < total {
			page.NextOffset = nextOff
			page.PageToken = digest
			page.Truncated = true
			page.TruncationReason = "page_budget"
		}
		rendered := jsonToolResult(page)
		if len(rendered.Content) > 0 && len(rendered.Content[0].Text) <= reviewPageLimit {
			files = candidateFiles
			lastGood = rendered
			continue
		}
		if lastGood.Content != nil {
			return lastGood
		}
		// Single window exceeds 16 KiB: truncate content cleanly so the caller still gets
		// progress and knows to inspect via get_file_context with a narrower range.
		ef.Content = ""
		ef.Status = "unavailable"
		ef.Truncated = true
		ef.Reason = "window exceeds 16 KiB page budget; fetch narrower range via get_file_context"
		page.Files = []reviewEvidenceFile{ef}
		fb := jsonToolResult(page)
		if !fb.IsError && len(fb.Content) > 0 && len(fb.Content[0].Text) > reviewPageLimit {
			return errToolResult("review_context: hunks window metadata exceeds 16 KiB page budget; use get_file_context with a narrower range")
		}
		return fb
	}
	if lastGood.Content != nil {
		return lastGood
	}
	return errToolResult("review_context: hunks page could not fit within page budget")
}
