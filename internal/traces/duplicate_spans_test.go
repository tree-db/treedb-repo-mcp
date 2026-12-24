package traces

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"treedb.dev/collections"
)

func TestWriteSpans_StoredDuplicateSkipsRepeatAndInsertsNew(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	spanA := SpanRecord{
		TraceID:   "tr-dup-1",
		SpanID:    "sp-a",
		StartNs:   now,
		OpName:    "chat",
		InputText: "original-A",
	}
	res0, err := ts.WriteSpans(ctx, []SpanRecord{spanA})
	if err != nil {
		t.Fatalf("initial WriteSpans(A): %v", err)
	}
	if res0.Accepted != 1 || res0.Duplicates != 0 || res0.Rejected != 0 {
		t.Fatalf("initial WriteResult = %+v, want Accepted=1 Duplicates=0 Rejected=0", res0)
	}

	batch := []SpanRecord{
		{TraceID: "tr-dup-1", SpanID: "sp-a", StartNs: now + 1, OpName: "chat", InputText: "modified-A"},
		{TraceID: "tr-dup-1", SpanID: "sp-b", StartNs: now + 2, OpName: "chat", InputText: "span-B"},
		{TraceID: "tr-dup-1", SpanID: "sp-c", StartNs: now + 3, OpName: "chat", InputText: "span-C"},
		{TraceID: "tr-dup-1", SpanID: "sp-d", StartNs: now + 4, OpName: "chat", InputText: "span-D"},
	}
	res, err := ts.WriteSpans(ctx, batch)
	if err != nil {
		t.Fatalf("WriteSpans(A,B,C,D) err = %v, want nil", err)
	}
	if res.Accepted != 3 || res.Duplicates != 1 || res.Rejected != 0 {
		t.Fatalf("WriteResult = %+v, want Accepted=3 Duplicates=1 Rejected=0", res)
	}

	gotA, ok, err := ts.GetSpan(ctx, "tr-dup-1", "sp-a")
	if err != nil || !ok {
		t.Fatalf("GetSpan(A): ok=%v err=%v", ok, err)
	}
	if gotA.InputText != "original-A" {
		t.Fatalf("stored span A was modified: InputText=%q, want %q", gotA.InputText, "original-A")
	}

	for _, want := range []struct {
		id   string
		text string
	}{
		{"sp-b", "span-B"},
		{"sp-c", "span-C"},
		{"sp-d", "span-D"},
	} {
		got, ok, err := ts.GetSpan(ctx, "tr-dup-1", want.id)
		if err != nil || !ok {
			t.Fatalf("GetSpan(%s): ok=%v err=%v", want.id, ok, err)
		}
		if got.InputText != want.text {
			t.Fatalf("GetSpan(%s) InputText=%q, want %q", want.id, got.InputText, want.text)
		}
	}

	// Resending an all-duplicate batch is not an error.
	resAllDup, err := ts.WriteSpans(ctx, []SpanRecord{spanA})
	if err != nil {
		t.Fatalf("WriteSpans(all-dup) err = %v, want nil", err)
	}
	if resAllDup.Accepted != 0 || resAllDup.Duplicates != 1 || resAllDup.Rejected != 0 {
		t.Fatalf("all-dup WriteResult = %+v, want Accepted=0 Duplicates=1 Rejected=0", resAllDup)
	}

	// Mixed batch: 1 invalid + 1 stored dup + 1 in-batch dup + 1 new span.
	mixed := []SpanRecord{
		{TraceID: "", SpanID: "sp-bad", StartNs: now + 10},
		{TraceID: "tr-dup-1", SpanID: "sp-b", StartNs: now + 11, InputText: "dup-B"},
		{TraceID: "tr-dup-1", SpanID: "sp-e", StartNs: now + 12, InputText: "first-E"},
		{TraceID: "tr-dup-1", SpanID: "sp-e", StartNs: now + 13, InputText: "second-E"},
	}
	resMixed, err := ts.WriteSpans(ctx, mixed)
	if err != nil {
		t.Fatalf("WriteSpans(mixed) err = %v, want nil", err)
	}
	if resMixed.Accepted != 1 || resMixed.Duplicates != 2 || resMixed.Rejected != 1 || !errors.Is(resMixed.FirstErr, ErrInvalidSpan) {
		t.Fatalf("mixed WriteResult = %+v, want Accepted=1 Duplicates=2 Rejected=1 FirstErr=ErrInvalidSpan", resMixed)
	}
	gotE, ok, err := ts.GetSpan(ctx, "tr-dup-1", "sp-e")
	if err != nil || !ok || gotE.InputText != "first-E" {
		t.Fatalf("GetSpan(E): ok=%v err=%v text=%q, want first-E", ok, err, gotE.InputText)
	}
}

func TestWriteSpans_InBatchDuplicateKeepsFirstAndCountsSkipped(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	batch := []SpanRecord{
		{TraceID: "tr-inbatch", SpanID: "sp-b", StartNs: now, InputText: "first-B"},
		{TraceID: "tr-inbatch", SpanID: "sp-b", StartNs: now + 1, InputText: "second-B"},
		{TraceID: "tr-inbatch", SpanID: "sp-c", StartNs: now + 2, InputText: "only-C"},
	}
	res, err := ts.WriteSpans(ctx, batch)
	if err != nil {
		t.Fatalf("WriteSpans(B,B,C) err = %v, want nil", err)
	}
	if res.Accepted != 2 || res.Duplicates != 1 || res.Rejected != 0 {
		t.Fatalf("WriteResult = %+v, want Accepted=2 Duplicates=1 Rejected=0", res)
	}

	gotB, ok, err := ts.GetSpan(ctx, "tr-inbatch", "sp-b")
	if err != nil || !ok {
		t.Fatalf("GetSpan(B): ok=%v err=%v", ok, err)
	}
	if gotB.InputText != "first-B" {
		t.Fatalf("in-batch duplicate kept wrong occurrence: InputText=%q, want %q", gotB.InputText, "first-B")
	}
	gotC, ok, err := ts.GetSpan(ctx, "tr-inbatch", "sp-c")
	if err != nil || !ok || gotC.InputText != "only-C" {
		t.Fatalf("GetSpan(C): ok=%v err=%v text=%q, want only-C", ok, err, gotC.InputText)
	}
}

func TestIngestQueue_StoredAndInBatchDuplicatesAcrossRequests(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	if res, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-q", SpanID: "sp-a", StartNs: now, InputText: "original-A"},
	}); err != nil || res.Accepted != 1 {
		t.Fatalf("seed A: res=%+v err=%v", res, err)
	}

	// Large batch size & long flush interval so separate Enqueue calls combine
	// into a single WriteSpans batch on Shutdown.
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      64,
		BatchSize:     32,
		FlushInterval: 10 * time.Second,
	})

	// Request 1: resent A + new B
	if enq, drop, err := q.Enqueue([]SpanRecord{
		{TraceID: "tr-q", SpanID: "sp-a", StartNs: now + 1, InputText: "resent-A"},
		{TraceID: "tr-q", SpanID: "sp-b", StartNs: now + 2, InputText: "first-B"},
	}); err != nil || enq != 2 || drop != 0 {
		t.Fatalf("Enqueue req1: enq=%d drop=%d err=%v", enq, drop, err)
	}
	// Request 2: new C + D from another client
	if enq, drop, err := q.Enqueue([]SpanRecord{
		{TraceID: "tr-q", SpanID: "sp-c", StartNs: now + 3, InputText: "span-C"},
		{TraceID: "tr-q", SpanID: "sp-d", StartNs: now + 4, InputText: "span-D"},
	}); err != nil || enq != 2 || drop != 0 {
		t.Fatalf("Enqueue req2: enq=%d drop=%d err=%v", enq, drop, err)
	}
	// Request 3: in-batch duplicate of B
	if enq, drop, err := q.Enqueue([]SpanRecord{
		{TraceID: "tr-q", SpanID: "sp-b", StartNs: now + 5, InputText: "second-B"},
	}); err != nil || enq != 1 || drop != 0 {
		t.Fatalf("Enqueue req3: enq=%d drop=%d err=%v", enq, drop, err)
	}

	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := q.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	st := q.Stats()
	if st.EnqueuedSpans != 5 || st.FlushedSpans != 3 || st.DuplicateSpans != 2 || st.FailedSpans != 0 {
		t.Fatalf("QueueStats = %+v, want Enqueued=5 Flushed=3 Duplicate=2 Failed=0", st)
	}

	gotA, ok, err := ts.GetSpan(ctx, "tr-q", "sp-a")
	if err != nil || !ok || gotA.InputText != "original-A" {
		t.Fatalf("GetSpan(A): ok=%v err=%v text=%q, want original-A", ok, err, gotA.InputText)
	}
	gotB, ok, err := ts.GetSpan(ctx, "tr-q", "sp-b")
	if err != nil || !ok || gotB.InputText != "first-B" {
		t.Fatalf("GetSpan(B): ok=%v err=%v text=%q, want first-B", ok, err, gotB.InputText)
	}
	for _, want := range []struct {
		id   string
		text string
	}{
		{"sp-c", "span-C"},
		{"sp-d", "span-D"},
	} {
		got, ok, err := ts.GetSpan(ctx, "tr-q", want.id)
		if err != nil || !ok || got.InputText != want.text {
			t.Fatalf("GetSpan(%s): ok=%v err=%v text=%q, want %q", want.id, ok, err, got.InputText, want.text)
		}
	}
}

func TestWriteSpans_EngineRLS_DuplicateAndCrossTenantIsolation(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore(RLS): %v", err)
	}
	defer ts.Close()

	if !ts.EngineRLSEnabled() {
		t.Fatalf("expected EngineRLSEnabled() == true")
	}

	now := time.Now().UTC().UnixNano()
	ctxA := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-a"})
	ctxB := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-b"})

	// 1. Same-tenant duplicate: write A, then batch [A, B, C, D] for tenant-a.
	if res, err := ts.WriteSpans(ctxA, []SpanRecord{
		{TraceID: "tr-rls-a", SpanID: "sp-a", TenantID: "tenant-a", StartNs: now, InputText: "tenant-a-original"},
	}); err != nil || res.Accepted != 1 {
		t.Fatalf("seed tenant-a A: res=%+v err=%v", res, err)
	}

	resSame, err := ts.WriteSpans(ctxA, []SpanRecord{
		{TraceID: "tr-rls-a", SpanID: "sp-a", TenantID: "tenant-a", StartNs: now + 1, InputText: "tenant-a-modified"},
		{TraceID: "tr-rls-a", SpanID: "sp-b", TenantID: "tenant-a", StartNs: now + 2, InputText: "tenant-a-B"},
		{TraceID: "tr-rls-a", SpanID: "sp-c", TenantID: "tenant-a", StartNs: now + 3, InputText: "tenant-a-C"},
		{TraceID: "tr-rls-a", SpanID: "sp-d", TenantID: "tenant-a", StartNs: now + 4, InputText: "tenant-a-D"},
	})
	if err != nil {
		t.Fatalf("same-tenant WriteSpans(A,B,C,D) err = %v, want nil", err)
	}
	if resSame.Accepted != 3 || resSame.Duplicates != 1 || resSame.Rejected != 0 {
		t.Fatalf("same-tenant WriteResult = %+v, want Accepted=3 Duplicates=1 Rejected=0", resSame)
	}

	gotA, ok, err := ts.GetSpan(ctxA, "tr-rls-a", "sp-a")
	if err != nil || !ok || gotA.InputText != "tenant-a-original" {
		t.Fatalf("tenant-a A changed or missing: ok=%v err=%v text=%q", ok, err, gotA.InputText)
	}
	for _, id := range []string{"sp-b", "sp-c", "sp-d"} {
		if _, ok, err := ts.GetSpan(ctxA, "tr-rls-a", id); err != nil || !ok {
			t.Fatalf("tenant-a %s missing: ok=%v err=%v", id, ok, err)
		}
	}

	// 2. Cross-tenant collision: tenant-b tries to write a batch containing
	// tenant-a's (tr-rls-a, sp-a) with tenant-b's own tenant_id.
	// Tenant-b MUST NOT learn that tenant-a's span exists (no ErrDocumentExists,
	// no Duplicates > 0, no overwrite of tenant-a's span).
	resCross, errCross := ts.WriteSpans(ctxB, []SpanRecord{
		{TraceID: "tr-rls-a", SpanID: "sp-a", TenantID: "tenant-b", StartNs: now + 10, InputText: "tenant-b-probe"},
		{TraceID: "tr-rls-b", SpanID: "sp-b1", TenantID: "tenant-b", StartNs: now + 11, InputText: "tenant-b-new"},
	})
	if !errors.Is(errCross, collections.ErrRLSDenied) {
		t.Fatalf("cross-tenant collision err = %v, want ErrRLSDenied", errCross)
	}
	if errors.Is(errCross, collections.ErrDocumentExists) {
		t.Fatalf("cross-tenant collision leaked ErrDocumentExists: %v", errCross)
	}
	if resCross.Duplicates != 0 || resCross.Accepted != 0 {
		t.Fatalf("cross-tenant collision WriteResult = %+v, want Accepted=0 Duplicates=0", resCross)
	}

	// Tenant-a's span is untouched and invisible to tenant-b.
	gotAAfter, ok, err := ts.GetSpan(ctxA, "tr-rls-a", "sp-a")
	if err != nil || !ok || gotAAfter.InputText != "tenant-a-original" || gotAAfter.TenantID != "tenant-a" {
		t.Fatalf("tenant-a A after cross-tenant probe: ok=%v err=%v rec=%+v", ok, err, gotAAfter)
	}
	if _, foundB, errB := ts.getSpan(ctxB, "tr-rls-a", "sp-a", compileScope(&SecurityContext{TenantID: "tenant-b"})); errB != nil || foundB {
		t.Fatalf("tenant-b saw tenant-a span: found=%v err=%v", foundB, errB)
	}

	// 3. Cross-tenant collision mixed with tenant-b's own duplicate must STILL
	// fail with ErrRLSDenied (not ErrDocumentExists) on the second resolve pass.
	if res, err := ts.WriteSpans(ctxB, []SpanRecord{
		{TraceID: "tr-rls-b", SpanID: "sp-b-own", TenantID: "tenant-b", StartNs: now + 20, InputText: "tenant-b-own"},
	}); err != nil || res.Accepted != 1 {
		t.Fatalf("seed tenant-b own span: res=%+v err=%v", res, err)
	}
	resCrossMixed, errCrossMixed := ts.WriteSpans(ctxB, []SpanRecord{
		{TraceID: "tr-rls-b", SpanID: "sp-b-own", TenantID: "tenant-b", StartNs: now + 21, InputText: "tenant-b-own-dup"},
		{TraceID: "tr-rls-a", SpanID: "sp-a", TenantID: "tenant-b", StartNs: now + 22, InputText: "tenant-b-probe-2"},
		{TraceID: "tr-rls-b", SpanID: "sp-b2", TenantID: "tenant-b", StartNs: now + 23, InputText: "tenant-b-new-2"},
	})
	if !errors.Is(errCrossMixed, collections.ErrRLSDenied) || errors.Is(errCrossMixed, collections.ErrDocumentExists) {
		t.Fatalf("mixed cross-tenant collision err = %v, want ErrRLSDenied (not ErrDocumentExists)", errCrossMixed)
	}
	if resCrossMixed.Accepted != 0 || resCrossMixed.Duplicates != 0 {
		t.Fatalf("mixed cross-tenant WriteResult = %+v, want Accepted=0 Duplicates=0", resCrossMixed)
	}

	// 4. Mixed-tenant IngestQueue batch with RLS enabled: tenant-a resends sp-a
	// alongside new spans from tenant-a and tenant-b.
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      64,
		BatchSize:     32,
		FlushInterval: 10 * time.Second,
	})
	if _, _, err := q.Enqueue([]SpanRecord{
		{TraceID: "tr-rls-a", SpanID: "sp-a", TenantID: "tenant-a", StartNs: now + 30, InputText: "tenant-a-resend"},
		{TraceID: "tr-rls-a", SpanID: "sp-e", TenantID: "tenant-a", StartNs: now + 31, InputText: "tenant-a-E"},
	}); err != nil {
		t.Fatalf("Enqueue tenant-a: %v", err)
	}
	if _, _, err := q.Enqueue([]SpanRecord{
		{TraceID: "tr-rls-b", SpanID: "sp-b3", TenantID: "tenant-b", StartNs: now + 32, InputText: "tenant-b-3"},
	}); err != nil {
		t.Fatalf("Enqueue tenant-b: %v", err)
	}
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := q.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	st := q.Stats()
	if st.FlushedSpans != 2 || st.DuplicateSpans != 1 || st.FailedSpans != 0 {
		t.Fatalf("RLS mixed-tenant QueueStats = %+v, want Flushed=2 Duplicate=1 Failed=0", st)
	}
	if _, ok, err := ts.GetSpan(ctxA, "tr-rls-a", "sp-e"); err != nil || !ok {
		t.Fatalf("tenant-a sp-e missing after queue flush: ok=%v err=%v", ok, err)
	}
	if _, ok, err := ts.GetSpan(ctxB, "tr-rls-b", "sp-b3"); err != nil || !ok {
		t.Fatalf("tenant-b sp-b3 missing after queue flush: ok=%v err=%v", ok, err)
	}

	// 5. In-batch duplicate with mismatched tenant under explicit caller
	// principal must be rejected with ErrRLSDenied (never skipped as a
	// successful duplicate).
	resInBatchCross, errInBatchCross := ts.WriteSpans(ctxA, []SpanRecord{
		{TraceID: "tr-rls-inbatch", SpanID: "sp-1", TenantID: "tenant-a", StartNs: now + 40, InputText: "tenant-a-first"},
		{TraceID: "tr-rls-inbatch", SpanID: "sp-1", TenantID: "tenant-b", StartNs: now + 41, InputText: "tenant-b-mismatch"},
	})
	if !errors.Is(errInBatchCross, collections.ErrRLSDenied) {
		t.Fatalf("in-batch cross-tenant dup err = %v, want ErrRLSDenied", errInBatchCross)
	}
	if resInBatchCross.Accepted != 0 || resInBatchCross.Duplicates != 0 {
		t.Fatalf("in-batch cross-tenant dup WriteResult = %+v, want Accepted=0 Duplicates=0", resInBatchCross)
	}
	if _, ok, err := ts.GetSpan(ctxA, "tr-rls-inbatch", "sp-1"); err != nil || ok {
		t.Fatalf("in-batch cross-tenant span should not have been stored: ok=%v err=%v", ok, err)
	}

	// 6. Tenantless span without caller principal (e.g. background queue flush)
	// colliding with a tenant-owned span must NOT inherit RLS bypass to match
	// as a duplicate; it must fail with ErrRLSDenied.
	resTenantlessCollision, errTenantlessCollision := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-rls-a", SpanID: "sp-a", TenantID: "", StartNs: now + 50, InputText: "tenantless-probe"},
		{TraceID: "tr-rls-tl", SpanID: "sp-tl-new", TenantID: "", StartNs: now + 51, InputText: "tenantless-new"},
	})
	if !errors.Is(errTenantlessCollision, collections.ErrRLSDenied) || errors.Is(errTenantlessCollision, collections.ErrDocumentExists) {
		t.Fatalf("tenantless collision err = %v, want ErrRLSDenied (not ErrDocumentExists)", errTenantlessCollision)
	}
	if resTenantlessCollision.Accepted != 0 || resTenantlessCollision.Duplicates != 0 {
		t.Fatalf("tenantless collision WriteResult = %+v, want Accepted=0 Duplicates=0", resTenantlessCollision)
	}
	gotAAfterTL, ok, err := ts.GetSpan(ctxA, "tr-rls-a", "sp-a")
	if err != nil || !ok || gotAAfterTL.InputText != "tenant-a-original" || gotAAfterTL.TenantID != "tenant-a" {
		t.Fatalf("tenant-a A modified after tenantless collision: ok=%v err=%v rec=%+v", ok, err, gotAAfterTL)
	}

	// Tenantless resend matching a tenantless stored span still deduplicates.
	if res, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-rls-tl", SpanID: "sp-tl-own", TenantID: "", StartNs: now + 60, InputText: "tenantless-original"},
	}); err != nil || res.Accepted != 1 {
		t.Fatalf("seed tenantless span: res=%+v err=%v", res, err)
	}
	resTLResend, errTLResend := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-rls-tl", SpanID: "sp-tl-own", TenantID: "", StartNs: now + 61, InputText: "tenantless-resend"},
		{TraceID: "tr-rls-tl", SpanID: "sp-tl-2", TenantID: "", StartNs: now + 62, InputText: "tenantless-2"},
	})
	if errTLResend != nil || resTLResend.Accepted != 1 || resTLResend.Duplicates != 1 || resTLResend.Rejected != 0 {
		t.Fatalf("tenantless resend WriteResult = %+v err=%v, want Accepted=1 Duplicates=1 Rejected=0 err=nil", resTLResend, errTLResend)
	}

	// 7. Invalid span (missing trace_id/span_id) in a batch with an explicit
	// caller principal must be rejected per-span (ErrInvalidSpan) rather than
	// failing the valid sibling spans with ErrRLSDenied.
	resInvalidWithRLS, errInvalidWithRLS := ts.WriteSpans(ctxA, []SpanRecord{
		{TraceID: "", SpanID: "sp-missing-trace", TenantID: "", StartNs: now + 70},
		{TraceID: "tr-rls-a", SpanID: "sp-valid-after-bad", TenantID: "tenant-a", StartNs: now + 71, InputText: "tenant-a-valid"},
	})
	if errInvalidWithRLS != nil {
		t.Fatalf("mixed invalid+valid with RLS err = %v, want nil", errInvalidWithRLS)
	}
	if resInvalidWithRLS.Accepted != 1 || resInvalidWithRLS.Rejected != 1 || resInvalidWithRLS.Duplicates != 0 || !errors.Is(resInvalidWithRLS.FirstErr, ErrInvalidSpan) {
		t.Fatalf("mixed invalid+valid with RLS WriteResult = %+v, want Accepted=1 Rejected=1 Duplicates=0 FirstErr=ErrInvalidSpan", resInvalidWithRLS)
	}

	// 8. In-batch same-key collision across different tenants without a caller
	// principal (e.g. mixed-tenant IngestQueue flush) must fail with
	// ErrRLSDenied rather than skipping the second tenant's span as a duplicate.
	resMixedInBatch, errMixedInBatch := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-rls-mix-inbatch", SpanID: "sp-1", TenantID: "tenant-a", StartNs: now + 80, InputText: "tenant-a-mix"},
		{TraceID: "tr-rls-mix-inbatch", SpanID: "sp-1", TenantID: "tenant-b", StartNs: now + 81, InputText: "tenant-b-mix"},
	})
	if !errors.Is(errMixedInBatch, collections.ErrRLSDenied) {
		t.Fatalf("mixed-tenant in-batch collision err = %v, want ErrRLSDenied", errMixedInBatch)
	}
	if resMixedInBatch.Accepted != 0 || resMixedInBatch.Duplicates != 0 {
		t.Fatalf("mixed-tenant in-batch collision WriteResult = %+v, want Accepted=0 Duplicates=0", resMixedInBatch)
	}
	if _, ok, err := ts.GetSpan(ctxA, "tr-rls-mix-inbatch", "sp-1"); err != nil || ok {
		t.Fatalf("mixed-tenant in-batch span should not have been stored: ok=%v err=%v", ok, err)
	}
}

func BenchmarkWriteSpans_NoRepeats(b *testing.B) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(b.TempDir(), "traces-db"), TraceStoreOptions{
		DisableColumnar: true,
	})
	if err != nil {
		b.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	const batchSize = 64
	now := time.Now().UTC().UnixNano()
	batch := make([]SpanRecord, batchSize)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		traceID := fmt.Sprintf("bench-tr-%d", i)
		for j := 0; j < batchSize; j++ {
			batch[j] = SpanRecord{
				TraceID:    traceID,
				SpanID:     fmt.Sprintf("sp-%d", j),
				OpName:     "chat",
				Status:     "ok",
				StartNs:    now + int64(i*batchSize+j),
				DurationMs: 12,
				InputText:  "benchmark payload",
			}
		}
		res, err := ts.WriteSpans(ctx, batch)
		if err != nil {
			b.Fatalf("WriteSpans: %v", err)
		}
		if res.Accepted != batchSize || res.Duplicates != 0 {
			b.Fatalf("WriteResult = %+v, want Accepted=%d Duplicates=0", res, batchSize)
		}
	}
}
