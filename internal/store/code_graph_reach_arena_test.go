package store

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestCompactReachArena_MatchesStreamingExact(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mk := func(caller, callerQ, kind, callee, calleeQ, path string, line int, isTest bool, snip string) NativeCodeGraphEdge {
		return NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         strings.ToLower(caller),
			CallerQualifiedName: callerQ,
			CallerKind:          kind,
			CallerStartLine:     line,
			CallerEndLine:       line + 2,
			CalleeName:          callee,
			CalleeLower:         strings.ToLower(callee),
			CalleeQualifiedName: calleeQ,
			Lang:                "go",
			Path:                path,
			TopDir:              "pkg",
			ParentID:            EncodeParentID(path),
			Line:                line,
			IsTest:              isTest,
			Snippet:             snip,
		}
	}

	updates := map[string][]NativeCodeGraphEdge{
		EncodeParentID("pkg/a.go"): {
			mk("MidA", "a.MidA", "func", "Target", "a.Target", "pkg/a.go", 10, false, "a.Target()"),
			mk("MidB", "b.MidB", "func", "Target", "b.Target", "pkg/a.go", 20, false, "b.Target()"),
			mk("MidBare", "MidBare", "func", "Target", "Target", "pkg/a.go", 30, false, "Target()"),
			mk("Target", "a.Target", "func", "MidA", "a.MidA", "pkg/a.go", 40, false, "MidA()"), // self-cycle
			mk("Top", "a.Top", "func", "MidA", "a.MidA", "pkg/a.go", 50, false, "MidA()"),
			mk("Top", "a.Top", "func", "MidB", "b.MidB", "pkg/a.go", 51, false, "MidB()"), // diamond
			mk("FileCaller", "pkg/a.go", "file", "MidA", "a.MidA", "pkg/a.go", 5, false, "MidA()"),
			mk("Apex", "a.Apex", "func", "Top", "a.Top", "pkg/a.go", 60, false, "Top()"),
			mk("EscapedCaller", "a.EscapedCaller", "func", "sym~1", "pkg.sym~1", "pkg/a.go", 70, false, "sym~1()"),
			mk("UniCaller", "α.Caller", "func", "ΩTarget", "α.ΩTarget", "pkg/a.go", 80, false, "ΩTarget()"),
			mk("SameSym", "s.Same", "func", "Target", "b.Target", "pkg/a.go", 90, false, "b.Target()"),
			mk("SameSym", "s.Same", "func", "Target", "a.Target", "pkg/a.go", 91, false, "a.Target()"),
		},
		EncodeParentID("pkg/a_test.go"): {
			mk("TestTarget", "a.TestTarget", "func", "Target", "a.Target", "pkg/a_test.go", 12, true, "a.Target()"),
			mk("TestMid", "a.TestMid", "func", "MidA", "a.MidA", "pkg/a_test.go", 22, true, "a.MidA()"),
		},
		// Deliberately share path between non-test and test partition to verify cross-partition dedup.
		EncodeParentID("pkg/shared.go"): {
			mk("SharedCaller", "s.Shared", "func", "Target", "s.Target", "pkg/shared.go", 1, false, "non-test"),
			mk("SharedCaller", "s.Shared", "func", "Target", "s.Target", "pkg/shared.go", 2, true, "test"),
		},
	}
	// Add a high-fan-in hub with mixed qualified names so truncation & exact-vs-bare ordering are exercised.
	hubEdges := make([]NativeCodeGraphEdge, 0, 30)
	for i := 0; i < 15; i++ {
		hubEdges = append(hubEdges,
			mk(fmt.Sprintf("HubOther%02d", i), fmt.Sprintf("other.HubOther%02d", i), "func", "Hub", "other.Hub", "pkg/hub.go", 10+i, false, "other.Hub()"),
			mk(fmt.Sprintf("HubExact%02d", i), fmt.Sprintf("exact.HubExact%02d", i), "func", "Hub", "exact.Hub", "pkg/hub.go", 100+i, false, "exact.Hub()"),
		)
	}
	hubEdges = append(hubEdges, mk("UseHubExact", "u.UseHubExact", "func", "Hub", "exact.Hub", "pkg/hub.go", 200, false, "exact.Hub()"))
	updates[EncodeParentID("pkg/hub.go")] = hubEdges

	if err := st.ReplaceFileCodeGraphEdgesBatch(updates, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}

	probeSyms := []string{"target", "mida", "midb", "top", "sym~1", "ωtarget", "hub", "usehubexact"}
	for _, maxCap := range []int{DefaultCodeGraphReachCap, 8, 3} {
		// 1) Arena path
		arenaStats, err := st.RebuildCodeGraphReachIndexWithCap(maxCap)
		if err != nil {
			t.Fatalf("arena rebuild cap=%d: %v", maxCap, err)
		}
		arenaRecs := make(map[string]NativeReachRecord, len(probeSyms))
		arenaFound := make(map[string]bool, len(probeSyms))
		v, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("snapshot arena cap=%d: %v", maxCap, err)
		}
		for _, sym := range probeSyms {
			rec, found, gErr := v.GetCodeGraphReach(sym)
			if gErr != nil {
				_ = v.Close()
				t.Fatalf("arena GetCodeGraphReach(%q): %v", sym, gErr)
			}
			arenaRecs[sym] = rec
			arenaFound[sym] = found
		}
		_ = v.Close()

		// 2) Streaming fallback path (force budget=1 byte)
		oldBudget := reachTransientGraphBudget
		reachTransientGraphBudget = 1
		streamStats, err := st.RebuildCodeGraphReachIndexWithCap(maxCap)
		reachTransientGraphBudget = oldBudget
		if err != nil {
			t.Fatalf("streaming rebuild cap=%d: %v", maxCap, err)
		}
		if streamStats != arenaStats {
			t.Fatalf("cap=%d stats mismatch: arena=%+v streaming=%+v", maxCap, arenaStats, streamStats)
		}
		v, err = st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("snapshot streaming cap=%d: %v", maxCap, err)
		}
		for _, sym := range probeSyms {
			rec, found, gErr := v.GetCodeGraphReach(sym)
			if gErr != nil {
				_ = v.Close()
				t.Fatalf("streaming GetCodeGraphReach(%q): %v", sym, gErr)
			}
			if found != arenaFound[sym] {
				_ = v.Close()
				t.Fatalf("cap=%d sym=%q found mismatch: arena=%v streaming=%v", maxCap, sym, arenaFound[sym], found)
			}
			if !reflect.DeepEqual(rec, arenaRecs[sym]) {
				_ = v.Close()
				t.Fatalf("cap=%d sym=%q record mismatch:\narena:     %+v\nstreaming: %+v", maxCap, sym, arenaRecs[sym], rec)
			}
		}
		_ = v.Close()
	}
}
