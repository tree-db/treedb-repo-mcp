package store_test

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func dumpAllReachRecords(t *testing.T, st *store.Store) map[string]store.NativeReachRecord {
	t.Helper()
	out := make(map[string]store.NativeReachRecord)
	prefix := []byte{'x', 0x1f}
	var ids [][]byte
	_, err := st.CodeGraphAdj.ScanDocumentIDsFunc(100000, func(id []byte) (bool, error) {
		if bytes.HasPrefix(id, prefix) {
			ids = append(ids, bytes.Clone(id))
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("ScanDocumentIDsFunc: %v", err)
	}
	view, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer func() { _ = view.Close() }()
	for _, id := range ids {
		sym := string(id[2:])
		rec, found, err := view.GetCodeGraphReach(sym)
		if err != nil || !found {
			t.Fatalf("GetCodeGraphReach(%q): found=%v err=%v", sym, found, err)
		}
		out[sym] = rec
	}
	return out
}

func TestNativeCodeGraph_IncrementalReachUpdateMatchesFullRebuild(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = t.TempDir()
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mkEdge := func(caller, callee, path, parent string, line int, isTest bool) store.NativeCodeGraphEdge {
		return store.NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         strings.ToLower(caller),
			CallerQualifiedName: caller,
			CallerKind:          "func",
			CallerStartLine:     line,
			CallerEndLine:       line + 3,
			CalleeName:          callee,
			CalleeLower:         strings.ToLower(callee),
			CalleeQualifiedName: callee,
			Lang:                "go",
			Path:                path,
			ParentID:            parent,
			Line:                line,
			IsTest:              isTest,
		}
	}

	// Build a 3-hop chain D3 -> D2 -> D1 -> Seed plus an unrelated island U1 -> U0.
	pChain := "file:chain.go"
	pTop := "file:top.go"
	pOther := "file:other.go"
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
		pChain: {
			mkEdge("D1", "Seed", "chain.go", pChain, 10, false),
			mkEdge("D2", "D1", "chain.go", pChain, 20, false),
		},
		pTop: {
			mkEdge("D3", "D2", "top.go", pTop, 10, false),
		},
		pOther: {
			mkEdge("U1", "U0", "other.go", pOther, 10, false),
		},
	}, nil, nil); err != nil {
		t.Fatalf("initial batch: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}

	// Edit ONLY top.go (D3New -> D2): D2, D1, and Seed must all update incrementally,
	// while U0 is untouched and SymbolsIndexed only covers the dirty cone (3, not 4).
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
		pTop: {
			mkEdge("D3New", "D2", "top.go", pTop, 12, false),
		},
	}, []string{pTop}, nil); err != nil {
		t.Fatalf("update pTop: %v", err)
	}
	if st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=false between mutation and rebuild")
	}

	incStats, err := st.RebuildCodeGraphReachIndex()
	if err != nil {
		t.Fatalf("incremental RebuildCodeGraphReachIndex: %v", err)
	}
	if !incStats.Incremental {
		t.Fatalf("expected Incremental=true for small single-file edit, got %+v", incStats)
	}
	if incStats.SymbolsIndexed != 3 {
		t.Fatalf("expected incremental SymbolsIndexed=3 (d2, d1, seed), got %+v", incStats)
	}
	incDump := dumpAllReachRecords(t, st)

	// Force a full rebuild and compare bit-for-bit.
	if err := st.ClearCodeGraphReachIndex(); err != nil {
		t.Fatalf("ClearCodeGraphReachIndex: %v", err)
	}
	fullStats, err := st.RebuildCodeGraphReachIndex()
	if err != nil {
		t.Fatalf("full RebuildCodeGraphReachIndex: %v", err)
	}
	if fullStats.Incremental {
		t.Fatalf("expected Incremental=false after ClearCodeGraphReachIndex, got %+v", fullStats)
	}
	fullDump := dumpAllReachRecords(t, st)
	if !reflect.DeepEqual(incDump, fullDump) {
		t.Fatalf("incremental reach dump diverged from full rebuild:\ninc = %+v\nfull = %+v", incDump, fullDump)
	}

	// Delete other.go completely: u0's reach record must be deleted incrementally.
	if err := st.ReplaceFileCodeGraphEdgesBatch(nil, nil, []string{pOther}); err != nil {
		t.Fatalf("delete pOther: %v", err)
	}
	delStats, err := st.RebuildCodeGraphReachIndex()
	if err != nil {
		t.Fatalf("incremental delete rebuild: %v", err)
	}
	if !delStats.Incremental {
		t.Fatalf("expected Incremental=true on file deletion, got %+v", delStats)
	}
	afterDelDump := dumpAllReachRecords(t, st)
	if _, exists := afterDelDump["u0"]; exists {
		t.Fatalf("expected deleted symbol u0 to be removed from reach index, got %+v", afterDelDump["u0"])
	}
}

func TestNativeCodeGraph_IncrementalReachRandomizedDifferential(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = t.TempDir()
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Reference store always runs full rebuilds for exact differential comparison.
	refCfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig ref: %v", err)
	}
	refCfg.DataDir = t.TempDir()
	refSt, err := store.Open(refCfg, false)
	if err != nil {
		t.Fatalf("Open ref: %v", err)
	}
	defer func() { _ = refSt.Close() }()

	rng := rand.New(rand.NewSource(42))
	syms := make([]string, 20)
	for i := range syms {
		syms[i] = fmt.Sprintf("Sym%02d", i)
	}
	files := []string{"f0.go", "f1.go", "f2.go", "f3.go", "f4_test.go", "f5.go"}

	genEdges := func(file string) []store.NativeCodeGraphEdge {
		n := rng.Intn(7)
		isTest := strings.HasSuffix(file, "_test.go")
		parent := "file:" + file
		out := make([]store.NativeCodeGraphEdge, 0, n)
		for i := 0; i < n; i++ {
			caller := syms[rng.Intn(len(syms))]
			callee := syms[rng.Intn(len(syms))]
			out = append(out, store.NativeCodeGraphEdge{
				CallerName:          caller,
				CallerLower:         strings.ToLower(caller),
				CallerQualifiedName: "Pkg." + caller,
				CallerKind:          "func",
				CallerStartLine:     10 + i*5,
				CallerEndLine:       13 + i*5,
				CalleeName:          callee,
				CalleeLower:         strings.ToLower(callee),
				CalleeQualifiedName: callee,
				Lang:                "go",
				Path:                file,
				ParentID:            parent,
				Line:                11 + i*5,
				IsTest:              isTest,
			})
		}
		return out
	}

	initUpdates := make(map[string][]store.NativeCodeGraphEdge)
	for _, f := range files {
		initUpdates["file:"+f] = genEdges(f)
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(initUpdates, nil, nil); err != nil {
		t.Fatalf("init st: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady st: %v", err)
	}
	if err := refSt.ReplaceFileCodeGraphEdgesBatch(initUpdates, nil, nil); err != nil {
		t.Fatalf("init ref: %v", err)
	}
	if err := refSt.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady ref: %v", err)
	}

	for step := 0; step < 30; step++ {
		updates := make(map[string][]store.NativeCodeGraphEdge)
		var replaceParents, deletedParents []string
		// Mutate 1-2 files per step.
		k := 1 + rng.Intn(2)
		perm := rng.Perm(len(files))
		for i := 0; i < k; i++ {
			f := files[perm[i]]
			p := "file:" + f
			if rng.Intn(4) == 0 {
				deletedParents = append(deletedParents, p)
			} else {
				updates[p] = genEdges(f)
				replaceParents = append(replaceParents, p)
			}
		}
		sort.Strings(replaceParents)
		sort.Strings(deletedParents)

		if err := st.ReplaceFileCodeGraphEdgesBatch(updates, replaceParents, deletedParents); err != nil {
			t.Fatalf("step %d st mutate: %v", step, err)
		}
		if err := refSt.ReplaceFileCodeGraphEdgesBatch(updates, replaceParents, deletedParents); err != nil {
			t.Fatalf("step %d ref mutate: %v", step, err)
		}

		if !st.HasCodeGraphReachIndex() {
			// Exercise cancellation safety on step 5 before healing.
			if step == 5 {
				cCtx, cancel := context.WithCancel(context.Background())
				cancel()
				if _, err := st.RebuildCodeGraphReachIndexContext(cCtx); err == nil {
					t.Fatalf("step %d: expected canceled error", step)
				}
			}
			incStats, err := st.RebuildCodeGraphReachIndex()
			if err != nil {
				t.Fatalf("step %d st rebuild: %v", step, err)
			}
			if !incStats.Incremental {
				t.Fatalf("step %d: expected Incremental=true, got %+v", step, incStats)
			}
		}
		if err := refSt.ClearCodeGraphReachIndex(); err != nil {
			t.Fatalf("step %d ref clear: %v", step, err)
		}
		if _, err := refSt.RebuildCodeGraphReachIndex(); err != nil {
			t.Fatalf("step %d ref rebuild: %v", step, err)
		}

		got := dumpAllReachRecords(t, st)
		want := dumpAllReachRecords(t, refSt)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("step %d differential mismatch:\n got keys=%d want keys=%d\n got=%+v\nwant=%+v", step, len(got), len(want), got, want)
		}
	}

	// Changing cap must fall back to a full rebuild with the new cap.
	capStats, err := st.RebuildCodeGraphReachIndexWithCap(2)
	if err != nil {
		t.Fatalf("RebuildCodeGraphReachIndexWithCap(2): %v", err)
	}
	if capStats.Incremental {
		t.Fatalf("expected Incremental=false when cap changes, got %+v", capStats)
	}
}

var _ = collections.DocumentFormatJSON
