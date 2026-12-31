package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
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

func TestCodeGraph_ReachIndexParityWithBFS(t *testing.T) {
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

	// Multi-hop graph with diamond, cross-tier edge, cycle back to seed, and test callers at d1 & d2.
	write("pkg/graph.go", `package pkg

func Target() {
	D1Alpha() // cycle back to d1
}

func D1Alpha() {
	Target()
	D1Beta()
}

func D1Beta() {
	Target()
}

func D2Diamond() {
	D1Alpha()
	D1Beta()
}

func D2Solo() {
	D1Beta()
}

func D3Entry() {
	D2Diamond()
}

func D3Second() {
	D2Solo()
}
`)
	write("pkg/graph_test.go", `package pkg

import "testing"

func TestTargetDirect(t *testing.T) {
	Target()
}

func TestD1Alpha(t *testing.T) {
	D1Alpha()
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
		t.Fatalf("SyncRepo: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected precomputed reach index after SyncRepo")
	}

	eng := search.NewEngine(st)
	incTrue := true
	incFalse := false
	cases := []struct {
		name string
		opts search.CodeGraphOptions
	}{
		{name: "d1_full_tests", opts: search.CodeGraphOptions{Symbol: "Target", Mode: "blast_radius", Depth: 1, IncludeTests: &incTrue, TopK: 50}},
		{name: "d2_full_tests", opts: search.CodeGraphOptions{Symbol: "Target", Mode: "blast_radius", Depth: 2, IncludeTests: &incTrue, TopK: 50}},
		{name: "d3_full_tests", opts: search.CodeGraphOptions{Symbol: "Target", Mode: "blast_radius", Depth: 3, IncludeTests: &incTrue, TopK: 50}},
		{name: "d3_full_notests", opts: search.CodeGraphOptions{Symbol: "Target", Mode: "blast_radius", Depth: 3, IncludeTests: &incFalse, TopK: 50}},
		{name: "d3_summary_tests", opts: search.CodeGraphOptions{Symbol: "Target", Mode: "blast_radius", Depth: 3, IncludeTests: &incTrue, SummaryOnly: true}},
		{name: "d3_summary_notests", opts: search.CodeGraphOptions{Symbol: "Target", Mode: "impact", Depth: 3, IncludeTests: &incFalse, SummaryOnly: true}},
		{name: "d3_topk_trunc", opts: search.CodeGraphOptions{Symbol: "Target", Mode: "blast_radius", Depth: 3, IncludeTests: &incTrue, TopK: 2}},
	}

	precomputed := make(map[string]search.CodeGraphResponse, len(cases))
	for _, tc := range cases {
		res, err := eng.CodeGraph(ctx, tc.opts)
		if err != nil {
			t.Fatalf("precomputed %s: %v", tc.name, err)
		}
		res.ElapsedMs = 0
		precomputed[tc.name] = res
	}

	// Verify expected disjoint counts on d3_summary_tests:
	// D1: D1Alpha, D1Beta, TestTargetDirect (3)
	// D2: D2Diamond, D2Solo, TestD1Alpha (3)
	// D3: D3Entry, D3Second (2)
	d3 := precomputed["d3_summary_tests"]
	if d3.Impact == nil || d3.Impact.Total != 8 ||
		d3.Impact.ByDepthCounts["1"] != 3 ||
		d3.Impact.ByDepthCounts["2"] != 3 ||
		d3.Impact.ByDepthCounts["3"] != 2 {
		t.Fatalf("unexpected d3_summary_tests impact: %+v", d3.Impact)
	}

	// Clear reach index so Engine falls back to live BFS, and assert exact parity.
	if err := st.ClearCodeGraphReachIndex(); err != nil {
		t.Fatalf("ClearCodeGraphReachIndex: %v", err)
	}
	if st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=false after ClearCodeGraphReachIndex")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bfsRes, err := eng.CodeGraph(ctx, tc.opts)
			if err != nil {
				t.Fatalf("bfs %s: %v", tc.name, err)
			}
			bfsRes.ElapsedMs = 0
			want := precomputed[tc.name]
			if !reflect.DeepEqual(want, bfsRes) {
				t.Fatalf("precomputed reach mismatch vs live BFS:\nprecomputed: %+v\nbfs:         %+v", want, bfsRes)
			}
		})
	}
}

func TestCodeGraph_ReachIndexHubTruncation(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	var sb strings.Builder
	sb.WriteString("package pkg\n\nfunc HubTarget() {}\n")
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&sb, "func CallerD1_%02d() { HubTarget() }\n", i)
		fmt.Fprintf(&sb, "func CallerD2_%02d() { CallerD1_%02d() }\n", i, i)
	}
	full := filepath.Join(repoDir, "pkg/hub.go")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(sb.String()), 0o644); err != nil {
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
	stats, err := st.RebuildCodeGraphReachIndexWithCap(5)
	if err != nil {
		t.Fatalf("RebuildCodeGraphReachIndexWithCap(5): %v", err)
	}
	if stats.TruncatedSymbols == 0 {
		t.Fatalf("expected truncated hub symbol, got %+v", stats)
	}

	eng := search.NewEngine(st)
	res, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:      "HubTarget",
		Mode:        "blast_radius",
		Depth:       3,
		SummaryOnly: true,
	})
	if err != nil {
		t.Fatalf("CodeGraph hub summary_only: %v", err)
	}
	if res.Impact == nil || !res.Impact.Truncated || res.Impact.Total != 5 {
		t.Fatalf("expected truncated=true and total=5 under cap=5, got %+v", res.Impact)
	}
	sum := res.Impact.ByDepthCounts["1"] + res.Impact.ByDepthCounts["2"] + res.Impact.ByDepthCounts["3"]
	if sum != 5 {
		t.Fatalf("expected by_depth_counts sum == 5, got %+v", res.Impact.ByDepthCounts)
	}
}

func TestCodeGraph_BlastRadiusSummaryOnly(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	var sb strings.Builder
	sb.WriteString("package pkg\n\nfunc CoreOp() {}\n")
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&sb, "func Layer1_%02d() { CoreOp() }\n", i)
		fmt.Fprintf(&sb, "func Layer2_%02d() { Layer1_%02d() }\n", i, i)
		fmt.Fprintf(&sb, "func Layer3_%02d() { Layer2_%02d() }\n", i, i)
	}
	full := filepath.Join(repoDir, "pkg/layers.go")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(sb.String()), 0o644); err != nil {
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

	eng := search.NewEngine(st)
	fullRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "CoreOp",
		Mode:   "blast_radius",
		Depth:  3,
		TopK:   50,
	})
	if err != nil {
		t.Fatalf("full blast_radius: %v", err)
	}
	sumRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:      "CoreOp",
		Mode:        "impact",
		Depth:       3,
		SummaryOnly: true,
	})
	if err != nil {
		t.Fatalf("summary_only impact: %v", err)
	}

	if len(sumRes.BlastRadius) != 0 || len(sumRes.Definitions) != 0 {
		t.Fatalf("expected blast_radius and definitions omitted in summary_only mode, got nodes=%d defs=%d", len(sumRes.BlastRadius), len(sumRes.Definitions))
	}
	if sumRes.Impact == nil || len(sumRes.Impact.ImpactedFiles) != 0 || len(sumRes.Impact.ExportedEntrypoints) != 0 {
		t.Fatalf("expected compact ImpactSummary without file/entrypoint lists, got %+v", sumRes.Impact)
	}
	if sumRes.Impact.Total != 30 ||
		sumRes.Impact.ByDepthCounts["1"] != 10 ||
		sumRes.Impact.ByDepthCounts["2"] != 10 ||
		sumRes.Impact.ByDepthCounts["3"] != 10 {
		t.Fatalf("unexpected by_depth_counts/total: %+v", sumRes.Impact)
	}

	fullJSON, err := json.Marshal(fullRes)
	if err != nil {
		t.Fatal(err)
	}
	sumJSON, err := json.Marshal(sumRes)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("blast_radius JSON payload: full=%d B, summary_only=%d B (%.1f%% reduction)",
		len(fullJSON), len(sumJSON), 100.0*(1.0-float64(len(sumJSON))/float64(len(fullJSON))))
	if len(sumJSON)*5 >= len(fullJSON) {
		t.Fatalf("expected >80%% payload reduction in summary_only mode: full=%d B summary=%d B", len(fullJSON), len(sumJSON))
	}
}

func TestCodeGraph_ReachIndexRefOverlayFallback(t *testing.T) {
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

func LeafOp() {}
func BaseCallerA() { LeafOp() }
func BaseCallerB() { LeafOp() }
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

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected precomputed reach index after SyncRepo")
	}

	// Mutate repo in a new commit WITHOUT re-syncing: remove BaseCallerB's call and add NewHop1 <- NewHop2.
	write("pkg/base.go", `package pkg

func LeafOp() {}
func BaseCallerA() { LeafOp() }
func BaseCallerB() {}
`)
	write("pkg/new_callers.go", `package pkg

func NewHop1() { LeafOp() }
func NewHop2() { NewHop1() }
`)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "update callers without resync")

	eng := search.NewEngine(st)
	// Base (no ref) still uses precomputed reach index (BaseCallerA, BaseCallerB).
	baseRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:      "LeafOp",
		Mode:        "blast_radius",
		Depth:       2,
		SummaryOnly: true,
	})
	if err != nil {
		t.Fatalf("base blast_radius: %v", err)
	}
	if baseRes.Impact == nil || baseRes.Impact.ByDepthCounts["1"] != 2 || baseRes.Impact.ByDepthCounts["2"] != 0 {
		t.Fatalf("expected base precomputed counts d1=2 d2=0, got %+v", baseRes.Impact)
	}

	// Commit-pinned ref=HEAD must fail-closed to live overlay BFS: d1={BaseCallerA, NewHop1} (2), d2={NewHop2} (1).
	refSumRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:      "LeafOp",
		Mode:        "blast_radius",
		Depth:       2,
		Ref:         "HEAD",
		SummaryOnly: true,
	})
	if err != nil {
		t.Fatalf("ref=HEAD summary_only: %v", err)
	}
	if refSumRes.Impact == nil || refSumRes.Impact.Total != 3 ||
		refSumRes.Impact.ByDepthCounts["1"] != 2 ||
		refSumRes.Impact.ByDepthCounts["2"] != 1 {
		t.Fatalf("expected ref=HEAD overlay counts d1=2 d2=1 total=3, got %+v", refSumRes.Impact)
	}

	refFullRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "LeafOp",
		Mode:   "blast_radius",
		Depth:  2,
		Ref:    "HEAD",
		TopK:   25,
	})
	if err != nil {
		t.Fatalf("ref=HEAD full: %v", err)
	}
	foundNewHop2 := false
	for _, n := range refFullRes.BlastRadius {
		if n.CallerName == "BaseCallerB" {
			t.Fatalf("stale BaseCallerB leaked into ref=HEAD blast_radius: %+v", refFullRes.BlastRadius)
		}
		if n.CallerName == "NewHop2" && n.Hop == 2 {
			foundNewHop2 = true
		}
	}
	if !foundNewHop2 {
		t.Fatalf("expected NewHop2 at hop=2 in ref=HEAD blast_radius, got %+v", refFullRes.BlastRadius)
	}
}

func TestCodeGraph_ReachIndexRebuildsAfterIncrementalSyncAndExistingStore(t *testing.T) {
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

func TargetFn() {}
func CallerA() { TargetFn() }
`)
	write("pkg/extra.go", `package pkg

func CallerB() { TargetFn() }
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
	if !st.HasNativeCodeGraph() || !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected native graph and reach index after initial SyncRepo")
	}

	// 1. Existing native store without reach index (e.g., upgraded store):
	// clearing reach leaves HasNativeCodeGraph=true and HasCodeGraphReachIndex=false.
	// A subsequent no-op SyncRepo must rebuild the reach index automatically.
	if err := st.ClearCodeGraphReachIndex(); err != nil {
		t.Fatalf("ClearCodeGraphReachIndex: %v", err)
	}
	if !st.HasNativeCodeGraph() || st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasNativeCodeGraph=true and HasCodeGraphReachIndex=false after ClearCodeGraphReachIndex")
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("upgrade SyncRepo: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected SyncRepo to rebuild reach index for existing native store")
	}

	// 2. Incremental file edit invalidates m\x1freach during edge mutation,
	// and SyncRepo must rebuild it so the O(1) reach fast path reflects the new graph.
	write("pkg/core.go", `package pkg

func TargetFn() {}
func CallerA() { TargetFn() }
func CallerC() { CallerA() }
`)
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("incremental SyncRepo: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=true after incremental SyncRepo")
	}
	view, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	rec, found, err := view.GetCodeGraphReach("targetfn")
	_ = view.Close()
	if err != nil || !found {
		t.Fatalf("GetCodeGraphReach(targetfn) after incremental edit: found=%v err=%v", found, err)
	}
	if len(rec.D1) != 2 || len(rec.D2) != 1 || rec.D2[0].CallerName != "CallerC" {
		t.Fatalf("unexpected precomputed reach record after incremental edit: %+v", rec)
	}

	// 3. Delete-only SyncRepoPaths must also rebuild the reach index.
	if err := os.Remove(filepath.Join(repoDir, "pkg/extra.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"pkg/extra.go"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("delete-only SyncRepoPaths: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=true after delete-only SyncRepoPaths")
	}
	eng := search.NewEngine(st)
	res, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:      "TargetFn",
		Mode:        "blast_radius",
		Depth:       3,
		SummaryOnly: true,
	})
	if err != nil {
		t.Fatalf("CodeGraph summary_only after delete: %v", err)
	}
	if res.Impact == nil || res.Impact.Total != 2 || res.Impact.ByDepthCounts["1"] != 1 || res.Impact.ByDepthCounts["2"] != 1 {
		t.Fatalf("expected updated reach counts d1=1 d2=1 total=2 after delete, got %+v", res.Impact)
	}
}

func BenchmarkCodeGraphBlastRadius_PrecomputedVsBFS(b *testing.B) {
	repoDir := b.TempDir()
	dataDir := b.TempDir()

	// Build a 3-hop call graph: 1 target <- 8 d1 <- 24 d2 <- 48 d3 (80 impacted symbols across 4 files).
	for f := 0; f < 4; f++ {
		var sb strings.Builder
		sb.WriteString("package pkg\n\n")
		if f == 0 {
			sb.WriteString("func BenchTarget() {}\n")
		}
		for i := f * 2; i < (f+1)*2; i++ {
			fmt.Fprintf(&sb, "func D1_%02d() { BenchTarget() }\n", i)
			for j := 0; j < 3; j++ {
				d2 := i*3 + j
				fmt.Fprintf(&sb, "func D2_%02d() { D1_%02d() }\n", d2, i)
				for k := 0; k < 2; k++ {
					d3 := d2*2 + k
					fmt.Fprintf(&sb, "func D3_%02d() { D2_%02d() }\n", d3, d2)
				}
			}
		}
		full := filepath.Join(repoDir, fmt.Sprintf("pkg/part_%d.go", f))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(sb.String()), 0o644); err != nil {
			b.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		b.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	b.Run("Precomputed_SummaryOnly", func(b *testing.B) {
		opts := search.CodeGraphOptions{Symbol: "BenchTarget", Mode: "blast_radius", Depth: 3, SummaryOnly: true}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.CodeGraph(ctx, opts)
			if err != nil || res.Impact == nil || res.Impact.Total != 80 {
				b.Fatalf("unexpected precomputed summary_only result: err=%v impact=%+v", err, res.Impact)
			}
		}
	})

	b.Run("Precomputed_Full", func(b *testing.B) {
		opts := search.CodeGraphOptions{Symbol: "BenchTarget", Mode: "blast_radius", Depth: 3, TopK: 100}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.CodeGraph(ctx, opts)
			if err != nil || res.Impact == nil || res.Impact.Total != 80 {
				b.Fatalf("unexpected precomputed full result: err=%v impact=%+v", err, res.Impact)
			}
		}
	})

	if err := st.ClearCodeGraphReachIndex(); err != nil {
		b.Fatalf("ClearCodeGraphReachIndex: %v", err)
	}

	b.Run("BFS_SummaryOnly", func(b *testing.B) {
		opts := search.CodeGraphOptions{Symbol: "BenchTarget", Mode: "blast_radius", Depth: 3, SummaryOnly: true}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.CodeGraph(ctx, opts)
			if err != nil || res.Impact == nil || res.Impact.Total != 80 {
				b.Fatalf("unexpected bfs summary_only result: err=%v impact=%+v", err, res.Impact)
			}
		}
	})

	b.Run("BFS_Full", func(b *testing.B) {
		opts := search.CodeGraphOptions{Symbol: "BenchTarget", Mode: "blast_radius", Depth: 3, TopK: 100}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.CodeGraph(ctx, opts)
			if err != nil || res.Impact == nil || res.Impact.Total != 80 {
				b.Fatalf("unexpected bfs full result: err=%v impact=%+v", err, res.Impact)
			}
		}
	})
}

func TestCodeGraph_TypeScriptValuePassedClassCallersAndBlastRadius(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	files := map[string]string{
		"src/auth.guard.ts": `export class AuthGuard {
  canActivate(): boolean {
    return true;
  }
}

export class UnusedClass {
  noop(): void {}
}
`,
		"src/users.controller.ts": `import { Controller, Get, UseGuards } from "@nestjs/common";
import { AuthGuard } from "./auth.guard";

@Controller("users")
@UseGuards(AuthGuard)
export class UsersController {
  @Get("me")
  getProfile() {
    return { ok: true };
  }
}
`,
		"src/billing.controller.ts": `import { Controller, Get, UseGuards } from "@nestjs/common";
import { AuthGuard } from "./auth.guard";

@Controller("billing")
export class BillingController {
  @Get("invoices")
  @UseGuards(AuthGuard)
  listInvoices() {
    return [];
  }
}
`,
		"src/admin.controller.ts": `import { Controller, Post, UseGuards } from "@nestjs/common";
import { AuthGuard } from "./auth.guard";

@Controller("admin")
@UseGuards(AuthGuard)
export class AdminController {
  @Post("reset")
  reset() {
    return true;
  }
}
`,
		"src/di.service.ts": `import { AuthGuard } from "./auth.guard";

export class DIService {
  async check(moduleRef: any) {
    const guard = await moduleRef.resolve(AuthGuard);
    return guard;
  }
}
`,
		"src/app.module.ts": `import { Module } from "@nestjs/common";
import { UsersController } from "./users.controller";

@Module({
  controllers: [UsersController],
})
export class AppModule {}
`,
		"src/types_only.ts": `import type { AuthGuard } from "./auth.guard";

export function inspectGuardType(g: AuthGuard): AuthGuard {
  return g;
}
`,
	}

	for rel, content := range files {
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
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

	eng := search.NewEngine(st)

	// 1. code_graph(mode="callers") must find all 4 value-passed call sites and exclude type-only file.
	callersRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "AuthGuard",
		Mode:   "callers",
		TopK:   25,
	})
	if err != nil {
		t.Fatalf("CodeGraph(callers, AuthGuard): %v", err)
	}
	gotCallerPaths := make(map[string]bool)
	for _, c := range callersRes.Callers {
		gotCallerPaths[c.Path] = true
	}
	for _, wantPath := range []string{
		"src/users.controller.ts",
		"src/billing.controller.ts",
		"src/admin.controller.ts",
		"src/di.service.ts",
	} {
		if !gotCallerPaths[wantPath] {
			t.Errorf("code_graph(callers) missing expected caller path %s; got callers=%+v", wantPath, callersRes.Callers)
		}
	}
	if gotCallerPaths["src/types_only.ts"] {
		t.Errorf("code_graph(callers) unexpectedly included type-only file src/types_only.ts; got callers=%+v", callersRes.Callers)
	}

	// 2. code_graph(mode="blast_radius") must include direct callers and transitive AppModule via UsersController.
	brRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "AuthGuard",
		Mode:   "blast_radius",
		Depth:  2,
		TopK:   25,
	})
	if err != nil {
		t.Fatalf("CodeGraph(blast_radius, AuthGuard): %v", err)
	}
	if brRes.Impact == nil || brRes.Impact.TotalImpactedSymbols < 4 {
		t.Fatalf("expected blast_radius total_impacted_symbols >= 4, got %+v", brRes.Impact)
	}
	impactFiles := make(map[string]bool)
	for _, p := range brRes.Impact.ImpactedFiles {
		impactFiles[p] = true
	}
	for _, wantPath := range []string{
		"src/users.controller.ts",
		"src/billing.controller.ts",
		"src/admin.controller.ts",
		"src/di.service.ts",
		"src/app.module.ts",
	} {
		if !impactFiles[wantPath] {
			t.Errorf("blast_radius missing expected impacted file %s; got impacted_files=%v", wantPath, brRes.Impact.ImpactedFiles)
		}
	}

	// 3. find_symbol(defs_only=true) + AttachSymbolCallerFiles must agree with code_graph.
	symRes, err := eng.SearchSymbols(ctx, search.SymbolOptions{
		Name:     "AuthGuard",
		DefsOnly: true,
		TopK:     5,
	})
	if err != nil || len(symRes.Hits) == 0 {
		t.Fatalf("SearchSymbols(AuthGuard): hits=%d err=%v", len(symRes.Hits), err)
	}
	eng.AttachSymbolCallerFiles(ctx, symRes.Hits, 3, 8)
	symCallerFiles := make(map[string]bool)
	for _, f := range symRes.Hits[0].CallerFiles {
		symCallerFiles[f] = true
	}
	for _, wantPath := range []string{
		"src/users.controller.ts",
		"src/billing.controller.ts",
		"src/admin.controller.ts",
		"src/di.service.ts",
	} {
		if !symCallerFiles[wantPath] {
			t.Errorf("find_symbol caller_files missing %s; got %v", wantPath, symRes.Hits[0].CallerFiles)
		}
	}

	// 4. Empty callers result must serialize explicit `"callers":[]` and include a phrase_search hint.
	emptyCallers, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "UnusedClass",
		Mode:   "callers",
	})
	if err != nil {
		t.Fatalf("CodeGraph(callers, UnusedClass): %v", err)
	}
	rawJSON, err := json.Marshal(emptyCallers)
	if err != nil {
		t.Fatalf("json.Marshal(emptyCallers): %v", err)
	}
	if !strings.Contains(string(rawJSON), `"callers":[]`) {
		t.Errorf("expected explicit empty callers array in JSON, got: %s", string(rawJSON))
	}
	if len(emptyCallers.Notes) == 0 || !strings.Contains(strings.Join(emptyCallers.Notes, " "), "phrase_search") {
		t.Errorf("expected phrase_search hint in notes for empty callers, got notes=%v", emptyCallers.Notes)
	}

	// 5. Empty blast_radius must include a phrase_search hint in notes.
	emptyBR, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "UnusedClass",
		Mode:   "blast_radius",
	})
	if err != nil {
		t.Fatalf("CodeGraph(blast_radius, UnusedClass): %v", err)
	}
	if emptyBR.Impact == nil || emptyBR.Impact.TotalImpactedSymbols != 0 {
		t.Fatalf("expected 0 impacted symbols for UnusedClass, got %+v", emptyBR.Impact)
	}
	if len(emptyBR.Notes) == 0 || !strings.Contains(strings.Join(emptyBR.Notes, " "), "phrase_search") {
		t.Errorf("expected phrase_search hint in notes for empty blast_radius, got notes=%v", emptyBR.Notes)
	}
}

func TestLookupCallers_MemoizationAndQualifiedParity(t *testing.T) {
	ctx := context.Background()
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

	write("pkg/store.go", `package pkg

type Closer interface {
	Close() error
}

type Store struct{}

func (s *Store) Close() error { return nil }
func (s *Store) Open() error  { return nil }

type Other struct{}

func (o *Other) Open() error { return nil }

type Hub struct{}

func (h *Hub) StepA(x int) int { return x + 1 }
func (h *Hub) StepB(x int) int { return x + 2 }
func (h *Hub) StepC(x int) int { return x + 3 }
`)
	write("alpha/callers.go", `package alpha

import "example.com/demo/pkg"

func UseStoreExact(s *pkg.Store) error {
	return s.Close()
}

func UseCloserBare(c pkg.Closer) error {
	return c.Close()
}

func UseOtherOpen(o *pkg.Other) error {
	return o.Open()
}

func HubRouter(h *pkg.Hub, x int) int {
	return h.StepA(x) + h.StepB(x) + h.StepC(x)
}

func AlphaTop(h *pkg.Hub, x int) int {
	return HubRouter(h, x)
}
`)
	write("beta/callers.go", `package beta

import (
	"example.com/demo/alpha"
	"example.com/demo/pkg"
)

func BetaStoreExact(s *pkg.Store) error {
	return s.Close()
}

func BetaTop(h *pkg.Hub, x int) int {
	return alpha.HubRouter(h, x)
}
`)
	write("alpha/callers_test.go", `package alpha

import (
	"testing"

	"example.com/demo/pkg"
)

func TestStoreCloseAndHub(t *testing.T) {
	s := &pkg.Store{}
	_ = s.Close()
	_ = HubRouter(&pkg.Hub{}, 1)
}
`)

	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "base")
	baseCmd := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD")
	baseOut, err := baseCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	baseSHA := strings.TrimSpace(string(baseOut))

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

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Unindexed PR head commit modifying Hub methods + adding >260 leaf symbols to test maxCallerMemoEntries cap.
	var many strings.Builder
	many.WriteString("package pkg\n\n")
	for i := 0; i < 270; i++ {
		fmt.Fprintf(&many, "func CapLeaf%03d(x int) int { return x + %d }\n", i, i)
	}
	many.WriteString("func CapAggregator(x int) int {\n\ts := 0\n")
	for i := 0; i < 270; i++ {
		fmt.Fprintf(&many, "\ts += CapLeaf%03d(x)\n", i)
	}
	many.WriteString("\treturn s\n}\n")
	write("pkg/many.go", many.String())
	write("pkg/store.go", `package pkg

type Closer interface {
	Close() error
}

type Store struct{}

func (s *Store) Close() error { return nil }
func (s *Store) Open() error  { return nil }

type Other struct{}

func (o *Other) Open() error { return nil }

type Hub struct{}

func (h *Hub) StepA(x int) int { return x + 10 }
func (h *Hub) StepB(x int) int { return x + 20 }
func (h *Hub) StepC(x int) int { return x + 30 }
`)
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "head")
	headCmd := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD")
	headOut, err := headCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	headSHA := strings.TrimSpace(string(headOut))

	eng := search.NewEngine(st)

	// 1. Qualified + bare parity, case-insensitivity, ordering (non-test before test, exact qualified before bare), and include_tests=false isolation.
	for _, symQuery := range []string{"Store.Close", "store.close"} {
		resAll, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
			Symbol: symQuery,
			Mode:   "callers",
			TopK:   20,
		})
		if err != nil {
			t.Fatalf("CodeGraph(%s): %v", symQuery, err)
		}
		if len(resAll.Callers) != 4 {
			t.Fatalf("CodeGraph(%s) callers = %d, want 4 (UseStoreExact, BetaStoreExact, UseCloserBare, TestStoreCloseAndHub): %+v", symQuery, len(resAll.Callers), resAll.Callers)
		}
		// Non-test callers must precede test callers, and UseOtherOpen must never appear.
		for i, c := range resAll.Callers {
			if c.CallerName == "UseOtherOpen" {
				t.Fatalf("unexpected non-matching caller UseOtherOpen in %+v", resAll.Callers)
			}
			if i < 3 && c.IsTest {
				t.Fatalf("expected non-test caller at index %d, got %+v", i, c)
			}
		}
		if !resAll.Callers[3].IsTest || resAll.Callers[3].CallerName != "TestStoreCloseAndHub" {
			t.Fatalf("expected TestStoreCloseAndHub last, got %+v", resAll.Callers[3])
		}
	}

	noTests := false
	resProdOnly, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:       "Store.Close",
		Mode:         "callers",
		IncludeTests: &noTests,
		TopK:         20,
	})
	if err != nil {
		t.Fatalf("CodeGraph(include_tests=false): %v", err)
	}
	if len(resProdOnly.Callers) != 3 {
		t.Fatalf("expected 3 non-test callers, got %d: %+v", len(resProdOnly.Callers), resProdOnly.Callers)
	}

	// 2. PathPrefix isolation + call_tree multi-method shared-hub memoization at unindexed Ref: headSHA.
	treeAll, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "Hub",
		Mode:   "call_tree",
		Depth:  2,
		Ref:    headSHA,
	})
	if err != nil {
		t.Fatalf("call_tree(all): %v", err)
	}
	foundAlphaTop, foundBetaTop := false, false
	for _, c := range treeAll.Callers {
		if c.CallerName == "AlphaTop" {
			foundAlphaTop = true
		}
		if c.CallerName == "BetaTop" {
			foundBetaTop = true
		}
	}
	if !foundAlphaTop || !foundBetaTop {
		t.Fatalf("expected both AlphaTop and BetaTop in call_tree callers, got %+v", treeAll.Callers)
	}

	treeAlphaOnly, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:     "Hub",
		Mode:       "call_tree",
		Depth:      2,
		PathPrefix: "alpha/",
		Ref:        headSHA,
	})
	if err != nil {
		t.Fatalf("call_tree(alpha/): %v", err)
	}
	for _, c := range treeAlphaOnly.Callers {
		if !strings.HasPrefix(c.Path, "alpha/") {
			t.Fatalf("expected only alpha/ callers with path_prefix=alpha/, got %+v", c)
		}
	}

	// 3. Verify PrepareReviewContext across >256 changed symbols (exceeding maxCallerMemoEntries=256)
	// and diamond Hub callers succeeds with accurate untouched callers & test coverage.
	prep, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:    baseSHA,
		Ref:        headSHA,
		MaxSymbols: 50,
	})
	if err != nil {
		t.Fatalf("PrepareReviewContext(>256 symbols): %v", err)
	}
	if prep.Response.Impact == nil || prep.Response.Impact.TotalUntouched == 0 {
		t.Fatalf("expected untouched callers in Impact, got %+v", prep.Response.Impact)
	}
	if prep.Response.TestCoverage == nil || len(prep.Response.TestCoverage.ExistingTestCallers) == 0 {
		t.Fatalf("expected ExistingTestCallers in TestCoverage, got %+v", prep.Response.TestCoverage)
	}

	// Also verify CapLeaf265 (well past the 256-entry memo cap) resolves CapAggregator cleanly at Ref: headSHA.
	capRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "CapLeaf265",
		Mode:   "blast_radius",
		Depth:  2,
		Ref:    headSHA,
	})
	if err != nil {
		t.Fatalf("CodeGraph(CapLeaf265): %v", err)
	}
	if capRes.Impact == nil || capRes.Impact.TotalImpactedSymbols == 0 {
		t.Fatalf("expected CapAggregator in blast_radius of CapLeaf265, got %+v", capRes.Impact)
	}
}

func TestLookupCallers_ByteBudgetCapsSingleAndAggregateMemo(t *testing.T) {
	ctx := context.Background()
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

	write("pkg/targets.go", `package pkg

func MegaTarget(x int) int { return x + 1 }
func MedA(x int) int       { return x + 2 }
func MedB(x int) int       { return x + 3 }
func MedC(x int) int       { return x + 4 }
func SmallSym(x int) int   { return x + 5 }
`)

	// 900 callers of MegaTarget (> 256 KiB default per-entry memo cap),
	// 25 callers each of MedA/MedB/MedC, and 2 callers of SmallSym.
	var callers strings.Builder
	callers.WriteString("package pkg\n\n")
	for i := 0; i < 900; i++ {
		fmt.Fprintf(&callers, "func MegaCallerWithDescriptiveIdentifier%04d(inputValue int) int { return MegaTarget(inputValue + %d) }\n", i, i)
	}
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&callers, "func MedCaller%02d(v int) int { return MedA(v) + MedB(v) + MedC(v) }\n", i)
	}
	callers.WriteString("func SmallCaller1(v int) int { return SmallSym(v) }\n")
	callers.WriteString("func SmallCaller2(v int) int { return SmallSym(v + 1) }\n")
	write("pkg/callers.go", callers.String())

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

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Default caps (2 MiB total, 256 KiB per entry): MegaTarget (> 256 KiB) MUST be skipped
	// from callerMemo while returning all 900 callers, and normal symbols MUST still be memoized.
	defRep, err := eng.ProbeCallerMemoBudget(ctx, []string{"MegaTarget", "MedA", "SmallSym"}, true, 0, 0)
	if err != nil {
		t.Fatalf("ProbeCallerMemoBudget(defaults): %v", err)
	}
	if defRep.ReturnedCounts["MegaTarget"] != 900 {
		t.Fatalf("MegaTarget returned %d callers, want 900", defRep.ReturnedCounts["MegaTarget"])
	}
	if defRep.MemoizedSymbols["megatarget"] {
		t.Fatalf("expected oversized MegaTarget (> 256 KiB) to be skipped from callerMemo, got %+v", defRep)
	}
	if !defRep.MemoizedSymbols["meda"] || !defRep.MemoizedSymbols["smallsym"] {
		t.Fatalf("expected normal-fanout MedA and SmallSym to be memoized, got %+v", defRep)
	}
	if defRep.MemoEntries != 2 || defRep.MemoBytes <= 0 || defRep.MemoBytes > 2<<20 {
		t.Fatalf("unexpected default memo accounting: entries=%d bytes=%d", defRep.MemoEntries, defRep.MemoBytes)
	}

	// 2. Cumulative multi-symbol byte cap: allow MedA + MedB to fit, force MedC to exceed total cap,
	// and verify a tiny symbol (SmallSym) that still fits in remaining headroom can memoize cleanly.
	singleMedRep, err := eng.ProbeCallerMemoBudget(ctx, []string{"MedA"}, true, 0, 0)
	if err != nil {
		t.Fatalf("ProbeCallerMemoBudget(MedA): %v", err)
	}
	singleSmallRep, err := eng.ProbeCallerMemoBudget(ctx, []string{"SmallSym"}, true, 0, 0)
	if err != nil {
		t.Fatalf("ProbeCallerMemoBudget(SmallSym): %v", err)
	}
	medBytes := singleMedRep.MemoBytes
	smallBytes := singleSmallRep.MemoBytes
	if medBytes <= smallBytes*2 {
		t.Fatalf("expected MedA (%d B) >> SmallSym (%d B)", medBytes, smallBytes)
	}

	// Budget fits 2 Med symbols + SmallSym, but NOT 3 Med symbols.
	aggBudget := medBytes*2 + smallBytes + 128
	aggRep, err := eng.ProbeCallerMemoBudget(ctx, []string{"MedA", "MedB", "MedC", "SmallSym"}, true, aggBudget, aggBudget)
	if err != nil {
		t.Fatalf("ProbeCallerMemoBudget(aggregate cap): %v", err)
	}
	if aggRep.ReturnedCounts["MedA"] != 25 || aggRep.ReturnedCounts["MedB"] != 25 || aggRep.ReturnedCounts["MedC"] != 25 || aggRep.ReturnedCounts["SmallSym"] != 2 {
		t.Fatalf("unexpected returned caller counts when skipping memo: %+v", aggRep.ReturnedCounts)
	}
	if !aggRep.MemoizedSymbols["meda"] || !aggRep.MemoizedSymbols["medb"] {
		t.Fatalf("expected MedA and MedB to fit in aggregate budget, got %+v", aggRep.MemoizedSymbols)
	}
	if aggRep.MemoizedSymbols["medc"] {
		t.Fatalf("expected MedC to be skipped after exhausting aggregate budget (%d), got bytes=%d syms=%+v", aggBudget, aggRep.MemoBytes, aggRep.MemoizedSymbols)
	}
	if !aggRep.MemoizedSymbols["smallsym"] {
		t.Fatalf("expected SmallSym to fit in remaining aggregate headroom, got %+v", aggRep.MemoizedSymbols)
	}
	if aggRep.MemoBytes > aggBudget {
		t.Fatalf("callerMemoBytes (%d) exceeded aggregate cap (%d)", aggRep.MemoBytes, aggBudget)
	}

	// 3. Unicode EqualFold fidelity: "Store.I" vs "Store.İ" (U+0130) both map to "store.i"
	// under strings.ToLower, yet strings.EqualFold("I", "İ") is false; equalFoldMemoKey
	// MUST keep them under distinct memo keys while folding ASCII "Store.I" / "store.i" together.
	write("pkg/unicode.go", "package pkg\n\ntype UStore struct{}\n\nfunc (u *UStore) I() int  { return 1 }\nfunc (u *UStore) \u0130() int { return 2 }\n\nfunc CallASCII(u *UStore) int   { return u.I() }\nfunc CallTurkish(u *UStore) int { return u.\u0130() }\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "unicode methods")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo unicode: %v", err)
	}
	uniRep, err := eng.ProbeCallerMemoBudget(ctx, []string{"UStore.I", "ustore.i", "UStore.\u0130"}, true, 0, 0)
	if err != nil {
		t.Fatalf("ProbeCallerMemoBudget(unicode): %v", err)
	}
	if uniRep.ReturnedCounts["UStore.I"] != 1 || uniRep.ReturnedCounts["ustore.i"] != 1 || uniRep.ReturnedCounts["UStore.\u0130"] != 1 {
		t.Fatalf("expected 1 distinct caller each without cross-contamination, got %+v", uniRep.ReturnedCounts)
	}
	if uniRep.MemoEntries != 2 || !uniRep.MemoizedSymbols["ustore.i"] || !uniRep.MemoizedSymbols["UStore.\u0130"] {
		t.Fatalf("expected 2 memo entries ('ustore.i' + 'UStore.İ'), got entries=%d syms=%+v", uniRep.MemoEntries, uniRep.MemoizedSymbols)
	}
}

func setupLookupCallersBenchEngine(b *testing.B) (*search.Engine, string, string) {
	b.Helper()
	repoDir := b.TempDir()
	dataDir := b.TempDir()

	write := func(rel, content string) {
		b.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}

	var core strings.Builder
	core.WriteString("package benchpkg\n\ntype Closer interface { Close() error }\n\ntype Store struct{}\n\nfunc (s *Store) Close() error { return nil }\n\ntype HubService struct{}\n\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&core, "func (h *HubService) Method%02d(x int) int { return x + %d }\n", i, i)
	}
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&core, "func Leaf%02d(x int) int { return x + %d }\n", i, i)
	}
	core.WriteString("\nfunc SharedHub(h *HubService, x int) int {\n\tsum := 0\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&core, "\tsum += h.Method%02d(x)\n", i)
	}
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&core, "\tsum += Leaf%02d(x)\n", i)
	}
	core.WriteString("\treturn sum\n}\n")
	write("pkg/core.go", core.String())

	var callers strings.Builder
	callers.WriteString("package benchpkg\n\n")
	for i := 0; i < 120; i++ {
		if i%2 == 0 {
			fmt.Fprintf(&callers, "func ProdCaller%03d(s *Store, h *HubService, x int) int {\n\t_ = s.Close()\n\treturn SharedHub(h, x+%d)\n}\n", i, i)
		} else {
			fmt.Fprintf(&callers, "func ProdCaller%03d(c Closer, h *HubService, x int) int {\n\t_ = c.Close()\n\treturn SharedHub(h, x+%d)\n}\n", i, i)
		}
	}
	write("pkg/callers.go", callers.String())

	var testCallers strings.Builder
	testCallers.WriteString("package benchpkg\n\nimport \"testing\"\n\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&testCallers, "func TestCaller%02d(t *testing.T) {\n\ts := &Store{}\n\t_ = s.Close()\n\t_ = SharedHub(&HubService{}, %d)\n}\n", i, i)
	}
	write("pkg/callers_test.go", testCallers.String())

	runGitB := func(args ...string) string {
		b.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Bench",
			"GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=Bench",
			"GIT_COMMITTER_EMAIL=bench@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGitB("init", "-b", "main")
	runGitB("add", ".")
	runGitB("commit", "-m", "indexed base")
	indexedSHA := runGitB("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		b.Fatalf("SyncRepo: %v", err)
	}

	// Unindexed PR head commit modifying all 8 HubService methods and all 20 Leaf functions
	// so ref=headSHA exercises non-fast-path overlay caller traversal + memoization.
	var headCore strings.Builder
	headCore.WriteString("package benchpkg\n\ntype Closer interface { Close() error }\n\ntype Store struct{}\n\nfunc (s *Store) Close() error { return nil }\n\ntype HubService struct{}\n\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&headCore, "func (h *HubService) Method%02d(x int) int { return x + %d + 100 }\n", i, i)
	}
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&headCore, "func Leaf%02d(x int) int { return x + %d + 100 }\n", i, i)
	}
	headCore.WriteString("\nfunc SharedHub(h *HubService, x int) int {\n\tsum := 0\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&headCore, "\tsum += h.Method%02d(x)\n", i)
	}
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&headCore, "\tsum += Leaf%02d(x)\n", i)
	}
	headCore.WriteString("\treturn sum\n}\n")
	write("pkg/core.go", headCore.String())
	runGitB("add", ".")
	runGitB("commit", "-m", "pr head")
	headSHA := runGitB("rev-parse", "HEAD")

	return search.NewEngine(st), indexedSHA, headSHA
}

func BenchmarkLookupCallers(b *testing.B) {
	eng, indexedSHA, headSHA := setupLookupCallersBenchEngine(b)
	ctx := context.Background()

	// Warm commit overlay cache once outside timed loops.
	if _, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol: "Store.Close",
		Mode:   "callers",
		TopK:   100,
		Ref:    headSHA,
	}); err != nil {
		b.Fatalf("warmup CodeGraph: %v", err)
	}

	b.Run("QualifiedDirectCallers", func(b *testing.B) {
		opts := search.CodeGraphOptions{
			Symbol: "Store.Close",
			Mode:   "callers",
			TopK:   100,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.CodeGraph(ctx, opts)
			if err != nil || len(res.Callers) == 0 {
				b.Fatalf("CodeGraph callers: len=%d err=%v", len(res.Callers), err)
			}
		}
	})

	b.Run("CallTreeMultiMethodMemo", func(b *testing.B) {
		opts := search.CodeGraphOptions{
			Symbol: "HubService",
			Mode:   "call_tree",
			Depth:  2,
			TopK:   32,
			Ref:    headSHA,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.CodeGraph(ctx, opts)
			if err != nil || len(res.Callers) == 0 {
				b.Fatalf("CodeGraph call_tree: len=%d err=%v", len(res.Callers), err)
			}
		}
	})

	b.Run("ReviewContextDiamondMemo", func(b *testing.B) {
		opts := search.ReviewContextOptions{
			BaseRef: indexedSHA,
			Ref:     headSHA,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.ReviewContext(ctx, opts)
			if err != nil || res.Impact == nil || res.Impact.TotalUntouched == 0 {
				b.Fatalf("ReviewContext: impact=%+v err=%v", res.Impact, err)
			}
		}
	})
}

func TestBlastRadius_PrecomputedAndLiveAgreeOnAtDelimiter(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = t.TempDir()
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Two distinct callers whose legacy `qual + "@" + path` keys would collide:
	// ("pkg@v2.Foo", "a.go") and ("pkg", "v2.Foo@a.go").
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
		"file:a.go": {
			{
				CallerName:          "Foo",
				CallerLower:         "foo",
				CallerQualifiedName: "pkg@v2.Foo",
				CallerKind:          "func",
				CalleeName:          "Target",
				CalleeLower:         "target",
				CalleeQualifiedName: "core.Target",
				Lang:                "go",
				Path:                "a.go",
				TopDir:              ".",
				ParentID:            "file:a.go",
				Line:                10,
				Snippet:             "core.Target()",
			},
		},
		"file:v2.Foo@a.go": {
			{
				CallerName:          "pkg",
				CallerLower:         "pkg",
				CallerQualifiedName: "pkg",
				CallerKind:          "func",
				CalleeName:          "Target",
				CalleeLower:         "target",
				CalleeQualifiedName: "core.Target",
				Lang:                "go",
				Path:                "v2.Foo@a.go",
				TopDir:              ".",
				ParentID:            "file:v2.Foo@a.go",
				Line:                20,
				Snippet:             "core.Target()",
			},
		},
	}, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatal("expected precomputed code-graph reach index ready")
	}

	eng := search.NewEngine(st)
	ctx := context.Background()
	includeTests := true

	// 1. Bare symbol uses the precomputed reach index (computeBlastRadiusFromReach).
	preRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:       "Target",
		Mode:         "blast_radius",
		Depth:        2,
		TopK:         10,
		IncludeTests: &includeTests,
	})
	if err != nil {
		t.Fatalf("precomputed CodeGraph blast_radius: %v", err)
	}
	if len(preRes.BlastRadius) != 2 {
		t.Fatalf("precomputed blast_radius hits = %d, want 2: %+v", len(preRes.BlastRadius), preRes.BlastRadius)
	}
	if preRes.Impact == nil || preRes.Impact.TotalImpactedSymbols != 2 {
		t.Fatalf("precomputed impact = %+v, want TotalImpactedSymbols=2", preRes.Impact)
	}

	// 2. Qualified symbol ("core.Target") bypasses precomputed reach and runs
	//    live BFS (computeBlastRadiusBFS).
	liveRes, err := eng.CodeGraph(ctx, search.CodeGraphOptions{
		Symbol:       "core.Target",
		Mode:         "blast_radius",
		Depth:        2,
		TopK:         10,
		IncludeTests: &includeTests,
	})
	if err != nil {
		t.Fatalf("live CodeGraph blast_radius: %v", err)
	}
	if len(liveRes.BlastRadius) != 2 {
		t.Fatalf("live blast_radius hits = %d, want 2: %+v", len(liveRes.BlastRadius), liveRes.BlastRadius)
	}
	if liveRes.Impact == nil || liveRes.Impact.TotalImpactedSymbols != 2 {
		t.Fatalf("live impact = %+v, want TotalImpactedSymbols=2", liveRes.Impact)
	}
	for i := range preRes.BlastRadius {
		if preRes.BlastRadius[i].CallerQualifiedName != liveRes.BlastRadius[i].CallerQualifiedName ||
			preRes.BlastRadius[i].Path != liveRes.BlastRadius[i].Path {
			t.Fatalf("precomputed vs live mismatch at %d: pre=%+v live=%+v", i, preRes.BlastRadius[i], liveRes.BlastRadius[i])
		}
	}
}
