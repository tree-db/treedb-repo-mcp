package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestNativeCodeGraph_IncrementalReachSafetyAndBudgets(t *testing.T) {
	t.Run("stored_caller_name_mismatch_forces_full_rebuild", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Stored edge Alias -> Leaf under caller key "alias" but with
		// CallerQualifiedName="Pkg.Middle" (bare name "middle" != "alias").
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:alias.go": {
				{
					CallerName:          "Alias",
					CallerLower:         "alias",
					CallerQualifiedName: "Pkg.Middle",
					CallerKind:          "func",
					CalleeName:          "Leaf",
					CalleeLower:         "leaf",
					CalleeQualifiedName: "Leaf",
					Lang:                "go",
					Path:                "alias.go",
					ParentID:            "file:alias.go",
					Line:                10,
				},
			},
		}, nil, nil); err != nil {
			t.Fatalf("seed mismatch edge: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}

		// Later clean edit Root -> Middle must NOT use incremental traversal
		// because the stored graph has a mismatched forward key.
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:root.go": {
				{
					CallerName:          "Root",
					CallerLower:         "root",
					CallerQualifiedName: "Root",
					CallerKind:          "func",
					CalleeName:          "Middle",
					CalleeLower:         "middle",
					CalleeQualifiedName: "Middle",
					Lang:                "go",
					Path:                "root.go",
					ParentID:            "file:root.go",
					Line:                20,
				},
			},
		}, nil, nil); err != nil {
			t.Fatalf("add root->middle: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("RebuildCodeGraphReachIndex: %v", err)
		}
		if stats.Incremental {
			t.Fatalf("expected Incremental=false when stored graph has caller-name mismatch, got %+v", stats)
		}
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		rec, found, err := view.GetCodeGraphReach("leaf")
		_ = view.Close()
		if err != nil || !found || len(rec.D2) != 1 || rec.D2[0].CallerName != "Root" {
			t.Fatalf("expected Leaf D2 to reflect Root via full rebuild: found=%v err=%v rec=%+v", found, err, rec)
		}
	})

	t.Run("legacy_marker_without_safety_flag_forces_full_rebuild", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:a.go": {{
				CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
				CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B", Lang: "go", Path: "a.go", ParentID: "file:a.go", Line: 5,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		// Overwrite m\x1freach with legacy format (version + cap uvarint, no flags byte).
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			t.Fatalf("delete marker: %v", err)
		}
		legacyDoc := wrapBSONBinary([]byte{nativeCGReachVersion, 0x80, 0x04}) // varint(512)
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs([][]byte{nativeCGReachMetaDocID}, [][]byte{legacyDoc}); err != nil {
			t.Fatalf("insert legacy marker: %v", err)
		}

		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:c.go": {{
				CallerName: "C", CallerLower: "c", CallerQualifiedName: "C", CallerKind: "func",
				CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B", Lang: "go", Path: "c.go", ParentID: "file:c.go", Line: 8,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("edit: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if stats.Incremental {
			t.Fatalf("expected legacy marker without safety flag to force full rebuild, got %+v", stats)
		}
	})

	t.Run("staged_bytes_budget_falls_back_to_full_rebuild", func(t *testing.T) {
		prev := reachIncrementalMaxStagedBytes
		reachIncrementalMaxStagedBytes = 32
		defer func() { reachIncrementalMaxStagedBytes = prev }()

		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:a.go": {{
				CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
				CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B", Lang: "go", Path: "a.go", ParentID: "file:a.go", Line: 5,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:c.go": {{
				CallerName: "C", CallerLower: "c", CallerQualifiedName: "C", CallerKind: "func",
				CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B", Lang: "go", Path: "c.go", ParentID: "file:c.go", Line: 8,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("edit: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if stats.Incremental {
			t.Fatalf("expected Incremental=false when staged bytes exceed budget, got %+v", stats)
		}
	})

	t.Run("scanned_edge_budget_falls_back_to_full_rebuild", func(t *testing.T) {
		prev := reachIncrementalMaxScannedEdges
		reachIncrementalMaxScannedEdges = 1
		defer func() { reachIncrementalMaxScannedEdges = prev }()

		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:a.go": {
				{
					CallerName: "Shared", CallerLower: "shared", CallerQualifiedName: "Shared", CallerKind: "func",
					CalleeName: "Target", CalleeLower: "target", CalleeQualifiedName: "Target", Lang: "go", Path: "a.go", ParentID: "file:a.go", Line: 5,
				},
				{
					CallerName: "Shared", CallerLower: "shared", CallerQualifiedName: "Shared", CallerKind: "func",
					CalleeName: "Target", CalleeLower: "target", CalleeQualifiedName: "Target", Lang: "go", Path: "a.go", ParentID: "file:a.go", Line: 6,
				},
			},
		}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:b.go": {{
				CallerName: "Caller", CallerLower: "caller", CallerQualifiedName: "Caller", CallerKind: "func",
				CalleeName: "Shared", CalleeLower: "shared", CalleeQualifiedName: "Shared", Lang: "go", Path: "b.go", ParentID: "file:b.go", Line: 10,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("edit: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if stats.Incremental {
			t.Fatalf("expected Incremental=false when scanned edge budget is exceeded, got %+v", stats)
		}
	})

	t.Run("file_scope_callers_keep_incremental_enabled", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// File-scope callers (e.g. src/app.ts -> app.ts) are terminal in reach
		// BFS and must NOT disable incremental rebuilds.
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:src/app.ts": {{
				CallerName: "app.ts", CallerLower: "app.ts", CallerQualifiedName: "src/app.ts", CallerKind: "file",
				CalleeName: "boot", CalleeLower: "boot", CalleeQualifiedName: "boot", Lang: "ts", Path: "src/app.ts", ParentID: "file:src/app.ts", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed file-scope edge: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:src/init.ts": {{
				CallerName: "init", CallerLower: "init", CallerQualifiedName: "init", CallerKind: "func",
				CalleeName: "boot", CalleeLower: "boot", CalleeQualifiedName: "boot", Lang: "ts", Path: "src/init.ts", ParentID: "file:src/init.ts", Line: 5,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("edit: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if !stats.Incremental {
			t.Fatalf("expected file-scope callers to keep Incremental=true, got %+v", stats)
		}
	})

	t.Run("stored_forward_key_mismatch_verified_even_when_names_match", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// CallerName == CallerQualifiedName == "Middle", but stored forward key
		// CallerLower == "alias". Full rebuild must inspect f\x1f keys and leave
		// incrementalSafe=false so a later Root -> Middle edit updates Leaf!
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:alias.go": {{
				CallerName: "Middle", CallerLower: "alias", CallerQualifiedName: "Middle", CallerKind: "func",
				CalleeName: "Leaf", CalleeLower: "leaf", CalleeQualifiedName: "Leaf", Lang: "go", Path: "alias.go", ParentID: "file:alias.go", Line: 10,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed alias fwd key: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:root.go": {{
				CallerName: "Root", CallerLower: "root", CallerQualifiedName: "Root", CallerKind: "func",
				CalleeName: "Middle", CalleeLower: "middle", CalleeQualifiedName: "Middle", Lang: "go", Path: "root.go", ParentID: "file:root.go", Line: 20,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("add root->middle: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if stats.Incremental {
			t.Fatalf("expected Incremental=false when stored f\\x1f key != effective caller bare name, got %+v", stats)
		}
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		rec, found, err := view.GetCodeGraphReach("leaf")
		_ = view.Close()
		if err != nil || !found || len(rec.D2) != 1 || rec.D2[0].CallerName != "Root" {
			t.Fatalf("expected Leaf D2 to reflect Root: found=%v err=%v rec=%+v", found, err, rec)
		}
	})

	t.Run("reverse_scan_budget_falls_back_to_full_rebuild", func(t *testing.T) {
		prev := reachIncrementalMaxScannedEdges
		reachIncrementalMaxScannedEdges = 3
		defer func() { reachIncrementalMaxScannedEdges = prev }()

		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Hub has 6 incoming callers and 0 outgoing edges, so forward scan scans
		// 0 edges while reverse computeSeedReachLocked scans 6 > 3 edges.
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:hub.go": {
				{CallerName: "C1", CallerLower: "c1", CallerQualifiedName: "C1", CallerKind: "func", CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "Hub", Lang: "go", Path: "hub.go", ParentID: "file:hub.go", Line: 1},
				{CallerName: "C2", CallerLower: "c2", CallerQualifiedName: "C2", CallerKind: "func", CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "Hub", Lang: "go", Path: "hub.go", ParentID: "file:hub.go", Line: 2},
				{CallerName: "C3", CallerLower: "c3", CallerQualifiedName: "C3", CallerKind: "func", CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "Hub", Lang: "go", Path: "hub.go", ParentID: "file:hub.go", Line: 3},
				{CallerName: "C4", CallerLower: "c4", CallerQualifiedName: "C4", CallerKind: "func", CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "Hub", Lang: "go", Path: "hub.go", ParentID: "file:hub.go", Line: 4},
				{CallerName: "C5", CallerLower: "c5", CallerQualifiedName: "C5", CallerKind: "func", CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "Hub", Lang: "go", Path: "hub.go", ParentID: "file:hub.go", Line: 5},
			},
		}, nil, nil); err != nil {
			t.Fatalf("seed hub: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:hub2.go": {{
				CallerName: "C6", CallerLower: "c6", CallerQualifiedName: "C6", CallerKind: "func",
				CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "Hub", Lang: "go", Path: "hub2.go", ParentID: "file:hub2.go", Line: 6,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("add C6->Hub: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if stats.Incremental {
			t.Fatalf("expected Incremental=false when reverse scan exceeds edge budget, got %+v", stats)
		}
	})

	t.Run("final_sigma_reverse_key_mismatch_forces_full_rebuild", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Preexisting edge middle -> Σ stored under final-sigma key "ς" while
		// strings.ToLower("Σ") produces "σ". Exact normalization check must
		// reject incremental certification so deleting A -> middle clears A from
		// ς's depth-2 reach record via full rebuild.
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:greek.go": {
				{
					CallerName: "Middle", CallerLower: "middle", CallerQualifiedName: "Middle", CallerKind: "func",
					CalleeName: "Σ", CalleeLower: "ς", CalleeQualifiedName: "Σ", Lang: "go", Path: "greek.go", ParentID: "file:greek.go", Line: 10,
				},
			},
			"file:caller.go": {
				{
					CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
					CalleeName: "Middle", CalleeLower: "middle", CalleeQualifiedName: "Middle", Lang: "go", Path: "caller.go", ParentID: "file:caller.go", Line: 20,
				},
			},
		}, nil, nil); err != nil {
			t.Fatalf("seed greek: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}

		// Delete A -> Middle.
		if err := st.ReplaceFileCodeGraphEdgesBatch(nil, nil, []string{"file:caller.go"}); err != nil {
			t.Fatalf("delete caller.go: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if stats.Incremental {
			t.Fatalf("expected Incremental=false for final-sigma reverse key mismatch, got %+v", stats)
		}
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		rec, found, err := view.GetCodeGraphReach("ς")
		_ = view.Close()
		if err != nil || !found || len(rec.D2) != 0 {
			t.Fatalf("expected ς D2 to be empty after deleting A -> Middle: found=%v err=%v rec=%+v", found, err, rec)
		}
	})

	t.Run("unchanged_callees_do_not_overflow_dirty_seed_budget", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Seed a single file calling more unique callees than reachIncrementalMaxSeeds
		// (simulating editing a large Go file with hundreds of unchanged fmt/error/helper calls).
		const totalCallees = reachIncrementalMaxSeeds + 40
		edges := make([]NativeCodeGraphEdge, 0, totalCallees+1)
		for i := 0; i < totalCallees; i++ {
			name := fmt.Sprintf("CommonHelper%04d", i)
			edges = append(edges, NativeCodeGraphEdge{
				CallerName: "BigFileFn", CallerLower: "bigfilefn", CallerQualifiedName: "BigFileFn", CallerKind: "func",
				CalleeName: name, CalleeLower: strings.ToLower(name), CalleeQualifiedName: name,
				Lang: "go", Path: "big.go", ParentID: "file:big.go", Line: i + 1,
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:big.go": edges}, nil, nil); err != nil {
			t.Fatalf("seed big.go: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}

		// Modify the file by adding just 1 new callee while keeping all existing
		// callees byte-identical. Diff-only dirty tracking must mark only the 1 new
		// callee dirty and complete incrementally instead of overflowing reachIncrementalMaxSeeds.
		updated := append(append([]NativeCodeGraphEdge(nil), edges...), NativeCodeGraphEdge{
			CallerName: "BigFileFn", CallerLower: "bigfilefn", CallerQualifiedName: "BigFileFn", CallerKind: "func",
			CalleeName: "BrandNewCallee", CalleeLower: "brandnewcallee", CalleeQualifiedName: "BrandNewCallee",
			Lang: "go", Path: "big.go", ParentID: "file:big.go", Line: totalCallees + 10,
		})
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:big.go": updated}, []string{"file:big.go"}, nil); err != nil {
			t.Fatalf("update big.go: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if !stats.Incremental {
			t.Fatalf("expected Incremental=true when only 1 of %d callees changed, got %+v", totalCallees+1, stats)
		}
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		rec, found, err := view.GetCodeGraphReach("brandnewcallee")
		_ = view.Close()
		if err != nil || !found || len(rec.D1) != 1 || rec.D1[0].CallerName != "BigFileFn" {
			t.Fatalf("expected brandnewcallee D1=[BigFileFn], got found=%v err=%v rec=%+v", found, err, rec)
		}
	})

	t.Run("zero_dirty_seeds_above_noop_check_republishes_marker", func(t *testing.T) {
		prevNoOpMax := reachNoOpCheckMaxItems
		reachNoOpCheckMaxItems = 2
		t.Cleanup(func() { reachNoOpCheckMaxItems = prevNoOpMax })

		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		edges := []NativeCodeGraphEdge{
			{
				CallerName: "CallerA", CallerLower: "callera", CallerQualifiedName: "CallerA", CallerKind: "func",
				CalleeName: "Leaf1", CalleeLower: "leaf1", CalleeQualifiedName: "Leaf1",
				Lang: "go", Path: "noop.go", ParentID: "file:noop.go", Line: 10,
			},
			{
				CallerName: "CallerA", CallerLower: "callera", CallerQualifiedName: "CallerA", CallerKind: "func",
				CalleeName: "Leaf2", CalleeLower: "leaf2", CalleeQualifiedName: "Leaf2",
				Lang: "go", Path: "noop.go", ParentID: "file:noop.go", Line: 20,
			},
			{
				CallerName: "CallerA", CallerLower: "callera", CallerQualifiedName: "CallerA", CallerKind: "func",
				CalleeName: "Leaf3", CalleeLower: "leaf3", CalleeQualifiedName: "Leaf3",
				Lang: "go", Path: "noop.go", ParentID: "file:noop.go", Line: 30,
			},
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:noop.go": edges}, nil, nil); err != nil {
			t.Fatalf("seed noop.go: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}

		// Replace with byte-identical edges exceeding reachNoOpCheckMaxItems=2 so
		// the pre-mutation early-return is bypassed and m\x1freach is deleted, while
		// UpdateBatch detects zero modified records (0 dirty seeds).
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:noop.go": edges}, []string{"file:noop.go"}, nil); err != nil {
			t.Fatalf("noop replace: %v", err)
		}
		if st.HasCodeGraphReachIndex() {
			t.Fatalf("expected readiness marker to be invalidated above reachNoOpCheckMaxItems")
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if !stats.Incremental || stats.SymbolsIndexed != 0 {
			t.Fatalf("expected Incremental=true with SymbolsIndexed=0 on zero-dirty-seed republish, got %+v", stats)
		}
		if !st.HasCodeGraphReachIndex() {
			t.Fatalf("expected readiness marker to be restored after zero-dirty-seed republish")
		}
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		rec, found, err := view.GetCodeGraphReach("leaf2")
		_ = view.Close()
		if err != nil || !found || len(rec.D1) != 1 || rec.D1[0].CallerName != "CallerA" {
			t.Fatalf("expected preserved leaf2 D1=[CallerA], got found=%v err=%v rec=%+v", found, err, rec)
		}
	})

	t.Run("incremental_above_256_changed_seeds", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:base.go": {{
				CallerName: "BaseCaller", CallerLower: "basecaller", CallerQualifiedName: "BaseCaller", CallerKind: "func",
				CalleeName: "BaseLeaf", CalleeLower: "baseleaf", CalleeQualifiedName: "BaseLeaf",
				Lang: "go", Path: "base.go", ParentID: "file:base.go", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed base.go: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}

		// Modify 300 distinct callees (>256 previous budget, <=2048 current budget):
		// must remain incremental with zero fallback.
		const changedSeeds = 300
		changedEdges := make([]NativeCodeGraphEdge, 0, changedSeeds)
		for i := 0; i < changedSeeds; i++ {
			callee := fmt.Sprintf("PRCallee%04d", i)
			changedEdges = append(changedEdges, NativeCodeGraphEdge{
				CallerName: "PRCaller", CallerLower: "prcaller", CallerQualifiedName: "PRCaller", CallerKind: "func",
				CalleeName: callee, CalleeLower: strings.ToLower(callee), CalleeQualifiedName: callee,
				Lang: "go", Path: "pr.go", ParentID: "file:pr.go", Line: i + 1,
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:pr.go": changedEdges,
		}, nil, nil); err != nil {
			t.Fatalf("add pr.go: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if !stats.Incremental || stats.FallbackReason != "" {
			t.Fatalf("expected Incremental=true FallbackReason=\"\" for %d changed seeds, got %+v", changedSeeds, stats)
		}
		if stats.SymbolsIndexed != changedSeeds {
			t.Fatalf("expected SymbolsIndexed=%d, got %+v", changedSeeds, stats)
		}
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		recFirst, okFirst, errFirst := view.GetCodeGraphReach("prcallee0000")
		recLast, okLast, errLast := view.GetCodeGraphReach("prcallee0299")
		_ = view.Close()
		if errFirst != nil || !okFirst || len(recFirst.D1) != 1 || recFirst.D1[0].CallerName != "PRCaller" {
			t.Fatalf("expected prcallee0000 D1=[PRCaller], got ok=%v err=%v rec=%+v", okFirst, errFirst, recFirst)
		}
		if errLast != nil || !okLast || len(recLast.D1) != 1 || recLast.D1[0].CallerName != "PRCaller" {
			t.Fatalf("expected prcallee0299 D1=[PRCaller], got ok=%v err=%v rec=%+v", okLast, errLast, recLast)
		}
	})

	t.Run("seeds_overflow_preserves_fallback_reason", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:a.go": {{
				CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
				CalleeName: "B0", CalleeLower: "b0", CalleeQualifiedName: "B0", Lang: "go", Path: "a.go", ParentID: "file:a.go", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}

		// Modify reachIncrementalMaxSeeds+1 distinct callees: dirty tracking
		// overflows and must report FallbackReason == "seeds_overflow" (not "base_invalid").
		overflowEdges := make([]NativeCodeGraphEdge, 0, reachIncrementalMaxSeeds+1)
		for i := 0; i <= reachIncrementalMaxSeeds; i++ {
			callee := fmt.Sprintf("callee_%04d", i)
			overflowEdges = append(overflowEdges, NativeCodeGraphEdge{
				CallerName: "B", CallerLower: "b", CallerQualifiedName: "B", CallerKind: "func",
				CalleeName: callee, CalleeLower: callee, CalleeQualifiedName: callee,
				Lang: "go", Path: "b.go", ParentID: "file:b.go", Line: i + 1,
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:b.go": overflowEdges,
		}, nil, nil); err != nil {
			t.Fatalf("overflow edit: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if stats.Incremental || stats.FallbackReason != "seeds_overflow" {
			t.Fatalf("expected Incremental=false FallbackReason=seeds_overflow, got %+v", stats)
		}
	})

	t.Run("multi_edge_callees_preserve_group_order_without_dirtying", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatalf("DefaultConfig: %v", err)
		}
		cfg.DataDir = t.TempDir()
		st, err := Open(cfg, false)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Seed 300 distinct callees, each with 2 call sites from different callers
		// so an unstable reverse-group sort would scramble intra-group order and
		// falsely dirty unchanged callees (verified via SymbolsIndexed == 1).
		baseEdges := make([]NativeCodeGraphEdge, 0, 600)
		for i := 0; i < 300; i++ {
			callee := fmt.Sprintf("MultiCallee%03d", i)
			calleeLower := strings.ToLower(callee)
			baseEdges = append(baseEdges,
				NativeCodeGraphEdge{
					CallerName: "CallerOne", CallerLower: "callerone", CallerQualifiedName: "CallerOne", CallerKind: "func",
					CalleeName: callee, CalleeLower: calleeLower, CalleeQualifiedName: callee,
					Lang: "go", Path: "multi.go", ParentID: "file:multi.go", Line: i*2 + 1,
				},
				NativeCodeGraphEdge{
					CallerName: "CallerTwo", CallerLower: "callertwo", CallerQualifiedName: "CallerTwo", CallerKind: "func",
					CalleeName: callee, CalleeLower: calleeLower, CalleeQualifiedName: callee,
					Lang: "go", Path: "multi.go", ParentID: "file:multi.go", Line: i*2 + 2,
				},
			)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:multi.go": baseEdges}, nil, nil); err != nil {
			t.Fatalf("seed multi.go: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}

		// Append 1 unrelated edge to a new callee; all 300 unchanged multi-edge
		// reverse groups must preserve intra-group order and stay byte-identical.
		updated := append(append([]NativeCodeGraphEdge(nil), baseEdges...), NativeCodeGraphEdge{
			CallerName: "CallerNew", CallerLower: "callernew", CallerQualifiedName: "CallerNew", CallerKind: "func",
			CalleeName: "BrandNewCallee", CalleeLower: "brandnewcallee", CalleeQualifiedName: "BrandNewCallee",
			Lang: "go", Path: "multi.go", ParentID: "file:multi.go", Line: 999,
		})
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:multi.go": updated}, []string{"file:multi.go"}, nil); err != nil {
			t.Fatalf("update multi.go: %v", err)
		}
		stats, err := st.RebuildCodeGraphReachIndex()
		if err != nil {
			t.Fatalf("rebuild: %v", err)
		}
		if !stats.Incremental || stats.FallbackReason != "" || stats.SymbolsIndexed != 1 {
			t.Fatalf("expected Incremental=true SymbolsIndexed=1 without dirtying unchanged multi-edge groups, got %+v", stats)
		}
	})
}
