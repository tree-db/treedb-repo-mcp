package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestRunSync_FactsComposableWithNoRepoNoGitHub(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	csvPath := filepath.Join(t.TempDir(), "metrics.csv")
	if err := os.WriteFile(csvPath, []byte("host,cpu_pct\nhost111,42.5\nhost185,18.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := runSync([]string{
		"--repo", repoDir,
		"--data-dir", dataDir,
		"--no-repo",
		"--no-github",
		"--no-maintain",
		"--facts", csvPath,
		"--facts-namespace", "fleet",
		"--facts-key", "host",
	})
	if err != nil {
		t.Fatalf("runSync --facts: %v", err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("store.Open RO: %v", err)
	}
	defer st.Close()

	eng := search.NewEngine(st)
	minCPU := 30.0
	resp, err := eng.QueryFacts(context.Background(), search.FactQueryOptions{
		Namespace: "fleet",
		Attr:      "cpu_pct",
		MinNum:    &minCPU,
	})
	if err != nil {
		t.Fatalf("QueryFacts: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].SubjectID != "host111" {
		t.Fatalf("expected host111 cpu_pct>=30, got %+v", resp.Hits)
	}
}
