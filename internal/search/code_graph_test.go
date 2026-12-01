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

func TestCodeGraph_BidirectionalCallPathAndPathFilter(t *testing.T) {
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

	// Receiver-unqualified Go call chain: Open -> d.Checkpoint -> FlushWAL -> WriteSegment
	write("pkg/db.go", `package pkg

type DB struct{}

func Open() *DB {
	d := &DB{}
	d.Checkpoint()
	return d
}

func (d *DB) Checkpoint() {
	FlushWAL()
}

func FlushWAL() {
	WriteSegment()
}

func WriteSegment() {}
`)

	// Same function name HandleInsert in two files:
	// - pkg/a.go has a 2-hop path: HandleInsert -> MidA -> TargetLeaf
	// - pkg/b.go has a 1-hop shortcut: HandleInsert -> TargetLeaf
	write("pkg/a.go", `package pkg

func HandleInsert() {
	MidA()
}

func MidA() {
	TargetLeaf()
}

func TargetLeaf() {}
`)
	write("pkg/b.go", `package pkg

func HandleInsert() {
	TargetLeaf()
}
`)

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

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	ctx := context.Background()

	// 1. Multi-hop bidirectional shortest path across Go receiver-unqualified d.Checkpoint -> DB.Checkpoint.
	res1, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "Open",
		Target: "WriteSegment",
		Mode:   "call_path",
		Depth:  5,
	})
	if err != nil {
		t.Fatalf("call_path Open->WriteSegment: %v", err)
	}
	if res1.PathFound == nil || !*res1.PathFound || len(res1.CallPath) != 3 {
		t.Fatalf("expected 3-hop path Open->Checkpoint->FlushWAL->WriteSegment, got found=%v steps=%+v", res1.PathFound, res1.CallPath)
	}
	for i, step := range res1.CallPath {
		if step.Hop != i+1 {
			t.Fatalf("expected sequential hop %d, got %+v", i+1, res1.CallPath)
		}
	}

	// 2. pathFilter on hop 1 must reject pkg/b.go's 1-hop shortcut even when backward BFS meets HandleInsert directly.
	res2, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "HandleInsert",
		Target: "TargetLeaf",
		Path:   "pkg/a.go",
		Mode:   "call_path",
		Depth:  4,
	})
	if err != nil {
		t.Fatalf("call_path with pathFilter: %v", err)
	}
	if res2.PathFound == nil || !*res2.PathFound || len(res2.CallPath) != 2 {
		t.Fatalf("expected 2-hop path via pkg/a.go, got found=%v steps=%+v", res2.PathFound, res2.CallPath)
	}
	if res2.CallPath[0].Path != "pkg/a.go" || res2.CallPath[0].Hop != 1 || res2.CallPath[1].Hop != 2 {
		t.Fatalf("expected hop 1 in pkg/a.go and sequential hops 1..2, got %+v", res2.CallPath)
	}

	// 3. Respect maxDepth when pathFilter forces 2 hops but Depth=1.
	res3, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "HandleInsert",
		Target: "TargetLeaf",
		Path:   "pkg/a.go",
		Mode:   "call_path",
		Depth:  1,
	})
	if err != nil {
		t.Fatalf("call_path depth=1: %v", err)
	}
	if res3.PathFound == nil || *res3.PathFound || len(res3.CallPath) != 0 {
		t.Fatalf("expected PathFound=false for depth=1 with pathFilter=pkg/a.go, got found=%v steps=%+v", res3.PathFound, res3.CallPath)
	}

	// 4. Unreachable target.
	res4, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "Open",
		Target: "DoesNotExist",
		Mode:   "call_path",
		Depth:  5,
	})
	if err != nil {
		t.Fatalf("call_path unreachable: %v", err)
	}
	if res4.PathFound == nil || *res4.PathFound || len(res4.CallPath) != 0 {
		t.Fatalf("expected PathFound=false for unreachable target, got found=%v steps=%+v", res4.PathFound, res4.CallPath)
	}
}

func TestCodeGraph_RefOverlayMasksSpecialPathChars(t *testing.T) {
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

	write("pkg/leaf.go", `package pkg

func SpecialLeaf() {}
`)
	write("pkg/foo#1.go", `package pkg

func StaleHashCaller() {
	SpecialLeaf()
}
`)
	write("pkg/bar%2.go", `package pkg

func StalePctCaller() {
	SpecialLeaf()
}
`)

	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "base with # and % paths")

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

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Modify both # and % files to remove their calls to SpecialLeaf and add a fresh caller,
	// committing WITHOUT re-syncing so ref=HEAD must mask the base packed docs.
	write("pkg/foo#1.go", `package pkg

func StaleHashCaller() {}
`)
	write("pkg/bar%2.go", `package pkg

func StalePctCaller() {}

func FreshPctCaller() {
	SpecialLeaf()
}
`)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "remove stale callers in # and % files")

	eng := search.NewEngine(st)
	res, err := eng.CodeGraph(context.Background(), search.CodeGraphOptions{
		Symbol: "SpecialLeaf",
		Mode:   "callers",
		Ref:    "HEAD",
	})
	if err != nil {
		t.Fatalf("ref=HEAD callers: %v", err)
	}
	if len(res.Callers) != 1 || res.Callers[0].CallerName != "FreshPctCaller" || res.Callers[0].Path != "pkg/bar%2.go" {
		t.Fatalf("expected ONLY FreshPctCaller from overlay (stale # and %% base docs masked), got %+v", res.Callers)
	}
}

func TestCodeGraph_CallersTopKShortCircuitAndIncludeTestsFalse(t *testing.T) {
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

	write("pkg/core.go", `package pkg

func HotTarget() {}

func ProdCallerA() { HotTarget() }
func ProdCallerB() { HotTarget() }
func ProdCallerC() { HotTarget() }
`)
	write("pkg/core_test.go", `package pkg

import "testing"

func TestHotTarget1(t *testing.T) { HotTarget() }
func TestHotTarget2(t *testing.T) { HotTarget() }
`)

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

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	ctx := context.Background()

	// 1. Full fetch (topK=25) returns 3 non-test callers followed by 2 test callers.
	fullRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "HotTarget",
		Mode:   "callers",
		TopK:   25,
	})
	if err != nil {
		t.Fatalf("full callers: %v", err)
	}
	if len(fullRes.Callers) != 5 {
		t.Fatalf("expected 5 total callers (3 prod + 2 test), got %+v", fullRes.Callers)
	}

	// 2. topK=2 (< 3 non-test callers) must short-circuit test fetches and match fullRes.Callers[:2] identically.
	shortRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "HotTarget",
		Mode:   "callers",
		TopK:   2,
	})
	if err != nil {
		t.Fatalf("short callers: %v", err)
	}
	if len(shortRes.Callers) != 2 {
		t.Fatalf("expected 2 callers, got %+v", shortRes.Callers)
	}
	for i := range shortRes.Callers {
		if shortRes.Callers[i] != fullRes.Callers[i] {
			t.Fatalf("short-circuit caller[%d] mismatch: got %+v, want %+v", i, shortRes.Callers[i], fullRes.Callers[i])
		}
	}

	// 3. include_tests=false must exclude test callers cleanly.
	incTests := false
	noTestRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:       "HotTarget",
		Mode:         "callers",
		IncludeTests: &incTests,
		TopK:         25,
	})
	if err != nil {
		t.Fatalf("include_tests=false callers: %v", err)
	}
	if len(noTestRes.Callers) != 3 {
		t.Fatalf("expected 3 non-test callers, got %+v", noTestRes.Callers)
	}
	for _, c := range noTestRes.Callers {
		if c.IsTest {
			t.Fatalf("unexpected test caller when include_tests=false: %+v", c)
		}
	}
}

func TestCodeGraph_BidirectionalCallPathRejectsDistinctQualifiedReceivers(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	full := filepath.Join(repoDir, "pkg/receivers.go")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(`package pkg

type A struct{}
type B struct{}

func (A) Start() {
	A.Close(A{})
}

func (A) Close() {
	SafeLeaf()
}

func (B) Close() {
	Target()
}

func SafeLeaf() {}
func Target()   {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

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

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	ctx := context.Background()

	// A.Start -> A.Close -> SafeLeaf must NOT join B.Close -> Target.
	badRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "A.Start",
		Target: "Target",
		Mode:   "call_path",
		Depth:  5,
	})
	if err != nil {
		t.Fatalf("call_path A.Start->Target: %v", err)
	}
	if badRes.PathFound == nil || *badRes.PathFound || len(badRes.CallPath) != 0 {
		t.Fatalf("expected PathFound=false across distinct qualified receivers A.Close vs B.Close, got found=%v steps=%+v", badRes.PathFound, badRes.CallPath)
	}

	// Valid same-receiver path A.Start -> A.Close -> SafeLeaf must still be found.
	okRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "A.Start",
		Target: "SafeLeaf",
		Mode:   "call_path",
		Depth:  5,
	})
	if err != nil {
		t.Fatalf("call_path A.Start->SafeLeaf: %v", err)
	}
	if okRes.PathFound == nil || !*okRes.PathFound || len(okRes.CallPath) != 2 {
		t.Fatalf("expected 2-hop path A.Start->A.Close->SafeLeaf, got found=%v steps=%+v", okRes.PathFound, okRes.CallPath)
	}
}
