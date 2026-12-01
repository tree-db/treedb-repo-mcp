package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/store"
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
