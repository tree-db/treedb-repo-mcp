package traces

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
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

	// Simulate a crash by removing the clean-close marker before reopening.
	if err := os.Remove(filepath.Join(dir, summariesCleanCloseFile)); err != nil {
		t.Fatalf("remove clean-close marker: %v", err)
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

	// Simulate a duplicate write: must skip the repeat cleanly (err==nil,
	// Accepted==0, Duplicates==1, Rejected==0) and must not double-count or
	// corrupt the trace summary.
	if dupRes, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "inc-1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 100, InputTokens: 70, OutputTokens: 25},
	}); err != nil || dupRes.Accepted != 0 || dupRes.Duplicates != 1 || dupRes.Rejected != 0 {
		t.Fatalf("duplicate WriteSpans = %+v, err=%v; want Accepted=0 Duplicates=1 Rejected=0 err=nil", dupRes, err)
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

// makeSummariesStuck leaves buffered writes in trace_summaries whose base is no
// longer the stored one, as storage maintenance can. Storage then refuses every flush.
func makeSummariesStuck(t *testing.T, ts *TraceStore) {
	t.Helper()
	insert := func(col *collections.Collection, key string, desc int64) error {
		doc := fmt.Sprintf(`{"v":%d,"trace_id":%q,"status":"ok","last_span_ns_desc":%d,"start_ns":1,"dirty_flag":0}`, traceSummaryVersion, key, desc)
		_, err := doccodec.InsertBatchJSON(col, [][]byte{[]byte("s:" + key)}, [][]byte{[]byte(doc)})
		return err
	}
	if err := insert(ts.summaries.col.Load(), "stuck-buffered", 10); err != nil {
		t.Fatal(err)
	}
	other, err := collections.NewCollectionManager(ts.backend).OpenCollection(ColTraceSummaries)
	if err != nil {
		t.Fatal(err)
	}
	if err := insert(other, "stuck-other", 20); err != nil {
		t.Fatal(err)
	}
	if err := other.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ts.SyncDurable(); !errors.Is(err, collections.ErrConcurrentMutation) || !strings.Contains(err.Error(), ColTraceSummaries) {
		t.Fatalf("SyncDurable = %v, want a conflict in %s", err, ColTraceSummaries)
	}
}

func assertSummariesMatchSpanScan(t *testing.T, label string, ts *TraceStore, q ListTracesQuery) {
	t.Helper()
	ctx := context.Background()
	fromSum, err := ts.ListTraces(ctx, q)
	if err != nil {
		t.Fatalf("%s: ListTraces(summaries): %v", label, err)
	}
	if fromSum.ExecutionPath != ExecutionPathTraceSummaries {
		t.Fatalf("%s: ExecutionPath = %q, want %q", label, fromSum.ExecutionPath, ExecutionPathTraceSummaries)
	}
	// Force span scan by setting MaxScanSpans.
	scanQ := q
	scanQ.MaxScanSpans = DefaultMaxScanSpans
	fromScan, err := ts.ListTraces(ctx, scanQ)
	if err != nil {
		t.Fatalf("%s: ListTraces(span_scan): %v", label, err)
	}
	if len(fromSum.Traces) != len(fromScan.Traces) {
		t.Fatalf("%s: traces count = %d (summaries) vs %d (scan)", label, len(fromSum.Traces), len(fromScan.Traces))
	}
	for i := range fromSum.Traces {
		a, b := fromSum.Traces[i], fromScan.Traces[i]
		if a.TraceID != b.TraceID || a.SpanCount != b.SpanCount || a.ErrorCount != b.ErrorCount ||
			a.InputTokens != b.InputTokens || a.OutputTokens != b.OutputTokens {
			t.Fatalf("%s: trace[%d] mismatch:\nsum =%+v\nscan=%+v", label, i, a, b)
		}
	}
}

func TestTraceSummaries_StuckCollectionDoesNotStopWrites(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var notes []string
	now := time.Now().UTC()

	for _, tc := range []struct {
		name string
		heal func(t *testing.T, ts *TraceStore)
	}{
		{"write", func(t *testing.T, ts *TraceStore) {
			if _, err := ts.WriteSpans(ctx, []SpanRecord{{
				TraceID: "t-after", SpanID: "s1", OpName: "chat", Model: "gpt-5",
				Status: "ok", StartNs: now.Add(-10 * time.Second).UnixNano(), InputTokens: 7,
			}}); err != nil {
				t.Fatalf("WriteSpans after stuck collection: %v", err)
			}
		}},
		{"builder", func(t *testing.T, ts *TraceStore) {
			if err := ts.backfillAllSummaries(ctx); err != nil {
				t.Fatalf("backfillAllSummaries after stuck collection: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := TraceStoreOptions{
				DisableColumnar: true, // profile without a durable log
				NotifyError: func(err error) {
					mu.Lock()
					defer mu.Unlock()
					notes = append(notes, err.Error())
				},
			}
			ts, err := OpenTraceStore(t.TempDir(), opts)
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()
			ts.summaries.inUse.Store(true)

			seed := []SpanRecord{
				{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-3 * time.Minute).UnixNano(), InputTokens: 10},
				{TraceID: "t2", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "error", ErrorType: "timeout", StartNs: now.Add(-2 * time.Minute).UnixNano(), InputTokens: 20},
			}
			if _, err := ts.WriteSpans(ctx, seed); err != nil {
				t.Fatalf("WriteSpans seed: %v", err)
			}
			if err := ts.backfillAllSummaries(ctx); err != nil {
				t.Fatalf("backfillAllSummaries seed: %v", err)
			}
			makeSummariesStuck(t, ts)

			tc.heal(t, ts)
			if err := ts.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable after repair: %v", err)
			}
			if err := ts.backfillAllSummaries(ctx); err != nil {
				t.Fatalf("backfillAllSummaries after repair: %v", err)
			}
			if !ts.SummariesReady() {
				t.Fatal("SummariesReady() = false after rebuild")
			}
			assertSummariesMatchSpanScan(t, "after repair", ts, ListTracesQuery{Limit: 10})
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) != 2 || !strings.Contains(notes[0], "built again") || !strings.Contains(notes[1], "built again") {
		t.Fatalf("reported errors = %q, want one reset report for each repair", notes)
	}
}

// A summary that cannot be marked dirty or updated in no_wal_fast must not stop
// WriteSpans and must never be served stale or omit newly written traces.
func TestTraceSummaries_UnwritableSummaryFallsBack(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	var mu sync.Mutex
	var notes []string
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{
		DisableColumnar: true,
		NotifyError: func(err error) {
			mu.Lock()
			defer mu.Unlock()
			notes = append(notes, err.Error())
		},
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	ts.summaries.inUse.Store(true)

	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-2 * time.Minute).UnixNano(), InputTokens: 10},
	}); err != nil {
		t.Fatalf("WriteSpans seed: %v", err)
	}
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries seed: %v", err)
	}

	fail := errors.New("storage says no")
	ts.summaries.failWrite = func() error { return fail }
	// Update an existing trace twice and add a brand-new trace while summary writes fail.
	for i := range 2 {
		if _, err := ts.WriteSpans(ctx, []SpanRecord{
			{TraceID: "t1", SpanID: fmt.Sprintf("s-extra-%d", i), OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-time.Duration(60-i) * time.Second).UnixNano(), InputTokens: 5},
			{TraceID: "t-new", SpanID: fmt.Sprintf("n-%d", i), OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-time.Duration(30-i) * time.Second).UnixNano(), InputTokens: 3},
		}); err != nil {
			t.Fatalf("WriteSpans while failWrite active: %v", err)
		}
	}
	res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces while failWrite active: %v", err)
	}
	if res.ExecutionPath == ExecutionPathTraceSummaries {
		t.Fatalf("ListTraces served trace_summaries while summaries are unreadable: %+v", res)
	}
	if len(res.Traces) != 2 || res.Traces[0].TraceID != "t-new" || res.Traces[0].SpanCount != 2 || res.Traces[1].TraceID != "t1" || res.Traces[1].SpanCount != 3 {
		t.Fatalf("unexpected fallback traces: %+v", res.Traces)
	}
	mu.Lock()
	gotNotes := len(notes)
	mu.Unlock()
	if gotNotes != 2 {
		t.Fatalf("reported errors = %d (%q), want one per affected trace", gotNotes, notes)
	}

	ts.summaries.failWrite = nil
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries recovery: %v", err)
	}
	if got := ts.summaries.unreadableCount.Load(); got != 0 {
		t.Fatalf("unreadableCount = %d after recovery, want 0", got)
	}
	assertSummariesMatchSpanScan(t, "after storage works again", ts, ListTracesQuery{Limit: 10})
}

func TestTraceSummaries_DurableLogReturnsError(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	if !ts.durableLog {
		t.Fatal("expected durableLog=true for default ProfileCommandWALDurable store")
	}
	ts.summaries.inUse.Store(true)
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.UnixNano(), InputTokens: 10},
	}); err != nil {
		t.Fatalf("WriteSpans seed: %v", err)
	}
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries: %v", err)
	}

	// A durable-log store must never drop trace_summaries on concurrent mutation,
	// because storage flushes before dropping and the conflict would persist.
	conflict := fmt.Errorf("concurrent root modification in %s: %w", ColTraceSummaries, collections.ErrConcurrentMutation)
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	resetErr := ts.resetSummaries(conflict)
	ts.unlockWrite()
	if !errors.Is(resetErr, collections.ErrConcurrentMutation) {
		t.Fatalf("resetSummaries on durable-log store = %v, want ErrConcurrentMutation", resetErr)
	}
	if ts.summaries.resetGen.Load() != 0 {
		t.Fatalf("resetGen = %d, durable-log store must not drop %s", ts.summaries.resetGen.Load(), ColTraceSummaries)
	}
	if raw, err := doccodec.GetJSON(ts.summaries.col.Load(), traceSummaryKey("t1")); err != nil || len(raw) == 0 {
		t.Fatalf("summary row t1 missing after durable resetSummaries refusal: len=%d err=%v", len(raw), err)
	}

	fail := errors.New("storage says no")
	ts.summaries.failWrite = func() error { return fail }
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t2", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(time.Second).UnixNano(), InputTokens: 5},
	}); !errors.Is(err, fail) {
		t.Fatalf("WriteSpans on failing durable-log trace_summaries = %v, want %v", err, fail)
	}
	if ts.summaries.unreadableCount.Load() != 0 {
		t.Fatalf("unreadableCount = %d on durable-log store, want 0", ts.summaries.unreadableCount.Load())
	}
	if _, found, err := ts.GetSpan(ctx, "t2", "s1"); err != nil || found {
		t.Fatalf("span t2/s1 written despite prepareSummariesWrite error: found=%v err=%v", found, err)
	}
}

// If resetSummaries drops trace_summaries and openTraceSummaries fails
// transiently, leaving col nil, subsequent builder passes must reopen it and
// rebuild readiness instead of staying on the span-scan fallback until restart.
func TestTraceSummaries_ReopensAfterFailedReset(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	ts.summaries.inUse.Store(true)

	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-time.Minute).UnixNano(), InputTokens: 10},
	}); err != nil {
		t.Fatalf("WriteSpans seed: %v", err)
	}
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries seed: %v", err)
	}

	// Simulate resetSummaries succeeding in DropCollection while openTraceSummaries failed.
	if _, err := ts.manager.DropCollection(ColTraceSummaries); err != nil {
		t.Fatalf("DropCollection: %v", err)
	}
	ts.summaries.col.Store(nil)
	ts.summaries.hasReadyState.Store(false)
	ts.markSummariesReady(false)
	ts.summaries.refill.Store(true)

	// A foreground write while col is nil still succeeds.
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t2", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.UnixNano(), InputTokens: 5},
	}); err != nil {
		t.Fatalf("WriteSpans while col nil: %v", err)
	}

	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries reopen: %v", err)
	}
	if ts.summaries.col.Load() == nil || !ts.SummariesReady() {
		t.Fatalf("expected col reopened and ready: col=%v ready=%v", ts.summaries.col.Load() != nil, ts.SummariesReady())
	}
	assertSummariesMatchSpanScan(t, "after reopen", ts, ListTracesQuery{Limit: 10})
}

// Without a durable log, trace_summaries survives a clean close only.
func TestTraceSummaries_KeptAfterCleanClose(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	opts := TraceStoreOptions{DisableColumnar: true}
	changeIndex := func(t *testing.T, dir string) {
		t.Helper()
		name := filepath.Join(dir, "db", "index.db")
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, time.Time{}, info.ModTime().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name   string
		before func(t *testing.T, ts *TraceStore)
		after  func(t *testing.T, dir string)
		kept   bool
	}{
		{name: "clean close", kept: true},
		{
			name: "missing marker as after a crash",
			after: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Remove(filepath.Join(dir, summariesCleanCloseFile)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "another version changed index.db",
			after: changeIndex,
		},
		{
			name: "pendingRebuild non-empty",
			before: func(t *testing.T, ts *TraceStore) {
				t.Helper()
				ts.stopSummaries()
				if err := ts.lockWrite(ctx); err != nil {
					t.Fatal(err)
				}
				ts.summaries.pendingRebuild["t1"] = struct{}{}
				ts.unlockWrite()
			},
		},
		{
			name: "unreadableCount non-zero",
			before: func(t *testing.T, ts *TraceStore) {
				t.Helper()
				ts.stopSummaries()
				ts.summaries.failWrite = func() error { return errors.New("storage says no") }
				if _, err := ts.WriteSpans(ctx, []SpanRecord{{
					TraceID: "t-unreadable", SpanID: "s1", OpName: "chat", Model: "gpt-5",
					Status: "ok", StartNs: now.Add(-10 * time.Second).UnixNano(), InputTokens: 5,
				}}); err != nil {
					t.Fatalf("WriteSpans with failing summaries: %v", err)
				}
				if ts.summaries.unreadableCount.Load() == 0 {
					t.Fatal("expected unreadableCount > 0")
				}
			},
		},
		{
			name: "unreconciled prune mutation",
			before: func(t *testing.T, ts *TraceStore) {
				t.Helper()
				ts.stopSummaries()
				ts.pruneMutationGen.Add(1)
			},
		},
		{
			name: "refill pending",
			before: func(t *testing.T, ts *TraceStore) {
				t.Helper()
				ts.stopSummaries()
				ts.summaries.refill.Store(true)
			},
		},
		{
			name: "dirty row persisted on disk",
			before: func(t *testing.T, ts *TraceStore) {
				t.Helper()
				ts.stopSummaries()
				if err := ts.withSummaries(ctx, func(col *collections.Collection) error {
					doc := traceSummaryDoc{
						V:              traceSummaryVersion,
						TraceID:        "t1",
						Status:         "ok",
						StartNs:        now.Add(-2 * time.Minute).UnixNano(),
						LatestStartNs:  now.Add(-2 * time.Minute).UnixNano(),
						LastSpanNsDesc: startNsDesc(now.Add(-2 * time.Minute).UnixNano()),
						SpanCount:      999,
					}
					doc.setDirty(true)
					raw, mErr := jsoncodec.Marshal(&doc)
					if mErr != nil {
						return mErr
					}
					return upsertSummariesBatch(col, [][]byte{traceSummaryKey("t1")}, [][]byte{raw})
				}); err != nil {
					t.Fatalf("inject dirty row: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "traces-clean-summaries")
			ts, err := OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore #1: %v", err)
			}
			if _, err := ts.WriteSpans(ctx, []SpanRecord{
				{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-2 * time.Minute).UnixNano(), DurationMs: 50, InputTokens: 100},
				{TraceID: "t2", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "error", ErrorType: "timeout", StartNs: now.Add(-time.Minute).UnixNano(), DurationMs: 25, InputTokens: 40},
			}); err != nil {
				t.Fatalf("WriteSpans: %v", err)
			}
			ts.StartSummaries()
			waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := ts.WaitSummariesReady(waitCtx); err != nil {
				t.Fatalf("WaitSummariesReady #1: %v", err)
			}
			if tc.before != nil {
				tc.before(t, ts)
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close #1: %v", err)
			}
			if tc.before != nil {
				if _, err := os.Stat(filepath.Join(dir, summariesCleanCloseFile)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected %s not written for untrusted state, stat err=%v", summariesCleanCloseFile, err)
				}
			}
			if tc.after != nil {
				tc.after(t, dir)
			}

			ts2, err := OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore #2: %v", err)
			}
			defer ts2.Close()
			if _, err := os.Stat(filepath.Join(dir, summariesCleanCloseFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the clean-close marker must not outlive open: %v", err)
			}
			if got := ts2.summaries.hasReadyState.Load(); got != tc.kept {
				t.Fatalf("hasReadyState=%v, want %v", got, tc.kept)
			}
			if got := ts2.summaries.ready.Load(); got != tc.kept {
				t.Fatalf("ready=%v, want %v", got, tc.kept)
			}

			if tc.kept {
				// Immediate service on StartSummaries with zero full backfill.
				ts2.StartSummaries()
				if !ts2.SummariesReady() {
					t.Fatal("expected SummariesReady() == true immediately after clean reopen")
				}
				imm, err := ts2.ListTraces(ctx, ListTracesQuery{Limit: 5})
				if err != nil {
					t.Fatalf("ListTraces immediate: %v", err)
				}
				if imm.ExecutionPath != ExecutionPathTraceSummaries || imm.ScannedSpans != 0 || len(imm.Traces) != 2 {
					t.Fatalf("expected immediate trace_summaries hit, got %+v", imm)
				}
				if gen := ts2.summaries.buildGen.Load(); gen != 0 {
					t.Fatalf("buildGen=%d after clean reopen, want 0 (no backfill)", gen)
				}
				assertSummariesMatchSpanScan(t, "after clean reopen", ts2, ListTracesQuery{Limit: 10})

				// Append a new span and verify a subsequent clean reopen preserves it too.
				if _, err := ts2.WriteSpans(ctx, []SpanRecord{
					{TraceID: "t3", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-30 * time.Second).UnixNano(), DurationMs: 10, InputTokens: 7},
				}); err != nil {
					t.Fatalf("WriteSpans t3: %v", err)
				}
				if err := ts2.Close(); err != nil {
					t.Fatalf("Close #2: %v", err)
				}
				ts3, err := OpenTraceStore(dir, opts)
				if err != nil {
					t.Fatalf("OpenTraceStore #3: %v", err)
				}
				defer ts3.Close()
				if !ts3.summaries.ready.Load() {
					t.Fatal("expected chained clean reopen to keep summaries ready")
				}
				ts3.StartSummaries()
				chained, err := ts3.ListTraces(ctx, ListTracesQuery{Limit: 5})
				if err != nil || chained.ExecutionPath != ExecutionPathTraceSummaries || len(chained.Traces) != 3 {
					t.Fatalf("chained=%+v err=%v", chained, err)
				}
				if gen := ts3.summaries.buildGen.Load(); gen != 0 {
					t.Fatalf("chained buildGen=%d, want 0", gen)
				}
				assertSummariesMatchSpanScan(t, "after chained clean reopen", ts3, ListTracesQuery{Limit: 10})
				return
			}

			// Untrusted/crash path: must fall back until StartSummaries finishes rebuilding.
			fb, err := ts2.ListTraces(ctx, ListTracesQuery{Limit: 5})
			if err != nil || fb.ExecutionPath == ExecutionPathTraceSummaries {
				t.Fatalf("expected span-scan fallback after drop, got %+v err=%v", fb, err)
			}
			ts2.StartSummaries()
			waitCtx2, cancel2 := context.WithTimeout(ctx, 10*time.Second)
			defer cancel2()
			if err := ts2.WaitSummariesReady(waitCtx2); err != nil {
				t.Fatalf("WaitSummariesReady #2: %v", err)
			}
			assertSummariesMatchSpanScan(t, "after rebuild", ts2, ListTracesQuery{Limit: 10})
		})
	}
}

// Finding 1 (#839): backfillAllSummaries must not clear unreadable markers in
// flushBatch because a failed WriteSpans after the scan may not be included in
// that batch. The marker stays set until rebuildSingleSummary completes its
// activeRebuilds check and flushes successfully.
func TestTraceSummaries_BackfillKeepsUnreadableUntilRebuild(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	ts.summaries.inUse.Store(true)

	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-2 * time.Minute).UnixNano(), InputTokens: 10},
	}); err != nil {
		t.Fatalf("WriteSpans seed: %v", err)
	}
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries seed: %v", err)
	}

	// Simulate a non-resetting summary write failure on WriteSpans: s2 commits
	// to trace_spans while t1 is marked unreadable and queued in pendingRebuild.
	fail := errors.New("storage says no")
	ts.summaries.failWrite = func() error { return fail }
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s2", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-time.Minute).UnixNano(), InputTokens: 20},
	}); err != nil {
		t.Fatalf("WriteSpans while failWrite active: %v", err)
	}
	ts.summaries.failWrite = nil
	if ts.summaries.unreadableCount.Load() != 1 {
		t.Fatalf("unreadableCount = %d, want 1", ts.summaries.unreadableCount.Load())
	}

	// Pin an overlapping dirty activeRebuild so reconciliation defers t1 while
	// backfillAllSummaries' flushBatch succeeds with resetGen unchanged.
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	ar := &activeRebuild{refs: 1, dirty: true}
	ts.summaries.activeRebuilds["t1"] = ar
	ts.unlockWrite()

	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries with deferred unreadable trace: %v", err)
	}
	if _, stillUnreadable := ts.summaries.unreadable.Load("t1"); !stillUnreadable || ts.summaries.unreadableCount.Load() != 1 {
		t.Fatalf("flushBatch cleared unreadable marker prematurely: present=%v count=%d", stillUnreadable, ts.summaries.unreadableCount.Load())
	}
	if ts.SummariesReady() {
		t.Fatal("SummariesReady() = true while t1 remains unreadable and pending rebuild")
	}
	fb, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces fallback: %v", err)
	}
	if fb.ExecutionPath == ExecutionPathTraceSummaries {
		t.Fatalf("ListTraces served trace_summaries while t1 is unreadable: %+v", fb)
	}
	if len(fb.Traces) != 1 || fb.Traces[0].TraceID != "t1" || fb.Traces[0].SpanCount != 2 || fb.Traces[0].InputTokens != 30 {
		t.Fatalf("unexpected fallback traces: %+v", fb.Traces)
	}

	// Release the overlapping rebuild pin; the next backfill drains t1 via
	// rebuildSingleSummary, clears the unreadable marker, and publishes readiness.
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	delete(ts.summaries.activeRebuilds, "t1")
	ts.unlockWrite()

	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries recovery: %v", err)
	}
	if got := ts.summaries.unreadableCount.Load(); got != 0 {
		t.Fatalf("unreadableCount = %d after rebuild, want 0", got)
	}
	if !ts.SummariesReady() {
		t.Fatal("SummariesReady() = false after rebuild completed")
	}
	assertSummariesMatchSpanScan(t, "after unreadable rebuild", ts, ListTracesQuery{Limit: 10})
}

// Finding 2 (#839): backfillAllSummaries must not publish readiness while
// pendingRebuild or activeRebuilds is non-empty, even when all storage writes
// succeed and unreadableCount is zero.
func TestTraceSummaries_BackfillNotReadyWhilePendingRebuild(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	ts.summaries.inUse.Store(true)

	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-2 * time.Minute).UnixNano(), InputTokens: 10},
	}); err != nil {
		t.Fatalf("WriteSpans seed: %v", err)
	}
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries seed: %v", err)
	}

	// Queue t1 in pendingRebuild and simulate an overlapping dirty rebuild so
	// bounded reconciliation leaves t1 pending with unreadableCount == 0.
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	ts.summaries.pendingRebuild["t1"] = struct{}{}
	ts.summaries.activeRebuilds["t1"] = &activeRebuild{refs: 1, dirty: true}
	ts.unlockWrite()

	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries with pending rebuild: %v", err)
	}
	if ts.summaries.unreadableCount.Load() != 0 {
		t.Fatalf("unreadableCount = %d, want 0", ts.summaries.unreadableCount.Load())
	}
	if ts.SummariesReady() || ts.summaries.hasReadyState.Load() {
		t.Fatalf("expected not ready while pendingRebuild is non-empty: ready=%v hasReadyState=%v", ts.SummariesReady(), ts.summaries.hasReadyState.Load())
	}
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	_, stillPending := ts.summaries.pendingRebuild["t1"]
	ts.unlockWrite()
	if !stillPending {
		t.Fatal("expected t1 to remain queued in pendingRebuild")
	}

	// Even with a newer span written and flushed cleanly over the summary row,
	// ListTraces must stay on the span path while repair work remains.
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s2", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now.Add(-time.Minute).UnixNano(), InputTokens: 25},
	}); err != nil {
		t.Fatalf("WriteSpans concurrent: %v", err)
	}
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries with concurrent span: %v", err)
	}
	if ts.SummariesReady() {
		t.Fatal("SummariesReady() = true while t1 rebuild is still deferred")
	}
	fb, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces fallback: %v", err)
	}
	if fb.ExecutionPath == ExecutionPathTraceSummaries {
		t.Fatalf("ListTraces served trace_summaries while rebuild pending: %+v", fb)
	}
	if len(fb.Traces) != 1 || fb.Traces[0].TraceID != "t1" || fb.Traces[0].SpanCount != 2 || fb.Traces[0].InputTokens != 35 {
		t.Fatalf("unexpected fallback traces: %+v", fb.Traces)
	}

	// Once the overlapping rebuild finishes and pendingRebuild drains,
	// backfillAllSummaries publishes readiness and matches span scan.
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	delete(ts.summaries.activeRebuilds, "t1")
	ts.unlockWrite()

	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries after drain: %v", err)
	}
	if !ts.SummariesReady() || !ts.summaries.hasReadyState.Load() {
		t.Fatalf("expected ready after pendingRebuild drained: ready=%v hasReadyState=%v", ts.SummariesReady(), ts.summaries.hasReadyState.Load())
	}
	assertSummariesMatchSpanScan(t, "after pending rebuild drained", ts, ListTracesQuery{Limit: 10})
}

func TestTraceSummaries_ReconcileDirtyPreserves1024Budget(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-dirty-budget")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	const total = 520 // > 4 * 128 (old coupled budget) and > 512
	batch := make([]SpanRecord, total)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID: fmt.Sprintf("budget-%04d", i),
			SpanID:  "s1",
			OpName:  "chat",
			Status:  "ok",
			StartNs: now.Add(-time.Duration(i+1) * time.Second).UnixNano(),
		}
	}
	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range batch {
		ts.summaries.pendingRebuild[batch[i].TraceID] = struct{}{}
	}
	ts.unlockWrite()

	if err := ts.reconcileDirtySummaries(ctx); err != nil {
		t.Fatalf("reconcileDirtySummaries: %v", err)
	}
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	remaining := len(ts.summaries.pendingRebuild)
	ts.unlockWrite()
	if remaining != 0 {
		t.Fatalf("pendingRebuild remaining = %d, want 0 (summaryDirtyRepairPage must stay decoupled from summaryBackfillPage=%d)", remaining, summaryBackfillPage)
	}
}

func TestTraceSummaries_ReconcileDirtyRequeuesOnAbort(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-dirty-requeue")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "req-1", SpanID: "s1", OpName: "chat", Status: "ok", StartNs: now.Add(-2 * time.Minute).UnixNano()},
		{TraceID: "req-2", SpanID: "s1", OpName: "chat", Status: "ok", StartNs: now.Add(-1 * time.Minute).UnixNano()},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	// Backfill first so both on-disk summaries are clean (dirty == 0).
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries: %v", err)
	}

	injectedErr := errors.New("injected rebuild failure")
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	ts.summaries.pendingRebuild["req-1"] = struct{}{}
	ts.summaries.pendingRebuild["req-2"] = struct{}{}
	ts.summaries.rebuildHook = func(tid string) error {
		if tid == "req-1" {
			return injectedErr
		}
		return nil
	}
	ts.unlockWrite()

	if err := ts.reconcileDirtySummaries(ctx); !errors.Is(err, injectedErr) {
		t.Fatalf("reconcileDirtySummaries err = %v, want injected error", err)
	}

	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	_, has1 := ts.summaries.pendingRebuild["req-1"]
	_, has2 := ts.summaries.pendingRebuild["req-2"]
	ts.summaries.rebuildHook = nil
	ts.unlockWrite()
	if !has1 || has2 {
		t.Fatalf("expected failing trace req-1 requeued and healthy trace req-2 repaired: req-1=%v req-2=%v", has1, has2)
	}

	// Also verify context cancellation requeues the entire unattempted suffix.
	cancelCtx, cancel := context.WithCancel(ctx)
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	ts.summaries.pendingRebuild["req-1"] = struct{}{}
	ts.summaries.pendingRebuild["req-2"] = struct{}{}
	ts.summaries.rebuildHook = func(string) error {
		cancel()
		return context.Canceled
	}
	ts.unlockWrite()

	if err := ts.reconcileDirtySummaries(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconcileDirtySummaries cancel err = %v, want context.Canceled", err)
	}
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	_, has1 = ts.summaries.pendingRebuild["req-1"]
	_, has2 = ts.summaries.pendingRebuild["req-2"]
	ts.summaries.rebuildHook = nil
	ts.unlockWrite()
	if !has1 || !has2 {
		t.Fatalf("expected both clean-on-disk pending traces requeued on cancellation: req-1=%v req-2=%v", has1, has2)
	}
}

func TestTraceSummaries_ReconcileDirtyContinuesAcrossRoundsAfterError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-dirty-rounds")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	const total = summaryDirtyRepairPage + 10 // forces 2 rounds
	batch := make([]SpanRecord, total)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID: fmt.Sprintf("rnd-%04d", i),
			SpanID:  "s1",
			OpName:  "chat",
			Status:  "ok",
			StartNs: now.Add(-time.Duration(i+1) * time.Second).UnixNano(),
		}
	}
	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	const badID = "rnd-0000"
	injectedErr := errors.New("persistent trace-local failure")
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range batch {
		ts.summaries.pendingRebuild[batch[i].TraceID] = struct{}{}
	}
	ts.summaries.rebuildHook = func(tid string) error {
		if tid == badID {
			return injectedErr
		}
		return nil
	}
	ts.unlockWrite()

	if err := ts.reconcileDirtySummaries(ctx); !errors.Is(err, injectedErr) {
		t.Fatalf("reconcileDirtySummaries err = %v, want injected error", err)
	}

	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	remaining := len(ts.summaries.pendingRebuild)
	_, hasBad := ts.summaries.pendingRebuild[badID]
	ts.summaries.rebuildHook = nil
	ts.unlockWrite()
	if remaining != 1 || !hasBad {
		t.Fatalf("expected only %s requeued after multi-round repair, got remaining=%d hasBad=%v", badID, remaining, hasBad)
	}
}

func TestTraceSummaries_LockWriteUntilStopUnblocksOnStop(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-stop-unblock")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	if err := ts.lockWrite(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer ts.unlockWrite()

	done := make(chan bool, 1)
	go func() {
		done <- ts.lockWriteUntilStop(ts.summaries.stopCh, "summaries:requeue_pending")
	}()
	time.Sleep(20 * time.Millisecond)
	ts.stopSummaries()

	select {
	case acquired := <-done:
		if acquired {
			t.Fatal("expected lockWriteUntilStop to return false on stopCh close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lockWriteUntilStop blocked shutdown while writeSem was held")
	}
}

func TestTraceSummaries_DroppedPendingRejectsSummariesTrusted(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-dropped-pending")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{{
		TraceID: "dp-1",
		SpanID:  "s1",
		OpName:  "chat",
		Status:  "ok",
		StartNs: now.Add(-time.Minute).UnixNano(),
	}}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if err := ts.backfillAllSummaries(ctx); err != nil {
		t.Fatalf("backfillAllSummaries: %v", err)
	}
	ts.mu.Lock()
	if !ts.summariesTrusted() {
		ts.mu.Unlock()
		t.Fatal("expected summariesTrusted() == true before shutdown drops pending repair")
	}
	ts.mu.Unlock()

	// Stop summaries so stopCh is closed; when reconcileDirtySummaries pops dp-1
	// and hits cancellation, requeuePending must skip writeSem, set droppedPending,
	// and cause summariesTrusted() to reject the clean-close marker.
	ts.stopSummaries()
	if err := ts.lockWrite(ctx); err != nil {
		t.Fatal(err)
	}
	ts.summaries.pendingRebuild["dp-1"] = struct{}{}
	ts.summaries.rebuildHook = func(string) error { return context.Canceled }
	ts.unlockWrite()

	if err := ts.reconcileDirtySummaries(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("reconcileDirtySummaries err = %v, want context.Canceled", err)
	}
	if !ts.summaries.droppedPending.Load() {
		t.Fatal("expected droppedPending == true after requeuePending skipped closed stopCh")
	}
	ts.mu.Lock()
	trusted := ts.summariesTrusted()
	ts.mu.Unlock()
	if trusted {
		t.Fatal("expected summariesTrusted() == false when droppedPending is set")
	}
}

func TestTraceSummaries_BackfillFinalizesBeforeReady(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	baseNs := time.Now().UTC().Add(-5 * time.Minute).UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "t1", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs, DurationMs: 50, InputTokens: 100},
		{TraceID: "t2", SpanID: "s1", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: baseNs + int64(time.Second), DurationMs: 25, InputTokens: 40},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	reached := make(chan struct{})
	release := make(chan struct{})
	ts.summaries.afterBackfillReady = func() {
		close(reached)
		<-release
	}

	ts.summaries.inUse.Store(true)
	errCh := make(chan error, 1)
	go func() {
		errCh <- ts.backfillAllSummaries(ctx)
	}()

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(waitCtx); err != nil {
		close(release)
		t.Fatalf("WaitSummariesReady: %v", err)
	}
	select {
	case <-reached:
	case <-waitCtx.Done():
		close(release)
		t.Fatalf("timed out waiting for afterBackfillReady: %v", waitCtx.Err())
	}

	genAtReady := ts.summaries.buildGen.Load()
	backfillingAtReady := ts.summaries.backfilling.Load()

	res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 10})
	close(release)
	if bfErr := <-errCh; bfErr != nil {
		t.Fatalf("backfillAllSummaries: %v", bfErr)
	}
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if res.ExecutionPath != ExecutionPathTraceSummaries || res.ScannedSpans != 0 || len(res.Traces) != 2 {
		t.Fatalf("ListTraces after ready = %+v, want ExecutionPath=%q ScannedSpans=0 len=2", res, ExecutionPathTraceSummaries)
	}
	if backfillingAtReady {
		t.Fatalf("backfilling = true after markSummariesReady(true), want false")
	}
	if genAfter := ts.summaries.buildGen.Load(); genAfter != genAtReady {
		t.Fatalf("buildGen changed after markSummariesReady(true): got %d, want %d", genAfter, genAtReady)
	}

	// Error / early-return path must still bump buildGen at both entry and exit
	// and clear backfilling.
	genBeforeErr := ts.summaries.buildGen.Load()
	ts.summaries.afterBackfillReady = nil
	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if err := ts.backfillAllSummaries(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("backfillAllSummaries(canceled) err = %v, want context.Canceled", err)
	}
	if ts.summaries.backfilling.Load() {
		t.Fatal("backfilling = true after canceled backfillAllSummaries, want false")
	}
	if got := ts.summaries.buildGen.Load(); got != genBeforeErr+2 {
		t.Fatalf("buildGen after canceled backfillAllSummaries = %d, want %d", got, genBeforeErr+2)
	}
}
