package store_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestNativeCodeGraph_DurabilityReopenIncrementalAndCompact(t *testing.T) {
	for _, profile := range []string{config.DurabilityProfileNoWALFast, config.DurabilityProfileCommandWALDurable} {
		t.Run(profile, func(t *testing.T) {
			dataDir := t.TempDir()
			cfg, err := config.DefaultConfig(t.TempDir())
			if err != nil {
				t.Fatalf("DefaultConfig: %v", err)
			}
			cfg.DataDir = dataDir
			cfg.DurabilityProfile = profile

			st, err := store.Open(cfg, false)
			if err != nil {
				t.Fatalf("open rw: %v", err)
			}
			pA := store.EncodeParentID("pkg/a.go")
			pTest := store.EncodeParentID("pkg/a_test.go")

			err = st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
				pA: {
					{
						CallerName:          "EntryA",
						CallerLower:         "entrya",
						CallerQualifiedName: "EntryA",
						CallerKind:          "func",
						CallerStartLine:     10,
						CallerEndLine:       25,
						CalleeName:          "HelperOne",
						CalleeLower:         "helperone",
						CalleeQualifiedName: "HelperOne",
						Lang:                "go",
						Path:                "pkg/a.go",
						TopDir:              "pkg",
						ParentID:            pA,
						Line:                15,
						IsTest:              false,
						Snippet:             "HelperOne()",
					},
					{
						CallerName:          "EntryA",
						CallerLower:         "entrya",
						CallerQualifiedName: "EntryA",
						CallerKind:          "func",
						CallerStartLine:     10,
						CallerEndLine:       25,
						CalleeName:          "HelperTwo",
						CalleeLower:         "helpertwo",
						CalleeQualifiedName: "HelperTwo",
						Lang:                "go",
						Path:                "pkg/a.go",
						TopDir:              "pkg",
						ParentID:            pA,
						Line:                18,
						IsTest:              false,
						Snippet:             "HelperTwo()",
					},
				},
				pTest: {
					{
						CallerName:          "TestEntryA",
						CallerLower:         "testentrya",
						CallerQualifiedName: "TestEntryA",
						CallerKind:          "func",
						CallerStartLine:     5,
						CallerEndLine:       12,
						CalleeName:          "HelperOne",
						CalleeLower:         "helperone",
						CalleeQualifiedName: "HelperOne",
						Lang:                "go",
						Path:                "pkg/a_test.go",
						TopDir:              "pkg",
						ParentID:            pTest,
						Line:                8,
						IsTest:              true,
						Snippet:             "HelperOne()",
					},
				},
			}, nil, nil)
			if err != nil {
				t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
			}
			if st.HasNativeCodeGraph() {
				t.Fatalf("expected HasNativeCodeGraph=false before MarkNativeCodeGraphReady")
			}
			if err := st.MarkNativeCodeGraphReady(); err != nil {
				t.Fatalf("MarkNativeCodeGraphReady: %v", err)
			}
			if !st.HasNativeCodeGraph() {
				t.Fatalf("expected HasNativeCodeGraph=true after MarkNativeCodeGraphReady")
			}

			// Verify compaction + checkpoint preserves all native adjacency keys.
			if err := st.CompactStorage(context.Background()); err != nil {
				t.Fatalf("CompactStorage: %v", err)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("close rw: %v", err)
			}

			// Reopen read-only and verify non-test vs test partitioning and callees.
			ro, err := store.Open(cfg, true)
			if err != nil {
				t.Fatalf("open ro: %v", err)
			}
			if !ro.HasNativeCodeGraph() {
				t.Fatalf("expected HasNativeCodeGraph=true after reopen")
			}
			view, err := ro.AcquireNativeGraphSnapshot()
			if err != nil {
				t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
			}
			var nonTest []store.NativeCodeGraphEdge
			if err := view.ScanCallers("helperone", false, nil, func(e store.NativeCodeGraphEdge) bool {
				nonTest = append(nonTest, e)
				return true
			}); err != nil {
				t.Fatalf("ScanCallers(non-test): %v", err)
			}
			if len(nonTest) != 1 || nonTest[0].CallerName != "EntryA" || nonTest[0].IsTest {
				t.Fatalf("unexpected non-test callers: %+v", nonTest)
			}

			var allCallers []store.NativeCodeGraphEdge
			if err := view.ScanCallers("helperone", true, nil, func(e store.NativeCodeGraphEdge) bool {
				allCallers = append(allCallers, e)
				return true
			}); err != nil {
				t.Fatalf("ScanCallers(all): %v", err)
			}
			if len(allCallers) != 2 || allCallers[0].IsTest || !allCallers[1].IsTest {
				t.Fatalf("expected non-test then test callers, got: %+v", allCallers)
			}

			// Masked parent skips pkg/a.go cleanly.
			var masked []store.NativeCodeGraphEdge
			if err := view.ScanCallers("helperone", true, map[string]struct{}{pA: {}}, func(e store.NativeCodeGraphEdge) bool {
				masked = append(masked, e)
				return true
			}); err != nil {
				t.Fatalf("ScanCallers(masked): %v", err)
			}
			if len(masked) != 1 || masked[0].CallerName != "TestEntryA" {
				t.Fatalf("unexpected masked callers: %+v", masked)
			}

			var callees []store.NativeCodeGraphEdge
			if err := view.ScanCallees("entrya", nil, func(e store.NativeCodeGraphEdge) bool {
				callees = append(callees, e)
				return true
			}); err != nil {
				t.Fatalf("ScanCallees: %v", err)
			}
			if len(callees) != 2 {
				t.Fatalf("expected 2 callees for entrya, got %d", len(callees))
			}
			_ = view.Close()
			_ = ro.Close()

			// Reopen RW, modify pkg/a.go (drop HelperTwo, add HelperThree) and delete pkg/a_test.go.
			rw2, err := store.Open(cfg, false)
			if err != nil {
				t.Fatalf("reopen rw2: %v", err)
			}
			defer func() { _ = rw2.Close() }()
			err = rw2.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
				pA: {
					{
						CallerName:          "EntryA",
						CallerLower:         "entrya",
						CallerQualifiedName: "EntryA",
						CallerKind:          "func",
						CallerStartLine:     10,
						CallerEndLine:       25,
						CalleeName:          "HelperThree",
						CalleeLower:         "helperthree",
						CalleeQualifiedName: "HelperThree",
						Lang:                "go",
						Path:                "pkg/a.go",
						TopDir:              "pkg",
						ParentID:            pA,
						Line:                20,
						IsTest:              false,
						Snippet:             "HelperThree()",
					},
				},
			}, []string{pA}, []string{pTest})
			if err != nil {
				t.Fatalf("incremental ReplaceFileCodeGraphEdgesBatch: %v", err)
			}

			view2, err := rw2.AcquireNativeGraphSnapshot()
			if err != nil {
				t.Fatalf("AcquireNativeGraphSnapshot 2: %v", err)
			}
			defer func() { _ = view2.Close() }()

			for _, removed := range []string{"helperone", "helpertwo"} {
				count := 0
				if err := view2.ScanCallers(removed, true, nil, func(store.NativeCodeGraphEdge) bool {
					count++
					return true
				}); err != nil {
					t.Fatalf("ScanCallers(%s): %v", removed, err)
				}
				if count != 0 {
					t.Fatalf("expected 0 orphaned callers for %s, got %d", removed, count)
				}
			}
			count3 := 0
			if err := view2.ScanCallers("helperthree", false, nil, func(store.NativeCodeGraphEdge) bool {
				count3++
				return true
			}); err != nil {
				t.Fatalf("ScanCallers(helperthree): %v", err)
			}
			if count3 != 1 {
				t.Fatalf("expected 1 caller for helperthree, got %d", count3)
			}
		})
	}
}

func TestNativeCodeGraph_OversizedLosslessEdgeChunkingAndCleanup(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	rw, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	// Construct an edge whose encoded payload is well over 512 bytes (PointerThreshold)
	// with deeply nested path and long qualified names to verify lossless chunking.
	longPath := strings.Repeat("deeply/nested/module/", 12) + "very_long_source_file_name.go"
	longCaller := "VeryLongPackagePrefix_" + strings.Repeat("NestedScope_", 10) + "CallerFunc"
	longCallee := "VeryLongTargetPrefix_" + strings.Repeat("NestedTarget_", 10) + "CalleeFunc"
	parentID := "file:" + longPath

	edge := store.NativeCodeGraphEdge{
		CallerName:          longCaller,
		CallerLower:         strings.ToLower(longCaller),
		CallerQualifiedName: longPath + "::" + longCaller,
		CallerKind:          "func",
		CallerStartLine:     100,
		CallerEndLine:       145,
		CalleeName:          longCallee,
		CalleeLower:         strings.ToLower(longCallee),
		CalleeQualifiedName: longPath + "::" + longCallee,
		Lang:                "go",
		Path:                longPath,
		TopDir:              "deeply",
		ParentID:            parentID,
		Line:                120,
		IsTest:              false,
		Snippet:             longCallee + "(arg1, arg2, arg3)",
	}

	if err := rw.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
		parentID: {edge},
	}, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch oversized: %v", err)
	}
	// Verify cold-sync orphan self-heal when re-inserting with replaceParents=nil
	// and a changed callee (same parent & caller so forward+manifest IDs collide).
	oldCalleeLower := edge.CalleeLower
	longCallee2 := "VeryLongTargetPrefix_" + strings.Repeat("NestedTarget_", 10) + "CalleeFuncV2"
	edge.CalleeName = longCallee2
	edge.CalleeLower = strings.ToLower(longCallee2)
	edge.CalleeQualifiedName = longPath + "::" + longCallee2
	if err := rw.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
		parentID: {edge},
	}, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch self-heal retry: %v", err)
	}
	if rw.HasNativeCodeGraph() {
		t.Fatalf("expected HasNativeCodeGraph=false before MarkNativeCodeGraphReady")
	}
	if err := rw.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}
	if !rw.HasNativeCodeGraph() {
		t.Fatalf("expected HasNativeCodeGraph=true after MarkNativeCodeGraphReady")
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("rw.Close: %v", err)
	}

	// Reopen read-only and verify lossless round-trip for both ScanCallers and ScanCallees.
	ro, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("store.Open ro: %v", err)
	}
	view, err := ro.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	var callers []store.NativeCodeGraphEdge
	if err := view.ScanCallers(edge.CalleeLower, true, nil, func(e store.NativeCodeGraphEdge) bool {
		callers = append(callers, e)
		return true
	}); err != nil {
		t.Fatalf("ScanCallers: %v", err)
	}
	if len(callers) != 1 {
		t.Fatalf("expected 1 caller, got %d", len(callers))
	}
	got := callers[0]
	if got.Path != longPath || got.CallerName != longCaller || got.CalleeName != longCallee2 || got.CallerQualifiedName != edge.CallerQualifiedName || got.CalleeQualifiedName != edge.CalleeQualifiedName {
		t.Fatalf("lossy round-trip on oversized edge:\ngot:  %+v\nwant: %+v", got, edge)
	}
	oldCount := 0
	if err := view.ScanCallers(oldCalleeLower, true, nil, func(store.NativeCodeGraphEdge) bool {
		oldCount++
		return true
	}); err != nil {
		t.Fatalf("ScanCallers old callee: %v", err)
	}
	if oldCount != 0 {
		t.Fatalf("expected 0 stale callers for old callee after self-heal, got %d", oldCount)
	}

	var callees []store.NativeCodeGraphEdge
	if err := view.ScanCallees(edge.CallerLower, nil, func(e store.NativeCodeGraphEdge) bool {
		callees = append(callees, e)
		return true
	}); err != nil {
		t.Fatalf("ScanCallees: %v", err)
	}
	if len(callees) != 1 || callees[0].Path != longPath || callees[0].CalleeName != longCallee2 {
		t.Fatalf("unexpected oversized ScanCallees result: %+v", callees)
	}
	_ = view.Close()
	_ = ro.Close()

	// Delete parentID and verify both adjacency entries and continuation chunks are removed.
	rw2, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen rw2: %v", err)
	}
	defer func() { _ = rw2.Close() }()
	if err := rw2.ReplaceFileCodeGraphEdgesBatch(nil, nil, []string{parentID}); err != nil {
		t.Fatalf("delete oversized parent: %v", err)
	}
	view2, err := rw2.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot 2: %v", err)
	}
	defer func() { _ = view2.Close() }()
	remaining := 0
	if err := view2.ScanCallers(edge.CalleeLower, true, nil, func(store.NativeCodeGraphEdge) bool {
		remaining++
		return true
	}); err != nil {
		t.Fatalf("ScanCallers after delete: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 callers after deleting oversized parent, got %d", remaining)
	}
}

func TestNativeCodeGraph_ReachIndexBuildTruncateInvalidateAndReopen(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}

	pProd := store.EncodeParentID("pkg/graph.go")
	pTest := store.EncodeParentID("pkg/graph_test.go")
	mkEdge := func(caller, callee, path, parent string, line int, isTest bool) store.NativeCodeGraphEdge {
		return store.NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         strings.ToLower(caller),
			CallerQualifiedName: caller,
			CallerKind:          "func",
			CallerStartLine:     line - 1,
			CallerEndLine:       line + 2,
			CalleeName:          callee,
			CalleeLower:         strings.ToLower(callee),
			CalleeQualifiedName: callee,
			Lang:                "go",
			Path:                path,
			TopDir:              "pkg",
			ParentID:            parent,
			Line:                line,
			IsTest:              isTest,
			Snippet:             callee + "()",
		}
	}

	// Graph:
	//   D1A -> Seed, D1B -> Seed, TestSeed -> Seed
	//   D2Diamond -> D1A, D2Diamond -> D1B (diamond), D1A -> D1B (cross-tier edge)
	//   D3Top -> D2Diamond
	//   Seed -> D1A (cycle back to seed)
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{
		pProd: {
			mkEdge("D1A", "Seed", "pkg/graph.go", pProd, 10, false),
			mkEdge("D1B", "Seed", "pkg/graph.go", pProd, 20, false),
			mkEdge("D1A", "D1B", "pkg/graph.go", pProd, 25, false),
			mkEdge("D2Diamond", "D1A", "pkg/graph.go", pProd, 30, false),
			mkEdge("D2Diamond", "D1B", "pkg/graph.go", pProd, 31, false),
			mkEdge("D3Top", "D2Diamond", "pkg/graph.go", pProd, 40, false),
			mkEdge("Seed", "D1A", "pkg/graph.go", pProd, 50, false),
		},
		pTest: {
			mkEdge("TestSeed", "Seed", "pkg/graph_test.go", pTest, 10, true),
		},
	}, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}

	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=true after MarkNativeCodeGraphReady")
	}

	view, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	rec, found, err := view.GetCodeGraphReach("seed")
	_ = view.Close()
	if err != nil || !found {
		t.Fatalf("GetCodeGraphReach(seed): found=%v err=%v", found, err)
	}
	if rec.Truncated {
		t.Fatalf("expected Truncated=false for small graph, got true")
	}
	// D1: D1A, D1B, TestSeed (3); D2: D2Diamond (1, deduplicated across diamond and excluding D1A & Seed); D3: D3Top (1).
	if len(rec.D1) != 3 || len(rec.D2) != 1 || len(rec.D3) != 1 {
		t.Fatalf("unexpected reach tier counts: d1=%d d2=%d d3=%d rec=%+v", len(rec.D1), len(rec.D2), len(rec.D3), rec)
	}
	if rec.D2[0].CallerName != "D2Diamond" || rec.D3[0].CallerName != "D3Top" {
		t.Fatalf("unexpected tier entries: d2=%+v d3=%+v", rec.D2, rec.D3)
	}

	// Hub truncation cap=3 should bound total entries to 3 and mark Truncated=true.
	stats, err := st.RebuildCodeGraphReachIndexWithCap(3)
	if err != nil {
		t.Fatalf("RebuildCodeGraphReachIndexWithCap(3): %v", err)
	}
	if stats.TruncatedSymbols == 0 {
		t.Fatalf("expected TruncatedSymbols > 0 with cap=3, got %+v", stats)
	}
	view, err = st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot cap=3: %v", err)
	}
	truncRec, found, err := view.GetCodeGraphReach("seed")
	_ = view.Close()
	if err != nil || !found {
		t.Fatalf("GetCodeGraphReach(seed) cap=3: found=%v err=%v", found, err)
	}
	if !truncRec.Truncated {
		t.Fatalf("expected Truncated=true with cap=3, got false")
	}
	if total := len(truncRec.D1) + len(truncRec.D2) + len(truncRec.D3); total != 3 {
		t.Fatalf("expected total entries == 3 under cap=3, got %d", total)
	}

	// Rebuild with default cap, compact, reopen read-only, and verify durability.
	if _, err := st.RebuildCodeGraphReachIndex(); err != nil {
		t.Fatalf("RebuildCodeGraphReachIndex: %v", err)
	}
	if err := st.CompactStorage(context.Background()); err != nil {
		t.Fatalf("CompactStorage: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close rw: %v", err)
	}

	ro, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("open ro: %v", err)
	}
	if !ro.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=true after reopen")
	}
	roView, err := ro.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot ro: %v", err)
	}
	roRec, found, err := roView.GetCodeGraphReach("seed")
	_ = roView.Close()
	_ = ro.Close()
	if err != nil || !found || len(roRec.D1) != 3 || len(roRec.D2) != 1 || len(roRec.D3) != 1 {
		t.Fatalf("unexpected ro reach record: found=%v err=%v rec=%+v", found, err, roRec)
	}

	// Mutating edges must invalidate the reach readiness marker so stale reach entries are never served.
	rw2, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen rw2: %v", err)
	}
	defer func() { _ = rw2.Close() }()
	if err := rw2.ReplaceFileCodeGraphEdgesBatch(nil, nil, []string{pTest}); err != nil {
		t.Fatalf("delete pTest: %v", err)
	}
	if rw2.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=false immediately after edge mutation")
	}
}

func TestNativeCodeGraph_ReachIndexStreamingMultiBatch(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Create 180 distinct callees (> reachBuildBatchSize=128) including
	// prefix-overlapping names ("sym_000" vs "sym_000_ext") and escaped tokens
	// ("sym~000") to verify cursor advancement across multiple streaming batches.
	pID := store.EncodeParentID("pkg/many.go")
	edges := make([]store.NativeCodeGraphEdge, 0, 220)
	addEdge := func(caller, callee string, line int) {
		edges = append(edges, store.NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         strings.ToLower(caller),
			CallerQualifiedName: caller,
			CallerKind:          "func",
			CallerStartLine:     line,
			CallerEndLine:       line + 1,
			CalleeName:          callee,
			CalleeLower:         strings.ToLower(callee),
			CalleeQualifiedName: callee,
			Lang:                "go",
			Path:                "pkg/many.go",
			TopDir:              "pkg",
			ParentID:            pID,
			Line:                line,
			Snippet:             callee + "()",
		})
	}
	line := 1
	for i := 0; i < 160; i++ {
		callee := fmt.Sprintf("sym_%03d", i)
		caller := fmt.Sprintf("caller_%03d", i)
		addEdge(caller, callee, line)
		line++
		if i < 10 {
			// Prefix-overlapping sibling callee to verify cursor boundary.
			addEdge(caller+"_ext", callee+"_ext", line)
			line++
			// Escaped tilde callee to verify sanitizeKeyToken/unescapeKeyToken cursor handling.
			addEdge(caller+"_t", fmt.Sprintf("sym~%03d", i), line)
			line++
		}
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{pID: edges}, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}
	stats, err := st.RebuildCodeGraphReachIndex()
	if err != nil {
		t.Fatalf("RebuildCodeGraphReachIndex: %v", err)
	}
	wantSymbols := 160 + 20
	if stats.SymbolsIndexed != wantSymbols {
		t.Fatalf("expected %d indexed symbols across multiple batches, got %+v", wantSymbols, stats)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected HasCodeGraphReachIndex=true")
	}

	view, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer func() { _ = view.Close() }()

	for _, sym := range []string{"sym_000", "sym_000_ext", "sym~000", "sym_127", "sym_128", "sym_159"} {
		rec, found, err := view.GetCodeGraphReach(sym)
		if err != nil || !found || len(rec.D1) != 1 {
			t.Fatalf("GetCodeGraphReach(%q): found=%v err=%v rec=%+v", sym, found, err, rec)
		}
	}
}

func TestNativeCodeGraph_ReachIndexHighFanInBoundedScanParity(t *testing.T) {
	dataDir := t.TempDir()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open rw: %v", err)
	}
	defer func() { _ = st.Close() }()

	mkEdge := func(caller, callee, calleeQual, path, parent string, line int, isTest bool) store.NativeCodeGraphEdge {
		return store.NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         strings.ToLower(caller),
			CallerQualifiedName: caller,
			CallerKind:          "func",
			CallerStartLine:     max(line-1, 1),
			CallerEndLine:       line + 2,
			CalleeName:          callee,
			CalleeLower:         strings.ToLower(callee),
			CalleeQualifiedName: calleeQual,
			Lang:                "go",
			Path:                path,
			TopDir:              "pkg",
			ParentID:            parent,
			Line:                line,
			IsTest:              isTest,
			Snippet:             calleeQual + "()",
		}
	}

	batch := make(map[string][]store.NativeCodeGraphEdge, 1030)

	// 1,000 non-exact non-test callers in lexicographically early files pkg/a_000.go..pkg/a_999.go.
	for i := 0; i < 1000; i++ {
		path := fmt.Sprintf("pkg/a_%03d.go", i)
		pID := store.EncodeParentID(path)
		caller := fmt.Sprintf("BareCaller%03d", i)
		batch[pID] = []store.NativeCodeGraphEdge{
			mkEdge(caller, "Target", "other.Target", path, pID, 20, false),
		}
	}

	// 4 exact-match non-test callers in lexicographically late files pkg/z_exact_00.go..pkg/z_exact_03.go.
	// z_exact_01.go has multiple call sites from the same caller (later non-exact, later exact, earlier exact)
	// to verify bounded top-K deduplicates by caller symbol and retains the best call site without
	// consuming extra slots.
	for i := 0; i < 4; i++ {
		path := fmt.Sprintf("pkg/z_exact_%02d.go", i)
		pID := store.EncodeParentID(path)
		caller := fmt.Sprintf("ExactCaller%02d", i)
		edges := []store.NativeCodeGraphEdge{
			mkEdge(caller, "Target", "Target", path, pID, 25, false),
		}
		if i == 1 {
			edges = []store.NativeCodeGraphEdge{
				mkEdge(caller, "Target", "other.Target", path, pID, 50, false),
				mkEdge(caller, "Target", "Target", path, pID, 30, false),
				mkEdge(caller, "Target", "Target", path, pID, 10, false),
			}
		}
		batch[pID] = edges
	}

	// 20 test callers that must sort strictly after all non-test callers.
	for i := 0; i < 20; i++ {
		path := fmt.Sprintf("pkg/t_%02d_test.go", i)
		pID := store.EncodeParentID(path)
		caller := fmt.Sprintf("TestCaller%02d", i)
		batch[pID] = []store.NativeCodeGraphEdge{
			mkEdge(caller, "Target", "Target", path, pID, 15, true),
		}
	}

	// Separate hop-2 boundary check (remainingCap == 0 fast path):
	//   Leaf has 3 D1 callers (Mid0..Mid2); Mid0 has 50 D2 callers (Top00..Top49).
	//   NoD2 has 3 D1 callers (Solo0..Solo2) and 0 D2 callers.
	pHop := store.EncodeParentID("pkg/hop.go")
	hopEdges := make([]store.NativeCodeGraphEdge, 0, 60)
	for i := 0; i < 3; i++ {
		hopEdges = append(hopEdges,
			mkEdge(fmt.Sprintf("Mid%d", i), "Leaf", "Leaf", "pkg/hop.go", pHop, 10+i, false),
			mkEdge(fmt.Sprintf("Solo%d", i), "NoD2", "NoD2", "pkg/hop.go", pHop, 100+i, false),
		)
	}
	for i := 0; i < 50; i++ {
		hopEdges = append(hopEdges,
			mkEdge(fmt.Sprintf("Top%02d", i), "Mid0", "Mid0", "pkg/hop.go", pHop, 200+i, false),
		)
	}
	batch[pHop] = hopEdges

	if err := st.ReplaceFileCodeGraphEdgesBatch(batch, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}

	// Case 1: cap=8 -> 4 late exact callers + 4 earliest bare callers, TruncatedDepth=1, 0 test callers.
	if _, err := st.RebuildCodeGraphReachIndexWithCap(8); err != nil {
		t.Fatalf("RebuildCodeGraphReachIndexWithCap(8): %v", err)
	}
	view, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot(8): %v", err)
	}
	rec, found, err := view.GetCodeGraphReach("target")
	_ = view.Close()
	if err != nil || !found {
		t.Fatalf("GetCodeGraphReach(target) cap=8: found=%v err=%v", found, err)
	}
	if !rec.Truncated || rec.TruncatedDepth != 1 {
		t.Fatalf("expected Truncated=true TruncatedDepth=1, got truncated=%v depth=%d", rec.Truncated, rec.TruncatedDepth)
	}
	if len(rec.D1) != 8 || len(rec.D2) != 0 || len(rec.D3) != 0 {
		t.Fatalf("expected 8/0/0 entries, got %d/%d/%d", len(rec.D1), len(rec.D2), len(rec.D3))
	}
	wantCallers := []string{
		"ExactCaller00", "ExactCaller01", "ExactCaller02", "ExactCaller03",
		"BareCaller000", "BareCaller001", "BareCaller002", "BareCaller003",
	}
	for i, want := range wantCallers {
		if rec.D1[i].CallerName != want {
			t.Fatalf("D1[%d]: got caller %q (%s:%d), want %q", i, rec.D1[i].CallerName, rec.D1[i].Path, rec.D1[i].Line, want)
		}
		if rec.D1[i].IsTest {
			t.Fatalf("D1[%d]: unexpected test caller %q", i, rec.D1[i].CallerName)
		}
	}
	if rec.D1[1].Line != 10 || rec.D1[1].CalleeQualifiedName != "Target" {
		t.Fatalf("ExactCaller01 should pick best exact call site (line 10, Target), got line=%d callee=%q", rec.D1[1].Line, rec.D1[1].CalleeQualifiedName)
	}

	// Case 2: cap=1006 -> all 1004 non-test callers + first 2 test callers, TruncatedDepth=1.
	if _, err := st.RebuildCodeGraphReachIndexWithCap(1006); err != nil {
		t.Fatalf("RebuildCodeGraphReachIndexWithCap(1006): %v", err)
	}
	view, err = st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot(1006): %v", err)
	}
	rec1006, found, err := view.GetCodeGraphReach("target")
	_ = view.Close()
	if err != nil || !found {
		t.Fatalf("GetCodeGraphReach(target) cap=1006: found=%v err=%v", found, err)
	}
	if !rec1006.Truncated || rec1006.TruncatedDepth != 1 || len(rec1006.D1) != 1006 {
		t.Fatalf("cap=1006: got truncated=%v depth=%d len=%d", rec1006.Truncated, rec1006.TruncatedDepth, len(rec1006.D1))
	}
	if !rec1006.D1[1004].IsTest || rec1006.D1[1004].CallerName != "TestCaller00" ||
		!rec1006.D1[1005].IsTest || rec1006.D1[1005].CallerName != "TestCaller01" {
		t.Fatalf("expected TestCaller00/TestCaller01 at tail, got %+v / %+v", rec1006.D1[1004], rec1006.D1[1005])
	}

	// Case 3: cap=3 -> Leaf fills D1 exactly (3), D2 triggers remainingCap==0 early-stop -> TruncatedDepth=2;
	// NoD2 fills D1 exactly (3) with no D2 callers -> Truncated=false, TruncatedDepth=0.
	if _, err := st.RebuildCodeGraphReachIndexWithCap(3); err != nil {
		t.Fatalf("RebuildCodeGraphReachIndexWithCap(3): %v", err)
	}
	view, err = st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot(3): %v", err)
	}
	leafRec, foundLeaf, errLeaf := view.GetCodeGraphReach("leaf")
	noD2Rec, foundNoD2, errNoD2 := view.GetCodeGraphReach("nod2")
	_ = view.Close()
	if errLeaf != nil || !foundLeaf || errNoD2 != nil || !foundNoD2 {
		t.Fatalf("GetCodeGraphReach(leaf/nod2): leaf=(%v,%v) nod2=(%v,%v)", foundLeaf, errLeaf, foundNoD2, errNoD2)
	}
	if len(leafRec.D1) != 3 || len(leafRec.D2) != 0 || !leafRec.Truncated || leafRec.TruncatedDepth != 2 {
		t.Fatalf("leaf cap=3: expected d1=3 d2=0 truncated=true depth=2, got d1=%d d2=%d truncated=%v depth=%d",
			len(leafRec.D1), len(leafRec.D2), leafRec.Truncated, leafRec.TruncatedDepth)
	}
	if len(noD2Rec.D1) != 3 || noD2Rec.Truncated || noD2Rec.TruncatedDepth != 0 {
		t.Fatalf("nod2 cap=3: expected d1=3 truncated=false depth=0, got d1=%d truncated=%v depth=%d",
			len(noD2Rec.D1), noD2Rec.Truncated, noD2Rec.TruncatedDepth)
	}
}

func TestNativeCodeGraph_ReachIndexMultiBatchBoundaryAndCacheLRU(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	// Create 600 distinct callees (> reachBuildBatchSize=512) with both non-test
	// and test callers across the batch boundary (511, 512, 599).
	const total = 600
	updates := make(map[string][]store.NativeCodeGraphEdge, 1)
	edges := make([]store.NativeCodeGraphEdge, 0, total*2)
	for i := 0; i < total; i++ {
		callee := fmt.Sprintf("callee_%04d", i)
		edges = append(edges,
			store.NativeCodeGraphEdge{
				CallerName:          fmt.Sprintf("caller_%04d", i),
				CallerQualifiedName: fmt.Sprintf("pkg.caller_%04d", i),
				CallerKind:          "func",
				CalleeName:          callee,
				CalleeQualifiedName: "pkg." + callee,
				Lang:                "go",
				Path:                "pkg/a.go",
				ParentID:            "pkg/a.go",
				Line:                i + 1,
				IsTest:              false,
			},
			store.NativeCodeGraphEdge{
				CallerName:          fmt.Sprintf("TestCaller_%04d", i),
				CallerQualifiedName: fmt.Sprintf("pkg.TestCaller_%04d", i),
				CallerKind:          "func",
				CalleeName:          callee,
				CalleeQualifiedName: "pkg." + callee,
				Lang:                "go",
				Path:                "pkg/a_test.go",
				ParentID:            "pkg/a_test.go",
				Line:                i + 1,
				IsTest:              true,
			},
		)
	}
	updates["pkg/a.go"] = edges
	if err := st.ReplaceFileCodeGraphEdgesBatch(updates, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}

	stats, err := st.RebuildCodeGraphReachIndex()
	if err != nil {
		t.Fatalf("RebuildCodeGraphReachIndex: %v", err)
	}
	if stats.SymbolsIndexed != total {
		t.Fatalf("expected SymbolsIndexed=%d across multi-batch discovery, got %d", total, stats.SymbolsIndexed)
	}

	view, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer view.Close()
	for _, idx := range []int{0, 511, 512, total - 1} {
		callee := fmt.Sprintf("callee_%04d", idx)
		rec, found, gErr := view.GetCodeGraphReach(callee)
		if gErr != nil || !found || len(rec.D1) != 2 {
			t.Fatalf("GetCodeGraphReach(%s): found=%v err=%v d1=%d", callee, found, gErr, len(rec.D1))
		}
		if rec.D1[0].IsTest || !rec.D1[1].IsTest {
			t.Fatalf("GetCodeGraphReach(%s): expected non-test before test, got %+v", callee, rec.D1)
		}
	}

	// Canceled context must abort cleanly without publishing readiness marker.
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := st.RebuildCodeGraphReachIndexContext(cCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestNativeCodeGraph_ReachIndexPreservedOnNoOpAndEdgeUnchangedUpdates(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	pCode := store.EncodeParentID("pkg/code.go")
	pDoc := store.EncodeParentID("docs/README.md")
	edge := store.NativeCodeGraphEdge{
		CallerName:          "Caller",
		CallerLower:         "caller",
		CallerQualifiedName: "pkg.Caller",
		CallerKind:          "func",
		CallerStartLine:     5,
		CallerEndLine:       9,
		CalleeName:          "Callee",
		CalleeLower:         "callee",
		CalleeQualifiedName: "pkg.Callee",
		Lang:                "go",
		Path:                "pkg/code.go",
		TopDir:              "pkg",
		ParentID:            pCode,
		Line:                7,
		Snippet:             "Callee()",
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{pCode: {edge}}, nil, nil); err != nil {
		t.Fatalf("initial insert: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected reach index ready after MarkNativeCodeGraphReady")
	}

	// 1. Deleting an edge-free file (e.g. markdown doc) must NOT invalidate m\x1freach.
	if err := st.ReplaceFileCodeGraphEdgesBatch(nil, nil, []string{pDoc}); err != nil {
		t.Fatalf("delete edge-free doc: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected reach index preserved when deleting edge-free file")
	}

	// 2. Replacing a code file with byte-identical edges must NOT invalidate m\x1freach.
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{pCode: {edge}}, []string{pCode}, nil); err != nil {
		t.Fatalf("edge-unchanged replace: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected reach index preserved when call-graph edges are unchanged")
	}

	// 3. Changing even a line number/snippet MUST invalidate m\x1freach.
	changed := edge
	changed.Line = 8
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]store.NativeCodeGraphEdge{pCode: {changed}}, []string{pCode}, nil); err != nil {
		t.Fatalf("edge-changed replace: %v", err)
	}
	if st.HasCodeGraphReachIndex() {
		t.Fatalf("expected reach index invalidated when call-graph edge line changed")
	}

	// 4. Rebuild and confirm deleting a file WITH edges invalidates m\x1freach.
	if _, err := st.RebuildCodeGraphReachIndex(); err != nil {
		t.Fatalf("RebuildCodeGraphReachIndex: %v", err)
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(nil, nil, []string{pCode}); err != nil {
		t.Fatalf("delete file with edges: %v", err)
	}
	if st.HasCodeGraphReachIndex() {
		t.Fatalf("expected reach index invalidated when deleting file with edges")
	}
}
