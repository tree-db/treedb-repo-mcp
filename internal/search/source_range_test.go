package search

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExactSourceDoesNotCertifyStitchedGap(t *testing.T) {
	chunks := []FileChunkView{
		{StartLine: 1, EndLine: 1, Body: "one\nunverified"},
		{StartLine: 3, EndLine: 3, Body: "three"},
	}
	req := FileContextRequest{StartLine: 1, EndLine: 3}
	legacy := buildFileContextItem("source.go", 3, req, chunks)
	if legacy.Error != "" || strings.Count(legacy.Content, "\n") != 2 {
		t.Fatalf("fixture must look like a complete range after legacy stitching: %+v", legacy)
	}

	// If the source blob is missing, never substitute the stitched range.
	req.ExactSource = true
	files := []FileContextItem{{Path: "source.go", Status: "indexed", sourceNeedsBlob: true}}
	fillExactSourceRanges(t.Context(), t.TempDir(), strings.Repeat("a", 40), []FileContextRequest{req}, files)
	if got := files[0]; got.Error == "" || got.StartLine != 0 || got.EndLine != 0 || got.Content != "" {
		t.Fatalf("unavailable source must be an error without coverage: %+v", got)
	}
}

func TestExactSourceLiteralPathsAndBatchBudget(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if _, err := gitRunStdout(t.Context(), repo, nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("init")
	sources := map[string]string{" src/ok.go": "want", "src/ok.go": "other", "a.go": "1234", "b.go": "1234", "c.go": "5678", "big.go": "123456"}
	if runtime.GOOS != "windows" {
		sources[":note.go"] = "note"
	}
	for name, body := range sources {
		path := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "-m", "fixture")
	fromDir := readExactSourceBlobs(t.Context(), filepath.Join(repo, " src"), "HEAD", []string{"ok.go"}, 10)
	if fromDir["ok.go"].data != "want" {
		t.Fatalf("wrong sibling: %v", fromDir)
	}
	if runtime.GOOS != "windows" {
		literal := readExactSourceBlobs(t.Context(), repo, "HEAD", []string{":note.go"}, 10)
		if literal[":note.go"].data != "note" {
			t.Fatalf("pathspec interpreted: %v", literal)
		}
	}
	paths := []string{"big.go", "a.go", "b.go", "c.go"}
	got := readExactSourceBlobs(t.Context(), repo, "HEAD", paths, 5)
	if !got["big.go"].oversized || got["a.go"].data != "1234" || got["b.go"].data != "1234" || !got["c.go"].deferred {
		t.Fatalf("expected shared blob and deferred tail: %v", got)
	}
	tail := readExactSourceBlobs(t.Context(), repo, "HEAD", paths[3:], 5)
	if tail["c.go"].data != "5678" {
		t.Fatalf("resume failed: %v", tail)
	}
}

func TestExactSourceRepeatedLongLineAllocations(t *testing.T) {
	line := strings.Repeat("a", 128<<10)
	blobs := map[string]exactSourceBlob{"x.go": prepareExactSource([]byte(line))}
	reqs := make([]FileContextRequest, MaxFileContextBatch)
	files := make([]FileContextItem, len(reqs))
	for i := range reqs {
		reqs[i] = FileContextRequest{Path: "x.go", StartLine: 1, EndLine: 1, ExactSource: true}
	}
	allocs := testing.AllocsPerRun(10, func() {
		for i := range files {
			files[i] = FileContextItem{Path: "x.go", sourceNeedsBlob: true}
		}
		applyExactSourceRanges(reqs, files, blobs)
	})
	for _, item := range files {
		if item.Content != line || item.EndLine != 1 {
			t.Fatal("lost line")
		}
	}
	t.Logf("range allocations for %d copies of %d-byte line: %.1f", len(reqs), len(line), allocs)
	if allocs > 1 {
		t.Fatalf("range copies per call: %.1f", allocs)
	}
}
