package search_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
}

func TestCodeGraph_CallersCalleesBlastRadiusCallPathAndRefOverlay(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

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

	write("pkg/engine.go", `package pkg

func LeafWrite(k string) error {
	return nil
}

func FlushBatch(k string) error {
	return LeafWrite(k)
}

func HandleInsert(k string) error {
	return FlushBatch(k)
}
`)
	write("pkg/engine_test.go", `package pkg

import "testing"

func TestLeafWrite(t *testing.T) {
	_ = LeafWrite("a")
}
`)

	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "base")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	stats, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if stats.EdgesWritten == 0 {
		t.Fatalf("expected EdgesWritten > 0, got 0")
	}

	eng := search.NewEngine(st)
	ctx := context.Background()

	// 1. Callers
	callersRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "LeafWrite",
		Mode:   "callers",
	})
	if err != nil {
		t.Fatalf("callers: %v", err)
	}
	if len(callersRes.Callers) != 2 {
		t.Fatalf("expected 2 callers of LeafWrite (FlushBatch + TestLeafWrite), got %+v", callersRes.Callers)
	}
	if callersRes.Callers[0].CallerName != "FlushBatch" || callersRes.Callers[0].IsTest {
		t.Fatalf("expected non-test caller FlushBatch ranked first, got %+v", callersRes.Callers[0])
	}

	// 2. Callees
	calleesRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "HandleInsert",
		Mode:   "callees",
	})
	if err != nil {
		t.Fatalf("callees: %v", err)
	}
	if len(calleesRes.Callees) != 1 || calleesRes.Callees[0].CalleeName != "FlushBatch" {
		t.Fatalf("expected callee FlushBatch, got %+v", calleesRes.Callees)
	}
	if calleesRes.Callees[0].TargetDefPath != "pkg/engine.go" {
		t.Fatalf("expected resolved TargetDefPath pkg/engine.go, got %+v", calleesRes.Callees[0])
	}

	// 3. Multi-hop Blast Radius
	impactRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "LeafWrite",
		Mode:   "blast_radius",
		Depth:  2,
	})
	if err != nil {
		t.Fatalf("blast_radius: %v", err)
	}
	if impactRes.Impact == nil || impactRes.Impact.TotalImpactedSymbols < 3 {
		t.Fatalf("expected >=3 impacted symbols (FlushBatch, HandleInsert, TestLeafWrite), got %+v", impactRes.Impact)
	}
	foundHop2 := false
	for _, n := range impactRes.BlastRadius {
		if n.CallerName == "HandleInsert" && n.Hop == 2 {
			foundHop2 = true
		}
	}
	if !foundHop2 {
		t.Fatalf("expected HandleInsert at hop=2 in blast_radius, got %+v", impactRes.BlastRadius)
	}

	// 4. Shortest Call Path (HandleInsert -> LeafWrite)
	pathRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "HandleInsert",
		Target: "LeafWrite",
		Mode:   "call_path",
	})
	if err != nil {
		t.Fatalf("call_path: %v", err)
	}
	if pathRes.PathFound == nil || !*pathRes.PathFound || len(pathRes.CallPath) != 2 {
		t.Fatalf("expected 2-hop call_path HandleInsert->FlushBatch->LeafWrite, got found=%v steps=%+v", pathRes.PathFound, pathRes.CallPath)
	}

	// 5. Commit-pinned fail-closed ref overlay: commit a brand new caller WITHOUT re-syncing!
	write("pkg/api.go", `package pkg

func HTTPInsert(k string) error {
	return LeafWrite(k)
}
`)
	runGit(t, repoDir, "add", "pkg/api.go")
	runGit(t, repoDir, "commit", "-m", "add HTTPInsert caller")

	refRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "LeafWrite",
		Mode:   "callers",
		Ref:    "HEAD",
	})
	if err != nil {
		t.Fatalf("ref=HEAD callers: %v", err)
	}
	if refRes.Snapshot == nil || refRes.Snapshot.Drift == nil || *refRes.Snapshot.Drift {
		t.Fatalf("expected verified drift=false snapshot, got %+v", refRes.Snapshot)
	}
	foundOverlayCaller := false
	for _, c := range refRes.Callers {
		if c.CallerName == "HTTPInsert" && c.Path == "pkg/api.go" {
			foundOverlayCaller = true
		}
	}
	if !foundOverlayCaller {
		t.Fatalf("expected ref=HEAD overlay to surface new caller HTTPInsert without re-sync, got %+v", refRes.Callers)
	}
}
