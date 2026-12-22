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

	// Verify Turkish dotted-I fold-equivalence edge case ("pkg.İ" vs "pkg.i"
	// share ToLower output "pkg.i" in Go/Unicode lowercasing, or differ under
	// strings.EqualFold): capped reach must match streaming exactly.
	foldEdges := []NativeCodeGraphEdge{
		mk("CallerDot", "f.CallerDot", "func", "i", "pkg.İ", "pkg/a_fold.go", 1, false, "pkg.İ()"),
		mk("CallerPlain", "f.CallerPlain", "func", "i", "pkg.i", "pkg/z_fold.go", 2, false, "pkg.i()"),
		mk("FoldEntry", "pkg.i", "func", "helper", "pkg.helper", "pkg/z_fold.go", 3, false, "pkg.helper()"),
	}
	updates[EncodeParentID("pkg/fold.go")] = foldEdges
	if err := st.ReplaceFileCodeGraphEdgesBatch(updates, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}

	probeSyms := []string{"target", "mida", "midb", "top", "sym~1", "ωtarget", "hub", "usehubexact", "helper", "i"}
	// Ensure the default budget actually exercises the arena path and budget=1
	// exercises the streaming fallback without exceeding the budget.
	st.codeGraphMu.RLock()
	aCheck, aOK, aErr := st.loadCompactReachArenaLocked(t.Context(), reachTransientGraphBudget)
	st.codeGraphMu.RUnlock()
	if aErr != nil || !aOK || aCheck == nil {
		t.Fatalf("expected arena path within default budget: ok=%v err=%v", aOK, aErr)
	}
	st.codeGraphMu.RLock()
	sCheck, sOK, sErr := st.loadCompactReachArenaLocked(t.Context(), 1)
	st.codeGraphMu.RUnlock()
	if sErr != nil || sOK || sCheck != nil {
		t.Fatalf("expected budget=1 to fall back to streaming: ok=%v err=%v", sOK, sErr)
	}

	for _, maxCap := range []int{DefaultCodeGraphReachCap, 8, 3, 2} {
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

func TestCompactReachPools_KeyBytesAndCombinedGrowth(t *testing.T) {
	// 1) Long unique snippets must count copied map key bytes in both
	// approxBytes() and projectedGrowth().
	sp := newCompactReachSnipPool(4)
	before := sp.approxBytes()
	snip := []byte(strings.Repeat("x", 1024))
	wantBufGrow := projectedSliceGrowth(len(sp.buf), cap(sp.buf), 1, len(snip))
	proj := sp.projectedGrowth(snip)
	if proj < wantBufGrow+int64(len(snip)) {
		t.Fatalf("expected snippet projectedGrowth >= %d (bufGrow+keyBytes), got %d", wantBufGrow+int64(len(snip)), proj)
	}
	sp.internBytes(snip)
	if sp.keyBytes != int64(len(snip)) {
		t.Fatalf("expected keyBytes=%d, got %d", len(snip), sp.keyBytes)
	}
	after := sp.approxBytes()
	if after-before < wantBufGrow+int64(len(snip)) {
		t.Fatalf("expected snippet approxBytes delta >= %d (bufGrow+keyBytes), got %d", wantBufGrow+int64(len(snip)), after-before)
	}
	sp.dropMaps()
	if sp.keyBytes != 0 {
		t.Fatalf("expected keyBytes=0 after dropMaps, got %d", sp.keyBytes)
	}

	// 2) Combined projection for shared strPool must account for multiple fields
	// that fit individually in remaining capacity but force reallocation together.
	p := &compactReachStrPool{
		buf:     make([]byte, 0, 16),
		spans:   make([]reachStrSpan, 1, 8),
		lowerID: make([]uint32, 1, 8),
		isASCII: make([]bool, 1, 8),
		byStr:   make(map[string]uint32, 8),
	}
	p.isASCII[0] = true
	f1 := strPoolPending{b: []byte("aaaa"), withLower: false} // 4 B (fits in 16 B)
	f2 := strPoolPending{b: []byte("bbbb"), withLower: false} // 4 B (fits in 16 B)
	f3 := strPoolPending{b: []byte("cccc"), withLower: false} // 4 B (fits in 16 B)
	f4 := strPoolPending{b: []byte("dddd"), withLower: false} // 4 B (fits in 16 B)
	f5 := strPoolPending{b: []byte("eeee"), withLower: false} // 4 B (combined 20 B > 16 B!)
	singleSum := p.projectedGrowth(f1.b, false) + p.projectedGrowth(f2.b, false) +
		p.projectedGrowth(f3.b, false) + p.projectedGrowth(f4.b, false) + p.projectedGrowth(f5.b, false)
	combined := p.projectedCombinedGrowth(f1, f2, f3, f4, f5)
	if combined <= singleSum {
		t.Fatalf("expected combined projection (%d) to include buf reallocation beyond sum of singles (%d)", combined, singleSum)
	}
}
