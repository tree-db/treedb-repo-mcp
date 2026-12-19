package mcpserver_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestHandleReviewContext_SurfacesTouchedInvariants(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runReviewGit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("engine.go", `package app

func ComputeTotal(a int) int {
	return a + 1
}
`)
	writeFile("caller.go", `package app

func HandleRequest(v int) int {
	return ComputeTotal(v)
}
`)
	writeFile("clean.go", `package app

func CleanHelper() int {
	return 7
}
`)
	writeFile("anchors.go", `package app

func AnchorDocOnly() {}
`)
	writeFile("caller_anchors.go", `package app

func CallerDocOnly() {}
`)
	runReviewGit(t, repoDir, "add", ".")
	runReviewGit(t, repoDir, "commit", "-m", "base")
	baseSHA := runReviewGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	srv := mcpserver.New(st, nil)

	// Retain a symbol-anchored invariant via MCP memory_retain (verifies invariant_class JSON decode too).
	rawRetain, isErr := callMCPToolRaw(t, srv, "memory_retain", map[string]any{
		"kind":              "invariant",
		"invariant_class":   "failure_containment",
		"title":             "ComputeTotal symbol-only invariant",
		"body":              "ComputeTotal must never panic on negative inputs.",
		"linked_paths":      []string{"anchors.go"}, // NOT in changed_files
		"linked_symbols":    []string{"ComputeTotal"},
		"linked_commit_sha": baseSHA,
	})
	if isErr {
		t.Fatalf("memory_retain symbol invariant error: %s", rawRetain)
	}

	// Retain a caller-anchored invariant linked to an unrelated doc file.
	memSvc := memory.NewService(st)
	if _, err := memSvc.Retain(ctx, memory.RetainInput{
		Kind:            "invariant",
		InvariantClass:  "liveness",
		Title:           "HandleRequest caller-only invariant",
		Body:            "HandleRequest must bound retry duration.",
		LinkedPaths:     []string{"caller_anchors.go"}, // NOT in changed_files or caller.go
		LinkedSymbols:   []string{"HandleRequest"},
		LinkedCommitSHA: baseSHA,
	}); err != nil {
		t.Fatalf("Retain caller invariant: %v", err)
	}

	// Retain a path-anchored invariant directly on engine.go (will drift at headSHA).
	if _, err := memSvc.Retain(ctx, memory.RetainInput{
		Kind:            "invariant",
		InvariantClass:  "durability",
		Title:           "Engine path invariant",
		Body:            "Engine state updates must stay idempotent.",
		LinkedPaths:     []string{"engine.go"},
		LinkedCommitSHA: baseSHA,
	}); err != nil {
		t.Fatalf("Retain path invariant: %v", err)
	}

	// Commit PR changing ComputeTotal in engine.go.
	runReviewGit(t, repoDir, "checkout", "-b", "feat/inv")
	writeFile("engine.go", `package app

func ComputeTotal(a int) int {
	return a + 2
}
`)
	runReviewGit(t, repoDir, "add", "engine.go")
	runReviewGit(t, repoDir, "commit", "-m", "update ComputeTotal")
	headSHA := runReviewGit(t, repoDir, "rev-parse", "HEAD")

	// Commit a clean unrelated PR changing only clean.go.
	runReviewGit(t, repoDir, "checkout", "main")
	runReviewGit(t, repoDir, "checkout", "-b", "feat/clean")
	writeFile("clean.go", `package app

func CleanHelper() int {
	return 8
}
`)
	runReviewGit(t, repoDir, "add", "clean.go")
	runReviewGit(t, repoDir, "commit", "-m", "touch clean.go")
	cleanHeadSHA := runReviewGit(t, repoDir, "rev-parse", "HEAD")
	runReviewGit(t, repoDir, "checkout", "main")

	// 1. Touching ComputeTotal surfaces path, symbol, and 1-hop caller invariants.
	txt, isErr := callMCPToolRaw(t, srv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("review_context error: %s", txt)
	}
	var rc search.ReviewContextResponse
	if err := json.Unmarshal([]byte(txt), &rc); err != nil {
		t.Fatalf("unmarshal review_context: %v\nraw=%s", err, txt)
	}
	byTitle := make(map[string]search.ReviewMemorySummary, len(rc.Memories))
	for _, m := range rc.Memories {
		byTitle[m.Title] = m
	}
	for _, want := range []string{
		"Engine path invariant",
		"ComputeTotal symbol-only invariant",
		"HandleRequest caller-only invariant",
	} {
		if _, ok := byTitle[want]; !ok {
			t.Fatalf("missing expected invariant %q in review_context memories: %+v", want, rc.Memories)
		}
	}
	pathMem := byTitle["Engine path invariant"]
	if !pathMem.StaleCodeWarning || !strings.Contains(pathMem.StaleCodeReason, memory.StaleCodePrefix) {
		t.Fatalf("expected [STALE CODE] drift warning on path invariant, got %+v", pathMem)
	}

	// 2. Clean PR returns 0 memories (no bloat).
	cleanTxt, isErr := callMCPToolRaw(t, srv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      cleanHeadSHA,
	})
	if isErr {
		t.Fatalf("clean review_context error: %s", cleanTxt)
	}
	var cleanRC search.ReviewContextResponse
	if err := json.Unmarshal([]byte(cleanTxt), &cleanRC); err != nil {
		t.Fatalf("unmarshal clean review_context: %v", err)
	}
	if len(cleanRC.Memories) != 0 {
		t.Fatalf("expected 0 memories on clean PR, got %+v", cleanRC.Memories)
	}
}
