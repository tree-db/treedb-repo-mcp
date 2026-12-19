package ingest_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestParseCITopology_PRVsNightly(t *testing.T) {
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	files := []ingest.WorkflowFile{
		{
			Path: ".github/workflows/ci.yml",
			Content: []byte(`
name: CI
on:
  pull_request:
    branches: [main]
  push:
    branches: [main]
jobs:
  checks:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Lint and test
        run: |
          echo "go test -race should not be detected"
          go vet ./... && go test -short ./...
          go test \
            -race \
            ./internal/...
          go run ./cmd/repoguards
          GOOS=js GOARCH=wasm go build ./...
      - name: Polyglot tests
        run: |
          npm test
          cargo test --workspace
          pytest -q
`),
		},
		{
			Path: ".github/workflows/formal-and-durability-nightly.yml",
			Content: []byte(`
name: Formal and Durability Nightly
on:
  schedule:
    - cron: '0 6 * * *'
  workflow_dispatch:
jobs:
  durability:
    runs-on: ubuntu-latest
    steps:
      - name: Power loss certification
        run: |
          ./scripts/power_loss_certify.sh
          go test -race -count=1 ./durability/...
`),
		},
		{
			Path:    ".github/workflows/pr-target.yaml",
			Content: []byte("name: PR Target\non: [pull_request_target]\njobs:\n  t:\n    steps:\n      - run: make check\n"),
		},
		{
			Path:    ".github/workflows/push-only.yml",
			Content: []byte("name: Push Only\non: push\njobs:\n  t:\n    steps:\n      - run: go build ./...\n"),
		},
		{
			Path:    ".github/workflows/broken.yml",
			Content: []byte("name: Broken\non: [pull_request\njobs:\n"),
		},
		{
			Path:    ".github/workflows/nested/ignored.yml",
			Content: []byte("name: Nested\non: pull_request\n"),
		},
	}

	got := ingest.ParseCITopology(files, now)
	if got.UpdatedAtUnix != now.Unix() {
		t.Fatalf("UpdatedAtUnix=%d want %d", got.UpdatedAtUnix, now.Unix())
	}
	if len(got.Workflows) != 5 {
		t.Fatalf("got %d workflows (%+v), want 5 (nested/ignored.yml must be skipped)", len(got.Workflows), got.Workflows)
	}

	byPath := make(map[string]store.CIWorkflowSummary, len(got.Workflows))
	for _, wf := range got.Workflows {
		byPath[wf.WorkflowPath] = wf
	}

	ci, ok := byPath[".github/workflows/ci.yml"]
	if !ok {
		t.Fatalf("missing ci.yml")
	}
	if ci.Name != "CI" || !ci.PRGated || ci.NightlyOrManualOnly {
		t.Fatalf("unexpected ci.yml flags: %+v", ci)
	}
	if !slices.Equal(ci.Triggers, []string{"pull_request", "push"}) {
		t.Fatalf("ci.yml triggers=%v want [pull_request push]", ci.Triggers)
	}
	for _, wantCmd := range []string{
		"go vet ./...",
		"go test -short ./...",
		"go test -race ./internal/...",
		"go run ./cmd/repoguards",
		"GOOS=js GOARCH=wasm go build ./...",
		"npm test",
		"cargo test --workspace",
		"pytest -q",
	} {
		if !slices.Contains(ci.Commands, wantCmd) {
			t.Fatalf("ci.yml missing command %q; got %v", wantCmd, ci.Commands)
		}
	}
	for _, cmd := range ci.Commands {
		if strings.Contains(cmd, "echo ") {
			t.Fatalf("ci.yml falsely extracted echo line as command: %q", cmd)
		}
	}

	nightly, ok := byPath[".github/workflows/formal-and-durability-nightly.yml"]
	if !ok {
		t.Fatalf("missing nightly workflow")
	}
	if nightly.PRGated || !nightly.NightlyOrManualOnly {
		t.Fatalf("unexpected nightly flags: %+v", nightly)
	}
	if !slices.Equal(nightly.Triggers, []string{"schedule", "workflow_dispatch"}) {
		t.Fatalf("nightly triggers=%v want [schedule workflow_dispatch]", nightly.Triggers)
	}
	if !slices.Contains(nightly.Commands, "./scripts/power_loss_certify.sh") {
		t.Fatalf("nightly missing power_loss_certify command; got %v", nightly.Commands)
	}

	prTarget, ok := byPath[".github/workflows/pr-target.yaml"]
	if !ok || !prTarget.PRGated || prTarget.NightlyOrManualOnly {
		t.Fatalf("unexpected pr-target.yaml: ok=%v %+v", ok, prTarget)
	}

	pushOnly, ok := byPath[".github/workflows/push-only.yml"]
	if !ok || pushOnly.PRGated || pushOnly.NightlyOrManualOnly {
		t.Fatalf("unexpected push-only.yml: ok=%v %+v", ok, pushOnly)
	}

	broken, ok := byPath[".github/workflows/broken.yml"]
	if !ok {
		t.Fatalf("missing broken.yml fail-open entry")
	}
	if broken.ParseNote == "" {
		t.Fatalf("expected non-empty ParseNote for malformed broken.yml: %+v", broken)
	}
	if len(got.Warnings) == 0 {
		t.Fatalf("expected top-level Warnings for malformed broken.yml")
	}
}

func TestSyncRepo_UpdatesCITopology(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "db")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commitAll := func(msg string) {
		t.Helper()
		runGit("add", "-A")
		runGit("commit", "-m", msg)
	}

	runGit("init", "-b", "main")
	write("go.mod", "module example.com/demo\n\ngo 1.26\n")
	write("main.go", "package main\n\nfunc main() {}\n")
	write(".github/workflows/ci.yml", "name: CI\non:\n  pull_request:\njobs:\n  test:\n    steps:\n      - run: go test -short ./...\n")
	write(".github/workflows/nightly.yml", "name: Nightly\non:\n  schedule:\n    - cron: '0 6 * * *'\njobs:\n  race:\n    steps:\n      - run: go test -race ./...\n")
	commitAll("initial")

	cfg := config.Config{RepoDir: repoDir, DataDir: dataDir, DisableGitHub: true}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// 1. Initial sync parses both workflows.
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo initial: %v", err)
	}
	topo1, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology after initial sync: ok=%v err=%v", ok, err)
	}
	if len(topo1.Workflows) != 2 {
		t.Fatalf("initial workflows=%d want 2: %+v", len(topo1.Workflows), topo1.Workflows)
	}

	// 2. Unchanged re-sync must NOT rewrite ci_topology.
	sentinel := *topo1
	sentinel.UpdatedAtUnix = 12345
	if err := st.PutCITopology(sentinel); err != nil {
		t.Fatalf("PutCITopology sentinel: %v", err)
	}
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo noop: %v", err)
	}
	topo2, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology after noop sync: ok=%v err=%v", ok, err)
	}
	if topo2.UpdatedAtUnix != 12345 {
		t.Fatalf("expected unchanged ci_topology UpdatedAtUnix sentinel 12345, got %d (noop sync rewrote ci_topology)", topo2.UpdatedAtUnix)
	}

	// 3. Updating ci.yml re-parses and reflects the new command.
	write(".github/workflows/ci.yml", "name: CI\non:\n  pull_request:\njobs:\n  test:\n    steps:\n      - run: go vet ./...\n      - run: go test -race ./...\n")
	commitAll("update ci.yml")
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo update ci: %v", err)
	}
	topo3, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology after update: ok=%v err=%v", ok, err)
	}
	foundUpdatedCI := false
	for _, wf := range topo3.Workflows {
		if wf.WorkflowPath == ".github/workflows/ci.yml" {
			if !slices.Contains(wf.Commands, "go vet ./...") || !slices.Contains(wf.Commands, "go test -race ./...") {
				t.Fatalf("updated ci.yml missing new commands: %+v", wf)
			}
			foundUpdatedCI = true
		}
	}
	if !foundUpdatedCI {
		t.Fatalf("updated ci.yml not found in %+v", topo3.Workflows)
	}

	// 4. Malformed workflow fails open without failing SyncRepo.
	write(".github/workflows/bad.yml", "name: Bad\non: [unclosed\n")
	commitAll("add malformed workflow")
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo with malformed workflow must succeed (fail open), got: %v", err)
	}
	topo4, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology after malformed: ok=%v err=%v", ok, err)
	}
	if len(topo4.Workflows) != 3 || len(topo4.Warnings) == 0 {
		t.Fatalf("expected 3 workflows + warning after malformed add, got %+v", topo4)
	}

	// 5. Deleting a subset removes deleted entries.
	if err := os.Remove(filepath.Join(repoDir, ".github/workflows/nightly.yml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repoDir, ".github/workflows/bad.yml")); err != nil {
		t.Fatal(err)
	}
	commitAll("remove nightly and bad workflows")
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo delete subset: %v", err)
	}
	topo5, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology after subset delete: ok=%v err=%v", ok, err)
	}
	if len(topo5.Workflows) != 1 || topo5.Workflows[0].WorkflowPath != ".github/workflows/ci.yml" {
		t.Fatalf("expected only ci.yml left, got %+v", topo5.Workflows)
	}
	if len(topo5.Warnings) != 0 {
		t.Fatalf("expected warnings cleared after removing bad.yml, got %v", topo5.Warnings)
	}

	// 6. Deleting the last workflow clears stored ci_topology.
	if err := os.Remove(filepath.Join(repoDir, ".github/workflows/ci.yml")); err != nil {
		t.Fatal(err)
	}
	commitAll("remove all workflows")
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
		t.Fatalf("SyncRepo delete all: %v", err)
	}
	topo6, ok, err := st.GetCITopology()
	if err != nil {
		t.Fatalf("GetCITopology after delete all: %v", err)
	}
	if ok || topo6 != nil {
		t.Fatalf("expected ci_topology cleared after removing all workflows, got ok=%v %+v", ok, topo6)
	}
}

func TestSyncRepoPathsWorkflowAncestorRemoval(t *testing.T) {
	for _, removedDir := range []string{".github/workflows", ".github"} {
		t.Run(removedDir, func(t *testing.T) {
			repoDir := t.TempDir()
			dataDir := t.TempDir()
			wfPath := filepath.Join(repoDir, ".github/workflows/ci.yml")
			if err := os.MkdirAll(filepath.Dir(wfPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(wfPath, []byte("name: CI\non: [push]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(config.Config{RepoDir: repoDir, DataDir: dataDir, DisableGitHub: true}, false)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
				t.Fatalf("initial SyncRepo: %v", err)
			}
			topo, ok, err := st.GetCITopology()
			if err != nil || !ok || len(topo.Workflows) != 1 {
				t.Fatalf("expected cached ci_topology before delete, ok=%v err=%v topo=%+v", ok, err, topo)
			}
			if err := os.RemoveAll(filepath.Join(repoDir, removedDir)); err != nil {
				t.Fatal(err)
			}
			if _, err := ingest.SyncRepoPaths(context.Background(), st, []string{removedDir}, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
				t.Fatalf("SyncRepoPaths(%q): %v", removedDir, err)
			}
			topo, ok, err = st.GetCITopology()
			if err != nil {
				t.Fatalf("GetCITopology after removing %s: %v", removedDir, err)
			}
			if ok || topo != nil {
				t.Fatalf("expected ci_topology cleared after removing %s, got ok=%v %+v", removedDir, ok, topo)
			}
		})
	}
}
