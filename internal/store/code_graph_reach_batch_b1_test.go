package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func openBatchB1TestStore(t *testing.T) *Store {
	t.Helper()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = t.TempDir()
	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestReachRebuild_ForwardRowDeletedFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		streaming bool
	}{
		{name: "compact_arena", streaming: false},
		{name: "streaming_fallback", streaming: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.streaming {
				prev := reachTransientGraphBudget
				reachTransientGraphBudget = 1
				t.Cleanup(func() { reachTransientGraphBudget = prev })
			}
			st := openBatchB1TestStore(t)
			edges := []NativeCodeGraphEdge{
				{
					CallerName: "CallerA", CallerLower: "callera", CallerQualifiedName: "pkg.CallerA", CallerKind: "func",
					CalleeName: "TargetB", CalleeLower: "targetb", CalleeQualifiedName: "pkg.TargetB",
					Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 10,
				},
				{
					CallerName: "CallerC", CallerLower: "callerc", CallerQualifiedName: "pkg.CallerC", CallerKind: "func",
					CalleeName: "TargetD", CalleeLower: "targetd", CalleeQualifiedName: "pkg.TargetD",
					Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 20,
				},
			}
			if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/a.go": edges}, nil, nil); err != nil {
				t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
			}
			if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
				t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
			}

			// Clean graph must certify incrementalSafe=true.
			if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
				t.Fatalf("clean rebuild: %v", err)
			}
			if _, incSafe := readReachMetaIncSafe(t, st); !incSafe {
				t.Fatalf("expected clean graph to certify incSafe=true")
			}

			// Delete ONLY the forward row f\x1fcallera\x1ffile:pkg/a.go while leaving
			// reverse row r\x1ftargetb\x1f0\x1ffile:pkg/a.go intact.
			fwdID := encodeNativeFwdGroupID("callera", "file:pkg/a.go")
			if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{fwdID}); err != nil {
				t.Fatalf("DeleteBatch fwdID: %v", err)
			}
			if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
				t.Fatalf("corrupted rebuild: %v", err)
			}
			if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
				t.Fatalf("expected incSafe=false when forward row for traversable reverse edge is deleted")
			}
		})
	}
}

func TestNativeRevEdgeHasBareNameMismatch_ASCIIAndUnicode(t *testing.T) {
	if nativeRevEdgeHasBareNameMismatch("callee", false, "func", "Caller", "pkg.Caller", "pkg.Callee") {
		t.Fatalf("expected valid ASCII edge to pass")
	}
	if !nativeRevEdgeHasBareNameMismatch("Callee", false, "func", "Caller", "pkg.Caller", "pkg.Callee") {
		t.Fatalf("expected uppercase calleeLower to mismatch strings.ToLower parity")
	}
	if !nativeRevEdgeHasBareNameMismatch("callee", false, "func", "Caller", "pkg.Other", "pkg.Callee") {
		t.Fatalf("expected mismatched caller qualified bare name to fail")
	}
	if nativeRevEdgeHasBareNameMismatch("é", false, "func", "Café", "pkg.Café", "pkg.É") {
		t.Fatalf("expected valid non-ASCII edge to pass")
	}
	// Kelvin sign K (U+212A) folds under EqualFold but strings.ToLower('\u212a') == "k".
	if nativeRevEdgeHasBareNameMismatch("k", false, "func", "Foo", "pkg.Foo", "pkg.\u212a") {
		t.Fatalf("expected Kelvin sign to match strings.ToLower('k')")
	}
	if !nativeRevEdgeHasBareNameMismatch("s", false, "func", "Foo", "pkg.Foo", "pkg.\u017f") {
		t.Fatalf("expected Latin small letter long s to mismatch strings.ToLower('s')")
	}

	allocs := testing.AllocsPerRun(100, func() {
		_ = nativeRevEdgeHasBareNameMismatch("callee", false, "func", "Caller", "pkg.Caller", "pkg.Callee")
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs for ASCII nativeRevEdgeHasBareNameMismatch, got %.2f", allocs)
	}
}

func TestScanCompactReachArena_SkipsNonCanonicalCalleeAlias(t *testing.T) {
	st := openBatchB1TestStore(t)
	canonicalEdge := NativeCodeGraphEdge{
		CallerName: "CallerReal", CallerLower: "callerreal", CallerQualifiedName: "pkg.CallerReal", CallerKind: "func",
		CalleeName: "b", CalleeLower: "b", CalleeQualifiedName: "pkg.b",
		Lang: "go", Path: "pkg/real.go", TopDir: "pkg", ParentID: "file:pkg/real.go", Line: 5,
	}
	aliasEdge := NativeCodeGraphEdge{
		CallerName: "CallerGhost", CallerLower: "callerghost", CallerQualifiedName: "pkg.CallerGhost", CallerKind: "func",
		CalleeName: "b", CalleeLower: "b", CalleeQualifiedName: "pkg.b",
		Lang: "go", Path: "pkg/ghost.go", TopDir: "pkg", ParentID: "file:pkg/ghost.go", Line: 7,
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		"file:pkg/real.go": {canonicalEdge},
	}, nil, nil); err != nil {
		t.Fatalf("seed real.go: %v", err)
	}
	if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
	}

	// Inject non-canonical reverse key encoding "b" as "~62".
	aliasID := []byte("r\x1f~62\x1f0\x1ffile:pkg/ghost.go")
	aliasDoc := wrapBSONBinary(encodeNativeEdgeGroup(nil, []NativeCodeGraphEdge{aliasEdge}))
	if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs([][]byte{aliasID}, [][]byte{aliasDoc}); err != nil {
		t.Fatalf("inject alias row: %v", err)
	}

	// 1. Live BFS baseline.
	liveRec, err := st.computeSeedReachLocked("b", DefaultCodeGraphReachCap, nil, nil, nil)
	if err != nil {
		t.Fatalf("live computeSeedReachLocked: %v", err)
	}

	// 2. Compact arena rebuild.
	if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
		t.Fatalf("compact rebuild: %v", err)
	}
	if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
		t.Fatalf("expected compact rebuild to fail closed (incSafe=false) on non-canonical callee alias")
	}
	compactDump := dumpReachRecordsInternal(t, st)

	// 3. Streaming fallback rebuild.
	prev := reachTransientGraphBudget
	reachTransientGraphBudget = 1
	defer func() { reachTransientGraphBudget = prev }()
	if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
		t.Fatalf("streaming rebuild: %v", err)
	}
	if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
		t.Fatalf("expected streaming rebuild to fail closed (incSafe=false) on non-canonical callee alias")
	}
	streamingDump := dumpReachRecordsInternal(t, st)

	if !reflect.DeepEqual(compactDump, streamingDump) {
		t.Fatalf("compact and streaming reach dumps diverged on non-canonical alias:\ncompact=%+v\nstreaming=%+v", compactDump, streamingDump)
	}
	gotB := compactDump["b"]
	if len(gotB.D1) != len(liveRec.D1) || len(gotB.D1) != 1 || gotB.D1[0].CallerName != "CallerReal" {
		t.Fatalf("expected only canonical CallerReal for 'b', compact=%+v live=%+v", gotB.D1, liveRec.D1)
	}
}

func TestRebuildCodeGraphReachIndex_IncrementalAcquiresRebuildSlot(t *testing.T) {
	st := openBatchB1TestStore(t)
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		"file:pkg/a.go": {{
			CallerName: "A", CallerLower: "a", CallerQualifiedName: "pkg.A", CallerKind: "func",
			CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "pkg.B",
			Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
		}},
	}, nil, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
	}
	if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
		t.Fatalf("initial rebuild: %v", err)
	}

	// Mutate one edge so the incremental path (not incNoOp) is eligible.
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		"file:pkg/a.go": {{
			CallerName: "A", CallerLower: "a", CallerQualifiedName: "pkg.A", CallerKind: "func",
			CalleeName: "C", CalleeLower: "c", CalleeQualifiedName: "pkg.C",
			Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 2,
		}},
	}, []string{"file:pkg/a.go"}, nil); err != nil {
		t.Fatalf("mutate: %v", err)
	}

	// Replace global semaphore with a full 1-slot semaphore.
	reachRebuildSemMu.Lock()
	prevSem := reachRebuildSem
	testSem := make(chan struct{}, 1)
	testSem <- struct{}{}
	reachRebuildSem = testSem
	reachRebuildSemMu.Unlock()
	t.Cleanup(func() {
		reachRebuildSemMu.Lock()
		reachRebuildSem = prevSem
		reachRebuildSemMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err := st.RebuildCodeGraphReachIndexWithCapContext(ctx, DefaultCodeGraphReachCap)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded waiting for rebuild slot on incremental path, got %v", err)
	}
}

func TestReachEdgeCache_OversizedNegativeSet(t *testing.T) {
	cache := newReachEdgeCache(4096, 16)
	edge := NativeCodeGraphEdge{CallerName: "A", Path: "pkg/a.go", Snippet: strings.Repeat("x", 1200)}
	byteKey := reachCacheKey{calleeLower: "bigbytes", testByte: '0'}
	cache.put(byteKey, []NativeCodeGraphEdge{edge})
	if !cache.isOversized(byteKey) {
		t.Fatalf("expected partition rejected by maxBytes/4 to be recorded in oversized set")
	}

	many := make([]NativeCodeGraphEdge, reachEdgeCacheMaxEdgesPerPart+1)
	countKey := reachCacheKey{calleeLower: "manyedges", testByte: '0'}
	cache.put(countKey, many)
	if !cache.isOversized(countKey) {
		t.Fatalf("expected partition rejected by reachEdgeCacheMaxEdgesPerPart to be recorded in oversized set")
	}

	// Bound the negative set size.
	for i := 0; i < 64; i++ {
		cache.markOversized(reachCacheKey{calleeLower: fmt.Sprintf("k%d", i), testByte: '0'})
	}
	if len(cache.oversized) > cache.maxOversized {
		t.Fatalf("oversized negative set exceeded cap: len=%d max=%d", len(cache.oversized), cache.maxOversized)
	}
}

func TestScanSortedCallersLocked_CachesConfirmedEmptyOnly(t *testing.T) {
	st := openBatchB1TestStore(t)
	if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
	}

	// Inject a corrupt record for "malformed" under partition '0'.
	malformedID := encodeNativeRevGroupID("malformed", false, "file:pkg/bad.go")
	if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
		[][]byte{malformedID},
		[][]byte{[]byte("not-bson-binary")},
	); err != nil {
		t.Fatalf("inject malformed row: %v", err)
	}

	cache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
	var scratch reachScratch
	st.codeGraphMu.RLock()
	defer st.codeGraphMu.RUnlock()

	// 1. Absent partition during checkOnly probe (remainingCap == 0) is cached as empty.
	if _, err := st.scanSortedCallersLocked("absent", "absent", "seed", nil, 0, cache, nil, &scratch); err != nil {
		t.Fatalf("probe absent: %v", err)
	}
	if cached, ok := cache.get(reachCacheKey{calleeLower: "absent", testByte: '0'}); !ok || len(cached) != 0 {
		t.Fatalf("expected absent partition cached as empty, got ok=%v len=%d", ok, len(cached))
	}

	// 2. Partition with a malformed/skipped record must NOT be mis-cached as empty.
	if _, err := st.scanSortedCallersLocked("malformed", "malformed", "seed", nil, 0, cache, nil, &scratch); err != nil {
		t.Fatalf("probe malformed: %v", err)
	}
	if _, ok := cache.get(reachCacheKey{calleeLower: "malformed", testByte: '0'}); ok {
		t.Fatalf("expected malformed partition NOT to be cached as empty")
	}
}
