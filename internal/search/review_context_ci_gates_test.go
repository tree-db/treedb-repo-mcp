package search_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestReviewContext_IncludesCIGates(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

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

	writeFile("go.mod", "module example.com/citest\n\ngo 1.26\n")
	writeFile("pkg/app/app.go", `package app

func Compute(x int) int {
	return x + 1
}
`)
	writeFile("pkg/caller/caller.go", `package caller

import "example.com/citest/pkg/app"

func Run() int {
	return app.Compute(42)
}
`)
	writeFile(".github/workflows/ci.yml", `name: CI
on:
  pull_request:
  push:
    branches: [main]
jobs:
  test:
    steps:
      - run: go vet ./...
      - run: go test -short ./...
`)
	writeFile(".github/workflows/formal-and-durability-nightly.yml", `name: Nightly
on:
  schedule:
    - cron: '0 6 * * *'
jobs:
  durability:
    steps:
      - run: go test -race ./...
`)
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	cfg := config.Config{
		RepoDir:       repoDir,
		DataDir:       filepath.Join(tmp, "db"),
		DisableGitHub: true,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	writeFile("pkg/app/app.go", `package app

func Compute(x int) int {
	return x * 2
}
`)
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "modify Compute")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	if resp.CIGates == nil {
		t.Fatalf("expected non-nil resp.CIGates")
	}
	if len(resp.CIGates.Workflows) != 2 {
		t.Fatalf("expected 2 workflows in ci_gates, got %+v", resp.CIGates.Workflows)
	}
	var sawCI, sawNightly bool
	for _, wf := range resp.CIGates.Workflows {
		switch wf.WorkflowPath {
		case ".github/workflows/ci.yml":
			sawCI = true
			if !wf.PRGated || wf.NightlyOrManualOnly || !slices.Contains(wf.Commands, "go vet ./...") {
				t.Fatalf("unexpected ci.yml in ci_gates: %+v", wf)
			}
		case ".github/workflows/formal-and-durability-nightly.yml":
			sawNightly = true
			if wf.PRGated || !wf.NightlyOrManualOnly || !slices.Contains(wf.Commands, "go test -race ./...") {
				t.Fatalf("unexpected nightly in ci_gates: %+v", wf)
			}
		}
	}
	if !sawCI || !sawNightly {
		t.Fatalf("missing workflows: sawCI=%v sawNightly=%v", sawCI, sawNightly)
	}

	// Verify JSON contains "ci_gates".
	rawWithGates, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(rawWithGates), `"ci_gates"`) {
		t.Fatalf("expected ci_gates in JSON output: %s", string(rawWithGates))
	}

	// Verify #537 and #538 fields remain intact.
	if resp.TestCoverage == nil {
		t.Fatalf("expected #538 TestCoverage to be populated alongside CIGates")
	}
	var sawPublicAPI bool
	for _, sym := range resp.ChangedSymbols {
		if sym.Name == "Compute" && sym.IsPublicAPI {
			sawPublicAPI = true
		}
	}
	if !sawPublicAPI {
		t.Fatalf("expected #537 IsPublicAPI=true on Compute, got %+v", resp.ChangedSymbols)
	}

	// Verify omission when ci_topology is absent.
	if err := st.DeleteCITopology(); err != nil {
		t.Fatalf("DeleteCITopology: %v", err)
	}
	respEmpty, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext empty ci_gates: %v", err)
	}
	if respEmpty.CIGates != nil {
		t.Fatalf("expected nil CIGates when absent, got %+v", respEmpty.CIGates)
	}
	rawWithoutGates, err := json.Marshal(respEmpty)
	if err != nil {
		t.Fatalf("json.Marshal empty: %v", err)
	}
	if strings.Contains(string(rawWithoutGates), `"ci_gates"`) {
		t.Fatalf("expected ci_gates omitted from JSON when empty: %s", string(rawWithoutGates))
	}
}
