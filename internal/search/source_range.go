package search

import (
	"bytes"
	"context"
	"strings"
	"unicode/utf8"
)

func fillExactSourceRanges(ctx context.Context, repoDir string, sha string, reqs []FileContextRequest, files []FileContextItem) {
	var paths []string
	for _, item := range files {
		if item.sourceNeedsBlob {
			paths = append(paths, item.Path)
		}
	}
	if len(paths) == 0 {
		return
	}
	blobs := readExactSourceBlobs(ctx, repoDir, sha, paths, defaultMaxOverlayTotalBytes)
	applyExactSourceRanges(reqs, files, blobs)
}

func applyExactSourceRanges(reqs []FileContextRequest, files []FileContextItem, blobs map[string]exactSourceBlob) {
	for i := range files {
		item := &files[i]
		if !item.sourceNeedsBlob {
			continue
		}
		item.sourceNeedsBlob = false
		blob := blobs[item.Path]
		if blob.deferred {
			item.SourceDeferred = true
			item.Error = "source batch budget exhausted; resume at this path"
			continue
		}
		if blob.oversized {
			item.Error = "source blob exceeds the per-page read budget"
			continue
		}
		source := blob.data
		if blob.invalid {
			item.Error = "pinned source is not valid UTF-8"
			continue
		}
		if blob.lines == 0 {
			item.Error = "could not verify whole source lines from the commit blob; try a narrower path batch"
			continue
		}
		item.TotalLines = blob.lines
		req := reqs[i]
		if req.StartLine > item.TotalLines {
			item.Error = "source range starts beyond EOF"
			continue
		}
		item.StartLine = req.StartLine
		item.EndLine = min(req.EndLine, item.TotalLines)
		for line := 1; line < item.StartLine; line++ {
			source = source[strings.IndexByte(source, '\n')+1:]
		}
		end := 0
		for line := item.StartLine; line < item.EndLine; line++ {
			end += strings.IndexByte(source[end:], '\n') + 1
		}
		if n := strings.IndexByte(source[end:], '\n'); n >= 0 {
			end += n
		} else {
			end = len(source)
		}
		item.Content = source[:end]
	}
}

type exactSourceBlob struct {
	data                string
	lines               int
	invalid             bool
	deferred, oversized bool
}

// Share a single immutable backing string by Git object ID, including
// identical content reached via different paths. A range is just a slice.
func prepareExactSource(data []byte) exactSourceBlob {
	if len(data) == 0 {
		return exactSourceBlob{}
	}
	if !utf8.Valid(data) {
		return exactSourceBlob{invalid: true}
	}
	text := string(bytes.TrimSuffix(data, []byte{'\n'}))
	return exactSourceBlob{data: text, lines: strings.Count(text, "\n") + 1}
}

func readExactSourceBlobs(ctx context.Context, repoDir, sha string, paths []string, budget int64) map[string]exactSourceBlob {
	prefix, err := gitRepoSubdirPrefix(ctx, repoDir)
	if err != nil {
		return nil
	}
	oidsByPath, err := gitBatchListBlobOIDsAtCommit(ctx, repoDir, prefix, sha, paths)
	if err != nil || len(oidsByPath) == 0 {
		return nil
	}
	oids := make([]string, 0, len(oidsByPath))
	for _, path := range paths {
		if oid := oidsByPath[path]; oid != "" {
			oids = append(oids, oid)
		}
	}
	sizes, err := gitBatchCheckBlobSizes(ctx, repoDir, oids)
	if err != nil {
		return nil
	}
	// Admit a prefix in request order. A blob that cannot fit even on an
	// empty page is a terminal path error, so it cannot stall the cursor.
	byPath := make(map[string]exactSourceBlob, len(paths))
	selected := make(map[string]bool, len(sizes))
	remaining := budget
	oids = oids[:0]
	for _, path := range paths {
		oid := oidsByPath[path]
		size, ok := sizes[oid]
		if !ok || selected[oid] {
			continue
		}
		if size > budget {
			byPath[path] = exactSourceBlob{oversized: true}
			continue
		}
		if size > remaining {
			byPath[path] = exactSourceBlob{deferred: true}
			break
		}
		remaining -= size
		selected[oid] = true
		oids = append(oids, oid)
	}
	if len(oids) == 0 {
		return byPath
	}
	blobs, err := gitBatchReadBlobsByOID(ctx, repoDir, oids)
	if err != nil {
		return byPath
	}
	prepared := make(map[string]exactSourceBlob, len(blobs))
	for oid, data := range blobs {
		prepared[oid] = prepareExactSource(data)
	}
	for path, oid := range oidsByPath {
		if blob, ok := prepared[oid]; ok {
			byPath[path] = blob
		}
	}
	return byPath
}
