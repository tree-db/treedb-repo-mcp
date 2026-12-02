package search_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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

func TestCodeGraph_CSRCacheParityWithUncached(t *testing.T) {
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

type Store struct{}

func (s *Store) LeafWrite(k string) error {
	return nil
}

func FlushBatch(s *Store, k string) error {
	return s.LeafWrite(k)
}

func HandleInsert(s *Store, k string) error {
	return FlushBatch(s, k)
}

func DirectCallerA(s *Store) { _ = s.LeafWrite("a") }
func DirectCallerB(s *Store) { _ = s.LeafWrite("b") }
`)
	write("pkg/engine_test.go", `package pkg

import "testing"

func TestLeafWrite1(t *testing.T) {
	var s Store
	_ = s.LeafWrite("t1")
}

func TestLeafWrite2(t *testing.T) {
	var s Store
	_ = s.LeafWrite("t2")
}
`)
	write("pkg/alt.go", `package pkg

func HandleInsert(s *Store, k string) error {
	return s.LeafWrite(k)
}
`)
	write("pkg/foo#1.go", `package pkg

func HashCaller(s *Store) {
	_ = s.LeafWrite("h")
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

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Commit a change WITHOUT re-syncing so ref=HEAD exercises overlay masking + merging.
	write("pkg/foo#1.go", `package pkg

func HashCaller(s *Store) {}
`)
	write("pkg/overlay_caller.go", `package pkg

func OverlayCaller(s *Store) {
	_ = s.LeafWrite("ov")
}
`)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "overlay mutation")

	uncached := search.NewEngine(st)
	cached := search.NewEngine(st)

	incFalse := false
	incTrue := true
	cases := []struct {
		name string
		opts search.CodeGraphOptions
	}{
		{
			name: "summary",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "summary"},
		},
		{
			name: "callers_all",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "callers", TopK: 25},
		},
		{
			name: "callers_topk_shortcircuit",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "callers", TopK: 2},
		},
		{
			name: "callers_no_tests",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "callers", IncludeTests: &incFalse, TopK: 25},
		},
		{
			name: "callers_qualified",
			opts: search.CodeGraphOptions{Symbol: "Store.LeafWrite", Mode: "callers", IncludeTests: &incTrue, TopK: 25},
		},
		{
			name: "callees_all",
			opts: search.CodeGraphOptions{Symbol: "HandleInsert", Mode: "callees"},
		},
		{
			name: "callees_path_filter",
			opts: search.CodeGraphOptions{Symbol: "HandleInsert", Path: "pkg/engine.go", Mode: "callees"},
		},
		{
			name: "blast_radius",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "blast_radius", Depth: 2, TopK: 25},
		},
		{
			name: "blast_radius_no_tests",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "blast_radius", Depth: 2, IncludeTests: &incFalse, TopK: 25},
		},
		{
			name: "call_path_with_path_filter",
			opts: search.CodeGraphOptions{Symbol: "HandleInsert", Target: "LeafWrite", Path: "pkg/engine.go", Mode: "call_path", Depth: 4},
		},
		{
			name: "call_path_unreachable",
			opts: search.CodeGraphOptions{Symbol: "HandleInsert", Target: "NoSuchFunc", Mode: "call_path", Depth: 4},
		},
		{
			name: "ref_overlay_callers",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "callers", Ref: "HEAD", TopK: 25},
		},
		{
			name: "ref_overlay_callees",
			opts: search.CodeGraphOptions{Symbol: "OverlayCaller", Mode: "callees", Ref: "HEAD"},
		},
		{
			name: "ref_overlay_summary",
			opts: search.CodeGraphOptions{Symbol: "LeafWrite", Mode: "summary", Ref: "HEAD"},
		},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := uncached.CodeGraph(ctx, tc.opts)
			if err != nil {
				t.Fatalf("uncached CodeGraph: %v", err)
			}
			got, err := cached.CodeGraph(ctx, tc.opts)
			if err != nil {
				t.Fatalf("cached CodeGraph: %v", err)
			}
			want.ElapsedMs = 0
			got.ElapsedMs = 0
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("CSR cache mismatch vs uncached DB:\ngot:  %+v\nwant: %+v", got, want)
			}
		})
	}
}

func TestCodeGraph_CSRCacheInvalidationAndConcurrentGuard(t *testing.T) {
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

	write("pkg/base.go", `package pkg

func TargetFn() {}

func OldCaller() {
	TargetFn()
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

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	// Query native B+Tree graph.
	res1, err := eng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "TargetFn", Mode: "callers"})
	if err != nil {
		t.Fatalf("initial CodeGraph: %v", err)
	}
	if len(res1.Callers) != 1 || res1.Callers[0].CallerName != "OldCaller" {
		t.Fatalf("expected OldCaller initially, got %+v", res1.Callers)
	}

	// Mutate repo: remove OldCaller, add NewCaller, sync.
	write("pkg/base.go", `package pkg

func TargetFn() {}

func NewCaller() {
	TargetFn()
}
`)
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("second SyncRepo: %v", err)
	}

	res2, err := eng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "TargetFn", Mode: "callers"})
	if err != nil {
		t.Fatalf("post-invalidation CodeGraph: %v", err)
	}
	if len(res2.Callers) != 1 || res2.Callers[0].CallerName != "NewCaller" {
		t.Fatalf("expected ONLY NewCaller after invalidation, got %+v", res2.Callers)
	}

	// Concurrent generation-guard stress: readers hammer CodeGraph while writer
	// mutates files, syncs, and invalidates repeatedly.
	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
					if _, err := eng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "TargetFn", Mode: "callers"}); err != nil {
						t.Errorf("concurrent CodeGraph callers: %v", err)
						return
					}
					if _, err := eng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "TargetFn", Mode: "blast_radius", Depth: 2}); err != nil {
						t.Errorf("concurrent CodeGraph blast_radius: %v", err)
						return
					}
				}
			}
		}()
	}

	const iterations = 6
	for iter := 0; iter < iterations; iter++ {
		write("pkg/base.go", fmt.Sprintf(`package pkg

func TargetFn() {}

func CallerIter%d() {
	TargetFn()
}
`, iter))
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			close(stopCh)
			wg.Wait()
			t.Fatalf("SyncRepo iter %d: %v", iter, err)
		}
	}
	close(stopCh)
	wg.Wait()

	// Final state must reflect CallerIter5 with zero stale callers.
	finalRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "TargetFn", Mode: "callers"})
	if err != nil {
		t.Fatalf("final CodeGraph: %v", err)
	}
	wantCaller := fmt.Sprintf("CallerIter%d", iterations-1)
	if len(finalRes.Callers) != 1 || finalRes.Callers[0].CallerName != wantCaller {
		t.Fatalf("expected ONLY %s after concurrent invalidations, got %+v", wantCaller, finalRes.Callers)
	}
}

func TestCodeGraph_CSRCacheRefWatermarkFallbackOnStaleCache(t *testing.T) {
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

	write("pkg/wm.go", `package pkg

func TargetWM() {}

func CallerC1() {
	TargetWM()
}
`)
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "commit C1")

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

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	// Query at commit C1.
	res1, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "TargetWM",
		Mode:   "callers",
		Ref:    "HEAD",
	})
	if err != nil {
		t.Fatalf("C1 CodeGraph: %v", err)
	}
	if len(res1.Callers) != 1 || res1.Callers[0].CallerName != "CallerC1" {
		t.Fatalf("expected CallerC1 at C1, got %+v", res1.Callers)
	}

	// Commit C2 replacing CallerC1 with CallerC2 and SyncRepo.
	write("pkg/wm.go", `package pkg

func TargetWM() {}

func CallerC2() {
	TargetWM()
}
`)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "commit C2")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("C2 SyncRepo: %v", err)
	}

	// Commit-pinned query at HEAD (C2) must detect CSR watermark mismatch and
	// fall back to DB instead of returning stale C1 edges stamped with C2.
	res2, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "TargetWM",
		Mode:   "callers",
		Ref:    "HEAD",
	})
	if err != nil {
		t.Fatalf("C2 CodeGraph: %v", err)
	}
	if len(res2.Callers) != 1 || res2.Callers[0].CallerName != "CallerC2" {
		t.Fatalf("expected fallback to DB returning ONLY CallerC2 at C2, got %+v", res2.Callers)
	}
}

func TestCodeGraph_CSRCacheSameLineCalleesDeterministicParity(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	full := filepath.Join(repoDir, "pkg/sameline.go")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(`package pkg

func Zeta() {}
func Alpha() {}
func Middle() {}

func SameLineCaller() {
	Zeta(); Alpha(); Middle()
}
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

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	uncached := search.NewEngine(st)
	cached := search.NewEngine(st)

	opts := search.CodeGraphOptions{
		Symbol: "SameLineCaller",
		Mode:   "callees",
	}
	want, err := uncached.CodeGraph(ctx, opts)
	if err != nil {
		t.Fatalf("uncached callees: %v", err)
	}
	got, err := cached.CodeGraph(ctx, opts)
	if err != nil {
		t.Fatalf("cached callees: %v", err)
	}
	want.ElapsedMs = 0
	got.ElapsedMs = 0
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("same-line callees CSR vs uncached mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if len(got.Callees) != 3 || got.Callees[0].CalleeQualifiedName != "Alpha" || got.Callees[1].CalleeQualifiedName != "Middle" || got.Callees[2].CalleeQualifiedName != "Zeta" {
		t.Fatalf("expected deterministic [Alpha, Middle, Zeta] order on same line, got %+v", got.Callees)
	}
}

func TestCodeGraph_CSRCacheWatermarkRefreshKeepsCacheWarm(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	full := filepath.Join(repoDir, "pkg/warm.go")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(`package pkg

func WarmTarget() {}

func WarmCaller() {
	WarmTarget()
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "base warm")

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

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	res1, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "WarmTarget",
		Mode:   "callers",
		Ref:    "HEAD",
	})
	if err != nil {
		t.Fatalf("initial ref=HEAD CodeGraph: %v", err)
	}
	if len(res1.Callers) != 1 || res1.Callers[0].CallerName != "WarmCaller" {
		t.Fatalf("expected WarmCaller, got %+v", res1.Callers)
	}

	// Simulate a watermark-only no-op SyncRepo (same HeadSHA, newer SyncedAt).
	rec1, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState(repo): ok=%v err=%v", ok, err)
	}
	stats2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("no-op SyncRepo: %v", err)
	}
	if stats2.FilesIndexed != 0 || stats2.FilesDeleted != 0 {
		t.Fatalf("expected no-op SyncRepo, got %+v", stats2)
	}
	rec2, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState(repo) after no-op: ok=%v err=%v", ok, err)
	}
	if rec2.HeadSHA != rec1.HeadSHA {
		t.Fatalf("HeadSHA changed on no-op sync: %s != %s", rec2.HeadSHA, rec1.HeadSHA)
	}

	res2, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "WarmTarget",
		Mode:   "callers",
		Ref:    "HEAD",
	})
	if err != nil {
		t.Fatalf("post-refresh ref=HEAD CodeGraph: %v", err)
	}
	if len(res2.Callers) != 1 || res2.Callers[0].CallerName != "WarmCaller" {
		t.Fatalf("expected WarmCaller after watermark refresh, got %+v", res2.Callers)
	}
}

func TestCodeGraph_PathPrefixFiltersCallersAndBlastRadius(t *testing.T) {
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

	write("core/target.go", `package core
func SharedTarget() {}
`)
	write("a/caller.go", `package a
import "core"
func CallerA() { core.SharedTarget() }
func TopA() { CallerA() }
`)
	write("b/caller.go", `package b
import "core"
func CallerB() { core.SharedTarget() }
func TopB() { CallerB() }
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

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	// mode="callers" with path_prefix="b/" and TopK=1 must return CallerB even if a/ sorts first.
	callersRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:     "SharedTarget",
		Mode:       "callers",
		PathPrefix: "b/",
		TopK:       1,
	})
	if err != nil {
		t.Fatalf("callers with path_prefix: %v", err)
	}
	if len(callersRes.Callers) != 1 || callersRes.Callers[0].CallerName != "CallerB" {
		t.Fatalf("expected only CallerB under b/, got %+v", callersRes.Callers)
	}

	// mode="blast_radius" with path_prefix="b/" must exclude a/ callers.
	blastRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:     "SharedTarget",
		Mode:       "blast_radius",
		Depth:      2,
		PathPrefix: "b/",
	})
	if err != nil {
		t.Fatalf("blast_radius with path_prefix: %v", err)
	}
	if len(blastRes.BlastRadius) == 0 {
		t.Fatalf("expected non-empty blast_radius under b/")
	}
	for _, hit := range blastRes.BlastRadius {
		if !strings.HasPrefix(hit.Path, "b/") {
			t.Fatalf("blast_radius leaked non-b/ caller: %+v", hit)
		}
	}
}

func TestCodeGraph_CallTreePreservesSameNamedReceiverMethodsAcrossPackages(t *testing.T) {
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

	write("pkga/service.go", `package pkga

type Service struct{}

func (s *Service) Run() {
	helperA()
}

func helperA() {}
`)
	write("pkgb/service.go", `package pkgb

type Service struct{}

func (s *Service) Run() {
	helperB()
}

func helperB() {}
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

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	res, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "Service",
		Mode:   "call_tree",
		Depth:  2,
	})
	if err != nil {
		t.Fatalf("call_tree Service: %v", err)
	}

	var sawA, sawB bool
	for _, step := range res.CallTree {
		if step.Path == "pkga/service.go" && step.To == "helperA" {
			sawA = true
		}
		if step.Path == "pkgb/service.go" && step.To == "helperB" {
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Fatalf("expected call_tree to expand both pkga/service.go->helperA and pkgb/service.go->helperB, got %+v", res.CallTree)
	}
}
