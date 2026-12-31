package store

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

// buildReachBenchStore populates a realistic multi-hop (depth 1/2/3) native
// code graph with both normal-fan-in callees and a high-fan-in hub (>
// reachEdgeCacheMaxEdgesPerPart = 2048) that exercises cache hits, cache misses
// over the per-partition limit, test/non-test partitions, duplicate caller
// deduplication, and cap truncation (remainingCap <= 0).
func buildReachBenchStore(tb testing.TB) (*Store, []string) {
	tb.Helper()
	cfg, err := config.DefaultConfig(tb.TempDir())
	if err != nil {
		tb.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = tb.TempDir()
	st, err := Open(cfg, false)
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	tb.Cleanup(func() { _ = st.Close() })

	byParent := make(map[string][]NativeCodeGraphEdge, 128)
	addEdge := func(parentID string, e NativeCodeGraphEdge) {
		e.ParentID = parentID
		byParent[parentID] = append(byParent[parentID], e)
	}

	// 1. High-fan-in hub callee ("hot_hub") with 2,400 distinct callers across
	//    24 files (> reachEdgeCacheMaxEdgesPerPart=2048) plus test callers.
	const hubCallers = 2400
	for i := 0; i < hubCallers; i++ {
		fileIdx := i / 100
		path := fmt.Sprintf("pkg/hub/caller_%02d.go", fileIdx)
		pid := "file:" + path
		caller := fmt.Sprintf("HubCaller%04d", i)
		qual := fmt.Sprintf("pkg/hub.%s", caller)
		addEdge(pid, NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         fmt.Sprintf("hubcaller%04d", i),
			CallerQualifiedName: qual,
			CallerKind:          "func",
			CalleeName:          "HotHub",
			CalleeLower:         "hothub",
			CalleeQualifiedName: "pkg/core.HotHub",
			Lang:                "go",
			Path:                path,
			TopDir:              "pkg",
			Line:                10 + (i % 100),
			Snippet:             "core.HotHub(ctx)",
		})
	}
	for i := 0; i < 64; i++ {
		path := fmt.Sprintf("pkg/hub/caller_%02d_test.go", i%8)
		pid := "file:" + path
		caller := fmt.Sprintf("TestHubCaller%02d", i)
		addEdge(pid, NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         fmt.Sprintf("testhubcaller%02d", i),
			CallerQualifiedName: "pkg/hub." + caller,
			CallerKind:          "func",
			CalleeName:          "HotHub",
			CalleeLower:         "hothub",
			CalleeQualifiedName: "pkg/core.HotHub",
			Lang:                "go",
			Path:                path,
			TopDir:              "pkg",
			Line:                20 + i,
			Snippet:             "core.HotHub(t)",
			IsTest:              true,
		})
	}

	// 2. 20 leaf seeds with multi-hop callers (depth 1 -> depth 2 -> depth 3),
	//    with half of the seeds flowing through HotHub at hop 2 to trigger
	//    truncation (remainingCap <= 0) and high-fan-in cache misses.
	seeds := make([]string, 0, 24)
	seeds = append(seeds, "hothub")
	for s := 0; s < 20; s++ {
		leaf := fmt.Sprintf("Leaf%02d", s)
		leafLower := fmt.Sprintf("leaf%02d", s)
		seeds = append(seeds, leafLower)

		// 12 hop-1 callers (including duplicate call lines per caller to exercise dedup).
		for c1 := 0; c1 < 12; c1++ {
			mid := fmt.Sprintf("Mid_%02d_%02d", s, c1)
			midLower := fmt.Sprintf("mid_%02d_%02d", s, c1)
			path := fmt.Sprintf("pkg/svc/mid_%02d.go", s)
			pid := "file:" + path
			for dup := 0; dup < 2; dup++ {
				addEdge(pid, NativeCodeGraphEdge{
					CallerName:          mid,
					CallerLower:         midLower,
					CallerQualifiedName: "pkg/svc." + mid,
					CallerKind:          "func",
					CalleeName:          leaf,
					CalleeLower:         leafLower,
					CalleeQualifiedName: "pkg/leaf." + leaf,
					Lang:                "go",
					Path:                path,
					TopDir:              "pkg",
					Line:                10 + c1*4 + dup,
					Snippet:             leaf + "()",
				})
			}

			// 6 hop-2 callers for each mid symbol.
			for c2 := 0; c2 < 6; c2++ {
				top := fmt.Sprintf("Top_%02d_%02d_%02d", s, c1, c2)
				topLower := fmt.Sprintf("top_%02d_%02d_%02d", s, c1, c2)
				tpath := fmt.Sprintf("pkg/api/top_%02d.go", s)
				tpid := "file:" + tpath
				addEdge(tpid, NativeCodeGraphEdge{
					CallerName:          top,
					CallerLower:         topLower,
					CallerQualifiedName: "pkg/api." + top,
					CallerKind:          "func",
					CalleeName:          mid,
					CalleeLower:         midLower,
					CalleeQualifiedName: "pkg/svc." + mid,
					Lang:                "go",
					Path:                tpath,
					TopDir:              "pkg",
					Line:                30 + c1*8 + c2,
					Snippet:             mid + "()",
				})
				// 3 hop-3 callers for each top symbol.
				for c3 := 0; c3 < 3; c3++ {
					entry := fmt.Sprintf("Entry_%02d_%02d_%02d_%d", s, c1, c2, c3)
					epath := fmt.Sprintf("pkg/cmd/entry_%02d.go", s)
					epid := "file:" + epath
					addEdge(epid, NativeCodeGraphEdge{
						CallerName:          entry,
						CallerLower:         fmt.Sprintf("entry_%02d_%02d_%02d_%d", s, c1, c2, c3),
						CallerQualifiedName: "pkg/cmd." + entry,
						CallerKind:          "func",
						CalleeName:          top,
						CalleeLower:         topLower,
						CalleeQualifiedName: "pkg/api." + top,
						Lang:                "go",
						Path:                epath,
						TopDir:              "pkg",
						Line:                50 + c2*4 + c3,
						Snippet:             top + "()",
					})
				}
			}
		}

		// Connect HotHub as a hop-1 caller for even leaves so hop-2 hits the
		// 2,400-caller uncacheable partition and overflows DefaultCodeGraphReachCap.
		if s%2 == 0 {
			path := fmt.Sprintf("pkg/core/hothub_%02d.go", s)
			pid := "file:" + path
			addEdge(pid, NativeCodeGraphEdge{
				CallerName:          "HotHub",
				CallerLower:         "hothub",
				CallerQualifiedName: "pkg/core.HotHub",
				CallerKind:          "func",
				CalleeName:          leaf,
				CalleeLower:         leafLower,
				CalleeQualifiedName: "pkg/leaf." + leaf,
				Lang:                "go",
				Path:                path,
				TopDir:              "pkg",
				Line:                5 + s,
				Snippet:             leaf + "()",
			})
		}
	}

	if err := st.ReplaceFileCodeGraphEdgesBatch(byParent, nil, nil); err != nil {
		tb.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}
	return st, seeds
}

func BenchmarkComputeSeedReachLocked(b *testing.B) {
	st, seeds := buildReachBenchStore(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
		var scratch reachScratch
		st.codeGraphMu.RLock()
		var total int
		for _, seed := range seeds {
			rec, err := st.computeSeedReachLocked(seed, DefaultCodeGraphReachCap, cache, nil, &scratch)
			if err != nil {
				st.codeGraphMu.RUnlock()
				b.Fatalf("computeSeedReachLocked(%q): %v", seed, err)
			}
			total += len(rec.D1) + len(rec.D2) + len(rec.D3)
		}
		st.codeGraphMu.RUnlock()
		if total == 0 {
			b.Fatal("expected non-empty reach entries")
		}
	}
}

func TestComputeSeedReachLocked_ScratchReuseParityAndBounds(t *testing.T) {
	st, seeds := buildReachBenchStore(t)

	// 1. Compare fresh-scratch (nil) vs single reused reachScratch across all
	//    seeds (both cold and warm edgeCache passes), verifying bit-for-bit
	//    identical NativeReachRecord output.
	st.codeGraphMu.RLock()
	defer st.codeGraphMu.RUnlock()

	freshCache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
	want := make([]NativeReachRecord, len(seeds))
	for i, seed := range seeds {
		rec, err := st.computeSeedReachLocked(seed, DefaultCodeGraphReachCap, freshCache, nil, nil)
		if err != nil {
			t.Fatalf("fresh computeSeedReachLocked(%q): %v", seed, err)
		}
		want[i] = rec
	}

	reusedCache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
	var scratch reachScratch
	for pass := 0; pass < 2; pass++ {
		for i, seed := range seeds {
			got, err := st.computeSeedReachLocked(seed, DefaultCodeGraphReachCap, reusedCache, nil, &scratch)
			if err != nil {
				t.Fatalf("pass %d reused computeSeedReachLocked(%q): %v", pass, seed, err)
			}
			if !reflect.DeepEqual(got, want[i]) {
				t.Fatalf("pass %d seed %q mismatch:\n got D1=%d D2=%d D3=%d trunc=%v/%d\nwant D1=%d D2=%d D3=%d trunc=%v/%d",
					pass, seed,
					len(got.D1), len(got.D2), len(got.D3), got.Truncated, got.TruncatedDepth,
					len(want[i].D1), len(want[i].D2), len(want[i].D3), want[i].Truncated, want[i].TruncatedDepth)
			}
		}
	}

	// 2. Verify scratch capacities stay strictly bounded after an oversized seed
	//    followed by a small cap.
	var bigScratch reachScratch
	if _, err := st.computeSeedReachLocked("hothub", reachScratchMaxTopKCap+1024, reusedCache, nil, &bigScratch); err != nil {
		t.Fatalf("oversized computeSeedReachLocked: %v", err)
	}
	if _, err := st.computeSeedReachLocked("leaf01", 16, reusedCache, nil, &bigScratch); err != nil {
		t.Fatalf("small follow-up computeSeedReachLocked: %v", err)
	}
	if cap(bigScratch.top.items) > reachScratchMaxTopKCap {
		t.Fatalf("top.items cap=%d exceeds bound %d", cap(bigScratch.top.items), reachScratchMaxTopKCap)
	}
	if cap(bigScratch.edgesOut) > reachScratchMaxTopKCap {
		t.Fatalf("edgesOut cap=%d exceeds bound %d", cap(bigScratch.edgesOut), reachScratchMaxTopKCap)
	}
	if cap(bigScratch.frontier) > reachScratchMaxFrontierCap || cap(bigScratch.nextFrontier) > reachScratchMaxFrontierCap {
		t.Fatalf("frontier caps (%d, %d) exceed bound %d", cap(bigScratch.frontier), cap(bigScratch.nextFrontier), reachScratchMaxFrontierCap)
	}
	if cap(bigScratch.partBuf) > reachEdgeCacheMaxEdgesPerPart {
		t.Fatalf("partBuf cap=%d exceeds bound %d", cap(bigScratch.partBuf), reachEdgeCacheMaxEdgesPerPart)
	}
	// Verify zeroed backing-array invariant on retained top.items, edgesOut, and partBuf.
	for i, it := range bigScratch.top.items[:cap(bigScratch.top.items)] {
		if it != (rankedCallerEdge{}) {
			t.Fatalf("expected cleared top.items backing[%d], got %+v", i, it)
		}
	}
	for i, e := range bigScratch.edgesOut[:cap(bigScratch.edgesOut)] {
		if e != (NativeCodeGraphEdge{}) {
			t.Fatalf("expected cleared edgesOut backing[%d], got %+v", i, e)
		}
	}
	for i, e := range bigScratch.partBuf[:cap(bigScratch.partBuf)] {
		if e != (NativeCodeGraphEdge{}) {
			t.Fatalf("expected cleared partBuf backing[%d], got %+v", i, e)
		}
	}

	// 3. Verify oversized top.items, top.bySym, and edgesOut (> reachScratchMaxTopKCap)
	//    are dropped immediately on scan/seed exit without waiting for a smaller follow-up seed.
	t.Run("drops_oversized_top_and_edgesOut_on_exit", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		bigSt, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = bigSt.Close() }()

		const callers = reachScratchMaxTopKCap + 64
		byParent := make(map[string][]NativeCodeGraphEdge, 48)
		for i := 0; i < callers; i++ {
			path := fmt.Sprintf("pkg/big/c_%02d.go", i/100)
			pid := "file:" + path
			name := fmt.Sprintf("BigCaller%05d", i)
			byParent[pid] = append(byParent[pid], NativeCodeGraphEdge{
				CallerName:          name,
				CallerLower:         fmt.Sprintf("bigcaller%05d", i),
				CallerQualifiedName: "pkg/big." + name,
				CallerKind:          "func",
				CalleeName:          "MegaHub",
				CalleeLower:         "megahub",
				CalleeQualifiedName: "pkg/core.MegaHub",
				Lang:                "go",
				Path:                path,
				TopDir:              "pkg",
				ParentID:            pid,
				Line:                10 + (i % 100),
				Snippet:             "MegaHub()",
			})
		}
		if err := bigSt.ReplaceFileCodeGraphEdgesBatch(byParent, nil, nil); err != nil {
			t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
		}

		bigSt.codeGraphMu.RLock()
		var s reachScratch
		rec, err := bigSt.computeSeedReachLocked("megahub", callers, nil, nil, &s)
		bigSt.codeGraphMu.RUnlock()
		if err != nil {
			t.Fatalf("computeSeedReachLocked(megahub): %v", err)
		}
		if len(rec.D1) != callers {
			t.Fatalf("len(rec.D1) = %d, want %d", len(rec.D1), callers)
		}
		if s.top.items != nil {
			t.Fatalf("expected oversized top.items to be released (nil) on scan exit, got cap=%d", cap(s.top.items))
		}
		if s.top.bySym != nil {
			t.Fatalf("expected oversized top.bySym to be released (nil) on scan exit")
		}
		if s.edgesOut != nil {
			t.Fatalf("expected oversized edgesOut to be released (nil) on seed exit, got cap=%d", cap(s.edgesOut))
		}
		if s.seenCaller != nil {
			t.Fatalf("expected oversized seenCaller to be released (nil) on seed exit")
		}
		if s.visitedSym != nil {
			t.Fatalf("expected oversized visitedSym to be released (nil) on seed exit")
		}
	})
}

func TestBoundedCallerTopK_StructKeyNoAtCollision(t *testing.T) {
	top := newBoundedCallerTopK(4)
	top.offer(rankedCallerEdge{
		edge:   NativeCodeGraphEdge{CallerQualifiedName: "pkg@v2.Foo", Path: "a.go", Line: 10},
		symKey: callerSymKey{qual: "pkg@v2.Foo", path: "a.go"},
		seq:    1,
	})
	top.offer(rankedCallerEdge{
		edge:   NativeCodeGraphEdge{CallerQualifiedName: "pkg", Path: "v2.Foo@a.go", Line: 20},
		symKey: callerSymKey{qual: "pkg", path: "v2.Foo@a.go"},
		seq:    2,
	})
	got := top.sortedEdges()
	if len(got) != 2 {
		t.Fatalf("expected 2 distinct caller symbols without '@' collision, got %d: %+v", len(got), got)
	}
}

func BenchmarkRebuildCodeGraphReachIndexStreamingFallback(b *testing.B) {
	st, _ := buildReachBenchStore(b)
	prevBudget := reachTransientGraphBudget
	reachTransientGraphBudget = 1 // force streaming fallback path
	b.Cleanup(func() { reachTransientGraphBudget = prevBudget })

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stats, err := st.RebuildCodeGraphReachIndexWithCap(DefaultCodeGraphReachCap)
		if err != nil {
			b.Fatalf("RebuildCodeGraphReachIndexWithCap: %v", err)
		}
		if stats.SymbolsIndexed == 0 || stats.TruncatedSymbols == 0 {
			b.Fatalf("expected non-zero indexed & truncated symbols, got %+v", stats)
		}
	}
}
