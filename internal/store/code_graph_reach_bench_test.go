package store

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

// buildReachBenchStore populates a realistic multi-hop (depth 1/2/3) native
// code graph with both normal-fan-in callees and a high-fan-in hub (>
// reachEdgeCacheMaxEdgesPerPart) that exercises cache hits, cache misses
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

	// 1. High-fan-in hub callee ("hot_hub") with distinct callers across
	//    multiple files (> reachEdgeCacheMaxEdgesPerPart) plus test callers.
	const hubCallers = ((reachEdgeCacheMaxEdgesPerPart / 100) + 4) * 100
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
	var prevD1Ptr, prevD2Ptr, prevD3Ptr *NativeReachEntry
	var d1Reused, d2Reused, d3Reused bool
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
			// Verify empty tiers remain nil (never non-nil [:0]).
			if len(got.D1) == 0 && got.D1 != nil {
				t.Fatalf("pass %d seed %q: expected nil D1 when empty", pass, seed)
			}
			if len(got.D2) == 0 && got.D2 != nil {
				t.Fatalf("pass %d seed %q: expected nil D2 when empty", pass, seed)
			}
			if len(got.D3) == 0 && got.D3 != nil {
				t.Fatalf("pass %d seed %q: expected nil D3 when empty", pass, seed)
			}
			if len(got.D1) > 0 {
				if prevD1Ptr == &got.D1[0] {
					d1Reused = true
				}
				prevD1Ptr = &got.D1[0]
			}
			if len(got.D2) > 0 {
				if prevD2Ptr == &got.D2[0] {
					d2Reused = true
				}
				prevD2Ptr = &got.D2[0]
			}
			if len(got.D3) > 0 {
				if prevD3Ptr == &got.D3[0] {
					d3Reused = true
				}
				prevD3Ptr = &got.D3[0]
			}
		}
	}
	if !d1Reused || !d2Reused || !d3Reused {
		t.Fatalf("expected tier buffer reuse across seeds, got d1=%v d2=%v d3=%v", d1Reused, d2Reused, d3Reused)
	}

	// Verify a seed with empty tiers after populated tiers returns nil slices
	// and zeroes the unused backing array tails.
	emptyGot, err := st.computeSeedReachLocked("nonexistent_seed_xyz", DefaultCodeGraphReachCap, reusedCache, nil, &scratch)
	if err != nil {
		t.Fatalf("computeSeedReachLocked(nonexistent): %v", err)
	}
	emptyWant, err := st.computeSeedReachLocked("nonexistent_seed_xyz", DefaultCodeGraphReachCap, freshCache, nil, nil)
	if err != nil {
		t.Fatalf("fresh computeSeedReachLocked(nonexistent): %v", err)
	}
	if emptyGot.D1 != nil || emptyGot.D2 != nil || emptyGot.D3 != nil {
		t.Fatalf("expected nil D1/D2/D3 for empty seed, got D1=%v D2=%v D3=%v", emptyGot.D1 != nil, emptyGot.D2 != nil, emptyGot.D3 != nil)
	}
	if !reflect.DeepEqual(emptyGot, emptyWant) {
		t.Fatalf("empty seed mismatch: got=%+v want=%+v", emptyGot, emptyWant)
	}
	for i, e := range scratch.d1Buf[:cap(scratch.d1Buf)] {
		if e != (NativeReachEntry{}) {
			t.Fatalf("expected cleared d1Buf backing[%d], got %+v", i, e)
		}
	}
	for i, e := range scratch.d2Buf[:cap(scratch.d2Buf)] {
		if e != (NativeReachEntry{}) {
			t.Fatalf("expected cleared d2Buf backing[%d], got %+v", i, e)
		}
	}
	for i, e := range scratch.d3Buf[:cap(scratch.d3Buf)] {
		if e != (NativeReachEntry{}) {
			t.Fatalf("expected cleared d3Buf backing[%d], got %+v", i, e)
		}
	}
	scratch.clear()
	if scratch.d1Buf != nil || scratch.d2Buf != nil || scratch.d3Buf != nil || scratch.edgesOut != nil || scratch.partBuf != nil {
		t.Fatalf("expected scratch.clear() to release all retained buffers")
	}

	// 2. Verify scratch capacities stay strictly bounded after an oversized seed
	//    followed by a small cap, and verify unused tier tails are zeroed.
	var bigScratch reachScratch
	if _, err := st.computeSeedReachLocked("hothub", reachScratchMaxTopKCap+1024, reusedCache, nil, &bigScratch); err != nil {
		t.Fatalf("oversized computeSeedReachLocked: %v", err)
	}
	smallRec, err := st.computeSeedReachLocked("leaf01", 16, reusedCache, nil, &bigScratch)
	if err != nil {
		t.Fatalf("small follow-up computeSeedReachLocked: %v", err)
	}
	if cap(bigScratch.top.items) > reachScratchMaxTopKCap {
		t.Fatalf("top.items cap=%d exceeds bound %d", cap(bigScratch.top.items), reachScratchMaxTopKCap)
	}
	if cap(bigScratch.edgesOut) > reachScratchMaxTopKCap {
		t.Fatalf("edgesOut cap=%d exceeds bound %d", cap(bigScratch.edgesOut), reachScratchMaxTopKCap)
	}
	if cap(bigScratch.d1Buf) > reachScratchMaxTopKCap || cap(bigScratch.d2Buf) > reachScratchMaxTopKCap || cap(bigScratch.d3Buf) > reachScratchMaxTopKCap {
		t.Fatalf("tier buffer caps (%d, %d, %d) exceed bound %d", cap(bigScratch.d1Buf), cap(bigScratch.d2Buf), cap(bigScratch.d3Buf), reachScratchMaxTopKCap)
	}
	if cap(bigScratch.frontier) > reachScratchMaxFrontierCap || cap(bigScratch.nextFrontier) > reachScratchMaxFrontierCap {
		t.Fatalf("frontier caps (%d, %d) exceed bound %d", cap(bigScratch.frontier), cap(bigScratch.nextFrontier), reachScratchMaxFrontierCap)
	}
	if cap(bigScratch.partBuf) > reachEdgeCacheMaxEdgesPerPart {
		t.Fatalf("partBuf cap=%d exceeds bound %d", cap(bigScratch.partBuf), reachEdgeCacheMaxEdgesPerPart)
	}
	// Verify zeroed backing-array invariant on retained top.items, edgesOut, partBuf, and tier tails.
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
	for i, e := range bigScratch.d1Buf[len(smallRec.D1):cap(bigScratch.d1Buf)] {
		if e != (NativeReachEntry{}) {
			t.Fatalf("expected cleared d1Buf tail[%d], got %+v", len(smallRec.D1)+i, e)
		}
	}
	for i, e := range bigScratch.d2Buf[len(smallRec.D2):cap(bigScratch.d2Buf)] {
		if e != (NativeReachEntry{}) {
			t.Fatalf("expected cleared d2Buf tail[%d], got %+v", len(smallRec.D2)+i, e)
		}
	}
	for i, e := range bigScratch.d3Buf[len(smallRec.D3):cap(bigScratch.d3Buf)] {
		if e != (NativeReachEntry{}) {
			t.Fatalf("expected cleared d3Buf tail[%d], got %+v", len(smallRec.D3)+i, e)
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
		if s.d1Buf != nil {
			t.Fatalf("expected oversized d1Buf to be released (nil) on seed exit, got cap=%d", cap(s.d1Buf))
		}
		if s.d2Buf != nil || s.d3Buf != nil {
			t.Fatalf("expected empty d2Buf/d3Buf to stay nil, got caps (%d, %d)", cap(s.d2Buf), cap(s.d3Buf))
		}
	})
}

func TestScanSortedCallersLocked_CacheIntegrityAndFilteredDecodeParity(t *testing.T) {
	st, seeds := buildReachBenchStore(t)

	// Add a small shared-partition fixture where SeedA is itself a caller of
	// SharedCallee and also reaches SharedCallee through another caller, so
	// SeedA rejects edges via seedLower and seenCaller while populating
	// reachEdgeCache, and SeedB then consumes those exact edges from cache.
	extra := map[string][]NativeCodeGraphEdge{
		"file:pkg/cache/shared.go": {
			{
				CallerName:          "SeedA",
				CallerLower:         "seeda",
				CallerQualifiedName: "SeedA", // bare == qualified
				CallerKind:          "func",
				CalleeName:          "SharedCallee",
				CalleeLower:         "sharedcallee",
				CalleeQualifiedName: "SharedCallee", // bare == qualified
				Lang:                "go",
				Path:                "pkg/cache/shared.go",
				TopDir:              "pkg",
				ParentID:            "file:pkg/cache/shared.go",
				Line:                10,
				Snippet:             "SharedCallee(fromSeedA)",
			},
			{
				CallerName:          "AlreadySeenCaller",
				CallerLower:         "alreadyseencaller",
				CallerQualifiedName: "pkg/cache.AlreadySeenCaller",
				CallerKind:          "method",
				CalleeName:          "SharedCallee",
				CalleeLower:         "sharedcallee",
				CalleeQualifiedName: "pkg/cache.SharedCallee",
				Lang:                "go",
				Path:                "pkg/cache/shared.go",
				TopDir:              "pkg",
				ParentID:            "file:pkg/cache/shared.go",
				Line:                20,
				Snippet:             "SharedCallee(fromAlreadySeen)",
			},
			{
				CallerName:          "SharedCallee",
				CallerLower:         "sharedcallee",
				CallerQualifiedName: "pkg/cache.SharedCallee",
				CallerKind:          "func",
				CalleeName:          "SeedA",
				CalleeLower:         "seeda",
				CalleeQualifiedName: "SeedA",
				Lang:                "go",
				Path:                "pkg/cache/shared.go",
				TopDir:              "pkg",
				ParentID:            "file:pkg/cache/shared.go",
				Line:                30,
				Snippet:             "SeedA()",
			},
			{
				CallerName:          "AlreadySeenCaller",
				CallerLower:         "alreadyseencaller",
				CallerQualifiedName: "pkg/cache.AlreadySeenCaller",
				CallerKind:          "method",
				CalleeName:          "SeedA",
				CalleeLower:         "seeda",
				CalleeQualifiedName: "SeedA",
				Lang:                "go",
				Path:                "pkg/cache/shared.go",
				TopDir:              "pkg",
				ParentID:            "file:pkg/cache/shared.go",
				Line:                35,
				Snippet:             "SeedA(direct)",
			},
			{
				CallerName:          "SharedCallee",
				CallerLower:         "sharedcallee",
				CallerQualifiedName: "pkg/cache.SharedCallee",
				CallerKind:          "func",
				CalleeName:          "SeedB",
				CalleeLower:         "seedb",
				CalleeQualifiedName: "pkg/cache.SeedB",
				Lang:                "go",
				Path:                "pkg/cache/shared.go",
				TopDir:              "pkg",
				ParentID:            "file:pkg/cache/shared.go",
				Line:                40,
				Snippet:             "SeedB()",
			},
		},
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(extra, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch(extra): %v", err)
	}

	st.codeGraphMu.RLock()
	defer st.codeGraphMu.RUnlock()

	// 1. Multi-seed cache integrity (cacheOK == true):
	//    SeedA populates cache for "sharedcallee" while rejecting both SeedA
	//    (self via seedLower) and AlreadySeenCaller (already in seenCaller at hop 1).
	//    SeedB then reads "sharedcallee" from cache and MUST see intact Snippets,
	//    CalleeName, and CalleeQualifiedName for BOTH SeedA and AlreadySeenCaller.
	cache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
	var scratch reachScratch
	defer scratch.clear()

	recACached, err := st.computeSeedReachLocked("seeda", DefaultCodeGraphReachCap, cache, nil, &scratch)
	if err != nil {
		t.Fatalf("computeSeedReachLocked(seeda cached): %v", err)
	}
	recAUncached, err := st.computeSeedReachLocked("seeda", DefaultCodeGraphReachCap, nil, nil, nil)
	if err != nil {
		t.Fatalf("computeSeedReachLocked(seeda uncached): %v", err)
	}
	if !reflect.DeepEqual(recACached, recAUncached) {
		t.Fatalf("seeda cached vs uncached mismatch:\ncached=%+v\nuncached=%+v", recACached, recAUncached)
	}

	cachedEdges, ok := cache.get(reachCacheKey{calleeLower: "sharedcallee", testByte: '0'})
	if !ok || len(cachedEdges) != 2 {
		t.Fatalf("expected 2 cached edges for sharedcallee partition 0, got ok=%v len=%d", ok, len(cachedEdges))
	}
	for _, ce := range cachedEdges {
		if ce.Snippet == "" || ce.CalleeName == "" || ce.CalleeQualifiedName == "" || ce.TopDir == "" || ce.ParentID == "" {
			t.Fatalf("cached edge missing fields (cache-integrity violation): %+v", ce)
		}
	}

	recBCached, err := st.computeSeedReachLocked("seedb", DefaultCodeGraphReachCap, cache, nil, &scratch)
	if err != nil {
		t.Fatalf("computeSeedReachLocked(seedb cached): %v", err)
	}
	recBUncached, err := st.computeSeedReachLocked("seedb", DefaultCodeGraphReachCap, nil, nil, nil)
	if err != nil {
		t.Fatalf("computeSeedReachLocked(seedb uncached): %v", err)
	}
	if !reflect.DeepEqual(recBCached, recBUncached) {
		t.Fatalf("seedb cached vs uncached mismatch:\ncached=%+v\nuncached=%+v", recBCached, recBUncached)
	}
	if len(recBCached.D2) != 2 {
		t.Fatalf("expected 2 D2 callers for seedb (SeedA + AlreadySeenCaller), got %d: %+v", len(recBCached.D2), recBCached.D2)
	}
	for _, entry := range recBCached.D2 {
		if entry.Snippet == "" || entry.CalleeName == "" || entry.CalleeQualifiedName == "" {
			t.Fatalf("seedb D2 entry lost fields from cache: %+v", entry)
		}
	}

	// 2. Full parity between cache == nil (filtered decode throughout) and
	//    cache != nil (including high-fan-in HotHub where cacheOK flips false
	//    after reachEdgeCacheMaxEdgesPerPart edges).
	for _, seed := range seeds {
		uncached, err := st.computeSeedReachLocked(seed, DefaultCodeGraphReachCap, nil, nil, nil)
		if err != nil {
			t.Fatalf("uncached computeSeedReachLocked(%q): %v", seed, err)
		}
		cachedRec, err := st.computeSeedReachLocked(seed, DefaultCodeGraphReachCap, cache, nil, &scratch)
		if err != nil {
			t.Fatalf("cached computeSeedReachLocked(%q): %v", seed, err)
		}
		if !reflect.DeepEqual(cachedRec, uncached) {
			t.Fatalf("seed %q cached vs uncached mismatch:\ncached D1=%d D2=%d D3=%d trunc=%v/%d\nuncached D1=%d D2=%d D3=%d trunc=%v/%d",
				seed,
				len(cachedRec.D1), len(cachedRec.D2), len(cachedRec.D3), cachedRec.Truncated, cachedRec.TruncatedDepth,
				len(uncached.D1), len(uncached.D2), len(uncached.D3), uncached.Truncated, uncached.TruncatedDepth)
		}
	}
	if _, hubCached := cache.get(reachCacheKey{calleeLower: "hothub", testByte: '0'}); hubCached {
		t.Fatalf("expected high-fan-in hothub partition 0 (> %d edges) to remain uncached", reachEdgeCacheMaxEdgesPerPart)
	}

	// 3. checkOnly probe (remainingCap == 0) must match uncached result and
	//    must NOT insert partial edges into reachEdgeCache.
	probeCache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
	seen := map[callerSymKey]struct{}{
		{qual: "SeedA", path: "pkg/cache/shared.go"}: {},
	}
	gotProbeCached, err := st.scanSortedCallersLocked("sharedcallee", "pkg/cache.SharedCallee", "otherseed", seen, 0, probeCache, nil, &scratch)
	if err != nil {
		t.Fatalf("checkOnly scanSortedCallersLocked(cached): %v", err)
	}
	gotProbeUncached, err := st.scanSortedCallersLocked("sharedcallee", "pkg/cache.SharedCallee", "otherseed", seen, 0, nil, nil, nil)
	if err != nil {
		t.Fatalf("checkOnly scanSortedCallersLocked(uncached): %v", err)
	}
	if !reflect.DeepEqual(gotProbeCached, gotProbeUncached) || len(gotProbeCached) != 1 {
		t.Fatalf("checkOnly probe mismatch: cached=%+v uncached=%+v", gotProbeCached, gotProbeUncached)
	}
	if _, cachedAfterProbe := probeCache.get(reachCacheKey{calleeLower: "sharedcallee", testByte: '0'}); cachedAfterProbe {
		t.Fatalf("checkOnly probe must not populate reachEdgeCache")
	}

	// 4. Late exact-qualified caller scanned after the 2,048-edge cache cutoff
	//    must still displace earlier non-exact callers in the bounded top-K
	//    heap once cacheOK switches from true to false, while leaving the
	//    oversized partition uncached.
	t.Run("late_exact_caller_displaces_after_cache_cutoff", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		hubSt, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = hubSt.Close() }()

		const nonExactCallers = reachEdgeCacheMaxEdgesPerPart + 64
		byParent := make(map[string][]NativeCodeGraphEdge, 32)
		for i := 0; i < nonExactCallers; i++ {
			path := fmt.Sprintf("pkg/a/caller_%02d.go", i/100)
			pid := "file:" + path
			caller := fmt.Sprintf("NonExactCaller%04d", i)
			byParent[pid] = append(byParent[pid], NativeCodeGraphEdge{
				CallerName:          caller,
				CallerLower:         fmt.Sprintf("nonexactcaller%04d", i),
				CallerQualifiedName: "pkg/a." + caller,
				CallerKind:          "func",
				CalleeName:          "LateExactHub",
				CalleeLower:         "lateexacthub",
				CalleeQualifiedName: "pkg/other.LateExactHub",
				Lang:                "go",
				Path:                path,
				TopDir:              "pkg",
				ParentID:            pid,
				Line:                10 + (i % 100),
				Snippet:             "other.LateExactHub()",
			})
		}
		const latePath = "pkg/z/exact_late.go"
		const latePID = "file:" + latePath
		byParent[latePID] = []NativeCodeGraphEdge{
			{
				CallerName:          "LateExactCaller",
				CallerLower:         "lateexactcaller",
				CallerQualifiedName: "pkg/z.LateExactCaller",
				CallerKind:          "method",
				CalleeName:          "LateExactHub",
				CalleeLower:         "lateexacthub",
				CalleeQualifiedName: "pkg/target.LateExactHub",
				Lang:                "go",
				Path:                latePath,
				TopDir:              "pkg",
				ParentID:            latePID,
				Line:                77,
				Snippet:             "target.LateExactHub(exact)",
			},
		}
		if err := hubSt.ReplaceFileCodeGraphEdgesBatch(byParent, nil, nil); err != nil {
			t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
		}

		hubSt.codeGraphMu.RLock()
		defer hubSt.codeGraphMu.RUnlock()

		const smallCap = 8
		hubCache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
		var hubScratch reachScratch
		defer hubScratch.clear()

		gotCached, err := hubSt.scanSortedCallersLocked(
			"lateexacthub",
			"pkg/target.LateExactHub",
			"otherseed",
			nil,
			smallCap,
			hubCache,
			nil,
			&hubScratch,
		)
		if err != nil {
			t.Fatalf("scanSortedCallersLocked(cached): %v", err)
		}
		gotUncached, err := hubSt.scanSortedCallersLocked(
			"lateexacthub",
			"pkg/target.LateExactHub",
			"otherseed",
			nil,
			smallCap,
			nil,
			nil,
			nil,
		)
		if err != nil {
			t.Fatalf("scanSortedCallersLocked(uncached): %v", err)
		}
		if len(gotCached) != smallCap+1 {
			t.Fatalf("len(gotCached) = %d, want %d", len(gotCached), smallCap+1)
		}
		if !reflect.DeepEqual(gotCached, gotUncached) {
			t.Fatalf("cached vs uncached mismatch after cache cutoff:\ncached=%+v\nuncached=%+v", gotCached, gotUncached)
		}
		if gotCached[0].CallerName != "LateExactCaller" ||
			gotCached[0].Path != latePath ||
			gotCached[0].CalleeQualifiedName != "pkg/target.LateExactHub" ||
			gotCached[0].Snippet != "target.LateExactHub(exact)" {
			t.Fatalf("expected late exact-qualified caller to rank first after cache cutoff, got %+v", gotCached[0])
		}
		if _, cached := hubCache.get(reachCacheKey{calleeLower: "lateexacthub", testByte: '0'}); cached {
			t.Fatalf("expected partition exceeding %d edges to remain uncached", reachEdgeCacheMaxEdgesPerPart)
		}
	})
}

func TestCodeGraphDecodeInterningDedupAndUnicodeFold(t *testing.T) {
	// Verify known tokens intern with 0 allocations and unknown tokens fall back cleanly.
	for _, tok := range []string{"", "go", "typescript", "python", "rust", "func", "method", "file", "class"} {
		b := []byte(tok)
		if got := internCodeGraphToken(b); got != tok {
			t.Fatalf("internCodeGraphToken(%q) = %q", tok, got)
		}
	}
	if got := internCodeGraphToken([]byte("custom_dsl_lang")); got != "custom_dsl_lang" {
		t.Fatalf("unknown lang fallback = %q", got)
	}
	if got := internCodeGraphToken([]byte("custom_kind")); got != "custom_kind" {
		t.Fatalf("unknown kind fallback = %q", got)
	}

	// Verify decodeNativeEdgeGroup round-trip for known + unknown tokens,
	// identical bare/qualified names, empty qualified names, and repeated edges.
	edges := []NativeCodeGraphEdge{
		{
			CallerName:          "Alpha",
			CallerQualifiedName: "Alpha",
			CallerKind:          "func",
			CallerStartLine:     1,
			CallerEndLine:       10,
			CalleeName:          "Target",
			CalleeQualifiedName: "Target",
			Lang:                "custom_lang",
			Path:                "pkg/a.custom",
			TopDir:              "pkg",
			ParentID:            "file:pkg/a.custom",
			Line:                5,
			Snippet:             "Target()",
		},
		{
			CallerName:          "Alpha",
			CallerQualifiedName: "",
			CallerKind:          "custom_kind",
			CallerStartLine:     1,
			CallerEndLine:       10,
			CalleeName:          "Target",
			CalleeQualifiedName: "",
			Lang:                "custom_lang",
			Path:                "pkg/a.custom",
			TopDir:              "pkg",
			ParentID:            "file:pkg/a.custom",
			Line:                6,
			Snippet:             "Target()",
		},
		{
			CallerName:          "Beta",
			CallerQualifiedName: "pkg.Beta",
			CallerKind:          "method",
			CallerStartLine:     12,
			CallerEndLine:       20,
			CalleeName:          "Target",
			CalleeQualifiedName: "pkg.Target",
			Lang:                "custom_lang",
			Path:                "pkg/a.custom",
			TopDir:              "pkg",
			ParentID:            "file:pkg/a.custom",
			Line:                15,
			Snippet:             "pkg.Target(x)",
		},
	}
	raw := encodeNativeEdgeGroup(nil, edges)
	var decoded []NativeCodeGraphEdge
	if _, err := decodeNativeEdgeGroup(raw, "file:pkg/a.custom", func(e NativeCodeGraphEdge) bool {
		decoded = append(decoded, e)
		return true
	}); err != nil {
		t.Fatalf("decodeNativeEdgeGroup: %v", err)
	}
	wantEdges := append([]NativeCodeGraphEdge(nil), edges...)
	wantEdges[1].CallerQualifiedName = wantEdges[1].CallerName
	wantEdges[1].CalleeQualifiedName = wantEdges[1].CalleeName
	if !reflect.DeepEqual(decoded, wantEdges) {
		t.Fatalf("decodeNativeEdgeGroup mismatch:\n got=%+v\nwant=%+v", decoded, wantEdges)
	}

	// Verify decodeNativeReachRecord round-trip with known + unknown tokens and dedup.
	wantRec := NativeReachRecord{
		D1: []NativeReachEntry{
			{
				CallerName:          "Alpha",
				CallerQualifiedName: "Alpha",
				CallerKind:          "func",
				CallerStartLine:     1,
				CallerEndLine:       10,
				CalleeName:          "Target",
				CalleeQualifiedName: "Target",
				Lang:                "go",
				Path:                "pkg/a.go",
				Line:                5,
				Snippet:             "Target()",
			},
			{
				CallerName:          "Beta",
				CallerQualifiedName: "pkg.Beta",
				CallerKind:          "custom_kind",
				CallerStartLine:     12,
				CallerEndLine:       20,
				CalleeName:          "Target",
				CalleeQualifiedName: "pkg.Target",
				Lang:                "custom_lang",
				Path:                "pkg/a.go",
				Line:                15,
				Snippet:             "pkg.Target(x)",
				IsTest:              true,
			},
		},
		Truncated:      true,
		TruncatedDepth: 2,
	}
	rawRec := encodeNativeReachRecord(nil, wantRec)
	gotRec, err := decodeNativeReachRecord(rawRec)
	if err != nil {
		t.Fatalf("decodeNativeReachRecord: %v", err)
	}
	if !reflect.DeepEqual(gotRec, wantRec) {
		t.Fatalf("decodeNativeReachRecord mismatch:\n got=%+v\nwant=%+v", gotRec, wantRec)
	}

	// Verify equalFoldBytesString matches strings.EqualFold across ASCII and non-ASCII cases.
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"HotHub", "hothub", true},
		{"pkg/core.HotHub", "pkg/core.hothub", true},
		{"HotHub", "hothub2", false},
		{"Σ", "ς", true},
		{"K", "k", true},
		{"k", "K", true},
		{"ſ", "s", true},
		{"αβ", "ΑΒ", true},
		{"αβ", "αγ", false},
	} {
		if got := equalFoldBytesString([]byte(tc.a), tc.b); got != tc.want {
			t.Fatalf("equalFoldBytesString(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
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
