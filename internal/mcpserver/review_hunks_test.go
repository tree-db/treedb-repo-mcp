package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestBuildReviewHunkWindows_CoalescesAndOrdersProdBeforeTests(t *testing.T) {
	changed := []search.ChangedFileSummary{
		{
			Path:   "pkg/foo_test.go",
			Status: "M",
			Hunks:  []search.DiffHunkRange{{StartLine: 10, EndLine: 15}},
		},
		{
			Path:   "pkg/deleted.go",
			Status: "D",
			Hunks:  []search.DiffHunkRange{{StartLine: 1, EndLine: 20}},
		},
		{
			Path:   "pkg/alpha.go",
			Status: "M",
			Hunks: []search.DiffHunkRange{
				{StartLine: 10, EndLine: 15},
				{StartLine: 25, EndLine: 30}, // within 15-line coalesce gap of 15+5=20
				{StartLine: 200, EndLine: 210},
			},
		},
		{
			Path:   "docs/spec.pdf",
			Status: "M",
			Hunks:  []search.DiffHunkRange{{StartLine: 1, EndLine: 5}},
		},
	}

	wins := buildReviewHunkWindows(changed)
	if len(wins) != 3 {
		t.Fatalf("expected 3 windows (2 prod coalesced + 1 test), got %d: %+v", len(wins), wins)
	}
	if wins[0].Path != "pkg/alpha.go" || wins[0].StartLine != 5 || wins[0].EndLine != 35 {
		t.Fatalf("wins[0] = %+v, want pkg/alpha.go:5-35", wins[0])
	}
	if wins[1].Path != "pkg/alpha.go" || wins[1].StartLine != 195 || wins[1].EndLine != 215 {
		t.Fatalf("wins[1] = %+v, want pkg/alpha.go:195-215", wins[1])
	}
	if wins[2].Path != "pkg/foo_test.go" || !wins[2].IsTest || wins[2].StartLine != 5 || wins[2].EndLine != 20 {
		t.Fatalf("wins[2] = %+v, want pkg/foo_test.go:5-20 (IsTest=true)", wins[2])
	}
}

func TestBuildReviewHunkWindows_SplitsLongHunkIntoConsecutiveWindows(t *testing.T) {
	changed := []search.ChangedFileSummary{
		{
			Path:   "pkg/new_large.go",
			Status: "A",
			Hunks:  []search.DiffHunkRange{{StartLine: 1, EndLine: 258}},
		},
	}
	wins := buildReviewHunkWindows(changed)
	if len(wins) != 3 {
		t.Fatalf("expected 3 windows covering 1..263, got %d: %+v", len(wins), wins)
	}
	if wins[0].StartLine != 1 || wins[0].EndLine != 120 {
		t.Fatalf("wins[0] = %+v, want 1..120", wins[0])
	}
	if wins[1].StartLine != 121 || wins[1].EndLine != 240 {
		t.Fatalf("wins[1] = %+v, want 121..240", wins[1])
	}
	if wins[2].StartLine != 241 || wins[2].EndLine != 263 {
		t.Fatalf("wins[2] = %+v, want 241..263", wins[2])
	}
}

func TestBuildReviewHunkWindows_OverlapTrimDoesNotSkipLines(t *testing.T) {
	files := []search.ChangedFileSummary{
		{
			Path:   "pkg/overlap.go",
			Status: "M",
			Hunks: []search.DiffHunkRange{
				{StartLine: 1, EndLine: 115},
				{StartLine: 120, EndLine: 300},
			},
		},
	}
	wins := buildReviewHunkWindows(files)
	if len(wins) != 3 {
		t.Fatalf("expected 3 contiguous windows, got %d: %+v", len(wins), wins)
	}
	want := [][2]int{{1, 120}, {121, 240}, {241, 305}}
	for i, w := range want {
		if wins[i].StartLine != w[0] || wins[i].EndLine != w[1] {
			t.Fatalf("window[%d] = %d-%d, want %d-%d", i, wins[i].StartLine, wins[i].EndLine, w[0], w[1])
		}
	}
}

func TestHandleReviewContext_HunksPaginationBoundsAndUnsupportedPaths(t *testing.T) {
	if isCanonicalExactSourcePath(" leading.go") || isCanonicalExactSourcePath("dir\\file.go") || isCanonicalExactSourcePath("../escape.go") {
		t.Fatalf("expected non-canonical paths to be rejected")
	}
	if !isCanonicalExactSourcePath("pkg/valid.go") {
		t.Fatalf("expected canonical path to be accepted")
	}

	repoDir := t.TempDir()
	runEvidenceGit(t, repoDir, "init")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	writeFile("pkg/a.go", "package pkg\nfunc A() int { return 1 }\n")
	writeFile("pkg/b.go", "package pkg\nfunc B() int { return 1 }\n")
	writeFile("pkg/c.go", "package pkg\nfunc C() int { return 1 }\n")
	runEvidenceGit(t, repoDir, "add", ".")
	runEvidenceGit(t, repoDir, "commit", "-m", "base")
	baseSHA := runEvidenceGit(t, repoDir, "rev-parse", "HEAD")

	// Make 3 changed files whose combined source exceeds 16 KiB so pagination is forced,
	// plus one leading-space filename that must be isolated as unavailable without failing the batch.
	pad := strings.Repeat("x", 180)
	makeBig := func(name string) string {
		var sb strings.Builder
		sb.WriteString("package pkg\n")
		for i := 0; i < 45; i++ {
			sb.WriteString(fmt.Sprintf("// %s line %02d %s\n", name, i, pad))
		}
		sb.WriteString(fmt.Sprintf("func %s() int { return 2 }\n", name))
		return sb.String()
	}
	writeFile("pkg/a.go", makeBig("A"))
	writeFile("pkg/b.go", makeBig("B"))
	writeFile("pkg/c.go", makeBig("C"))
	writeFile(" leading.go", "package pkg\nfunc Weird() int { return 3 }\n")
	runEvidenceGit(t, repoDir, "add", ".")
	runEvidenceGit(t, repoDir, "commit", "-m", "head")
	headSHA := runEvidenceGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DisableGitHub = true
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	srv := New(st, nil)

	seen := map[string]int{}
	offset := 0
	pageToken := ""
	pages := 0
	for {
		args := map[string]any{
			"view":     "hunks",
			"base_ref": baseSHA,
			"ref":      headSHA,
			"offset":   offset,
		}
		if pageToken != "" {
			args["page_token"] = pageToken
		}
		text, isErr := callEvidenceTool(t, srv, "review_context", args)
		if isErr {
			t.Fatalf("page %d (offset=%d) returned error: %s", pages, offset, text)
		}
		if len(text) > 16384 {
			t.Fatalf("page %d exceeded %d bytes: got %d", pages, 16384, len(text))
		}
		var page reviewHunksPage
		if err := json.Unmarshal([]byte(text), &page); err != nil {
			t.Fatalf("unmarshal page %d: %v", pages, err)
		}
		if len(page.Files) == 0 {
			t.Fatalf("page %d returned zero files", pages)
		}
		for _, f := range page.Files {
			seen[f.Path]++
			if f.Path == " leading.go" {
				if f.Status != "unavailable" {
					t.Fatalf("expected leading-space path to be unavailable, got %+v", f)
				}
			} else if f.Status != "indexed" || f.Content == "" {
				t.Fatalf("expected valid path %s to be indexed with content, got %+v", f.Path, f)
			}
		}
		pages++
		if !page.Truncated || page.NextOffset == 0 {
			break
		}
		if page.PageToken == "" {
			t.Fatalf("expected non-empty page_token on truncated page %d", pages)
		}
		// Tampered token must fail closed.
		if pages == 1 {
			badText, badErr := callEvidenceTool(t, srv, "review_context", map[string]any{
				"view":       "hunks",
				"base_ref":   baseSHA,
				"ref":        headSHA,
				"offset":     page.NextOffset,
				"page_token": "deadbeef",
			})
			if !badErr || !strings.Contains(badText, "result or query changed") {
				t.Fatalf("expected tampered token rejection, got err=%v text=%q", badErr, badText)
			}
		}
		offset = page.NextOffset
		pageToken = page.PageToken
	}

	if pages < 2 {
		t.Fatalf("expected multi-page pagination (>1 page), got %d", pages)
	}
	for _, wantPath := range []string{"pkg/a.go", "pkg/b.go", "pkg/c.go", " leading.go"} {
		if seen[wantPath] != 1 {
			t.Fatalf("path %q seen %d times across %d pages, want 1", wantPath, seen[wantPath], pages)
		}
	}
}

func TestHandleReviewContext_HunksSingleWindowExceedsPageBudgetFallback(t *testing.T) {
	repoDir := t.TempDir()
	runEvidenceGit(t, repoDir, "init")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	writeFile("pkg/huge.go", "package pkg\nfunc Huge() {}\n")
	writeFile("pkg/tail.go", "package pkg\nfunc Tail() int { return 1 }\n")
	runEvidenceGit(t, repoDir, "add", ".")
	runEvidenceGit(t, repoDir, "commit", "-m", "base")
	baseSHA := runEvidenceGit(t, repoDir, "rev-parse", "HEAD")

	// Single 5-line hunk with >20 KiB on one line triggers single-window >16 KiB fallback.
	writeFile("pkg/huge.go", "package pkg\nvar Big = `"+strings.Repeat("a", 20_000)+"`\n")
	writeFile("pkg/tail.go", "package pkg\nfunc Tail() int { return 2 }\n")
	runEvidenceGit(t, repoDir, "add", ".")
	runEvidenceGit(t, repoDir, "commit", "-m", "head")
	headSHA := runEvidenceGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DisableGitHub = true
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	srv := New(st, nil)

	text1, isErr := callEvidenceTool(t, srv, "review_context", map[string]any{
		"view":     "hunks",
		"base_ref": baseSHA,
		"ref":      headSHA,
		"offset":   0,
	})
	if isErr {
		t.Fatalf("page 1 error: %s", text1)
	}
	if len(text1) > reviewPageLimit {
		t.Fatalf("fallback page exceeded 16 KiB: %d", len(text1))
	}
	var p1 reviewHunksPage
	if err := json.Unmarshal([]byte(text1), &p1); err != nil {
		t.Fatalf("unmarshal p1: %v", err)
	}
	if len(p1.Files) != 1 || p1.Files[0].Path != "pkg/huge.go" || p1.Files[0].Status != "unavailable" || !p1.Files[0].Truncated {
		t.Fatalf("expected truncated unavailable fallback for pkg/huge.go, got %+v", p1.Files)
	}
	if p1.NextOffset != 1 || p1.PageToken == "" {
		t.Fatalf("expected continuation to offset 1, got next=%d token=%q", p1.NextOffset, p1.PageToken)
	}

	text2, isErr := callEvidenceTool(t, srv, "review_context", map[string]any{
		"view":       "hunks",
		"base_ref":   baseSHA,
		"ref":        headSHA,
		"offset":     p1.NextOffset,
		"page_token": p1.PageToken,
	})
	if isErr {
		t.Fatalf("page 2 error: %s", text2)
	}
	var p2 reviewHunksPage
	if err := json.Unmarshal([]byte(text2), &p2); err != nil {
		t.Fatalf("unmarshal p2: %v", err)
	}
	if len(p2.Files) != 1 || p2.Files[0].Path != "pkg/tail.go" || p2.Files[0].Status != "indexed" {
		t.Fatalf("expected indexed pkg/tail.go on page 2, got %+v", p2.Files)
	}
}
