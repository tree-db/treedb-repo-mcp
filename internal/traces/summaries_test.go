package traces

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func seedGiantSessionsCorpus(t testing.TB, ts *TraceStore, baseNs int64) {
	t.Helper()
	ctx := context.Background()
	writeChunk := func(spans []SpanRecord) {
		if _, err := ts.WriteSpans(ctx, spans); err != nil {
			t.Fatalf("WriteSpans: %v", err)
		}
	}

	const batchSize = 500
	pad := strings.Repeat("encrypted-session-payload-", 4)

	// Session 1: 14,000 spans (newest activity at baseNs + 20s)
	batch := make([]SpanRecord, 0, batchSize)
	for i := 0; i < 14000; i++ {
		st := baseNs + int64(i)*int64(time.Millisecond)
		if i == 13999 {
			st = baseNs + 20*int64(time.Second)
		}
		batch = append(batch, SpanRecord{
			TraceID:      "giant-session-1",
			SpanID:       fmt.Sprintf("g1-%05d", i),
			AgentID:      "agent-a",
			Client:       "claude-code",
			Repo:         "tree-db/treedb-repo-mcp",
			OpName:       "chat",
			Model:        "claude-sonnet-4",
			Status:       "ok",
			StartNs:      st,
			DurationMs:   10,
			InputTokens:  10,
			OutputTokens: 5,
			CostUSD:      0.001,
			InputText:    pad,
		})
		if len(batch) == batchSize {
			writeChunk(batch)
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		writeChunk(batch)
	}

	// Session 2: 6,000 spans (newest activity at baseNs + 19s)
	batch = batch[:0]
	for i := 0; i < 6000; i++ {
		st := baseNs + int64(i)*int64(time.Millisecond)
		if i == 5999 {
			st = baseNs + 19*int64(time.Second)
		}
		status := "ok"
		errType := ""
		if i == 42 {
			status = "error"
			errType = "rate_limit"
		}
		batch = append(batch, SpanRecord{
			TraceID:      "giant-session-2",
			SpanID:       fmt.Sprintf("g2-%05d", i),
			AgentID:      "agent-b",
			Client:       "codex",
			Repo:         "tree-db/treedb-repo-mcp",
			OpName:       "chat",
			Model:        "gpt-5",
			Status:       status,
			ErrorType:    errType,
			StartNs:      st,
			DurationMs:   15,
			InputTokens:  20,
			OutputTokens: 8,
			CostUSD:      0.002,
			InputText:    pad,
		})
		if len(batch) == batchSize {
			writeChunk(batch)
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		writeChunk(batch)
	}

	// 3 older small traces
	for i := 0; i < 3; i++ {
		tid := fmt.Sprintf("small-trace-%d", i+1)
		st := baseNs - int64(i+1)*int64(time.Second)
		writeChunk([]SpanRecord{
			{
				TraceID:      tid,
				SpanID:       fmt.Sprintf("sm-%d-1", i+1),
				AgentID:      "agent-c",
				Client:       "pi",
				Repo:         "tree-db/treedb-repo-mcp",
				OpName:       "chat",
				Model:        "gpt-5",
				Status:       "ok",
				StartNs:      st,
				DurationMs:   100,
				InputTokens:  100,
				OutputTokens: 50,
				CostUSD:      0.01,
				InputText:    pad,
			},
		})
	}
}

func TestTraceSummaries_GiantSessionsFastList(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-db")
	ring, err := treedb.NewSingleKeyRing(1, bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatalf("NewSingleKeyRing: %v", err)
	}
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		EncryptionKeyRing: ring,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	baseNs := time.Now().UTC().Add(-time.Hour).UnixNano()
	seedGiantSessionsCorpus(t, ts, baseNs)

	// Default span scan (MaxScanSpans=20,000) is defeated by the 2 giant sessions (14k + 6k = 20k spans).
	beforeStart := time.Now()
	before, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 5})
	beforeElapsed := time.Since(beforeStart)
	if err != nil {
		t.Fatalf("ListTraces before summaries: %v", err)
	}
	if before.ScannedSpans < 20000 {
		t.Fatalf("expected baseline to scan >=20000 spans, got %d", before.ScannedSpans)
	}
	// Full ground truth with raised scan cap so we verify exact parity on all 5 traces.
	truth, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 5, MaxScanSpans: 25000})
	if err != nil {
		t.Fatalf("ListTraces ground truth: %v", err)
	}
	if len(truth.Traces) != 5 {
		t.Fatalf("truth len=%d want 5", len(truth.Traces))
	}

	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
	}

	afterStart := time.Now()
	after, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 5})
	afterElapsed := time.Since(afterStart)
	if err != nil {
		t.Fatalf("ListTraces after summaries: %v", err)
	}
	if after.ExecutionPath != ExecutionPathTraceSummaries {
		t.Fatalf("execution_path=%q want %q", after.ExecutionPath, ExecutionPathTraceSummaries)
	}
	if after.ScannedSpans != 0 {
		t.Fatalf("scanned_spans=%d want 0", after.ScannedSpans)
	}
	if after.SummariesRead != 5 {
		t.Fatalf("summaries_read=%d want 5", after.SummariesRead)
	}
	if len(after.Traces) != 5 {
		t.Fatalf("after len=%d want 5", len(after.Traces))
	}
	for i := range truth.Traces {
		b, a := truth.Traces[i], after.Traces[i]
		if a.TraceID != b.TraceID || a.SpanCount != b.SpanCount || a.LatestStartNs != b.LatestStartNs ||
			a.InputTokens != b.InputTokens || a.OutputTokens != b.OutputTokens || a.ErrorCount != b.ErrorCount {
			t.Fatalf("trace[%d] mismatch:\ntruth =%+v\nafter =%+v", i, b, a)
		}
	}
	t.Logf("ListTraces(limit=5) before: %s (scanned_spans=%d, returned=%d), after: %s (scanned_spans=%d, summaries_read=%d, returned=%d)",
		beforeElapsed, before.ScannedSpans, len(before.Traces), afterElapsed, after.ScannedSpans, after.SummariesRead, len(after.Traces))
}

func TestTraceSummaries_NoWALFastReopenAndBackfill(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-nowal")
	baseNs := time.Now().UTC().Add(-10 * time.Minute).UnixNano()

	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		DisableColumnar: true,
		NotifyError:     func(err error) { t.Logf("notify: %v", err) },
	})
	if err != nil {
		t.Fatalf("OpenTraceStore #1: %v", err)
	}
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 50, InputTokens: 100},
		{TraceID: "t2", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "error", ErrorType: "timeout", StartNs: baseNs + int64(time.Second), DurationMs: 20, InputTokens: 40},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady #1: %v", err)
	}
	r1, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || r1.ExecutionPath != ExecutionPathTraceSummaries || len(r1.Traces) != 2 {
		t.Fatalf("r1=%+v err=%v", r1, err)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close #1: %v", err)
	}

	// Reopen: no_wal_fast must drop trace_summaries and rebuild in background.
	ts2, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore #2: %v", err)
	}
	defer ts2.Close()
	if ts2.summaries.hasReadyState.Load() {
		t.Fatal("expected no_wal_fast reopen to drop trace_summaries and clear ready state")
	}

	// Before StartSummaries finishes, ListTraces falls back cleanly to span scan.
	fb, err := ts2.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || fb.ExecutionPath == ExecutionPathTraceSummaries || len(fb.Traces) != 2 {
		t.Fatalf("fallback=%+v err=%v", fb, err)
	}

	ts2.StartSummaries()
	waitCtx2, cancel2 := context.WithTimeout(ctx, 10*time.Second)
	defer cancel2()
	if err := ts2.WaitSummariesReady(waitCtx2); err != nil {
		t.Fatalf("WaitSummariesReady #2: %v", err)
	}
	r2, err := ts2.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || r2.ExecutionPath != ExecutionPathTraceSummaries || len(r2.Traces) != 2 {
		t.Fatalf("r2=%+v err=%v", r2, err)
	}
	if r2.Traces[0].TraceID != "t2" || r2.Traces[1].TraceID != "t1" {
		t.Fatalf("unexpected order after rebuild: %+v", r2.Traces)
	}
}

func TestTraceSummaries_IncrementalWriteOverwriteAndCrashDirty(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-inc")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
	}

	baseNs := time.Now().UTC().Add(-5 * time.Minute).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "inc-1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 100, InputTokens: 50, OutputTokens: 20},
		{TraceID: "inc-1", SpanID: "s2", OpName: "execute_tool", ToolName: "search", Status: "ok", StartNs: baseNs + int64(time.Second), DurationMs: 200, InputTokens: 10},
	}); err != nil {
		t.Fatalf("WriteSpans #1: %v", err)
	}

	got, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || got.ExecutionPath != ExecutionPathTraceSummaries {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if len(got.Traces) != 1 || got.Traces[0].SpanCount != 2 || got.Traces[0].InputTokens != 60 || got.Traces[0].OutputTokens != 20 {
		t.Fatalf("unexpected incremental summary: %+v", got.Traces)
	}

	// Incremental append of s3 to the same trace updates totals in O(1) without double-counting s1/s2.
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "inc-1", SpanID: "s3", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs + 2*int64(time.Second), DurationMs: 50, InputTokens: 20, OutputTokens: 5},
	}); err != nil {
		t.Fatalf("WriteSpans append: %v", err)
	}
	afterAppend, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || afterAppend.ExecutionPath != ExecutionPathTraceSummaries {
		t.Fatalf("afterAppend=%+v err=%v", afterAppend, err)
	}
	if afterAppend.Traces[0].SpanCount != 3 || afterAppend.Traces[0].InputTokens != 80 || afterAppend.Traces[0].OutputTokens != 25 {
		t.Fatalf("unexpected summary after append: %+v", afterAppend.Traces[0])
	}

	// Simulate an attempted duplicate write: must fail cleanly (document already exists)
	// and must not double-count or corrupt the trace summary.
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "inc-1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 100, InputTokens: 70, OutputTokens: 25},
	}); err == nil {
		t.Fatal("expected duplicate WriteSpans to fail")
	}
	if err := ts.reconcileDirtySummaries(ctx); err != nil {
		t.Fatalf("reconcileDirtySummaries: %v", err)
	}
	afterOw, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || afterOw.ExecutionPath != ExecutionPathTraceSummaries {
		t.Fatalf("afterOw=%+v err=%v", afterOw, err)
	}
	if afterOw.Traces[0].SpanCount != 3 || afterOw.Traces[0].InputTokens != 80 || afterOw.Traces[0].OutputTokens != 25 {
		t.Fatalf("double-counted after failed duplicate write: %+v", afterOw.Traces[0])
	}

	// Simulate crash leaving dirty_flag=1 on inc-1.
	if err := ts.withSummaries(ctx, func(col *collections.Collection) error {
		doc := traceSummaryDoc{
			V:              traceSummaryVersion,
			TraceID:        "inc-1",
			Status:         "ok",
			StartNs:        baseNs,
			LatestStartNs:  baseNs + int64(time.Second),
			LastSpanNsDesc: startNsDesc(baseNs + int64(time.Second)),
			SpanCount:      999, // intentionally bogus
		}
		doc.setDirty(true)
		raw, mErr := jsoncodec.Marshal(&doc)
		if mErr != nil {
			return mErr
		}
		return upsertSummariesBatch(col, [][]byte{traceSummaryKey("inc-1")}, [][]byte{raw})
	}); err != nil {
		t.Fatalf("inject dirty row: %v", err)
	}

	// Must fall back cleanly instead of returning bogus SpanCount=999.
	fb, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces dirty fallback: %v", err)
	}
	if fb.ExecutionPath == ExecutionPathTraceSummaries {
		t.Fatalf("expected fallback on dirty row, got trace_summaries: %+v", fb)
	}
	if len(fb.Traces) != 1 || fb.Traces[0].SpanCount != 3 {
		t.Fatalf("unexpected fallback result: %+v", fb.Traces)
	}

	// Reconcile dirty row and verify trace_summaries serves accurate row again.
	if err := ts.reconcileDirtySummaries(ctx); err != nil {
		t.Fatalf("reconcileDirtySummaries after crash: %v", err)
	}
	recovered, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil || recovered.ExecutionPath != ExecutionPathTraceSummaries {
		t.Fatalf("recovered=%+v err=%v", recovered, err)
	}
	if recovered.Traces[0].SpanCount != 3 || recovered.Traces[0].InputTokens != 80 {
		t.Fatalf("unexpected recovered summary: %+v", recovered.Traces[0])
	}
}

func TestTraceSummaries_RLSScopeIsolation(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-rls")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	baseNs := time.Now().UTC().Add(-5 * time.Minute).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-a", SpanID: "s1", TenantID: "tenant-a", Repo: "org/a", ACLGroups: []string{"team-a"}, OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs + 10},
		{TraceID: "tr-b", SpanID: "s1", TenantID: "tenant-b", Repo: "org/b", ACLGroups: []string{"team-b"}, OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs + 20},
		{TraceID: "tr-mixed", SpanID: "s1", TenantID: "tenant-a", Repo: "org/a", ACLGroups: []string{"team-a"}, OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs + 30},
		{TraceID: "tr-mixed", SpanID: "s2", TenantID: "tenant-b", Repo: "org/b", ACLGroups: []string{"team-b"}, OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs + 40},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
	}

	// Single-tenant query with mixed trace in range falls back safely and never leaks tenant-b.
	resA, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10, Scope: &SecurityContext{TenantID: "tenant-a"}})
	if err != nil {
		t.Fatalf("ListTraces tenant-a: %v", err)
	}
	for _, tr := range resA.Traces {
		if tr.TraceID == "tr-b" {
			t.Fatalf("leaked tenant-b trace to tenant-a: %+v", resA.Traces)
		}
	}
	if len(resA.Traces) != 2 {
		t.Fatalf("tenant-a len=%d want 2 (%+v)", len(resA.Traces), resA.Traces)
	}

	// Single-tenant query excluding mixed trace via repo filter must still be exact.
	resB, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10, Scope: &SecurityContext{AllowedRepos: []string{"org/b"}}})
	if err != nil {
		t.Fatalf("ListTraces allowed_repos=org/b: %v", err)
	}
	for _, tr := range resB.Traces {
		if tr.TraceID == "tr-a" {
			t.Fatalf("leaked org/a trace to org/b: %+v", resB.Traces)
		}
	}
	if len(resB.Traces) != 2 {
		t.Fatalf("org/b len=%d want 2 (%+v)", len(resB.Traces), resB.Traces)
	}
}

func TestTraceSummaries_WindowAndHideInternalParity(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-win")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	sinceNs := now - int64(time.Hour)
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		// Small straddling trace: 1 span before sinceNs, 1 span after.
		{TraceID: "straddle", SpanID: "old", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: sinceNs - int64(time.Minute), InputTokens: 100},
		{TraceID: "straddle", SpanID: "new", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now - int64(time.Minute), InputTokens: 25},
		// Internal-only plumbing trace inside window.
		{TraceID: "plumbing", SpanID: "p1", OpName: "internal_tick", Status: "ok", StartNs: now - 30*int64(time.Second)},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
	}

	res, err := ts.ListTraces(ctx, ListTracesQuery{
		SinceNs:      sinceNs,
		HideInternal: true,
		Limit:        10,
	})
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if res.ExecutionPath != ExecutionPathTraceSummaries {
		t.Fatalf("execution_path=%q want %q", res.ExecutionPath, ExecutionPathTraceSummaries)
	}
	if len(res.Traces) != 1 || res.Traces[0].TraceID != "straddle" {
		t.Fatalf("traces=%+v want [straddle]", res.Traces)
	}
	if res.Traces[0].SpanCount != 1 || res.Traces[0].InputTokens != 25 {
		t.Fatalf("expected exact windowed recompute for small straddling trace, got %+v", res.Traces[0])
	}

	// Add a trace with work BEFORE sinceNs and only plumbing INSIDE the window,
	// plus an older eligible trace to prove pagination continues past dropped straddlers.
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "old-work-straddle", SpanID: "w1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: sinceNs - 2*int64(time.Minute)},
		{TraceID: "old-work-straddle", SpanID: "p1", OpName: "internal_tick", Status: "ok", StartNs: now - 10*int64(time.Second)},
		{TraceID: "older-eligible", SpanID: "e1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now - 2*int64(time.Minute)},
	}); err != nil {
		t.Fatalf("WriteSpans straddlers: %v", err)
	}
	res2, err := ts.ListTraces(ctx, ListTracesQuery{
		SinceNs:      sinceNs,
		HideInternal: true,
		Limit:        1,
	})
	if err != nil {
		t.Fatalf("ListTraces page limit=1: %v", err)
	}
	if res2.ExecutionPath != ExecutionPathTraceSummaries || len(res2.Traces) != 1 || res2.Traces[0].TraceID != "straddle" || !res2.HasMore {
		t.Fatalf("expected [straddle] with has_more=true (continuation past dropped straddler), got %+v", res2)
	}

	// Finding #8: large straddling trace (>128 spans) with work only BEFORE sinceNs
	// must be excluded by HideInternal in the window.
	large := make([]SpanRecord, 0, 140)
	large = append(large, SpanRecord{TraceID: "large-old-work", SpanID: "w0", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: sinceNs - 5*int64(time.Minute)})
	for i := 1; i < 140; i++ {
		large = append(large, SpanRecord{TraceID: "large-old-work", SpanID: fmt.Sprintf("p%d", i), OpName: "internal_tick", Status: "ok", StartNs: now - int64(i)*int64(time.Millisecond)})
	}
	if _, err := ts.WriteSpans(ctx, large); err != nil {
		t.Fatalf("WriteSpans large-old-work: %v", err)
	}
	res3, err := ts.ListTraces(ctx, ListTracesQuery{
		SinceNs:      sinceNs,
		HideInternal: true,
		Limit:        10,
	})
	if err != nil {
		t.Fatalf("ListTraces res3: %v", err)
	}
	for _, tr := range res3.Traces {
		if tr.TraceID == "large-old-work" || tr.TraceID == "old-work-straddle" {
			t.Fatalf("windowed HideInternal leaked trace with only old work: %+v", tr)
		}
	}
}

func TestTraceSummaries_EmptyRepoFirstSetsMixedRepo(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-mixed-repo")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	baseNs := time.Now().UTC().Add(-5 * time.Minute).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-empty-first", SpanID: "s1", Repo: "", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, InputTokens: 100},
		{TraceID: "tr-empty-first", SpanID: "s2", Repo: "org/a", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs + 10, InputTokens: 25},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
	}

	res, err := ts.ListTraces(ctx, ListTracesQuery{Repo: "org/a", Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces repo=org/a: %v", err)
	}
	if len(res.Traces) != 1 || res.Traces[0].SpanCount != 1 || res.Traces[0].InputTokens != 25 {
		t.Fatalf("expected only org/a span (count=1 tokens=25), got %+v", res.Traces)
	}
}

func TestTraceSummaries_CappedToolsFallsBack(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-tools")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	baseNs := time.Now().UTC().Add(-5 * time.Minute).UnixNano()
	spans := make([]SpanRecord, 0, 66)
	for i := 0; i < 66; i++ {
		spans = append(spans, SpanRecord{
			TraceID:  "many-tools",
			SpanID:   fmt.Sprintf("s%02d", i),
			OpName:   "execute_tool",
			ToolName: fmt.Sprintf("tool-%02d", i),
			Status:   "ok",
			StartNs:  baseNs + int64(i),
		})
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		t.Fatalf("WaitSummariesReady: %v", err)
	}

	res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if res.ExecutionPath == ExecutionPathTraceSummaries {
		t.Fatalf("expected fallback for capped tool list (>64 tools), got trace_summaries")
	}
	if len(res.Traces) != 1 || len(res.Traces[0].Tools) != 66 {
		t.Fatalf("expected all 66 distinct tools, got %d", len(res.Traces[0].Tools))
	}
}

func TestTraceSummaries_OrderIndependentMetadata(t *testing.T) {
	baseNs := time.Now().UTC().Add(-5 * time.Minute).UnixNano()
	spans := []SpanRecord{
		{TraceID: "ord", SpanID: "b-root", OpName: "op-b", SessionID: "sess-b", AgentID: "ag-b", Model: "m-b", Status: "error", ErrorType: "err-b", StartNs: baseNs},
		{TraceID: "ord", SpanID: "a-root", OpName: "op-a", SessionID: "sess-a", AgentID: "ag-a", Model: "m-a", Status: "error", ErrorType: "err-a", StartNs: baseNs},
		{TraceID: "ord", SpanID: "c-child", ParentSpanID: "a-root", OpName: "op-c", Provider: "prov-c", StartNs: baseNs + 10},
	}

	buildSummary := func(in []SpanRecord) TraceSummary {
		t.Helper()
		ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "db"), TraceStoreOptions{})
		if err != nil {
			t.Fatalf("OpenTraceStore: %v", err)
		}
		defer ts.Close()
		ts.StartSummaries()
		waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := ts.WaitSummariesReady(waitCtx); err != nil {
			t.Fatalf("WaitSummariesReady: %v", err)
		}
		for _, sp := range in {
			if _, err := ts.WriteSpans(context.Background(), []SpanRecord{sp}); err != nil {
				t.Fatalf("WriteSpans: %v", err)
			}
		}
		res, err := ts.ListTraces(context.Background(), ListTracesQuery{Limit: 5})
		if err != nil || len(res.Traces) != 1 || res.ExecutionPath != ExecutionPathTraceSummaries {
			t.Fatalf("res=%+v err=%v", res, err)
		}
		return res.Traces[0]
	}

	fwd := buildSummary(spans)
	rev := buildSummary([]SpanRecord{spans[2], spans[1], spans[0]})
	if fwd.RootSpanID != "a-root" || fwd.RootOpName != "op-a" || fwd.SessionID != "sess-a" || fwd.Model != "m-a" || fwd.ErrorType != "err-a" {
		t.Fatalf("unexpected winning metadata: %+v", fwd)
	}
	if fwd.RootSpanID != rev.RootSpanID || fwd.RootOpName != rev.RootOpName || fwd.SessionID != rev.SessionID ||
		fwd.AgentID != rev.AgentID || fwd.Model != rev.Model || fwd.Provider != rev.Provider || fwd.ErrorType != rev.ErrorType {
		t.Fatalf("order-dependent metadata:\nfwd=%+v\nrev=%+v", fwd, rev)
	}
}

func BenchmarkTraceSummaries_ListTracesGiantSessions(b *testing.B) {
	ctx := context.Background()
	dir := filepath.Join(b.TempDir(), "traces-bench")
	ring, err := treedb.NewSingleKeyRing(1, bytes.Repeat([]byte{0x77}, 32))
	if err != nil {
		b.Fatalf("NewSingleKeyRing: %v", err)
	}
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		EncryptionKeyRing: ring,
	})
	if err != nil {
		b.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	baseNs := time.Now().UTC().Add(-time.Hour).UnixNano()
	seedGiantSessionsCorpus(b, ts, baseNs)

	b.Run("span_scan", func(b *testing.B) {
		var totalScanned int64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 5})
			if err != nil {
				b.Fatalf("ListTraces: %v", err)
			}
			totalScanned += int64(res.ScannedSpans)
		}
		b.ReportMetric(float64(totalScanned)/float64(b.N), "scanned_spans/op")
	})

	ts.StartSummaries()
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		b.Fatalf("WaitSummariesReady: %v", err)
	}

	b.Run("trace_summaries", func(b *testing.B) {
		var totalScanned, totalSummaries int64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 5})
			if err != nil {
				b.Fatalf("ListTraces: %v", err)
			}
			totalScanned += int64(res.ScannedSpans)
			totalSummaries += int64(res.SummariesRead)
		}
		b.ReportMetric(float64(totalScanned)/float64(b.N), "scanned_spans/op")
		b.ReportMetric(float64(totalSummaries)/float64(b.N), "summaries_read/op")
	})
}
