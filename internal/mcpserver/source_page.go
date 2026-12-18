package mcpserver

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	minSourcePageBytes = 4096
	maxSourcePageBytes = 16384
	// Byte-bounded pages can fill more of the budget than legacy 121-line
	// reads. Bound lookahead per path even when the client asks for all lines.
	maxSourcePageLineDelta = 511
)

type sourcePagePosition struct {
	PathIndex int `json:"path_index"`
	StartLine int `json:"start_line"`
}

type sourcePage struct {
	search.BatchFileContextResponse
	Next *sourcePagePosition `json:"next,omitempty"`
}

func (s *Server) readSourcePage(ctx context.Context, params getFileContextParams) toolCallResult {
	maxBytes := *params.MaxBytes
	if maxBytes < minSourcePageBytes || maxBytes > maxSourcePageBytes {
		return errToolResult(fmt.Sprintf("max_bytes must be an integer from %d to %d", minSourcePageBytes, maxSourcePageBytes))
	}
	ref := strings.TrimSpace(params.Ref)
	if !isReviewSHA(ref) {
		return errToolResult("max_bytes requires ref to be a full commit SHA")
	}
	if params.ChunkOrdinal != nil || params.Full || params.Outline || params.IncludeImage || params.StartPage != 0 || params.EndPage != 0 {
		return errToolResult("max_bytes cannot be combined with chunk_ordinal, full, outline, include_image, start_page, or end_page")
	}
	paths := params.Paths
	if len(paths) == 0 {
		paths = []fileContextPathArg{{Path: params.Path, StartLine: params.StartLine, EndLine: params.EndLine}}
	} else if params.StartLine != 0 || params.EndLine != 0 {
		return errToolResult("max_bytes with paths requires start_line and end_line on each item")
	}
	if len(paths) > search.MaxFileContextBatch {
		return errToolResult(fmt.Sprintf("paths exceeds maximum batch size of %d", search.MaxFileContextBatch))
	}

	reqs := make([]search.FileContextRequest, len(paths))
	for i, path := range paths {
		if path.ChunkOrdinal != nil || path.Full {
			return errToolResult(fmt.Sprintf("max_bytes cannot be combined with chunk_ordinal or full on path index %d", i))
		}
		if strings.TrimSpace(path.Path) == "" || path.StartLine < 1 || path.EndLine < path.StartLine {
			return errToolResult(fmt.Sprintf("max_bytes requires a path and explicit 1-based start_line <= end_line at path index %d", i))
		}
		if isSourcePageDocExt(path.Path) {
			return errToolResult(fmt.Sprintf("max_bytes requires source text at path index %d; use document context for this path", i))
		}
		reqs[i] = search.FileContextRequest{
			Path:        path.Path,
			StartLine:   path.StartLine,
			EndLine:     path.StartLine + min(path.EndLine-path.StartLine, maxSourcePageLineDelta),
			ExactSource: true,
		}
	}

	target, err := s.resolveOneTarget(params.Repo)
	if err != nil {
		return errToolResult(err.Error())
	}
	if target.Engine == nil {
		return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
	}
	for i, path := range paths {
		if target.Engine.HasDocOutline(path.Path) {
			return errToolResult(fmt.Sprintf("max_bytes requires source text at path index %d; use document context for this path", i))
		}
	}
	batch, err := fetchExactSourceBatch(ctx, target.Engine, ref, reqs)
	if err != nil {
		return errToolResult(err.Error())
	}
	if target.Name != "" && (s.multiMode || batch.Repo == "") {
		batch.Repo = target.Name
	}
	return packSourcePage(batch, paths, reqs, maxBytes)
}

func packSourcePage(batch search.BatchFileContextResponse, paths []fileContextPathArg, reqs []search.FileContextRequest, maxBytes int) toolCallResult {
	if len(batch.Files) != len(reqs) || len(paths) != len(reqs) {
		return errToolResult("get_file_context returned a mismatched batch")
	}
	page := sourcePage{BatchFileContextResponse: batch}
	page.Files = make([]search.FileContextItem, 0, len(batch.Files))
	var lastGood toolCallResult
	for i, item := range batch.Files {
		if item.Path != paths[i].Path {
			return errToolResult(fmt.Sprintf("get_file_context returned a different path at index %d", i))
		}
		if item.SourceDeferred && lastGood.Content != nil {
			return lastGood
		}
		req := reqs[i]
		item.ChunkOrdinal = nil
		hasLines := item.Status == "indexed" && item.Error == ""
		if hasLines && !verifyExactSourceItem(req, item) {
			return errToolResult(fmt.Sprintf("get_file_context could not verify complete source lines at path index %d, start_line %d", i, req.StartLine))
		}

		page.Files = append(page.Files, item)
		page.Next = nil
		samePath := hasLines && item.EndLine < min(paths[i].EndLine, item.TotalLines)
		if samePath {
			page.Next = &sourcePagePosition{PathIndex: i, StartLine: item.EndLine + 1}
		} else if i+1 < len(reqs) {
			page.Next = &sourcePagePosition{PathIndex: i + 1, StartLine: reqs[i+1].StartLine}
		}
		// Raw content can give a lower bound. Always measure encoded bytes for a fit.
		if len(item.Content) <= maxBytes {
			candidate := jsonToolResult(page)
			if candidate.IsError {
				return candidate
			}
			if len(candidate.Content[0].Text) <= maxBytes {
				lastGood = candidate
				if samePath {
					return lastGood
				}
				continue
			}
		}

		if hasLines && item.EndLine > item.StartLine {
			// Every shorter prefix still resumes at this path. Encoded lengths grow
			// monotonically as lines and their separators are appended.
			// JSON escaping cannot shorten the raw bytes. Only consider
			// complete line prefixes within the cap, without copying them.
			ends := make([]int, 0, min(maxSourcePageLineDelta, item.EndLine-item.StartLine))
			for pos := 0; pos < min(maxBytes, len(item.Content)); pos++ {
				if item.Content[pos] == '\n' {
					ends = append(ends, pos)
				}
			}
			for lo, hi := 1, len(ends); lo <= hi; {
				n := lo + (hi-lo)/2
				prefix := item
				prefix.EndLine = item.StartLine + (n - 1)
				prefix.Content = item.Content[:ends[n-1]]
				page.Files[i] = prefix
				page.Next = &sourcePagePosition{PathIndex: i, StartLine: prefix.EndLine + 1}
				candidate := jsonToolResult(page)
				if candidate.IsError {
					return candidate
				}
				if len(candidate.Content[0].Text) <= maxBytes {
					lastGood = candidate
					lo = n + 1
				} else {
					hi = n - 1
				}
			}
		}
		if lastGood.Content != nil {
			return lastGood
		}
		return errToolResult(fmt.Sprintf("max_bytes=%d cannot fit a complete result at path index %d, start_line %d; increase max_bytes up to %d or request that path and line without max_bytes", maxBytes, i, req.StartLine, maxSourcePageBytes))
	}
	return lastGood
}

func isSourcePageDocExt(path string) bool {
	switch strings.ToLower(filepath.Ext(filepath.Clean(strings.TrimSpace(path)))) {
	case ".pdf", ".docx", ".xlsx", ".pptx", ".epub":
		return true
	}
	return false
}

func fetchExactSourceBatch(ctx context.Context, engine *search.Engine, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
	batch, err := engine.GetFilesContextAtRef(ctx, reqs, ref)
	if err != nil {
		return search.BatchFileContextResponse{}, err
	}
	if batch.Snapshot == nil || batch.Snapshot.Drift == nil || *batch.Snapshot.Drift ||
		!strings.EqualFold(batch.Snapshot.VerifiedCommit, ref) {
		return search.BatchFileContextResponse{}, fmt.Errorf("get_file_context could not verify the requested source commit")
	}
	if len(batch.Files) != len(reqs) {
		return search.BatchFileContextResponse{}, fmt.Errorf("get_file_context returned a mismatched batch")
	}
	return batch, nil
}

func verifyExactSourceItem(req search.FileContextRequest, item search.FileContextItem) bool {
	return item.StartLine == req.StartLine &&
		item.EndLine >= item.StartLine &&
		item.EndLine == min(req.EndLine, item.TotalLines) &&
		strings.Count(item.Content, "\n") == item.EndLine-item.StartLine &&
		utf8.ValidString(item.Content)
}
