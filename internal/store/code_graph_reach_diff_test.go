package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func dumpReachRecordsInternal(t *testing.T, st *Store) map[string]NativeReachRecord {
	t.Helper()
	ids, err := scanReachIDsKeyOnly(st.CodeGraphAdj.ScanDocumentIDsFunc)
	if err != nil {
		t.Fatalf("scanReachIDsKeyOnly: %v", err)
	}
	v, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer func() { _ = v.Close() }()
	out := make(map[string]NativeReachRecord, len(ids))
	for _, id := range ids {
		sym := unescapeKeyToken(string(bytes.TrimPrefix(id, []byte{'x', nativeCGSep})))
		rec, found, gErr := v.GetCodeGraphReach(sym)
		if gErr != nil || !found {
			t.Fatalf("GetCodeGraphReach(%q): found=%v err=%v", sym, found, gErr)
		}
		out[sym] = rec
	}
	return out
}

func TestRebuildCodeGraphReachIndex_DiffSkipsUnchangedAndDeletesRemoved(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mkEdge := func(caller, callee, path string, line int) NativeCodeGraphEdge {
		return NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         strings.ToLower(caller),
			CallerQualifiedName: "pkg." + caller,
			CallerKind:          "func",
			CallerStartLine:     line,
			CallerEndLine:       line + 2,
			CalleeName:          callee,
			CalleeLower:         strings.ToLower(callee),
			CalleeQualifiedName: "pkg." + callee,
			Lang:                "go",
			Path:                path,
			ParentID:            EncodeParentID(path),
			Line:                line,
		}
	}

	updates := make(map[string][]NativeCodeGraphEdge)
	const stableFiles = 20
	for i := 0; i < stableFiles; i++ {
		p := fmt.Sprintf("pkg/stable_%02d.go", i)
		updates[EncodeParentID(p)] = []NativeCodeGraphEdge{
			mkEdge(fmt.Sprintf("StableCaller%02d", i), fmt.Sprintf("StableCallee%02d", i), p, 10),
		}
	}
	updates[EncodeParentID("pkg/mutable.go")] = []NativeCodeGraphEdge{
		mkEdge("MutCallerA", "MutTarget", "pkg/mutable.go", 10),
		mkEdge("DeadCaller", "DeadCallee", "pkg/mutable.go", 20),
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(updates, nil, nil); err != nil {
		t.Fatalf("seed batch: %v", err)
	}

	// Cold build: all 22 symbols written, 0 skipped, 0 deleted.
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}
	if got := st.reachFullRebuildRowsWritten.Load(); got != stableFiles+2 {
		t.Fatalf("cold build rows written = %d, want %d", got, stableFiles+2)
	}
	if got := st.reachFullRebuildRowsSkipped.Load(); got != 0 {
		t.Fatalf("cold build rows skipped = %d, want 0", got)
	}

	// Reset counters and edit ONLY pkg/mutable.go:
	// - MutTarget gains a second caller (changed)
	// - DeadCallee loses its only caller (deleted)
	// - BrandNewCallee is added (inserted)
	// - All 20 StableCalleeXX rows are byte-identical (must be skipped!)
	st.reachFullRebuildRowsWritten.Store(0)
	st.reachFullRebuildRowsSkipped.Store(0)
	st.reachFullRebuildRowsDeleted.Store(0)

	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		EncodeParentID("pkg/mutable.go"): {
			mkEdge("MutCallerA", "MutTarget", "pkg/mutable.go", 10),
			mkEdge("MutCallerB", "MutTarget", "pkg/mutable.go", 15),
			mkEdge("NewCaller", "BrandNewCallee", "pkg/mutable.go", 30),
		},
	}, []string{EncodeParentID("pkg/mutable.go")}, nil); err != nil {
		t.Fatalf("update mutable.go: %v", err)
	}

	// Force a full rebuild (simulating seeds_overflow / cone_overflow fallback)
	// while keeping existing x\x1f... reach rows intact in TreeDB.
	st.codeGraphMu.Lock()
	st.resetReachDirtyTrackingLocked()
	st.reachDirtyOverflow = true
	st.codeGraphMu.Unlock()

	stats, err := st.RebuildCodeGraphReachIndex()
	if err != nil {
		t.Fatalf("warm full rebuild: %v", err)
	}
	if stats.Incremental || stats.FallbackReason != "seeds_overflow" {
		t.Fatalf("expected full rebuild with FallbackReason=seeds_overflow, got %+v", stats)
	}
	if got := st.reachFullRebuildRowsSkipped.Load(); got != stableFiles {
		t.Fatalf("warm full rebuild skipped = %d, want %d unchanged rows", got, stableFiles)
	}
	if got := st.reachFullRebuildRowsWritten.Load(); got != 2 {
		t.Fatalf("warm full rebuild written = %d, want 2 (1 updated + 1 inserted)", got)
	}
	if got := st.reachFullRebuildRowsDeleted.Load(); got != 1 {
		t.Fatalf("warm full rebuild deleted = %d, want 1 (deadcallee)", got)
	}
	warmDump := dumpReachRecordsInternal(t, st)
	if _, exists := warmDump["deadcallee"]; exists {
		t.Fatalf("expected deadcallee deleted from reach index, still present: %+v", warmDump["deadcallee"])
	}

	// Second back-to-back full rebuild with zero changes must skip 100% of rows
	// and perform 0 writes / 0 deletes.
	st.reachFullRebuildRowsWritten.Store(0)
	st.reachFullRebuildRowsSkipped.Store(0)
	st.reachFullRebuildRowsDeleted.Store(0)
	if _, err := st.RebuildCodeGraphReachIndex(); err != nil {
		t.Fatalf("idempotent warm full rebuild: %v", err)
	}
	if got := st.reachFullRebuildRowsWritten.Load(); got != 0 {
		t.Fatalf("idempotent full rebuild wrote %d rows, want 0", got)
	}
	if got := st.reachFullRebuildRowsDeleted.Load(); got != 0 {
		t.Fatalf("idempotent full rebuild deleted %d rows, want 0", got)
	}
	if got := st.reachFullRebuildRowsSkipped.Load(); got != stableFiles+2 {
		t.Fatalf("idempotent full rebuild skipped %d rows, want %d", got, stableFiles+2)
	}

	// Compare bit-for-bit against a clean cold rebuild after ClearCodeGraphReachIndex.
	if err := st.ClearCodeGraphReachIndex(); err != nil {
		t.Fatalf("ClearCodeGraphReachIndex: %v", err)
	}
	if _, err := st.RebuildCodeGraphReachIndex(); err != nil {
		t.Fatalf("clean cold rebuild: %v", err)
	}
	coldDump := dumpReachRecordsInternal(t, st)
	if !reflect.DeepEqual(warmDump, coldDump) {
		t.Fatalf("diff-rebuild diverged from clean cold rebuild:\nwarm=%+v\ncold=%+v", warmDump, coldDump)
	}
}

func TestRebuildCodeGraphReachIndex_BoundedConcurrencyAndParity(t *testing.T) {
	limit := reachRebuildConcurrencyLimit()
	wantLimit := min(4, max(1, runtime.NumCPU()/2))
	if limit != wantLimit || limit < 1 || limit > 4 {
		t.Fatalf("reachRebuildConcurrencyLimit() = %d, want %d (in [1, 4])", limit, wantLimit)
	}

	// Override process-wide reach rebuild semaphore to cap=2 to deterministically
	// verify bounded concurrency and clean ctx cancellation while waiting.
	reachRebuildSemMu.Lock()
	prevSem := reachRebuildSem
	testSem := make(chan struct{}, 2)
	reachRebuildSem = testSem
	reachRebuildSemMu.Unlock()
	t.Cleanup(func() {
		reachRebuildSemMu.Lock()
		reachRebuildSem = prevSem
		reachRebuildSemMu.Unlock()
	})

	// 1. Verify cancellation while blocked on a full semaphore leaves an
	// existing ready reach index untouched.
	cfg0, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg0.DataDir = filepath.Join(t.TempDir(), "data0")
	st0, err := Open(cfg0, false)
	if err != nil {
		t.Fatalf("Open st0: %v", err)
	}
	defer func() { _ = st0.Close() }()
	if err := st0.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		EncodeParentID("a.go"): {{
			CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
			CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B", Lang: "go", Path: "a.go", ParentID: EncodeParentID("a.go"), Line: 1,
		}},
	}, nil, nil); err != nil {
		t.Fatalf("seed st0: %v", err)
	}
	if err := st0.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady st0: %v", err)
	}
	testSem <- struct{}{}
	testSem <- struct{}{}
	cCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, waitErr := st0.RebuildCodeGraphReachIndexContext(cCtx)
	<-testSem
	<-testSem
	if !errors.Is(waitErr, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded while semaphore full, got %v", waitErr)
	}
	if !st0.HasCodeGraphReachIndex() {
		t.Fatalf("expected ready reach index preserved when canceled waiting for concurrency slot")
	}

	// 2. Concurrent full rebuilds across 6 stores must complete with exact
	// parity and never leak semaphore permits.
	const storeCount = 6
	stores := make([]*Store, storeCount)
	for i := 0; i < storeCount; i++ {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), fmt.Sprintf("data-%d", i))
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open %d: %v", i, err)
		}
		t.Cleanup(func() { _ = st.Close() })
		edges := make([]NativeCodeGraphEdge, 0, 40)
		for j := 0; j < 40; j++ {
			caller := fmt.Sprintf("Caller_%d_%02d", i, j)
			callee := fmt.Sprintf("Callee_%d_%02d", i, j)
			edges = append(edges, NativeCodeGraphEdge{
				CallerName: caller, CallerLower: strings.ToLower(caller), CallerQualifiedName: caller, CallerKind: "func",
				CalleeName: callee, CalleeLower: strings.ToLower(callee), CalleeQualifiedName: callee,
				Lang: "go", Path: "p.go", ParentID: EncodeParentID("p.go"), Line: j + 1,
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{EncodeParentID("p.go"): edges}, nil, nil); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		stores[i] = st
	}

	var (
		wg       sync.WaitGroup
		errCount atomic.Int32
	)
	for i := 0; i < storeCount; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			stats, rErr := stores[idx].RebuildCodeGraphReachIndex()
			if rErr != nil || stats.SymbolsIndexed != 40 {
				errCount.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if errCount.Load() != 0 {
		t.Fatalf("expected all %d concurrent rebuilds to index 40 symbols without error", storeCount)
	}
	if len(testSem) != 0 {
		t.Fatalf("expected 0 leaked semaphore permits after concurrent rebuilds, got %d", len(testSem))
	}
}

func TestIncrementalReach_SkipsTestAndFileForwardCone(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// TestHelper (in a *_test.go file, IsTest=true) calls more callees than
	// reachIncrementalMaxAffected; because test callers are terminal in reach
	// BFS, editing a caller of TestHelper must NOT expand TestHelper's outgoing
	// test edges and must NOT trigger cone_overflow.
	const fanOut = 64
	testEdges := make([]NativeCodeGraphEdge, 0, fanOut+1)
	testEdges = append(testEdges, NativeCodeGraphEdge{
		CallerName: "TestEntryA", CallerLower: "testentrya", CallerQualifiedName: "TestEntryA", CallerKind: "func",
		CalleeName: "TestHelper", CalleeLower: "testhelper", CalleeQualifiedName: "TestHelper",
		Lang: "go", Path: "pkg/a_test.go", ParentID: EncodeParentID("pkg/a_test.go"), Line: 1, IsTest: true,
	})
	for i := 0; i < fanOut; i++ {
		callee := fmt.Sprintf("ProdTarget%03d", i)
		testEdges = append(testEdges, NativeCodeGraphEdge{
			CallerName: "TestHelper", CallerLower: "testhelper", CallerQualifiedName: "TestHelper", CallerKind: "func",
			CalleeName: callee, CalleeLower: strings.ToLower(callee), CalleeQualifiedName: callee,
			Lang: "go", Path: "pkg/a_test.go", ParentID: EncodeParentID("pkg/a_test.go"), Line: i + 10, IsTest: true,
		})
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		EncodeParentID("pkg/a_test.go"): testEdges,
	}, nil, nil); err != nil {
		t.Fatalf("seed test edges: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}

	// Add a second test calling TestHelper.
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		EncodeParentID("pkg/b_test.go"): {{
			CallerName: "TestEntryB", CallerLower: "testentryb", CallerQualifiedName: "TestEntryB", CallerKind: "func",
			CalleeName: "TestHelper", CalleeLower: "testhelper", CalleeQualifiedName: "TestHelper",
			Lang: "go", Path: "pkg/b_test.go", ParentID: EncodeParentID("pkg/b_test.go"), Line: 5, IsTest: true,
		}},
	}, nil, nil); err != nil {
		t.Fatalf("add b_test.go: %v", err)
	}

	incStats, err := st.RebuildCodeGraphReachIndex()
	if err != nil {
		t.Fatalf("incremental rebuild: %v", err)
	}
	if !incStats.Incremental {
		t.Fatalf("expected Incremental=true when only TestHelper was dirtied, got %+v", incStats)
	}
	// Only "testhelper" itself should be recomputed (1 symbol, not 1+64!).
	if incStats.SymbolsIndexed != 1 {
		t.Fatalf("expected SymbolsIndexed=1 (testhelper only, not its 64 test-caller targets), got %+v", incStats)
	}
	incDump := dumpReachRecordsInternal(t, st)

	if err := st.ClearCodeGraphReachIndex(); err != nil {
		t.Fatalf("ClearCodeGraphReachIndex: %v", err)
	}
	if _, err := st.RebuildCodeGraphReachIndex(); err != nil {
		t.Fatalf("full rebuild: %v", err)
	}
	fullDump := dumpReachRecordsInternal(t, st)
	if !reflect.DeepEqual(incDump, fullDump) {
		t.Fatalf("incremental test-cone skip diverged from full rebuild:\ninc=%+v\nfull=%+v", incDump, fullDump)
	}
}
