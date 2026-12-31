package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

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

func readReachMetaIncSafe(t *testing.T, st *Store) (int, bool) {
	t.Helper()
	metaDoc, found, err := getIntoWithRetry(st.CodeGraphAdj, nativeCGReachMetaDocID)
	if err != nil {
		t.Fatalf("getIntoWithRetry(meta): %v", err)
	}
	if !found {
		t.Fatalf("expected native reach readiness marker %q to exist", string(nativeCGReachMetaDocID))
	}
	capVal, incSafe, ok := decodeNativeReachMeta(metaDoc)
	if !ok {
		t.Fatalf("decodeNativeReachMeta failed on %x", metaDoc)
	}
	return capVal, incSafe
}

func TestRebuildCodeGraphReachIndex_StreamingFallbackEnablesIncremental(t *testing.T) {
	prevBudget := reachTransientGraphBudget
	reachTransientGraphBudget = 1
	t.Cleanup(func() { reachTransientGraphBudget = prevBudget })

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

	baseEdges := map[string][]NativeCodeGraphEdge{
		"file:pkg/a.go": {
			{
				CallerName: "Mid", CallerLower: "mid", CallerQualifiedName: "pkg.Mid", CallerKind: "func",
				CalleeName: "Leaf", CalleeLower: "leaf", CalleeQualifiedName: "pkg.Leaf",
				Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 10, Snippet: "Leaf()",
			},
			{
				CallerName: "Top", CallerLower: "top", CallerQualifiedName: "pkg.Top", CallerKind: "func",
				CalleeName: "Mid", CalleeLower: "mid", CalleeQualifiedName: "pkg.Mid",
				Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 20, Snippet: "Mid()",
			},
		},
		"file:pkg/b.go": {
			{
				CallerName: "Other", CallerLower: "other", CallerQualifiedName: "pkg.Other", CallerKind: "func",
				CalleeName: "Leaf", CalleeLower: "leaf", CalleeQualifiedName: "pkg.Leaf",
				Lang: "go", Path: "pkg/b.go", TopDir: "pkg", ParentID: "file:pkg/b.go", Line: 15, Snippet: "Leaf()",
			},
		},
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(baseEdges, nil, nil); err != nil {
		t.Fatalf("seed edges: %v", err)
	}
	if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
	}

	// Initial streaming full rebuild must publish incSafe == true.
	initialStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
	if err != nil {
		t.Fatalf("initial streaming rebuild: %v", err)
	}
	if initialStats.Incremental {
		t.Fatalf("expected initial rebuild to be full, got %+v", initialStats)
	}
	capVal, incSafe := readReachMetaIncSafe(t, st)
	if capVal != DefaultCodeGraphReachCap || !incSafe {
		t.Fatalf("expected streaming full rebuild meta (cap=%d, incSafe=true), got (cap=%d, incSafe=%v)", DefaultCodeGraphReachCap, capVal, incSafe)
	}

	// Mutate 1 file: subsequent rebuild must take the incremental fast path
	// (Incremental == true, FallbackReason == "") even with reachTransientGraphBudget == 1.
	updatedB := []NativeCodeGraphEdge{
		{
			CallerName: "Other", CallerLower: "other", CallerQualifiedName: "pkg.Other", CallerKind: "func",
			CalleeName: "Leaf", CalleeLower: "leaf", CalleeQualifiedName: "pkg.Leaf",
			Lang: "go", Path: "pkg/b.go", TopDir: "pkg", ParentID: "file:pkg/b.go", Line: 15, Snippet: "Leaf()",
		},
		{
			CallerName: "Entry", CallerLower: "entry", CallerQualifiedName: "pkg.Entry", CallerKind: "func",
			CalleeName: "Top", CalleeLower: "top", CalleeQualifiedName: "pkg.Top",
			Lang: "go", Path: "pkg/b.go", TopDir: "pkg", ParentID: "file:pkg/b.go", Line: 30, Snippet: "Top()",
		},
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/b.go": updatedB}, []string{"file:pkg/b.go"}, nil); err != nil {
		t.Fatalf("mutate pkg/b.go: %v", err)
	}
	incStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
	if err != nil {
		t.Fatalf("incremental rebuild: %v", err)
	}
	if !incStats.Incremental || incStats.FallbackReason != "" {
		t.Fatalf("expected Incremental=true FallbackReason=\"\" after streaming base, got %+v", incStats)
	}

	// Capture incremental reach records for every symbol and compare against a
	// forced full rebuild of the exact same graph.
	symbols := []string{"leaf", "mid", "top", "other", "entry"}
	readAll := func(label string) map[string]NativeReachRecord {
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
		}
		defer func() { _ = view.Close() }()
		out := make(map[string]NativeReachRecord, len(symbols))
		for _, sym := range symbols {
			rec, found, err := view.GetCodeGraphReach(sym)
			if err != nil {
				t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
			}
			if found {
				out[sym] = rec
			}
		}
		return out
	}
	gotInc := readAll("incremental")
	if len(gotInc["leaf"].D3) != 1 || gotInc["leaf"].D3[0].CallerName != "Entry" {
		t.Fatalf("expected Entry at Leaf D3 after incremental update, got %+v", gotInc["leaf"])
	}

	// Force a full streaming rebuild and assert exact parity across all symbols.
	st.codeGraphMu.Lock()
	st.resetReachDirtyTrackingLocked()
	st.codeGraphMu.Unlock()
	if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
		t.Fatalf("delete meta: %v", err)
	}
	fullStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
	if err != nil {
		t.Fatalf("forced full rebuild: %v", err)
	}
	if fullStats.Incremental {
		t.Fatalf("expected forced full rebuild, got %+v", fullStats)
	}
	gotFull := readAll("full")
	if !reflect.DeepEqual(gotInc, gotFull) {
		t.Fatalf("incremental vs full reach parity mismatch:\n inc=%+v\nfull=%+v", gotInc, gotFull)
	}
}

func TestRebuildCodeGraphReachIndex_StreamingFallbackRejectsOversizedPartitionMismatch(t *testing.T) {
	prevBudget := reachTransientGraphBudget
	reachTransientGraphBudget = 1
	t.Cleanup(func() { reachTransientGraphBudget = prevBudget })

	overwriteRevRecord := func(t *testing.T, st *Store, calleeLower string, isTest bool, parentID string, edges []NativeCodeGraphEdge) {
		t.Helper()
		revID := encodeNativeRevGroupID(calleeLower, isTest, parentID)
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{revID}); err != nil {
			t.Fatalf("delete reverse record %q: %v", string(revID), err)
		}
		doc := wrapBSONBinary(encodeNativeEdgeGroup(nil, edges))
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs([][]byte{revID}, [][]byte{doc}); err != nil {
			t.Fatalf("insert corrupted reverse record %q: %v", string(revID), err)
		}
	}

	t.Run("same_record_after_cache_cutoff", func(t *testing.T) {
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

		const total = reachEdgeCacheMaxEdgesPerPart + 16
		cleanEdges := make([]NativeCodeGraphEdge, 0, total)
		for i := 0; i < total; i++ {
			caller := fmt.Sprintf("Caller%04d", i)
			cleanEdges = append(cleanEdges, NativeCodeGraphEdge{
				CallerName: caller, CallerLower: strings.ToLower(caller), CallerQualifiedName: "pkg." + caller, CallerKind: "func",
				CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
				Lang: "go", Path: "pkg/big.go", TopDir: "pkg", ParentID: "file:pkg/big.go", Line: i + 1,
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/big.go": cleanEdges}, nil, nil); err != nil {
			t.Fatalf("seed clean big.go: %v", err)
		}
		if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
		}

		// Overwrite ONLY the reverse record with a bare-name mismatch strictly
		// past the 2,048-edge cache cutoff so forward keys remain 100% clean.
		revEdges := append([]NativeCodeGraphEdge(nil), cleanEdges...)
		revEdges[reachEdgeCacheMaxEdgesPerPart+5].CallerQualifiedName = "pkg.DifferentBareName"
		overwriteRevRecord(t, st, "hub", false, "file:pkg/big.go", revEdges)

		fwdSafe, fwdErr := st.verifyStoredForwardKeysIncrementalSafe(context.Background(), st.nativeReachGen.Load())
		if fwdErr != nil || !fwdSafe {
			t.Fatalf("expected clean forward keys to isolate reverse check, got fwdSafe=%v err=%v", fwdSafe, fwdErr)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("streaming rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected incSafe=false when bare-name mismatch occurs past cache cutoff in same record")
		}
	})

	t.Run("subsequent_record_after_cache_cutoff", func(t *testing.T) {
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

		const perFile = 100
		const files = (reachEdgeCacheMaxEdgesPerPart / perFile) + 4 // > reachEdgeCacheMaxEdgesPerPart clean edges
		byParent := make(map[string][]NativeCodeGraphEdge, files+1)
		for f := 0; f < files; f++ {
			path := fmt.Sprintf("pkg/p_%02d.go", f)
			pid := "file:" + path
			list := make([]NativeCodeGraphEdge, 0, perFile)
			for i := 0; i < perFile; i++ {
				caller := fmt.Sprintf("C_%02d_%02d", f, i)
				list = append(list, NativeCodeGraphEdge{
					CallerName: caller, CallerLower: strings.ToLower(caller), CallerQualifiedName: "pkg." + caller, CallerKind: "func",
					CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
					Lang: "go", Path: path, TopDir: "pkg", ParentID: pid, Line: i + 1,
				})
			}
			byParent[pid] = list
		}
		// Seed clean forward+reverse record for z_mismatch.go first.
		byParent["file:pkg/z_mismatch.go"] = []NativeCodeGraphEdge{{
			CallerName: "LateAlias", CallerLower: "latealias", CallerQualifiedName: "pkg.LateAlias", CallerKind: "func",
			CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
			Lang: "go", Path: "pkg/z_mismatch.go", TopDir: "pkg", ParentID: "file:pkg/z_mismatch.go", Line: 1,
		}}
		if err := st.ReplaceFileCodeGraphEdgesBatch(byParent, nil, nil); err != nil {
			t.Fatalf("seed clean multi-file oversized partition: %v", err)
		}
		if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
		}

		// Overwrite ONLY the reverse record for z_mismatch.go with a bare-name
		// mismatch so forward verification still passes.
		overwriteRevRecord(t, st, "hub", false, "file:pkg/z_mismatch.go", []NativeCodeGraphEdge{{
			CallerName: "LateAlias", CallerLower: "latealias", CallerQualifiedName: "pkg.OtherSym", CallerKind: "func",
			CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
			Lang: "go", Path: "pkg/z_mismatch.go", TopDir: "pkg", ParentID: "file:pkg/z_mismatch.go", Line: 1,
		}})

		fwdSafe, fwdErr := st.verifyStoredForwardKeysIncrementalSafe(context.Background(), st.nativeReachGen.Load())
		if fwdErr != nil || !fwdSafe {
			t.Fatalf("expected clean forward keys to isolate reverse check, got fwdSafe=%v err=%v", fwdSafe, fwdErr)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("streaming rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected incSafe=false when bare-name mismatch occurs in subsequent record of oversized partition")
		}
	})
}

func TestRebuildCodeGraphReachIndex_CompactArenaRejectsMalformedReverse(t *testing.T) {
	t.Run("malformed_rev_key", func(t *testing.T) {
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
			"file:pkg/a.go": {{
				CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
				CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B",
				Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		malformedID := []byte{'r', nativeCGSep, 'b', nativeCGSep, '9', nativeCGSep, 'p'}
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
			[][]byte{malformedID},
			[][]byte{wrapBSONBinary([]byte{nativeCGVersion, 0})},
		); err != nil {
			t.Fatalf("inject malformed r key: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("compact arena rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected compact arena rebuild to fail closed (incSafe=false) on malformed r\\x1f key")
		}
	})

	t.Run("malformed_rev_payload", func(t *testing.T) {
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
			"file:pkg/a.go": {{
				CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
				CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B",
				Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		revID := encodeNativeRevGroupID("b", false, "file:pkg/a.go")
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{revID}); err != nil {
			t.Fatalf("delete rev record: %v", err)
		}
		// Truncated edge-group payload (version+flags only, missing header strings).
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
			[][]byte{revID},
			[][]byte{wrapBSONBinary([]byte{nativeCGVersion, 0})},
		); err != nil {
			t.Fatalf("insert truncated rev payload: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("compact arena rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected compact arena rebuild to fail closed (incSafe=false) on malformed reverse payload")
		}
	})
}

func TestRebuildCodeGraphReachIndex_RejectsNonCanonicalKeysAndTestFlagDisagreement(t *testing.T) {
	// Verify zero-alloc isCanonicalKeyTokenBytes matches round-trip canonicalization.
	for _, tok := range []string{"", "b", "file:pkg/a.go", "~62", "~1f", "~1F", "~7e", "~7E", "~zz", "a~", "a\x01b"} {
		want := tok == sanitizeKeyToken(unescapeKeyToken(tok))
		if got := isCanonicalKeyTokenBytes([]byte(tok)); got != want {
			t.Fatalf("isCanonicalKeyTokenBytes(%q) = %v, want %v", tok, got, want)
		}
	}

	t.Run("streaming_non_canonical_reverse_callee_and_parent", func(t *testing.T) {
		prevBudget := reachTransientGraphBudget
		reachTransientGraphBudget = 1
		t.Cleanup(func() { reachTransientGraphBudget = prevBudget })

		for _, tc := range []struct {
			name  string
			revID []byte
		}{
			{
				name:  "non_canonical_callee_token",
				revID: []byte("r\x1f~62\x1f0\x1ffile:pkg/a.go"), // ~62 decodes to "b"
			},
			{
				name:  "non_canonical_parent_token",
				revID: []byte("r\x1fb\x1f0\x1ffile:pkg/~61.go"), // ~61 decodes to "a"
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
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

				edge := NativeCodeGraphEdge{
					CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
					CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B",
					Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
				}
				if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/a.go": {edge}}, nil, nil); err != nil {
					t.Fatalf("seed: %v", err)
				}
				// Replace canonical reverse key with non-canonical key.
				canonRev := encodeNativeRevGroupID("b", false, "file:pkg/a.go")
				if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{canonRev}); err != nil {
					t.Fatalf("delete canon rev: %v", err)
				}
				if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
					[][]byte{tc.revID},
					[][]byte{wrapBSONBinary(encodeNativeEdgeGroup(nil, []NativeCodeGraphEdge{edge}))},
				); err != nil {
					t.Fatalf("insert non-canonical rev: %v", err)
				}

				// Verify discoverNextCalleeBatchLocked rejects it and does NOT preload into cache.
				cache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
				var scratch reachScratch
				st.codeGraphMu.RLock()
				_, _, mismatch, err := st.discoverNextCalleeBatchLocked(context.Background(), []byte{'r', nativeCGSepPrev}, 16, cache, &scratch)
				st.codeGraphMu.RUnlock()
				scratch.clear()
				if err != nil || !mismatch {
					t.Fatalf("expected mismatch=true err=nil for %s, got mismatch=%v err=%v", tc.name, mismatch, err)
				}
				if _, cached := cache.get(reachCacheKey{calleeLower: "b", testByte: '0'}); cached {
					t.Fatalf("expected non-canonical partition (%s) NOT to be preloaded into cache", tc.name)
				}

				if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
					t.Fatalf("streaming rebuild: %v", err)
				}
				if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
					t.Fatalf("expected incSafe=false for %s", tc.name)
				}
			})
		}
	})

	t.Run("streaming_payload_test_flag_disagrees_with_key_test_byte", func(t *testing.T) {
		prevBudget := reachTransientGraphBudget
		reachTransientGraphBudget = 1
		t.Cleanup(func() { reachTransientGraphBudget = prevBudget })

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

		cleanEdge := NativeCodeGraphEdge{
			CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
			CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B",
			Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/a.go": {cleanEdge}}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		// Write payload with IsTest=true under non-test key testByte='0'.
		revID := encodeNativeRevGroupID("b", false, "file:pkg/a.go")
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{revID}); err != nil {
			t.Fatalf("delete rev: %v", err)
		}
		mismatchedEdge := cleanEdge
		mismatchedEdge.IsTest = true
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
			[][]byte{revID},
			[][]byte{wrapBSONBinary(encodeNativeEdgeGroup(nil, []NativeCodeGraphEdge{mismatchedEdge}))},
		); err != nil {
			t.Fatalf("insert test-flag-mismatched rev: %v", err)
		}

		cache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
		var scratch reachScratch
		st.codeGraphMu.RLock()
		_, _, mismatch, err := st.discoverNextCalleeBatchLocked(context.Background(), []byte{'r', nativeCGSepPrev}, 16, cache, &scratch)
		st.codeGraphMu.RUnlock()
		scratch.clear()
		if err != nil || !mismatch {
			t.Fatalf("expected mismatch=true on test-flag disagreement, got mismatch=%v err=%v", mismatch, err)
		}
		if _, cached := cache.get(reachCacheKey{calleeLower: "b", testByte: '0'}); cached {
			t.Fatalf("expected test-flag-mismatched partition NOT to be preloaded into cache")
		}

		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("streaming rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected incSafe=false on payload test-flag disagreement")
		}
	})

	t.Run("non_canonical_forward_key_alias_fails_closed", func(t *testing.T) {
		prevBudget := reachTransientGraphBudget
		reachTransientGraphBudget = 1
		t.Cleanup(func() { reachTransientGraphBudget = prevBudget })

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

		edge := NativeCodeGraphEdge{
			CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
			CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B",
			Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/a.go": {edge}}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		// Keep canonical reverse record intact; replace canonical forward key
		// f\x1fa\x1ffile:pkg/a.go with non-canonical alias f\x1f~61\x1ffile:pkg/a.go.
		canonFwd := encodeNativeFwdGroupID("a", "file:pkg/a.go")
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{canonFwd}); err != nil {
			t.Fatalf("delete canon fwd: %v", err)
		}
		aliasFwd := []byte("f\x1f~61\x1ffile:pkg/a.go")
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
			[][]byte{aliasFwd},
			[][]byte{wrapBSONBinary(encodeNativeEdgeGroup(nil, []NativeCodeGraphEdge{edge}))},
		); err != nil {
			t.Fatalf("insert alias fwd: %v", err)
		}

		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("streaming rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected incSafe=false when forward record uses non-canonical alias key ~61")
		}
	})

	t.Run("discover_next_callee_batch_honors_context_cancellation", func(t *testing.T) {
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

		edge := NativeCodeGraphEdge{
			CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
			CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B",
			Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/a.go": {edge}}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		st.codeGraphMu.RLock()
		_, _, _, err = st.discoverNextCalleeBatchLocked(canceledCtx, []byte{'r', nativeCGSepPrev}, 16, nil, nil)
		st.codeGraphMu.RUnlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from discoverNextCalleeBatchLocked, got %v", err)
		}

		raw := encodeNativeEdgeGroup(nil, []NativeCodeGraphEdge{edge})
		if _, err := nativeEdgeGroupHasBareNameMismatch(canceledCtx, raw, "b", false); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from nativeEdgeGroupHasBareNameMismatch, got %v", err)
		}
	})
}

func TestRebuildCodeGraphReachIndex_StreamingFallbackRejectsMalformedRevKey(t *testing.T) {
	prevBudget := reachTransientGraphBudget
	reachTransientGraphBudget = 1
	t.Cleanup(func() { reachTransientGraphBudget = prevBudget })

	t.Run("alongside_valid_callees", func(t *testing.T) {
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
			"file:pkg/a.go": {{
				CallerName: "A", CallerLower: "a", CallerQualifiedName: "A", CallerKind: "func",
				CalleeName: "B", CalleeLower: "b", CalleeQualifiedName: "B",
				Lang: "go", Path: "pkg/a.go", TopDir: "pkg", ParentID: "file:pkg/a.go", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("seed: %v", err)
		}
		// Inject a malformed reverse adjacency key (bad testByte '2').
		malformedID := []byte{'r', nativeCGSep, 'b', nativeCGSep, '2', nativeCGSep, 'p'}
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
			[][]byte{malformedID},
			[][]byte{wrapBSONBinary([]byte{nativeCGVersion, 0})},
		); err != nil {
			t.Fatalf("inject malformed r key: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("streaming rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected incSafe=false when malformed r\\x1f key is present alongside valid callees")
		}
	})

	t.Run("only_malformed_key_zero_valid_seeds", func(t *testing.T) {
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

		// Inject ONLY a malformed reverse adjacency key (no second separator) so
		// discoverNextCalleeBatchLocked returns len(seeds) == 0 with batchMismatch == true.
		malformedID := []byte{'r', nativeCGSep, 'b', 'a', 'd'}
		if err := st.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(
			[][]byte{malformedID},
			[][]byte{wrapBSONBinary([]byte{nativeCGVersion, 0})},
		); err != nil {
			t.Fatalf("inject malformed r key: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("streaming rebuild: %v", err)
		}
		if _, incSafe := readReachMetaIncSafe(t, st); incSafe {
			t.Fatalf("expected incSafe=false when only a malformed r\\x1f key exists (len(seeds) == 0)")
		}
	})
}

func TestIncrementalCodeGraphReach_ExceedsLegacy32KBudgetWithParity(t *testing.T) {
	if reachIncrementalMaxScannedEdges != 8<<20 {
		t.Fatalf("reachIncrementalMaxScannedEdges = %d, want %d", reachIncrementalMaxScannedEdges, 8<<20)
	}
	if reachIncrementalMaxStagedBytes != 64<<20 {
		t.Fatalf("reachIncrementalMaxStagedBytes = %d, want %d", reachIncrementalMaxStagedBytes, 64<<20)
	}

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

	// Construct a compact graph whose incremental update scans > 38,000 reverse
	// edges (well above the legacy 32,768 ceiling):
	//   420 callers -> Hub -> 90 targets (T00..T89)
	// Touching 1 caller of Hub dirties "hub", expands the forward cone to 91
	// affected symbols, and scans Hub's 421 callers for each target (~38.3K edges).
	const (
		hubCallers = 420
		numTargets = 90
	)
	hubCallerEdges := make([]NativeCodeGraphEdge, 0, hubCallers)
	for i := 0; i < hubCallers; i++ {
		caller := fmt.Sprintf("HubCaller%03d", i)
		hubCallerEdges = append(hubCallerEdges, NativeCodeGraphEdge{
			CallerName: caller, CallerLower: strings.ToLower(caller), CallerQualifiedName: "pkg." + caller, CallerKind: "func",
			CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
			Lang: "go", Path: "pkg/callers.go", TopDir: "pkg", ParentID: "file:pkg/callers.go", Line: i + 1,
		})
	}
	targetEdges := make([]NativeCodeGraphEdge, 0, numTargets)
	symbols := make([]string, 0, numTargets+1)
	symbols = append(symbols, "hub")
	for i := 0; i < numTargets; i++ {
		target := fmt.Sprintf("Target%02d", i)
		targetLower := strings.ToLower(target)
		symbols = append(symbols, targetLower)
		targetEdges = append(targetEdges, NativeCodeGraphEdge{
			CallerName: "Hub", CallerLower: "hub", CallerQualifiedName: "pkg.Hub", CallerKind: "func",
			CalleeName: target, CalleeLower: targetLower, CalleeQualifiedName: "pkg." + target,
			Lang: "go", Path: "pkg/targets.go", TopDir: "pkg", ParentID: "file:pkg/targets.go", Line: i + 1,
		})
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		"file:pkg/callers.go": hubCallerEdges,
		"file:pkg/targets.go": targetEdges,
	}, nil, nil); err != nil {
		t.Fatalf("seed graph: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}

	// Track chunked RLock yields during the incremental update.
	var yieldCount atomic.Int64
	hook := func() { yieldCount.Add(1) }
	reachIncrementalRLockYieldHook.Store(&hook)
	t.Cleanup(func() { reachIncrementalRLockYieldHook.Store(nil) })

	// Add 1 new caller of Hub.
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		"file:pkg/new_caller.go": {{
			CallerName: "NewHubCaller", CallerLower: "newhubcaller", CallerQualifiedName: "pkg.NewHubCaller", CallerKind: "func",
			CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
			Lang: "go", Path: "pkg/new_caller.go", TopDir: "pkg", ParentID: "file:pkg/new_caller.go", Line: 1,
		}},
	}, nil, nil); err != nil {
		t.Fatalf("add new caller: %v", err)
	}

	incStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
	if err != nil {
		t.Fatalf("incremental rebuild: %v", err)
	}
	if !incStats.Incremental || incStats.FallbackReason != "" {
		t.Fatalf("expected Incremental=true FallbackReason=\"\" above 32K scanned edges, got %+v", incStats)
	}
	if yieldCount.Load() == 0 {
		t.Fatalf("expected chunked RLock yield to trigger during >32K-edge incremental update")
	}

	readAll := func(label string) map[string]NativeReachRecord {
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
		}
		defer func() { _ = view.Close() }()
		out := make(map[string]NativeReachRecord, len(symbols))
		for _, sym := range symbols {
			rec, found, err := view.GetCodeGraphReach(sym)
			if err != nil {
				t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
			}
			if found {
				out[sym] = rec
			}
		}
		return out
	}
	gotInc := readAll("incremental")
	if len(gotInc["target00"].D2) != hubCallers+1 {
		t.Fatalf("expected target00 D2=%d after incremental update, got %d", hubCallers+1, len(gotInc["target00"].D2))
	}

	// Force full rebuild and assert exact parity across all affected symbols.
	reachIncrementalRLockYieldHook.Store(nil)
	st.codeGraphMu.Lock()
	st.resetReachDirtyTrackingLocked()
	st.codeGraphMu.Unlock()
	if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
		t.Fatalf("delete meta: %v", err)
	}
	fullStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
	if err != nil {
		t.Fatalf("forced full rebuild: %v", err)
	}
	if fullStats.Incremental {
		t.Fatalf("expected forced full rebuild, got %+v", fullStats)
	}
	gotFull := readAll("full")
	if !reflect.DeepEqual(gotInc, gotFull) {
		t.Fatalf("incremental vs full reach parity mismatch above 32K scanned edges")
	}
}

func TestIncrementalCodeGraphReach_YieldsRLockAndAbortsOnConcurrentMutation(t *testing.T) {
	setupStore := func(t *testing.T) *Store {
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

		edges := make([]NativeCodeGraphEdge, 0, 12)
		for i := 0; i < 12; i++ {
			target := fmt.Sprintf("Sym%02d", i)
			edges = append(edges, NativeCodeGraphEdge{
				CallerName: "Root", CallerLower: "root", CallerQualifiedName: "pkg.Root", CallerKind: "func",
				CalleeName: target, CalleeLower: strings.ToLower(target), CalleeQualifiedName: "pkg." + target,
				Lang: "go", Path: "pkg/base.go", TopDir: "pkg", ParentID: "file:pkg/base.go", Line: i + 1,
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/base.go": edges}, nil, nil); err != nil {
			t.Fatalf("seed base: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		// Dirty multiple callees so incremental update reaches yieldRLock.
		dirty := make([]NativeCodeGraphEdge, 0, 6)
		for i := 0; i < 6; i++ {
			target := fmt.Sprintf("Sym%02d", i)
			dirty = append(dirty, NativeCodeGraphEdge{
				CallerName: "Extra", CallerLower: "extra", CallerQualifiedName: "pkg.Extra", CallerKind: "func",
				CalleeName: target, CalleeLower: strings.ToLower(target), CalleeQualifiedName: "pkg." + target,
				Lang: "go", Path: "pkg/extra.go", TopDir: "pkg", ParentID: "file:pkg/extra.go", Line: i + 1,
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/extra.go": dirty}, nil, nil); err != nil {
			t.Fatalf("seed dirty: %v", err)
		}
		return st
	}

	t.Run("concurrent_mutation_during_yield_aborts_without_publishing_marker", func(t *testing.T) {
		prevItems := reachIncrementalRLockYieldItems
		reachIncrementalRLockYieldItems = 2
		t.Cleanup(func() {
			reachIncrementalRLockYieldItems = prevItems
			reachIncrementalRLockYieldHook.Store(nil)
		})

		st := setupStore(t)
		var mutated atomic.Bool
		var mutateErr error
		hook := func() {
			if !mutated.CompareAndSwap(false, true) {
				return
			}
			// Acquires st.codeGraphMu.Lock() directly inside the yield window:
			// succeeds without deadlock only if yieldRLock truly released RLock,
			// and bumps nativeReachGen so incremental update must abort cleanly.
			mutateErr = st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
				"file:pkg/concurrent.go": {{
					CallerName: "Concurrent", CallerLower: "concurrent", CallerQualifiedName: "pkg.Concurrent", CallerKind: "func",
					CalleeName: "Sym00", CalleeLower: "sym00", CalleeQualifiedName: "pkg.Sym00",
					Lang: "go", Path: "pkg/concurrent.go", TopDir: "pkg", ParentID: "file:pkg/concurrent.go", Line: 1,
				}},
			}, nil, nil)
		}
		reachIncrementalRLockYieldHook.Store(&hook)

		stats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("expected clean abort with err=nil, got err=%v", err)
		}
		if mutateErr != nil {
			t.Fatalf("concurrent ReplaceFileCodeGraphEdgesBatch failed: %v", mutateErr)
		}
		if !mutated.Load() {
			t.Fatalf("expected yield hook to fire during incremental update")
		}
		if stats != (NativeReachStats{}) {
			t.Fatalf("expected empty NativeReachStats on concurrent-mutation abort, got %+v", stats)
		}
		if _, found, err := getIntoWithRetry(st.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
			t.Fatalf("check readiness marker: %v", err)
		} else if found {
			t.Fatalf("aborted incremental rebuild must NOT publish stale readiness marker")
		}
	})

	t.Run("context_cancel_during_yield_returns_canceled", func(t *testing.T) {
		prevItems := reachIncrementalRLockYieldItems
		reachIncrementalRLockYieldItems = 2
		t.Cleanup(func() {
			reachIncrementalRLockYieldItems = prevItems
			reachIncrementalRLockYieldHook.Store(nil)
		})

		st := setupStore(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var canceled atomic.Bool
		hook := func() {
			if canceled.CompareAndSwap(false, true) {
				cancel()
			}
		}
		reachIncrementalRLockYieldHook.Store(&hook)

		_, err := st.RebuildCodeGraphReachIndexWithCapContext(ctx, DefaultCodeGraphReachCap)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on cancel during yield, got %v", err)
		}
		if !canceled.Load() {
			t.Fatalf("expected yield hook to trigger cancellation")
		}
		if _, found, err := getIntoWithRetry(st.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
			t.Fatalf("check readiness marker: %v", err)
		} else if found {
			t.Fatalf("canceled incremental rebuild must NOT publish readiness marker")
		}
	})
}

func TestIncrementalCodeGraphReach_YieldsMidSingleHighDegreeSymbol(t *testing.T) {
	// Build a single high-degree symbol ("MegaSym") spread across 20 parent files
	// in BOTH forward (20 files * 4 outgoing callees = 80 forward edges) and
	// reverse (20 files * 4 incoming callers = 80 reverse edges) directions,
	// with reachIncrementalRLockYieldEdges = 16 so yields MUST occur multiple
	// times strictly inside the single symbol's forward scan AND single symbol's
	// reverse scan.
	buildHighDegreeStore := func(t *testing.T) (*Store, []string) {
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

		byParent := make(map[string][]NativeCodeGraphEdge, 44)
		symbols := []string{"megasym"}

		// 20 parent files with MegaSym calling 4 outgoing targets each (80 forward edges).
		for f := 0; f < 20; f++ {
			path := fmt.Sprintf("pkg/fwd/f_%02d.go", f)
			pid := "file:" + path
			edges := make([]NativeCodeGraphEdge, 0, 4)
			for j := 0; j < 4; j++ {
				callee := fmt.Sprintf("Out_%02d_%d", f, j)
				calleeLower := strings.ToLower(callee)
				symbols = append(symbols, calleeLower)
				edges = append(edges, NativeCodeGraphEdge{
					CallerName: "MegaSym", CallerLower: "megasym", CallerQualifiedName: "pkg.MegaSym", CallerKind: "func",
					CalleeName: callee, CalleeLower: calleeLower, CalleeQualifiedName: "pkg." + callee,
					Lang: "go", Path: path, TopDir: "pkg", ParentID: pid, Line: j + 1,
				})
			}
			byParent[pid] = edges
		}
		// 20 parent files with 4 incoming callers each calling MegaSym (80 reverse edges).
		for f := 0; f < 20; f++ {
			path := fmt.Sprintf("pkg/rev/r_%02d.go", f)
			pid := "file:" + path
			edges := make([]NativeCodeGraphEdge, 0, 4)
			for j := 0; j < 4; j++ {
				caller := fmt.Sprintf("In_%02d_%d", f, j)
				edges = append(edges, NativeCodeGraphEdge{
					CallerName: caller, CallerLower: strings.ToLower(caller), CallerQualifiedName: "pkg." + caller, CallerKind: "func",
					CalleeName: "MegaSym", CalleeLower: "megasym", CalleeQualifiedName: "pkg.MegaSym",
					Lang: "go", Path: path, TopDir: "pkg", ParentID: pid, Line: j + 1,
				})
			}
			byParent[pid] = edges
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(byParent, nil, nil); err != nil {
			t.Fatalf("seed high-degree graph: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		return st, symbols
	}

	t.Run("mid_symbol_forward_and_reverse_yields_with_exact_parity", func(t *testing.T) {
		prevItems := reachIncrementalRLockYieldItems
		prevEdges := reachIncrementalRLockYieldEdges
		reachIncrementalRLockYieldItems = 10000 // ensure yields come purely from mid-symbol edge threshold
		reachIncrementalRLockYieldEdges = 16
		t.Cleanup(func() {
			reachIncrementalRLockYieldItems = prevItems
			reachIncrementalRLockYieldEdges = prevEdges
			reachIncrementalRLockYieldHook.Store(nil)
		})

		st, symbols := buildHighDegreeStore(t)

		// 1. Directly verify multiple yields inside a single symbol's forward scan
		//    and a single symbol's reverse scan using scanCalleesWithBudget / scanSortedCallersLocked.
		var fwdYields, revYields atomic.Int64
		st.codeGraphMu.RLock()
		view := &NativeGraphView{col: st.CodeGraphAdj}
		fwdBudget := &reachScanBudget{
			ctx:        context.Background(),
			max:        reachIncrementalMaxScannedEdges,
			yieldEvery: 16,
			yieldFn: func() (bool, error) {
				fwdYields.Add(1)
				st.codeGraphMu.RUnlock()
				st.codeGraphMu.RLock()
				return false, nil
			},
		}
		fwdSeen := 0
		if err := view.scanCalleesWithBudget("megasym", nil, fwdBudget, func(e NativeCodeGraphEdge) bool {
			if !fwdBudget.charge() {
				return false
			}
			fwdSeen++
			return true
		}); err != nil {
			st.codeGraphMu.RUnlock()
			t.Fatalf("scanCalleesWithBudget(megasym): %v", err)
		}
		if fwdSeen != 80 || fwdYields.Load() < 4 {
			st.codeGraphMu.RUnlock()
			t.Fatalf("expected 80 forward edges with >=4 mid-symbol yields, got edges=%d yields=%d", fwdSeen, fwdYields.Load())
		}

		revBudget := &reachScanBudget{
			ctx:        context.Background(),
			max:        reachIncrementalMaxScannedEdges,
			yieldEvery: 16,
			yieldFn: func() (bool, error) {
				revYields.Add(1)
				st.codeGraphMu.RUnlock()
				st.codeGraphMu.RLock()
				return false, nil
			},
		}
		var scratch reachScratch
		revEdges, err := st.scanSortedCallersLocked("megasym", "pkg.MegaSym", "otherseed", nil, DefaultCodeGraphReachCap, nil, revBudget, &scratch)
		scratch.clear()
		st.codeGraphMu.RUnlock()
		if err != nil {
			t.Fatalf("scanSortedCallersLocked(megasym): %v", err)
		}
		if len(revEdges) != 80 || revYields.Load() < 4 {
			t.Fatalf("expected 80 reverse edges with >=4 mid-symbol yields, got edges=%d yields=%d", len(revEdges), revYields.Load())
		}

		// 2. End-to-end incremental update touching ONLY MegaSym: must yield
		//    multiple times and match a forced full rebuild bit-for-bit.
		var totalYields atomic.Int64
		hook := func() { totalYields.Add(1) }
		reachIncrementalRLockYieldHook.Store(&hook)

		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:pkg/rev/r_new.go": {{
				CallerName: "InNew", CallerLower: "innew", CallerQualifiedName: "pkg.InNew", CallerKind: "func",
				CalleeName: "MegaSym", CalleeLower: "megasym", CalleeQualifiedName: "pkg.MegaSym",
				Lang: "go", Path: "pkg/rev/r_new.go", TopDir: "pkg", ParentID: "file:pkg/rev/r_new.go", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("add InNew -> MegaSym: %v", err)
		}

		incStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("incremental rebuild: %v", err)
		}
		if !incStats.Incremental || incStats.FallbackReason != "" {
			t.Fatalf("expected Incremental=true FallbackReason=\"\", got %+v", incStats)
		}
		if totalYields.Load() < 10 {
			t.Fatalf("expected >=10 mid-symbol RLock yields during end-to-end incremental update, got %d", totalYields.Load())
		}

		readAll := func(label string) map[string]NativeReachRecord {
			v, err := st.AcquireNativeGraphSnapshot()
			if err != nil {
				t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
			}
			defer func() { _ = v.Close() }()
			out := make(map[string]NativeReachRecord, len(symbols))
			for _, sym := range symbols {
				rec, found, err := v.GetCodeGraphReach(sym)
				if err != nil {
					t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
				}
				if found {
					out[sym] = rec
				}
			}
			return out
		}
		gotInc := readAll("incremental")
		if len(gotInc["megasym"].D1) != 81 {
			t.Fatalf("expected megasym D1=81, got %d", len(gotInc["megasym"].D1))
		}
		if len(gotInc["out_00_0"].D2) != 81 {
			t.Fatalf("expected out_00_0 D2=81, got %d", len(gotInc["out_00_0"].D2))
		}

		reachIncrementalRLockYieldHook.Store(nil)
		st.codeGraphMu.Lock()
		st.resetReachDirtyTrackingLocked()
		st.codeGraphMu.Unlock()
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			t.Fatalf("delete meta: %v", err)
		}
		fullStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("forced full rebuild: %v", err)
		}
		if fullStats.Incremental {
			t.Fatalf("expected forced full rebuild, got %+v", fullStats)
		}
		gotFull := readAll("full")
		if !reflect.DeepEqual(gotInc, gotFull) {
			t.Fatalf("mid-symbol yield incremental vs full reach parity mismatch")
		}
	})

	t.Run("concurrent_mutation_during_mid_symbol_yield_aborts_cleanly", func(t *testing.T) {
		prevItems := reachIncrementalRLockYieldItems
		prevEdges := reachIncrementalRLockYieldEdges
		reachIncrementalRLockYieldItems = 10000 // guarantee first yield happens mid-symbol
		reachIncrementalRLockYieldEdges = 16
		t.Cleanup(func() {
			reachIncrementalRLockYieldItems = prevItems
			reachIncrementalRLockYieldEdges = prevEdges
			reachIncrementalRLockYieldHook.Store(nil)
		})

		st, _ := buildHighDegreeStore(t)
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:pkg/rev/r_dirty.go": {{
				CallerName: "InDirty", CallerLower: "indirty", CallerQualifiedName: "pkg.InDirty", CallerKind: "func",
				CalleeName: "MegaSym", CalleeLower: "megasym", CalleeQualifiedName: "pkg.MegaSym",
				Lang: "go", Path: "pkg/rev/r_dirty.go", TopDir: "pkg", ParentID: "file:pkg/rev/r_dirty.go", Line: 1,
			}},
		}, nil, nil); err != nil {
			t.Fatalf("dirty megasym: %v", err)
		}

		// Trigger concurrent mutation on the 2nd yield (inside the single MegaSym forward scan).
		var yields atomic.Int64
		var mutateErr error
		var mutated atomic.Bool
		hook := func() {
			if yields.Add(1) == 2 && mutated.CompareAndSwap(false, true) {
				mutateErr = st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
					"file:pkg/rev/r_concurrent.go": {{
						CallerName: "InConcurrent", CallerLower: "inconcurrent", CallerQualifiedName: "pkg.InConcurrent", CallerKind: "func",
						CalleeName: "MegaSym", CalleeLower: "megasym", CalleeQualifiedName: "pkg.MegaSym",
						Lang: "go", Path: "pkg/rev/r_concurrent.go", TopDir: "pkg", ParentID: "file:pkg/rev/r_concurrent.go", Line: 1,
					}},
				}, nil, nil)
			}
		}
		reachIncrementalRLockYieldHook.Store(&hook)

		stats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("expected clean abort with err=nil, got %v", err)
		}
		if mutateErr != nil {
			t.Fatalf("concurrent mutation failed: %v", mutateErr)
		}
		if !mutated.Load() {
			t.Fatalf("expected concurrent mutation to fire during mid-symbol yield")
		}
		if stats != (NativeReachStats{}) {
			t.Fatalf("expected empty NativeReachStats on mid-symbol abort, got %+v", stats)
		}
		if _, found, err := getIntoWithRetry(st.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
			t.Fatalf("check readiness marker: %v", err)
		} else if found {
			t.Fatalf("aborted mid-symbol incremental rebuild must NOT publish readiness marker")
		}
	})
}

func TestIncrementalCodeGraphReach_DiffBeforeStageSkipsUnchangedRecords(t *testing.T) {
	prevMaxStaged := reachIncrementalMaxStagedBytes
	// 2 KiB cap is far smaller than the ~60 KiB of unchanged reach records in
	// the 2-hop affected cone, so incremental update succeeds ONLY because
	// diff-before-stage skips unchanged records with 0 staged bytes.
	reachIncrementalMaxStagedBytes = 2048
	t.Cleanup(func() { reachIncrementalMaxStagedBytes = prevMaxStaged })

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

	const numTargets = 40
	longSnippet := strings.Repeat("x", 180)
	byParent := make(map[string][]NativeCodeGraphEdge, 4)
	symbols := make([]string, 0, numTargets+1)
	symbols = append(symbols, "hub")

	hubFwd := make([]NativeCodeGraphEdge, 0, numTargets)
	targetCallers := make([]NativeCodeGraphEdge, 0, numTargets*6)
	for i := 0; i < numTargets; i++ {
		target := fmt.Sprintf("UnchangedTarget%02d", i)
		targetLower := strings.ToLower(target)
		symbols = append(symbols, targetLower)
		hubFwd = append(hubFwd, NativeCodeGraphEdge{
			CallerName: "Hub", CallerLower: "hub", CallerQualifiedName: "pkg.Hub", CallerKind: "func",
			CalleeName: target, CalleeLower: targetLower, CalleeQualifiedName: "pkg." + target,
			Lang: "go", Path: "pkg/hub.go", TopDir: "pkg", ParentID: "file:pkg/hub.go", Line: i + 1, Snippet: longSnippet,
		})
		for c := 0; c < 6; c++ {
			caller := fmt.Sprintf("SteadyCaller_%02d_%d", i, c)
			targetCallers = append(targetCallers, NativeCodeGraphEdge{
				CallerName: caller, CallerLower: strings.ToLower(caller), CallerQualifiedName: "pkg." + caller, CallerKind: "func",
				CalleeName: target, CalleeLower: targetLower, CalleeQualifiedName: "pkg." + target,
				Lang: "go", Path: "pkg/steady.go", TopDir: "pkg", ParentID: "file:pkg/steady.go", Line: i*10 + c + 1, Snippet: longSnippet,
			})
		}
	}
	byParent["file:pkg/hub.go"] = hubFwd
	byParent["file:pkg/steady.go"] = targetCallers
	byParent["file:pkg/mid.go"] = []NativeCodeGraphEdge{{
		CallerName: "Mid", CallerLower: "mid", CallerQualifiedName: "pkg.Mid", CallerKind: "func",
		CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
		Lang: "go", Path: "pkg/mid.go", TopDir: "pkg", ParentID: "file:pkg/mid.go", Line: 5, Snippet: "Hub(first)",
	}}
	symbols = append(symbols, "smallsym")
	if err := st.ReplaceFileCodeGraphEdgesBatch(byParent, nil, nil); err != nil {
		t.Fatalf("seed graph: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}

	// Verify the total on-disk bytes of the 40 target reach records vastly
	// exceed the 2 KiB cap.
	totalExistingBytes := 0
	for _, sym := range symbols[1 : numTargets+1] {
		doc, found, err := getIntoWithRetry(st.CodeGraphAdj, encodeNativeReachID(sym))
		if err != nil || !found {
			t.Fatalf("expected existing reach record for %q, found=%v err=%v", sym, found, err)
		}
		totalExistingBytes += len(doc)
	}
	if totalExistingBytes <= reachIncrementalMaxStagedBytes*10 {
		t.Fatalf("expected unchanged affected cone (%d B) to exceed 10x cap (%d B)", totalExistingBytes, reachIncrementalMaxStagedBytes)
	}

	// Add a second (later-line) call from Mid -> Hub plus one small new edge
	// Mid -> SmallSym:
	// - Hub is dirtied (its reverse group changed), pulling all 40 downstream
	//   UnchangedTarget00..39 symbols (~60 KiB) into affectedList.
	// - Because Mid already called Hub at line 5 < line 20, Hub and all 40
	//   UnchangedTarget00..39 reach records stay 100% byte-identical and are
	//   diff-skipped with 0 staged bytes.
	// - Only SmallSym (~200 B) is staged, staying well under the 2 KiB cap.
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		"file:pkg/mid.go": {
			{
				CallerName: "Mid", CallerLower: "mid", CallerQualifiedName: "pkg.Mid", CallerKind: "func",
				CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
				Lang: "go", Path: "pkg/mid.go", TopDir: "pkg", ParentID: "file:pkg/mid.go", Line: 5, Snippet: "Hub(first)",
			},
			{
				CallerName: "Mid", CallerLower: "mid", CallerQualifiedName: "pkg.Mid", CallerKind: "func",
				CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
				Lang: "go", Path: "pkg/mid.go", TopDir: "pkg", ParentID: "file:pkg/mid.go", Line: 20, Snippet: "Hub(second)",
			},
			{
				CallerName: "Mid", CallerLower: "mid", CallerQualifiedName: "pkg.Mid", CallerKind: "func",
				CalleeName: "SmallSym", CalleeLower: "smallsym", CalleeQualifiedName: "pkg.SmallSym",
				Lang: "go", Path: "pkg/mid.go", TopDir: "pkg", ParentID: "file:pkg/mid.go", Line: 25, Snippet: "SmallSym()",
			},
		},
	}, []string{"file:pkg/mid.go"}, nil); err != nil {
		t.Fatalf("update pkg/mid.go: %v", err)
	}

	incStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
	if err != nil {
		t.Fatalf("incremental rebuild: %v", err)
	}
	if !incStats.Incremental || incStats.FallbackReason != "" {
		t.Fatalf("expected Incremental=true FallbackReason=\"\" when unchanged cone is diff-skipped, got %+v", incStats)
	}

	readAll := func(label string) map[string]NativeReachRecord {
		v, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
		}
		defer func() { _ = v.Close() }()
		out := make(map[string]NativeReachRecord, len(symbols))
		for _, sym := range symbols {
			rec, found, err := v.GetCodeGraphReach(sym)
			if err != nil {
				t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
			}
			if found {
				out[sym] = rec
			}
		}
		return out
	}
	gotInc := readAll("incremental")
	if len(gotInc["smallsym"].D1) != 1 || gotInc["smallsym"].D1[0].CallerName != "Mid" {
		t.Fatalf("expected SmallSym D1=[Mid], got %+v", gotInc["smallsym"])
	}

	// Force full rebuild and assert exact parity across all symbols.
	st.codeGraphMu.Lock()
	st.resetReachDirtyTrackingLocked()
	st.codeGraphMu.Unlock()
	if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
		t.Fatalf("delete meta: %v", err)
	}
	fullStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
	if err != nil {
		t.Fatalf("forced full rebuild: %v", err)
	}
	if fullStats.Incremental {
		t.Fatalf("expected forced full rebuild, got %+v", fullStats)
	}
	gotFull := readAll("full")
	if !reflect.DeepEqual(gotInc, gotFull) {
		t.Fatalf("diff-before-stage incremental vs full reach parity mismatch")
	}
}

func TestIncrementalCodeGraphReach_MultiBatchFlushParityAndConcurrentAbort(t *testing.T) {
	setupMultiTargetStore := func(t *testing.T) (*Store, []string) {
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

		const n = 12
		base := make([]NativeCodeGraphEdge, 0, n)
		symbols := make([]string, 0, n)
		for i := 0; i < n; i++ {
			target := fmt.Sprintf("BatchSym%02d", i)
			targetLower := strings.ToLower(target)
			symbols = append(symbols, targetLower)
			base = append(base, NativeCodeGraphEdge{
				CallerName: "BaseCaller", CallerLower: "basecaller", CallerQualifiedName: "pkg.BaseCaller", CallerKind: "func",
				CalleeName: target, CalleeLower: targetLower, CalleeQualifiedName: "pkg." + target,
				Lang: "go", Path: "pkg/base.go", TopDir: "pkg", ParentID: "file:pkg/base.go", Line: i + 1, Snippet: target + "()",
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/base.go": base}, nil, nil); err != nil {
			t.Fatalf("seed base: %v", err)
		}
		if err := st.MarkNativeCodeGraphReady(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReady: %v", err)
		}
		return st, symbols
	}

	t.Run("multi_batch_flush_exact_parity", func(t *testing.T) {
		prevFlush := reachIncrementalFlushBytes
		// Larger than each individual ~170 B record yet small enough to force
		// >= 4 batches across 12 changed symbols, proving pre-append flushing
		// bounds every batch to <= reachIncrementalFlushBytes.
		reachIncrementalFlushBytes = 350
		t.Cleanup(func() {
			reachIncrementalFlushBytes = prevFlush
			reachIncrementalFlushHook.Store(nil)
		})

		st, symbols := setupMultiTargetStore(t)

		// Modify all 12 symbols (add 10 new callers + delete callers for BatchSym10/11).
		updated := make([]NativeCodeGraphEdge, 0, 20)
		for i := 0; i < 10; i++ {
			target := fmt.Sprintf("BatchSym%02d", i)
			targetLower := strings.ToLower(target)
			updated = append(updated,
				NativeCodeGraphEdge{
					CallerName: "BaseCaller", CallerLower: "basecaller", CallerQualifiedName: "pkg.BaseCaller", CallerKind: "func",
					CalleeName: target, CalleeLower: targetLower, CalleeQualifiedName: "pkg." + target,
					Lang: "go", Path: "pkg/base.go", TopDir: "pkg", ParentID: "file:pkg/base.go", Line: i + 1, Snippet: target + "()",
				},
				NativeCodeGraphEdge{
					CallerName: "SecondCaller", CallerLower: "secondcaller", CallerQualifiedName: "pkg.SecondCaller", CallerKind: "func",
					CalleeName: target, CalleeLower: targetLower, CalleeQualifiedName: "pkg." + target,
					Lang: "go", Path: "pkg/base.go", TopDir: "pkg", ParentID: "file:pkg/base.go", Line: 100 + i, Snippet: target + "(2)",
				},
			)
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/base.go": updated}, []string{"file:pkg/base.go"}, nil); err != nil {
			t.Fatalf("update base.go: %v", err)
		}

		var flushCount atomic.Int64
		var maxBatchBytes atomic.Int64
		var sawFinalPublish atomic.Bool
		hook := func(batchIdx int, batchBytes int, publishMeta bool) {
			flushCount.Add(1)
			for {
				cur := maxBatchBytes.Load()
				if int64(batchBytes) <= cur || maxBatchBytes.CompareAndSwap(cur, int64(batchBytes)) {
					break
				}
			}
			if publishMeta {
				sawFinalPublish.Store(true)
			}
		}
		reachIncrementalFlushHook.Store(&hook)

		incStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("multi-batch incremental rebuild: %v", err)
		}
		if !incStats.Incremental || incStats.FallbackReason != "" {
			t.Fatalf("expected Incremental=true FallbackReason=\"\", got %+v", incStats)
		}
		if flushCount.Load() < 4 || !sawFinalPublish.Load() {
			t.Fatalf("expected >=4 flushes with final publishMeta=true, got flushes=%d finalPublish=%v", flushCount.Load(), sawFinalPublish.Load())
		}
		if maxBatchBytes.Load() > int64(reachIncrementalFlushBytes) {
			t.Fatalf("pre-append flush failed to bound batch size: maxBatchBytes=%d > flushThreshold=%d", maxBatchBytes.Load(), reachIncrementalFlushBytes)
		}

		readAll := func(label string) map[string]NativeReachRecord {
			v, err := st.AcquireNativeGraphSnapshot()
			if err != nil {
				t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
			}
			defer func() { _ = v.Close() }()
			out := make(map[string]NativeReachRecord, len(symbols))
			for _, sym := range symbols {
				rec, found, err := v.GetCodeGraphReach(sym)
				if err != nil {
					t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
				}
				if found {
					out[sym] = rec
				}
			}
			return out
		}
		gotInc := readAll("incremental")
		if _, exists := gotInc["batchsym10"]; exists {
			t.Fatalf("expected deleted batchsym10 reach record to be removed")
		}
		if _, exists := gotInc["batchsym11"]; exists {
			t.Fatalf("expected deleted batchsym11 reach record to be removed")
		}

		reachIncrementalFlushHook.Store(nil)
		st.codeGraphMu.Lock()
		st.resetReachDirtyTrackingLocked()
		st.codeGraphMu.Unlock()
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			t.Fatalf("delete meta: %v", err)
		}
		fullStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("forced full rebuild: %v", err)
		}
		if fullStats.Incremental {
			t.Fatalf("expected forced full rebuild, got %+v", fullStats)
		}
		gotFull := readAll("full")
		if !reflect.DeepEqual(gotInc, gotFull) {
			t.Fatalf("multi-batch incremental vs full reach parity mismatch:\n inc=%+v\nfull=%+v", gotInc, gotFull)
		}
	})

	t.Run("concurrent_mutation_between_batches_aborts_and_preserves_dirty_tracking", func(t *testing.T) {
		prevFlush := reachIncrementalFlushBytes
		reachIncrementalFlushBytes = 128
		t.Cleanup(func() {
			reachIncrementalFlushBytes = prevFlush
			reachIncrementalFlushHook.Store(nil)
		})

		st, symbols := setupMultiTargetStore(t)

		// Dirty all 12 symbols so multiple flushes occur.
		extra := make([]NativeCodeGraphEdge, 0, len(symbols))
		for i, sym := range symbols {
			extra = append(extra, NativeCodeGraphEdge{
				CallerName: "ExtraCaller", CallerLower: "extracaller", CallerQualifiedName: "pkg.ExtraCaller", CallerKind: "func",
				CalleeName: fmt.Sprintf("BatchSym%02d", i), CalleeLower: sym, CalleeQualifiedName: fmt.Sprintf("pkg.BatchSym%02d", i),
				Lang: "go", Path: "pkg/extra.go", TopDir: "pkg", ParentID: "file:pkg/extra.go", Line: i + 1, Snippet: "extra()",
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/extra.go": extra}, nil, nil); err != nil {
			t.Fatalf("seed extra: %v", err)
		}

		// After batch 0 flushes (mutated == true) and right before batch 1
		// acquires Lock, inject a concurrent mutation to BatchSym05.
		var injected atomic.Bool
		var injectErr error
		hook := func(batchIdx int, _ int, publishMeta bool) {
			if batchIdx == 1 && injected.CompareAndSwap(false, true) {
				injectErr = st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
					"file:pkg/concurrent.go": {{
						CallerName: "ConcurrentCaller", CallerLower: "concurrentcaller", CallerQualifiedName: "pkg.ConcurrentCaller", CallerKind: "func",
						CalleeName: "BatchSym05", CalleeLower: "batchsym05", CalleeQualifiedName: "pkg.BatchSym05",
						Lang: "go", Path: "pkg/concurrent.go", TopDir: "pkg", ParentID: "file:pkg/concurrent.go", Line: 1, Snippet: "concurrent()",
					}},
				}, nil, nil)
			}
		}
		reachIncrementalFlushHook.Store(&hook)

		stats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("expected clean abort with err=nil, got %v", err)
		}
		if injectErr != nil {
			t.Fatalf("concurrent ReplaceFileCodeGraphEdgesBatch failed: %v", injectErr)
		}
		if !injected.Load() {
			t.Fatalf("expected concurrent mutation to be injected between batch 0 and batch 1")
		}
		if stats != (NativeReachStats{}) {
			t.Fatalf("expected empty NativeReachStats on concurrent-batch abort, got %+v", stats)
		}
		if _, found, err := getIntoWithRetry(st.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
			t.Fatalf("check readiness marker: %v", err)
		} else if found {
			t.Fatalf("aborted multi-batch incremental rebuild must NOT publish stale readiness marker")
		}

		// Verify concurrent writer's dirty tracking was preserved (not clobbered
		// by the aborted rebuild's defer!) and follow-up rebuild completes cleanly
		// on the incremental path with exact parity vs full rebuild.
		reachIncrementalFlushHook.Store(nil)
		st.codeGraphMu.RLock()
		baseValid := st.reachDirtyBaseValid
		_, hasConcurrentSeed := st.reachDirtyCallees["batchsym05"]
		st.codeGraphMu.RUnlock()
		if !baseValid || !hasConcurrentSeed {
			t.Fatalf("expected concurrent writer dirty tracking preserved (baseValid=%v hasConcurrentSeed=%v)", baseValid, hasConcurrentSeed)
		}

		followUpStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("follow-up incremental rebuild: %v", err)
		}
		if !followUpStats.Incremental || followUpStats.FallbackReason != "" {
			t.Fatalf("expected follow-up rebuild to run incrementally, got %+v", followUpStats)
		}

		readAll := func(label string) map[string]NativeReachRecord {
			v, err := st.AcquireNativeGraphSnapshot()
			if err != nil {
				t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
			}
			defer func() { _ = v.Close() }()
			out := make(map[string]NativeReachRecord, len(symbols))
			for _, sym := range symbols {
				rec, found, err := v.GetCodeGraphReach(sym)
				if err != nil {
					t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
				}
				if found {
					out[sym] = rec
				}
			}
			return out
		}
		gotInc := readAll("follow-up incremental")
		if len(gotInc["batchsym05"].D1) != 3 {
			t.Fatalf("expected batchsym05 D1=3 (BaseCaller+ExtraCaller+ConcurrentCaller), got %d", len(gotInc["batchsym05"].D1))
		}

		st.codeGraphMu.Lock()
		st.resetReachDirtyTrackingLocked()
		st.codeGraphMu.Unlock()
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			t.Fatalf("delete meta: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("forced full rebuild: %v", err)
		}
		gotFull := readAll("full")
		if !reflect.DeepEqual(gotInc, gotFull) {
			t.Fatalf("follow-up incremental vs full reach parity mismatch after concurrent-batch abort")
		}
	})

	t.Run("cancel_after_batch_commit_invalidates_base_without_gen_change", func(t *testing.T) {
		prevFlush := reachIncrementalFlushBytes
		reachIncrementalFlushBytes = 128
		t.Cleanup(func() {
			reachIncrementalFlushBytes = prevFlush
			reachIncrementalFlushHook.Store(nil)
		})

		st, symbols := setupMultiTargetStore(t)

		// Dirty all 12 symbols so batch 0 commits before batch 1 runs.
		extra := make([]NativeCodeGraphEdge, 0, len(symbols))
		for i, sym := range symbols {
			extra = append(extra, NativeCodeGraphEdge{
				CallerName: "CancelExtra", CallerLower: "cancelextra", CallerQualifiedName: "pkg.CancelExtra", CallerKind: "func",
				CalleeName: fmt.Sprintf("BatchSym%02d", i), CalleeLower: sym, CalleeQualifiedName: fmt.Sprintf("pkg.BatchSym%02d", i),
				Lang: "go", Path: "pkg/cancel_extra.go", TopDir: "pkg", ParentID: "file:pkg/cancel_extra.go", Line: i + 1, Snippet: "cancel_extra()",
			})
		}
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{"file:pkg/cancel_extra.go": extra}, nil, nil); err != nil {
			t.Fatalf("seed cancel_extra: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Cancel context on batch 1 (after batch 0 has already committed) without
		// mutating edges (nativeReachGen stays identical to startGen).
		var canceled atomic.Bool
		hook := func(batchIdx int, _ int, _ bool) {
			if batchIdx == 1 && canceled.CompareAndSwap(false, true) {
				cancel()
			}
		}
		reachIncrementalFlushHook.Store(&hook)

		_, err := st.RebuildCodeGraphReachIndexWithCapContext(ctx, DefaultCodeGraphReachCap)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled after batch 0 commit, got %v", err)
		}
		if !canceled.Load() {
			t.Fatalf("expected cancel hook to fire on batch 1")
		}
		if _, found, err := getIntoWithRetry(st.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
			t.Fatalf("check readiness marker: %v", err)
		} else if found {
			t.Fatalf("canceled incremental rebuild must NOT publish readiness marker")
		}

		// Same nativeReachGen + mutated && !published must fail closed by
		// invalidating reachDirtyBaseValid.
		reachIncrementalFlushHook.Store(nil)
		st.codeGraphMu.RLock()
		baseValid := st.reachDirtyBaseValid
		st.codeGraphMu.RUnlock()
		if baseValid {
			t.Fatalf("expected reachDirtyBaseValid=false after mid-commit cancellation without gen change")
		}

		// Subsequent rebuild must fall back cleanly to full rebuild (base_invalid)
		// and restore exact parity with a clean rebuild.
		recoveryStats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("recovery rebuild: %v", err)
		}
		if recoveryStats.Incremental || recoveryStats.FallbackReason != "base_invalid" {
			t.Fatalf("expected full recovery rebuild (Incremental=false, FallbackReason=base_invalid), got %+v", recoveryStats)
		}

		readAll := func(label string) map[string]NativeReachRecord {
			v, err := st.AcquireNativeGraphSnapshot()
			if err != nil {
				t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
			}
			defer func() { _ = v.Close() }()
			out := make(map[string]NativeReachRecord, len(symbols))
			for _, sym := range symbols {
				rec, found, err := v.GetCodeGraphReach(sym)
				if err != nil {
					t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
				}
				if found {
					out[sym] = rec
				}
			}
			return out
		}
		gotRecovered := readAll("recovered")

		st.codeGraphMu.Lock()
		st.resetReachDirtyTrackingLocked()
		st.codeGraphMu.Unlock()
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			t.Fatalf("delete meta: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("clean rebuild: %v", err)
		}
		gotClean := readAll("clean")
		if !reflect.DeepEqual(gotRecovered, gotClean) {
			t.Fatalf("recovery vs clean rebuild parity mismatch after post-commit cancel")
		}
	})
}

func TestIncrementalCodeGraphReach_CachedHitsDiscountedAndBounded(t *testing.T) {
	// Unit-level verification of reachScanBudget.chargeCached:
	// - charges 1 unit per reachScanBudgetCachedWeight (8) cached hits
	// - enforces strict finite termination and stays stopped once overflowed
	// - observes ctx cancellation on hit 1 and every 64 hits.
	t.Run("budget_unit_discount_and_cancel", func(t *testing.T) {
		b := &reachScanBudget{max: 10}
		okCount := 0
		for i := 0; i < 200; i++ {
			if !b.chargeCached() {
				break
			}
			okCount++
		}
		if !b.overflow {
			t.Fatalf("expected overflow=true after exceeding 8x cached budget")
		}
		// max=10 at 1/8 weight allows 8*10 + 7 = 87 hits and overflows on hit 88.
		if okCount < 10*reachScanBudgetCachedWeight || okCount >= (10+1)*reachScanBudgetCachedWeight {
			t.Fatalf("unexpected okCount=%d for max=10 weight=%d", okCount, reachScanBudgetCachedWeight)
		}
		if b.chargeCached() {
			t.Fatalf("expected already-overflowed budget to reject subsequent chargeCached calls")
		}

		// Pre-canceled context stops on hit 1.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		cb1 := &reachScanBudget{ctx: canceledCtx, max: 100}
		if cb1.chargeCached() {
			t.Fatalf("expected pre-canceled context to fail on hit 1")
		}
		if !errors.Is(cb1.ctxErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", cb1.ctxErr)
		}

		// Mid-scan cancellation stops by hit 64.
		midCtx, midCancel := context.WithCancel(context.Background())
		cb2 := &reachScanBudget{ctx: midCtx, max: 100}
		if !cb2.chargeCached() {
			t.Fatalf("expected hit 1 to succeed before cancel")
		}
		midCancel()
		extra := 0
		for i := 0; i < 128; i++ {
			if !cb2.chargeCached() {
				break
			}
			extra++
		}
		if !errors.Is(cb2.ctxErr, context.Canceled) {
			t.Fatalf("expected context.Canceled by hit 64, got %v (extra=%d)", cb2.ctxErr, extra)
		}
		if extra > 64 {
			t.Fatalf("expected cancellation check within 64 hits, took %d", extra)
		}
	})

	// Build a graph where Hub has 320 callers (well below reachEdgeCacheMaxEdgesPerPart=4096)
	// and calls 60 targets (Target00..Target59). Dirtying Hub triggers:
	//   - 60 forward edges
	//   - 321 uncached reverse edges for Hub (populates edgeCache[("hub", '0')])
	//   - 60 uncached depth-1 reverse edges for Target00..Target59
	//   - 60 * 321 = 19,260 cached depth-2 reverse edge hits for Hub
	// Total 1:1 edges ~= 19,701; total 8x-discounted budget ~= 2,848.
	const (
		hubCallers = 320
		numTargets = 60
	)
	setupCachedHubStore := func(t *testing.T) (*Store, []string) {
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

		byParent := make(map[string][]NativeCodeGraphEdge, 2)
		callers := make([]NativeCodeGraphEdge, 0, hubCallers)
		for i := 0; i < hubCallers; i++ {
			caller := fmt.Sprintf("HubCaller%03d", i)
			callers = append(callers, NativeCodeGraphEdge{
				CallerName: caller, CallerLower: strings.ToLower(caller), CallerQualifiedName: "pkg." + caller, CallerKind: "func",
				CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
				Lang: "go", Path: "pkg/hub_callers.go", TopDir: "pkg", ParentID: "file:pkg/hub_callers.go", Line: i + 1, Snippet: "Hub()",
			})
		}
		byParent["file:pkg/hub_callers.go"] = callers

		targets := make([]NativeCodeGraphEdge, 0, numTargets)
		syms := make([]string, 0, numTargets+1)
		syms = append(syms, "hub")
		for i := 0; i < numTargets; i++ {
			name := fmt.Sprintf("CacheTarget%02d", i)
			lower := strings.ToLower(name)
			syms = append(syms, lower)
			targets = append(targets, NativeCodeGraphEdge{
				CallerName: "Hub", CallerLower: "hub", CallerQualifiedName: "pkg.Hub", CallerKind: "func",
				CalleeName: name, CalleeLower: lower, CalleeQualifiedName: "pkg." + name,
				Lang: "go", Path: "pkg/hub.go", TopDir: "pkg", ParentID: "file:pkg/hub.go", Line: i + 1, Snippet: name + "()",
			})
		}
		byParent["file:pkg/hub.go"] = targets

		if err := st.ReplaceFileCodeGraphEdgesBatch(byParent, nil, nil); err != nil {
			t.Fatalf("seed cached hub graph: %v", err)
		}
		if err := st.MarkNativeCodeGraphReadyOnly(); err != nil {
			t.Fatalf("MarkNativeCodeGraphReadyOnly: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("initial reach rebuild: %v", err)
		}

		// Dirty Hub by adding one new caller.
		if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
			"file:pkg/hub_new_caller.go": {{
				CallerName: "NewHubCaller", CallerLower: "newhubcaller", CallerQualifiedName: "pkg.NewHubCaller", CallerKind: "func",
				CalleeName: "Hub", CalleeLower: "hub", CalleeQualifiedName: "pkg.Hub",
				Lang: "go", Path: "pkg/hub_new_caller.go", TopDir: "pkg", ParentID: "file:pkg/hub_new_caller.go", Line: 1, Snippet: "Hub()",
			}},
		}, nil, nil); err != nil {
			t.Fatalf("add NewHubCaller: %v", err)
		}
		return st, syms
	}

	readReach := func(t *testing.T, st *Store, syms []string, label string) map[string]NativeReachRecord {
		t.Helper()
		v, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("%s AcquireNativeGraphSnapshot: %v", label, err)
		}
		defer func() { _ = v.Close() }()
		out := make(map[string]NativeReachRecord, len(syms))
		for _, sym := range syms {
			rec, found, err := v.GetCodeGraphReach(sym)
			if err != nil {
				t.Fatalf("%s GetCodeGraphReach(%q): %v", label, sym, err)
			}
			if found {
				out[sym] = rec
			}
		}
		return out
	}

	// (a) & (d): Cached hits succeed incrementally under a tight budget where
	// 1:1 charging (~19.7K) would overflow, with exact reach parity vs full rebuild,
	// and (b) RLock still yields during cached scans.
	t.Run("discounted_cached_hits_yield_and_parity", func(t *testing.T) {
		prevBudget := reachIncrementalMaxScannedEdges
		prevYieldEdges := reachIncrementalRLockYieldEdges
		reachIncrementalMaxScannedEdges = 5000 // < 19,701 (1:1), > ~2,848 (8x discounted)
		reachIncrementalRLockYieldEdges = 512
		defer func() {
			reachIncrementalMaxScannedEdges = prevBudget
			reachIncrementalRLockYieldEdges = prevYieldEdges
			reachIncrementalRLockYieldHook.Store(nil)
		}()

		st, syms := setupCachedHubStore(t)

		var yields atomic.Int32
		hook := func() { yields.Add(1) }
		reachIncrementalRLockYieldHook.Store(&hook)

		stats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("incremental rebuild under tight cached budget: %v", err)
		}
		if !stats.Incremental || stats.FallbackReason != "" {
			t.Fatalf("expected Incremental=true with 8x cached hit discount, got %+v", stats)
		}
		// 19,260+ cached edges at yieldEvery=512 must trigger >= 30 RLock yields.
		if gotYields := yields.Load(); gotYields < 20 {
			t.Fatalf("expected >= 20 RLock yields during cached scans, got %d", gotYields)
		}
		gotInc := readReach(t, st, syms, "incremental")
		if len(gotInc["cachetarget00"].D2) != hubCallers+1 {
			t.Fatalf("expected cachetarget00 D2=%d, got %d", hubCallers+1, len(gotInc["cachetarget00"].D2))
		}

		// Force clean full rebuild and assert exact reflect.DeepEqual parity.
		reachIncrementalRLockYieldHook.Store(nil)
		st.codeGraphMu.Lock()
		st.resetReachDirtyTrackingLocked()
		st.codeGraphMu.Unlock()
		if _, err := st.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			t.Fatalf("delete meta: %v", err)
		}
		if _, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap); err != nil {
			t.Fatalf("full rebuild: %v", err)
		}
		gotFull := readReach(t, st, syms, "full")
		if !reflect.DeepEqual(gotInc, gotFull) {
			t.Fatalf("incremental cached-discount vs full rebuild reach parity mismatch")
		}
	})

	// (b) Context cancellation during cached-scan RLock yields stops cleanly.
	t.Run("cached_scan_cancel_stops_cleanly", func(t *testing.T) {
		prevBudget := reachIncrementalMaxScannedEdges
		prevYieldEdges := reachIncrementalRLockYieldEdges
		reachIncrementalMaxScannedEdges = 5000
		reachIncrementalRLockYieldEdges = 512
		defer func() {
			reachIncrementalMaxScannedEdges = prevBudget
			reachIncrementalRLockYieldEdges = prevYieldEdges
			reachIncrementalRLockYieldHook.Store(nil)
		}()

		st, _ := setupCachedHubStore(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var yields atomic.Int32
		hook := func() {
			if yields.Add(1) == 3 {
				cancel()
			}
		}
		reachIncrementalRLockYieldHook.Store(&hook)

		_, err := st.RebuildCodeGraphReachIndexWithCapContext(ctx, DefaultCodeGraphReachCap)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during cached-scan yield, got %v", err)
		}
		if got := yields.Load(); got < 3 || got > 6 {
			t.Fatalf("expected cancel to stop promptly after yield 3, got %d yields", got)
		}
	})

	// (c) Pathological cached scans still hit scan_budget_rev at 8x budget
	// (strict finite termination) and fall back cleanly to full rebuild.
	t.Run("pathological_cached_scan_hits_8x_budget", func(t *testing.T) {
		prevBudget := reachIncrementalMaxScannedEdges
		// Uncached work is ~441 edges; setting max=1500 leaves ~1,059 budget units
		// (~8,472 cached hits), well below the 19,260 cached hits required.
		reachIncrementalMaxScannedEdges = 1500
		defer func() { reachIncrementalMaxScannedEdges = prevBudget }()

		st, syms := setupCachedHubStore(t)

		stats, err := st.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
		if err != nil {
			t.Fatalf("rebuild with 8x cached budget overflow: %v", err)
		}
		if stats.Incremental || stats.FallbackReason != "scan_budget_rev" {
			t.Fatalf("expected full fallback with FallbackReason=scan_budget_rev at 8x cached budget, got %+v", stats)
		}
		gotFallback := readReach(t, st, syms, "fallback")
		if len(gotFallback["cachetarget00"].D2) != hubCallers+1 {
			t.Fatalf("expected fallback rebuild to produce complete cachetarget00 D2=%d, got %d", hubCallers+1, len(gotFallback["cachetarget00"].D2))
		}
	})
}

func TestReachEdgeCache_EstimateBytesAndEviction(t *testing.T) {
	edges := make([]NativeCodeGraphEdge, 16)
	var payloadBytes int64
	for i := range edges {
		e := NativeCodeGraphEdge{
			CallerName:          fmt.Sprintf("Caller%02d", i),
			CallerLower:         fmt.Sprintf("caller%02d", i),
			CallerQualifiedName: fmt.Sprintf("pkg/sub.Caller%02d", i),
			CallerKind:          "func",
			CalleeName:          "Target",
			CalleeLower:         "target",
			CalleeQualifiedName: "pkg/sub.Target",
			Lang:                "go",
			Path:                fmt.Sprintf("pkg/sub/file_%02d.go", i),
			TopDir:              "pkg",
			ParentID:            fmt.Sprintf("file:pkg/sub/file_%02d.go", i),
			Line:                i + 1,
			Snippet:             "Target(ctx, arg)",
		}
		edges[i] = e
		payloadBytes += int64(len(e.CallerName) + len(e.CallerLower) + len(e.CallerQualifiedName) + len(e.CallerKind) +
			len(e.CalleeName) + len(e.CalleeLower) + len(e.CalleeQualifiedName) + len(e.Lang) +
			len(e.Path) + len(e.TopDir) + len(e.ParentID) + len(e.Snippet))
	}

	edgeSize := int64(unsafe.Sizeof(NativeCodeGraphEdge{}))
	minExpected := int64(len(edges))*edgeSize + payloadBytes
	entryBytes := estimateEdgeSliceBytes(edges)
	if int64(entryBytes) < minExpected {
		t.Fatalf("estimateEdgeSliceBytes = %d, want >= %d (len=%d * sizeof=%d + payload=%d)",
			entryBytes, minExpected, len(edges), edgeSize, payloadBytes)
	}

	// Capacity fits exactly 4 entries (each entry == maxBytes/4, allowed by put).
	maxBytes := entryBytes * 4
	cache := newReachEdgeCache(maxBytes, 16)
	for i := 0; i < 6; i++ {
		key := reachCacheKey{calleeLower: fmt.Sprintf("sym%d", i), testByte: '0'}
		cache.put(key, edges)
		if cache.curBytes > cache.maxBytes {
			t.Fatalf("after put(%d): curBytes=%d exceeds maxBytes=%d", i, cache.curBytes, cache.maxBytes)
		}
	}
	if len(cache.items) != 4 {
		t.Fatalf("expected 4 retained entries after LRU eviction, got %d", len(cache.items))
	}
	for i := 0; i < 2; i++ {
		if _, ok := cache.get(reachCacheKey{calleeLower: fmt.Sprintf("sym%d", i), testByte: '0'}); ok {
			t.Fatalf("expected oldest key sym%d to be evicted", i)
		}
	}
	for i := 2; i < 6; i++ {
		if _, ok := cache.get(reachCacheKey{calleeLower: fmt.Sprintf("sym%d", i), testByte: '0'}); !ok {
			t.Fatalf("expected recent key sym%d to remain cached", i)
		}
	}

	// An entry larger than maxBytes/4 must be ignored without evicting existing entries.
	oversized := append(append([]NativeCodeGraphEdge(nil), edges...), edges...)
	cache.put(reachCacheKey{calleeLower: "too_big", testByte: '0'}, oversized)
	if _, ok := cache.get(reachCacheKey{calleeLower: "too_big", testByte: '0'}); ok {
		t.Fatalf("expected oversized entry (> maxBytes/4) to be skipped")
	}
	if len(cache.items) != 4 || cache.curBytes > cache.maxBytes {
		t.Fatalf("oversized put altered cache unexpectedly: items=%d curBytes=%d maxBytes=%d", len(cache.items), cache.curBytes, cache.maxBytes)
	}
}
