package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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
	// Also verify whitespace-padded unqualified frontier symbols (" Padded ")
	// match streaming's nativeBareSymbolName normalization.
	foldEdges := []NativeCodeGraphEdge{
		mk("CallerDot", "f.CallerDot", "func", "i", "pkg.İ", "pkg/a_fold.go", 1, false, "pkg.İ()"),
		mk("CallerPlain", "f.CallerPlain", "func", "i", "pkg.i", "pkg/z_fold.go", 2, false, "pkg.i()"),
		mk("FoldEntry", "pkg.i", "func", "helper", "pkg.helper", "pkg/z_fold.go", 3, false, "pkg.helper()"),
		mk("PaddedHop1", " Padded ", "func", "padseed", "padseed", "pkg/pad.go", 10, false, "padseed()"),
		mk("PaddedHop2", "padtop", "func", "padded", "padded", "pkg/pad.go", 20, false, "padded()"),
	}
	updates[EncodeParentID("pkg/fold.go")] = foldEdges
	if err := st.ReplaceFileCodeGraphEdgesBatch(updates, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}

	probeSyms := []string{"target", "mida", "midb", "top", "sym~1", "ωtarget", "hub", "usehubexact", "helper", "i", "padseed"}
	// Ensure the default budget actually exercises the arena path and budget=1
	// exercises the streaming fallback without exceeding the budget.
	aCheck, aOK, aErr := st.scanCompactReachArena(t.Context(), reachTransientGraphBudget, st.nativeReachGen.Load())
	if aErr != nil || !aOK || aCheck == nil || !aCheck.finalize(reachTransientGraphBudget) {
		t.Fatalf("expected arena path within default budget: ok=%v err=%v", aOK, aErr)
	}
	sCheck, sOK, sErr := st.scanCompactReachArena(t.Context(), 1, st.nativeReachGen.Load())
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
	oldCap := cap(sp.buf)
	before := sp.approxBytes()
	snip := []byte(strings.Repeat("x", 1024))
	wantPeakBuf := projectedSliceGrowth(len(sp.buf), oldCap, 1, len(snip))
	proj := sp.projectedGrowth(snip)
	if proj < wantPeakBuf+int64(len(snip)) {
		t.Fatalf("expected snippet projectedGrowth >= %d (peakBuf+keyBytes), got %d", wantPeakBuf+int64(len(snip)), proj)
	}
	sp.internBytes(snip)
	if sp.keyBytes != int64(len(snip)) {
		t.Fatalf("expected keyBytes=%d, got %d", len(snip), sp.keyBytes)
	}
	after := sp.approxBytes()
	wantNetDelta := int64(cap(sp.buf)-oldCap) + int64(len(snip))
	if after-before < wantNetDelta {
		t.Fatalf("expected snippet approxBytes delta >= %d (netBufDelta+keyBytes), got %d", wantNetDelta, after-before)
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

	// 3) Metadata backing arrays must be projected independently: if spans has
	// spare capacity while lowerID is full, projectedCombinedGrowth must still
	// charge the lowerID replacement allocation.
	pMeta := &compactReachStrPool{
		buf:     make([]byte, 0, 64),
		spans:   make([]reachStrSpan, 1, 16), // plenty of room
		lowerID: make([]uint32, 1, 1),        // full
		isASCII: make([]bool, 1, 16),         // plenty of room
		byStr:   make(map[string]uint32, 4),
	}
	pMeta.isASCII[0] = true
	metaProj := pMeta.projectedCombinedGrowth(strPoolPending{b: []byte("abc"), withLower: false})
	wantLowerPeak := projectedSliceGrowth(1, 1, 4, 1)
	if metaProj < wantLowerPeak+int64(len("abc"))+48 {
		t.Fatalf("expected metadata projection >= %d (including lowerID peak %d), got %d",
			wantLowerPeak+int64(len("abc"))+48, wantLowerPeak, metaProj)
	}
}

func TestStreamingReachMultiBatchBoundary(t *testing.T) {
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

	// Create 1,100 distinct callees (> reachBuildBatchSize=1024), including
	// prefix-overlapping and escaped '~' names around the 1024 cursor boundary.
	const total = 1100
	edges := make([]NativeCodeGraphEdge, 0, total+2)
	add := func(caller, callee string, line int) {
		edges = append(edges, NativeCodeGraphEdge{
			CallerName:          caller,
			CallerLower:         strings.ToLower(caller),
			CallerQualifiedName: "pkg." + caller,
			CallerKind:          "func",
			CalleeName:          callee,
			CalleeLower:         strings.ToLower(callee),
			CalleeQualifiedName: "pkg." + callee,
			Lang:                "go",
			Path:                "pkg/many.go",
			ParentID:            EncodeParentID("pkg/many.go"),
			Line:                line,
		})
	}
	for i := 0; i < total; i++ {
		add(fmt.Sprintf("caller_%04d", i), fmt.Sprintf("callee_%04d", i), i+1)
	}
	add("caller_ext", "callee_1023_ext", total+1)
	add("caller_tilde", "callee~1023", total+2)
	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		EncodeParentID("pkg/many.go"): edges,
	}, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}

	oldBudget := reachTransientGraphBudget
	reachTransientGraphBudget = 1
	stats, err := st.RebuildCodeGraphReachIndex()
	reachTransientGraphBudget = oldBudget
	if err != nil {
		t.Fatalf("streaming rebuild: %v", err)
	}
	if stats.SymbolsIndexed != total+2 {
		t.Fatalf("expected SymbolsIndexed=%d across streaming 1024-seed boundary, got %+v", total+2, stats)
	}

	v, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer func() { _ = v.Close() }()
	for _, sym := range []string{"callee_0000", "callee_1022", "callee_1023", "callee_1023_ext", "callee_1024", "callee~1023", "callee_1099"} {
		rec, found, gErr := v.GetCodeGraphReach(sym)
		if gErr != nil || !found || len(rec.D1) != 1 {
			t.Fatalf("GetCodeGraphReach(%q): found=%v err=%v d1=%d", sym, found, gErr, len(rec.D1))
		}
	}
}

func TestRebuildCodeGraphReachIndex_CanceledWhileQueuedPreservesReadyIndex(t *testing.T) {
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

	if err := st.ReplaceFileCodeGraphEdgesBatch(map[string][]NativeCodeGraphEdge{
		EncodeParentID("pkg/a.go"): {{
			CallerName:          "Caller",
			CallerLower:         "caller",
			CallerQualifiedName: "pkg.Caller",
			CallerKind:          "func",
			CalleeName:          "Target",
			CalleeLower:         "target",
			CalleeQualifiedName: "pkg.Target",
			Lang:                "go",
			Path:                "pkg/a.go",
			ParentID:            EncodeParentID("pkg/a.go"),
			Line:                1,
		}},
	}, nil, nil); err != nil {
		t.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}
	if err := st.MarkNativeCodeGraphReady(); err != nil {
		t.Fatalf("MarkNativeCodeGraphReady: %v", err)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected ready reach index before queued cancel test")
	}

	// Hold reachBuildMu to simulate an in-flight rebuild, enqueue a second
	// rebuild, cancel it while queued, then release reachBuildMu. The canceled
	// rebuild must exit with context.Canceled without deleting m\x1freach.
	st.reachBuildMu.Lock()
	cCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, rErr := st.RebuildCodeGraphReachIndexContext(cCtx)
		errCh <- rErr
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	st.reachBuildMu.Unlock()

	if rErr := <-errCh; !errors.Is(rErr, context.Canceled) {
		t.Fatalf("expected context.Canceled from queued rebuild, got %v", rErr)
	}
	if !st.HasCodeGraphReachIndex() {
		t.Fatalf("expected canceled queued rebuild to leave ready reach index intact")
	}
}
