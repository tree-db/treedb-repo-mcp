package traces_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

type xorTestCipher struct {
	key byte
}

func (c xorTestCipher) Encrypt(_ context.Context, aad, plaintext []byte) ([]byte, error) {
	out := make([]byte, len(plaintext))
	mask := c.key
	for _, b := range aad {
		mask ^= b
	}
	for i, b := range plaintext {
		out[i] = b ^ mask ^ byte(i)
	}
	return out, nil
}

func (c xorTestCipher) Decrypt(ctx context.Context, aad, ciphertext []byte) ([]byte, error) {
	return c.Encrypt(ctx, aad, ciphertext)
}

func TestTraceStore_WriteReopenAndIndexedLookup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	spans := []traces.SpanRecord{
		{
			TraceID:           "trace-001",
			SpanID:            "span-root",
			SessionID:         "sess-42",
			AgentID:           "agent-alpha",
			Client:            "agy",
			Host:              "host185",
			Repo:              "snissn/treedb-repo-mcp",
			OpName:            "invoke_agent",
			Provider:          "anthropic",
			Model:             "claude-sonnet-4-5",
			Status:            "ok",
			StartNs:           now.UnixNano(),
			DurationMs:        1250,
			InputTokens:       500,
			OutputTokens:      250,
			ReasoningTokens:   100,
			CacheReadTokens:   300,
			CacheCreateTokens: 50,
			CostUSD:           0.0123,
			TenantID:          "tenant-acme",
			ProjectID:         "proj-obs",
			OwnerID:           "user-mike",
			ACLGroups:         []string{"eng", "sec-audit"},
			Sensitivity:       "restricted",
			InputText:         "Explain TreeDB value-log garbage collection.",
			OutputText:        "TreeDB value-log GC scans live index pointers...",
			AttributesJSON:    `{"env":"prod","tier":1}`,
		},
		{
			TraceID:        "trace-001",
			SpanID:         "span-tool-1",
			ParentSpanID:   "span-root",
			SessionID:      "sess-42",
			AgentID:        "agent-alpha",
			Client:         "agy",
			Host:           "host185",
			Repo:           "snissn/treedb-repo-mcp",
			OpName:         "execute_tool",
			ToolName:       "search_code",
			Status:         "error",
			ErrorType:      "timeout",
			ErrorMessage:   "context deadline exceeded",
			StartNs:        now.Add(10 * time.Millisecond).UnixNano(),
			DurationMs:     45,
			ToolArgsJSON:   `{"query":"InspectStorageHygiene"}`,
			ToolResultText: `{"error":"timeout"}`,
		},
	}

	res, err := ts.WriteSpans(ctx, spans)
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if res.Accepted != 2 || res.Rejected != 0 {
		t.Fatalf("WriteResult = %+v, want Accepted=2 Rejected=0", res)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Fresh reopen durability check
	ts2, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("reopen TraceStore: %v", err)
	}
	defer ts2.Close()

	got, ok, err := ts2.GetSpan(ctx, "trace-001", "span-root")
	if err != nil || !ok {
		t.Fatalf("GetSpan(trace-001, span-root) = (%v, %v), want found", ok, err)
	}
	if got.TenantID != "tenant-acme" || got.ProjectID != "proj-obs" || got.OwnerID != "user-mike" ||
		got.Sensitivity != "restricted" || len(got.ACLGroups) != 2 || got.ACLGroups[0] != "eng" || got.ACLGroups[1] != "sec-audit" {
		t.Fatalf("Stage 0 RLS fields did not round-trip: %+v", got)
	}
	if got.InputTokens != 500 || got.OutputTokens != 250 || got.ReasoningTokens != 100 ||
		got.CacheReadTokens != 300 || got.CacheCreateTokens != 50 || got.CostUSD != 0.0123 {
		t.Fatalf("token/cost fields did not round-trip: %+v", got)
	}
	if got.InputText != spans[0].InputText || got.OutputText != spans[0].OutputText || got.AttributesJSON != spans[0].AttributesJSON {
		t.Fatalf("payload fields did not round-trip: %+v", got)
	}

	listed, err := ts2.ListByTraceID(ctx, "trace-001")
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("ListByTraceID len = %d, want 2", len(listed))
	}

	// Verify storage hygiene snapshot works on live TraceStore
	hyg := ts2.InspectStorageHygiene(ctx)
	if hyg.TotalBytes <= 0 || hyg.DBDir == "" {
		t.Fatalf("InspectStorageHygiene returned empty snapshot: %+v", hyg)
	}
}

func TestTraceStore_MixedBatchValidationContract(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC().UnixNano()

	// Mixed batch: 1 valid, 2 invalid -> Accepted=1, Rejected=2, err==nil, FirstErr!=nil
	mixed := []traces.SpanRecord{
		{TraceID: "", SpanID: "s-no-trace", StartNs: now},
		{TraceID: "t-valid", SpanID: "s-valid", StartNs: now, InputText: "hello"},
		{TraceID: "t-no-span", SpanID: "", StartNs: now},
	}
	res, err := ts.WriteSpans(ctx, mixed)
	if err != nil {
		t.Fatalf("mixed batch err = %v, want nil when Accepted > 0", err)
	}
	if res.Accepted != 1 || res.Rejected != 2 || !errors.Is(res.FirstErr, traces.ErrInvalidSpan) {
		t.Fatalf("mixed WriteResult = %+v, want Accepted=1 Rejected=2 FirstErr=ErrInvalidSpan", res)
	}
	got, ok, err := ts.GetSpan(ctx, "t-valid", "s-valid")
	if err != nil || !ok || got.InputText != "hello" {
		t.Fatalf("expected valid span persisted in mixed batch, got ok=%v err=%v rec=%+v", ok, err, got)
	}

	// All-invalid batch: Accepted=0, Rejected=2 -> returns ErrInvalidSpan
	allBad := []traces.SpanRecord{
		{TraceID: "", SpanID: "s1"},
		{TraceID: "t1", SpanID: "   "},
	}
	res2, err2 := ts.WriteSpans(ctx, allBad)
	if !errors.Is(err2, traces.ErrInvalidSpan) {
		t.Fatalf("all-invalid batch err = %v, want ErrInvalidSpan", err2)
	}
	if res2.Accepted != 0 || res2.Rejected != 2 {
		t.Fatalf("all-invalid WriteResult = %+v, want Accepted=0 Rejected=2", res2)
	}
}

func TestTraceStore_PayloadCipherRoundTripAndNilFastPath(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().UnixNano()

	// 1. nil cipher fast path: PayloadEncAlg & PayloadKeyID remain empty
	plainDir := filepath.Join(t.TempDir(), "plain-traces")
	plainStore, err := traces.OpenTraceStore(plainDir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore(plain): %v", err)
	}
	_, err = plainStore.WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:   "t-plain",
		SpanID:    "s-plain",
		StartNs:   now,
		InputText: "plaintext prompt content",
	}})
	if err != nil {
		t.Fatalf("plain WriteSpans: %v", err)
	}
	plainGot, ok, err := plainStore.GetSpan(ctx, "t-plain", "s-plain")
	if err != nil || !ok {
		t.Fatalf("plain GetSpan: ok=%v err=%v", ok, err)
	}
	if plainGot.PayloadEncAlg != "" || plainGot.PayloadKeyID != "" {
		t.Fatalf("nil cipher fast path unexpectedly set enc metadata: alg=%q key=%q", plainGot.PayloadEncAlg, plainGot.PayloadKeyID)
	}
	if plainGot.InputText != "plaintext prompt content" {
		t.Fatalf("plain InputText = %q", plainGot.InputText)
	}
	_ = plainStore.Close()

	// 2. Non-nil mock PayloadCipher: encrypted on disk, decrypted on read
	encDir := filepath.Join(t.TempDir(), "enc-traces")
	cipher := xorTestCipher{key: 0x5A}
	encStore, err := traces.OpenTraceStore(encDir, traces.TraceStoreOptions{
		PayloadCipher: cipher,
		PayloadEncAlg: "xor-test-v1",
		PayloadKeyID:  "kms-key-2026",
	})
	if err != nil {
		t.Fatalf("OpenTraceStore(enc): %v", err)
	}
	sentinel := "ULTRA_SENSITIVE_PROMPT_PAYLOAD_987654321"
	_, err = encStore.WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:        "t-enc",
		SpanID:         "s-enc",
		StartNs:        now,
		InputText:      sentinel,
		OutputText:     "encrypted output " + sentinel,
		ToolArgsJSON:   `{"arg":"` + sentinel + `"}`,
		ToolResultText: "result " + sentinel,
		ErrorMessage:   "err " + sentinel,
		AttributesJSON: `{"attr":"` + sentinel + `"}`,
	}})
	if err != nil {
		t.Fatalf("enc WriteSpans: %v", err)
	}
	if err := encStore.Close(); err != nil {
		t.Fatalf("enc Close: %v", err)
	}

	// Verify plaintext sentinel does NOT appear anywhere on disk
	assertNoSubstringOnDisk(t, encDir, []byte(sentinel))

	// Reopen with same cipher and verify full round-trip decryption
	encStore2, err := traces.OpenTraceStore(encDir, traces.TraceStoreOptions{
		PayloadCipher: cipher,
		PayloadEncAlg: "xor-test-v1",
		PayloadKeyID:  "kms-key-2026",
	})
	if err != nil {
		t.Fatalf("reopen enc store: %v", err)
	}
	defer encStore2.Close()

	decGot, ok, err := encStore2.GetSpan(ctx, "t-enc", "s-enc")
	if err != nil || !ok {
		t.Fatalf("enc GetSpan: ok=%v err=%v", ok, err)
	}
	if decGot.PayloadEncAlg != "xor-test-v1" || decGot.PayloadKeyID != "kms-key-2026" {
		t.Fatalf("enc metadata = (%q, %q), want (xor-test-v1, kms-key-2026)", decGot.PayloadEncAlg, decGot.PayloadKeyID)
	}
	if decGot.InputText != sentinel || !strings.Contains(decGot.OutputText, sentinel) ||
		!strings.Contains(decGot.ToolArgsJSON, sentinel) || !strings.Contains(decGot.ToolResultText, sentinel) ||
		!strings.Contains(decGot.ErrorMessage, sentinel) || !strings.Contains(decGot.AttributesJSON, sentinel) {
		t.Fatalf("decrypted payload mismatch: %+v", decGot)
	}
}

func TestTraceStore_SecretRedactionAndTruncation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{
		MaxPayloadBytes: 1024,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}

	ctx := context.Background()
	rawToken := "ghp_99887766554433221100aabbccddeeff001122"
	longPrompt := strings.Repeat("A", 300) + " secret=" + rawToken + " " + strings.Repeat("B", 300)
	oversized := strings.Repeat("X", 2048)

	res, err := ts.WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:    "t-sec",
		SpanID:     "s-sec",
		StartNs:    time.Now().UTC().UnixNano(),
		InputText:  longPrompt,
		OutputText: oversized,
	}})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if res.Accepted != 1 || res.Redacted != 1 {
		t.Fatalf("WriteResult = %+v, want Accepted=1 Redacted=1", res)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Assert zero raw secret bytes anywhere on disk in traces-db
	assertNoSubstringOnDisk(t, dir, []byte(rawToken))

	ts2, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{MaxPayloadBytes: 1024})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer ts2.Close()

	got, ok, err := ts2.GetSpan(ctx, "t-sec", "s-sec")
	if err != nil || !ok {
		t.Fatalf("GetSpan: ok=%v err=%v", ok, err)
	}
	if strings.Contains(got.InputText, rawToken) {
		t.Fatalf("raw token leaked into InputText")
	}
	if !strings.Contains(got.InputText, "[REDACTED]") || !strings.Contains(got.InputText, strings.Repeat("A", 300)) || !strings.Contains(got.InputText, strings.Repeat("B", 300)) {
		t.Fatalf("InputText redaction altered surrounding long prompt: %q", got.InputText)
	}
	if !got.PayloadTruncated {
		t.Fatalf("expected PayloadTruncated=true for oversized OutputText")
	}
	if !strings.HasSuffix(got.OutputText, "...[truncated]") || len(got.OutputText) > 1024 {
		t.Fatalf("OutputText truncation invalid: len=%d suffix=%q", len(got.OutputText), got.OutputText[max(0, len(got.OutputText)-20):])
	}
}

func TestTraceStore_TwoTierTTLPruneAndReclaim(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	bigPayload := strings.Repeat("prompt-body-data-0123456789abcdef-", 200) // ~6.8 KiB

	var batch []traces.SpanRecord
	// 1. Fresh spans (age 1d): untouched
	for i := 0; i < 10; i++ {
		batch = append(batch, traces.SpanRecord{
			TraceID:      "t-fresh",
			SpanID:       fmt.Sprintf("s-fresh-%02d", i),
			StartNs:      now.Add(-24 * time.Hour).UnixNano(),
			Model:        "claude-sonnet-4-5",
			InputTokens:  100,
			OutputTokens: 50,
			CostUSD:      0.01,
			InputText:    bigPayload,
			OutputText:   bigPayload,
		})
	}
	// 2. Mid-age spans (age 20d > 14d, < 90d): Tier-1 strips payload, keeps metadata
	for i := 0; i < 20; i++ {
		batch = append(batch, traces.SpanRecord{
			TraceID:        "t-mid",
			SpanID:         fmt.Sprintf("s-mid-%02d", i),
			StartNs:        now.Add(-20 * 24 * time.Hour).UnixNano(),
			Model:          "claude-sonnet-4-5",
			Status:         "error",
			ErrorType:      "timeout",
			ErrorMessage:   "stack trace: " + bigPayload,
			InputTokens:    200,
			OutputTokens:   80,
			CostUSD:        0.02,
			InputText:      bigPayload,
			OutputText:     bigPayload,
			ToolArgsJSON:   `{"k":"` + bigPayload + `"}`,
			ToolResultText: bigPayload,
			AttributesJSON: `{"a":"` + bigPayload + `"}`,
		})
	}
	// 3. Expired spans (age 100d > 90d): Tier-2 deletes entirely
	for i := 0; i < 30; i++ {
		batch = append(batch, traces.SpanRecord{
			TraceID:      "t-old",
			SpanID:       fmt.Sprintf("s-old-%02d", i),
			StartNs:      now.Add(-100 * 24 * time.Hour).UnixNano(),
			Model:        "claude-sonnet-4-5",
			InputTokens:  300,
			OutputTokens: 90,
			InputText:    bigPayload,
			OutputText:   bigPayload,
		})
	}

	if _, err := ts.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if err := ts.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pr.StrippedPayloads != 20 || pr.DeletedSpans != 30 {
		t.Fatalf("PruneResult = %+v, want StrippedPayloads=20 DeletedSpans=30", pr)
	}

	// Fresh span still has payload
	fresh, ok, err := ts.GetSpan(ctx, "t-fresh", "s-fresh-00")
	if err != nil || !ok || fresh.InputText != bigPayload {
		t.Fatalf("fresh span altered: ok=%v err=%v len=%d", ok, err, len(fresh.InputText))
	}

	// Mid-age span has stripped payloads but preserved metadata/tokens/cost
	mid, ok, err := ts.GetSpan(ctx, "t-mid", "s-mid-00")
	if err != nil || !ok {
		t.Fatalf("mid span missing after Tier-1 prune: ok=%v err=%v", ok, err)
	}
	if mid.InputText != "" || mid.OutputText != "" || mid.ToolArgsJSON != "" || mid.ToolResultText != "" || mid.ErrorMessage != "" || mid.AttributesJSON != "" {
		t.Fatalf("mid span payloads not stripped: %+v", mid)
	}
	if !mid.PayloadStripped {
		t.Fatalf("expected mid.PayloadStripped=true after Tier-1 prune")
	}
	if mid.InputTokens != 200 || mid.OutputTokens != 80 || mid.CostUSD != 0.02 || mid.Model != "claude-sonnet-4-5" || mid.ErrorType != "timeout" {
		t.Fatalf("mid span metadata not preserved: %+v", mid)
	}

	// Old span deleted
	_, ok, err = ts.GetSpan(ctx, "t-old", "s-old-00")
	if err != nil || ok {
		t.Fatalf("old span still exists after Tier-2 prune: ok=%v err=%v", ok, err)
	}

	// Second prune at same timestamp should be idempotent (0 stripped, 0 deleted)
	pr2, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune(2): %v", err)
	}
	if pr2.StrippedPayloads != 0 || pr2.DeletedSpans != 0 {
		t.Fatalf("second Prune = %+v, want 0/0", pr2)
	}

	// CompactIfNeeded runs cleanly
	if _, err := ts.CompactIfNeeded(ctx); err != nil {
		t.Fatalf("CompactIfNeeded: %v", err)
	}
}

func TestTraceStore_ConcurrentRace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC().UnixNano()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		worker := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				tid := fmt.Sprintf("trace-%d-%d", worker, i)
				sid := fmt.Sprintf("span-%d-%d", worker, i)
				_, err := ts.WriteSpans(ctx, []traces.SpanRecord{{
					TraceID:   tid,
					SpanID:    sid,
					AgentID:   fmt.Sprintf("agent-%d", worker),
					Model:     "claude-sonnet-4-5",
					Status:    "ok",
					StartNs:   now + int64(i),
					InputText: "concurrent prompt payload",
				}})
				if err != nil {
					t.Errorf("WriteSpans: %v", err)
					return
				}
				if _, ok, err := ts.GetSpan(ctx, tid, sid); err != nil || !ok {
					t.Errorf("GetSpan(%s,%s): ok=%v err=%v", tid, sid, ok, err)
					return
				}
				if _, err := ts.ListByTraceID(ctx, tid); err != nil {
					t.Errorf("ListByTraceID(%s): %v", tid, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestTraceStore_10kScaleMemoryAndDiskFootprint(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 10k scale footprint test in -short mode")
	}
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	payload4KiB := strings.Repeat("The quick brown fox jumps over the lazy dog in TreeDB trace storage. ", 60) // ~4.1 KiB

	runtime.GC()
	var mBefore runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	var peakMu sync.Mutex
	var peakHeapAlloc, peakHeapInuse uint64
	samplePeak := func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		peakMu.Lock()
		if m.HeapAlloc > peakHeapAlloc {
			peakHeapAlloc = m.HeapAlloc
		}
		if m.HeapInuse > peakHeapInuse {
			peakHeapInuse = m.HeapInuse
		}
		peakMu.Unlock()
	}

	const totalSpans = 10_000
	const batchSize = 250
	batch := make([]traces.SpanRecord, batchSize)
	for off := 0; off < totalSpans; off += batchSize {
		for j := 0; j < batchSize; j++ {
			idx := off + j
			age := 24 * time.Hour // fresh (30%)
			if idx >= 3000 && idx < 6500 {
				age = 20 * 24 * time.Hour // Tier-1 strip (35%)
			} else if idx >= 6500 {
				age = 100 * 24 * time.Hour // Tier-2 delete (35%)
			}
			batch[j] = traces.SpanRecord{
				TraceID:      fmt.Sprintf("trace-%05d", idx/4),
				SpanID:       fmt.Sprintf("span-%05d", idx),
				SessionID:    fmt.Sprintf("sess-%03d", idx%100),
				AgentID:      fmt.Sprintf("agent-%02d", idx%16),
				Client:       "agy",
				Repo:         "snissn/treedb-repo-mcp",
				OpName:       "chat",
				Provider:     "anthropic",
				Model:        "claude-sonnet-4-5",
				Status:       "ok",
				StartNs:      now.Add(-age).UnixNano(),
				DurationMs:   int64(50 + idx%500),
				InputTokens:  512,
				OutputTokens: 256,
				CostUSD:      0.004,
				InputText:    payload4KiB,
				OutputText:   payload4KiB[:1024],
			}
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("WriteSpans(off=%d): %v", off, err)
		}
		samplePeak()
	}
	if err := ts.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}
	samplePeak()

	beforeDisk := ts.InspectStorageHygiene(ctx)

	// Sample peak heap continuously through Prune and CompactIfNeeded before forced GC.
	stopSampler := make(chan struct{})
	var samplerWG sync.WaitGroup
	samplerWG.Add(1)
	go func() {
		defer samplerWG.Done()
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSampler:
				return
			case <-ticker.C:
				samplePeak()
			}
		}
	}()

	pr, err := ts.Prune(ctx, now)
	samplePeak()
	if err != nil {
		close(stopSampler)
		samplerWG.Wait()
		t.Fatalf("Prune: %v", err)
	}
	cs, err := ts.CompactIfNeeded(ctx)
	samplePeak()
	close(stopSampler)
	samplerWG.Wait()
	if err != nil {
		t.Fatalf("CompactIfNeeded: %v", err)
	}
	afterDisk := ts.InspectStorageHygiene(ctx)

	runtime.GC()
	var mAfter runtime.MemStats
	runtime.ReadMemStats(&mAfter)

	t.Logf("10k-span ingest+prune+compact: beforeDisk=%d B (%.1f B/span, idx=%d leaf=%d vlog=%d) afterDisk=%d B reclaimed=%d B (compactReclaimed=%d B, stripped=%d deleted=%d) heapBefore=%d MiB peakHeapAlloc=%d MiB peakHeapInuse=%d MiB retainedHeapAfterGC=%d MiB",
		beforeDisk.TotalBytes, float64(beforeDisk.TotalBytes)/float64(totalSpans),
		beforeDisk.IndexDBBytes, beforeDisk.LeafLogBytes, beforeDisk.ValueLogBytes,
		afterDisk.TotalBytes, beforeDisk.TotalBytes-afterDisk.TotalBytes, cs.ReclaimedBytes,
		pr.StrippedPayloads, pr.DeletedSpans,
		mBefore.HeapAlloc>>20, peakHeapAlloc>>20, peakHeapInuse>>20, mAfter.HeapAlloc>>20,
	)
	if pr.StrippedPayloads != 3500 || pr.DeletedSpans != 3500 {
		t.Fatalf("Prune = %+v, want stripped=3500 deleted=3500", pr)
	}
	if afterDisk.TotalBytes >= beforeDisk.TotalBytes {
		t.Fatalf("expected disk shrink after Tier-1+Tier-2 prune+compact: before=%d after=%d", beforeDisk.TotalBytes, afterDisk.TotalBytes)
	}
}

func BenchmarkTraceStoreWriteSpans(b *testing.B) {
	payload4KiB := strings.Repeat("Benchmark LLM trace prompt content for TreeDB value-log storage. ", 64) // ~4.1 KiB
	for _, batchSize := range []int{1, 64, 512} {
		b.Run(fmt.Sprintf("batch_%d", batchSize), func(b *testing.B) {
			dir := filepath.Join(b.TempDir(), "traces-db")
			ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
			if err != nil {
				b.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			ctx := context.Background()
			now := time.Now().UTC().UnixNano()
			batch := make([]traces.SpanRecord, batchSize)

			b.ReportAllocs()
			b.ResetTimer()
			var seq int64
			for i := 0; i < b.N; i++ {
				for j := 0; j < batchSize; j++ {
					seq++
					batch[j] = traces.SpanRecord{
						TraceID:      fmt.Sprintf("trace-%08d", seq/4),
						SpanID:       fmt.Sprintf("span-%08d", seq),
						SessionID:    "sess-bench",
						AgentID:      "agent-bench",
						Client:       "agy",
						Repo:         "snissn/treedb-repo-mcp",
						OpName:       "chat",
						Provider:     "anthropic",
						Model:        "claude-sonnet-4-5",
						Status:       "ok",
						StartNs:      now + seq,
						DurationMs:   120,
						InputTokens:  512,
						OutputTokens: 256,
						CostUSD:      0.004,
						InputText:    payload4KiB,
					}
				}
				if _, err := ts.WriteSpans(ctx, batch); err != nil {
					b.Fatalf("WriteSpans: %v", err)
				}
			}
			b.StopTimer()
			elapsed := b.Elapsed().Seconds()
			if elapsed > 0 {
				b.ReportMetric(float64(seq)/elapsed, "spans/sec")
			}
			if err := ts.SyncDurable(); err != nil {
				b.Fatalf("SyncDurable: %v", err)
			}
			hyg := ts.InspectStorageHygiene(ctx)
			if seq > 0 {
				b.ReportMetric(float64(hyg.TotalBytes)/float64(seq), "disk_B/span")
			}
		})
	}
}

func assertNoSubstringOnDisk(t *testing.T, root string, needle []byte) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, needle) {
			t.Fatalf("found forbidden raw bytes %q on disk in %s", string(needle), path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

func TestTraceStore_SpanKeyNoCollision(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC().UnixNano()
	pairs := []struct {
		traceID string
		spanID  string
		body    string
	}{
		{"a/b", "c", "slash-trace-ab-span-c"},
		{"a", "b/c", "slash-trace-a-span-bc"},
		{"a:b", "c", "colon-trace-ab-span-c"},
		{"a", "b:c", "colon-trace-a-span-bc"},
	}
	records := make([]traces.SpanRecord, 0, len(pairs))
	for i, p := range pairs {
		records = append(records, traces.SpanRecord{
			TraceID:   p.traceID,
			SpanID:    p.spanID,
			StartNs:   now + int64(i),
			InputText: p.body,
		})
	}
	res, err := ts.WriteSpans(ctx, records)
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if res.Accepted != len(pairs) {
		t.Fatalf("Accepted = %d, want %d", res.Accepted, len(pairs))
	}

	for _, p := range pairs {
		got, ok, err := ts.GetSpan(ctx, p.traceID, p.spanID)
		if err != nil || !ok {
			t.Fatalf("GetSpan(%q, %q): ok=%v err=%v", p.traceID, p.spanID, ok, err)
		}
		if got.TraceID != p.traceID || got.SpanID != p.spanID || got.InputText != p.body {
			t.Fatalf("GetSpan(%q, %q) collision: got (%q, %q, %q)", p.traceID, p.spanID, got.TraceID, got.SpanID, got.InputText)
		}
	}
}

type recordingAADCipher struct {
	mu          sync.Mutex
	encryptAADs []string
	decryptAADs []string
	inner       xorTestCipher
}

func (c *recordingAADCipher) Encrypt(ctx context.Context, aad, plaintext []byte) ([]byte, error) {
	c.mu.Lock()
	c.encryptAADs = append(c.encryptAADs, string(aad))
	c.mu.Unlock()
	return c.inner.Encrypt(ctx, aad, plaintext)
}

func (c *recordingAADCipher) Decrypt(ctx context.Context, aad, ciphertext []byte) ([]byte, error) {
	c.mu.Lock()
	c.decryptAADs = append(c.decryptAADs, string(aad))
	c.mu.Unlock()
	return c.inner.Decrypt(ctx, aad, ciphertext)
}

func TestTraceStore_PayloadAADUnambiguous(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	cipher := &recordingAADCipher{inner: xorTestCipher{key: 0x3C}}
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{
		PayloadCipher: cipher,
		PayloadEncAlg: "xor-rec-v1",
		PayloadKeyID:  "key-1",
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC().UnixNano()
	_, err = ts.WriteSpans(ctx, []traces.SpanRecord{
		{TraceID: "a:b", SpanID: "c", StartNs: now, InputText: "payload-1"},
		{TraceID: "a", SpanID: "b:c", StartNs: now + 1, InputText: "payload-2"},
	})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if len(cipher.encryptAADs) != 2 {
		t.Fatalf("encryptAADs = %v, want 2 entries", cipher.encryptAADs)
	}
	if cipher.encryptAADs[0] == cipher.encryptAADs[1] {
		t.Fatalf("ambiguous AAD collision between (a:b, c) and (a, b:c): both produced %q", cipher.encryptAADs[0])
	}

	got1, ok, err := ts.GetSpan(ctx, "a:b", "c")
	if err != nil || !ok || got1.InputText != "payload-1" {
		t.Fatalf("GetSpan(a:b, c) = (%+v, %v, %v)", got1, ok, err)
	}
	got2, ok, err := ts.GetSpan(ctx, "a", "b:c")
	if err != nil || !ok || got2.InputText != "payload-2" {
		t.Fatalf("GetSpan(a, b:c) = (%+v, %v, %v)", got2, ok, err)
	}
	if len(cipher.decryptAADs) != 2 || cipher.decryptAADs[0] != cipher.encryptAADs[0] || cipher.decryptAADs[1] != cipher.encryptAADs[1] {
		t.Fatalf("decryptAADs=%v did not match encryptAADs=%v", cipher.decryptAADs, cipher.encryptAADs)
	}
}

func TestTraceStore_EncryptionMetadataConsistency(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().UnixNano()

	// 1. Plaintext store must clear caller-supplied PayloadEncAlg/PayloadKeyID
	// so reads never fail expecting a cipher.
	plainDir := filepath.Join(t.TempDir(), "plain-meta")
	plainStore, err := traces.OpenTraceStore(plainDir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore(plain): %v", err)
	}
	defer plainStore.Close()

	_, err = plainStore.WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:       "t-spoof",
		SpanID:        "s-spoof",
		StartNs:       now,
		PayloadEncAlg: "aead",
		PayloadKeyID:  "caller-spoof-key",
		InputText:     "plaintext content",
	}})
	if err != nil {
		t.Fatalf("WriteSpans(plain): %v", err)
	}
	gotPlain, ok, err := plainStore.GetSpan(ctx, "t-spoof", "s-spoof")
	if err != nil || !ok {
		t.Fatalf("GetSpan(plain) failed despite nil cipher: ok=%v err=%v", ok, err)
	}
	if gotPlain.PayloadEncAlg != "" || gotPlain.PayloadKeyID != "" {
		t.Fatalf("plaintext write retained encryption metadata: alg=%q key=%q", gotPlain.PayloadEncAlg, gotPlain.PayloadKeyID)
	}
	if gotPlain.InputText != "plaintext content" {
		t.Fatalf("plaintext InputText = %q", gotPlain.InputText)
	}

	// 2. Encrypted store sets encryption metadata only when payload fields are
	// actually encrypted, and clears stale caller metadata when no payload exists.
	encDir := filepath.Join(t.TempDir(), "enc-meta")
	encStore, err := traces.OpenTraceStore(encDir, traces.TraceStoreOptions{
		PayloadCipher: xorTestCipher{key: 0x42},
		PayloadEncAlg: "xor-v1",
		PayloadKeyID:  "kms-1",
	})
	if err != nil {
		t.Fatalf("OpenTraceStore(enc): %v", err)
	}
	defer encStore.Close()

	_, err = encStore.WriteSpans(ctx, []traces.SpanRecord{
		{
			TraceID:       "t-enc-empty",
			SpanID:        "s-empty",
			StartNs:       now,
			PayloadEncAlg: "caller-spoof",
			PayloadKeyID:  "caller-key",
		},
		{
			TraceID:   "t-enc-full",
			SpanID:    "s-full",
			StartNs:   now + 1,
			InputText: "secret prompt",
		},
	})
	if err != nil {
		t.Fatalf("WriteSpans(enc): %v", err)
	}
	gotEmpty, ok, err := encStore.GetSpan(ctx, "t-enc-empty", "s-empty")
	if err != nil || !ok {
		t.Fatalf("GetSpan(empty): ok=%v err=%v", ok, err)
	}
	if gotEmpty.PayloadEncAlg != "" || gotEmpty.PayloadKeyID != "" {
		t.Fatalf("empty-payload span unexpectedly recorded enc metadata: alg=%q key=%q", gotEmpty.PayloadEncAlg, gotEmpty.PayloadKeyID)
	}
	gotFull, ok, err := encStore.GetSpan(ctx, "t-enc-full", "s-full")
	if err != nil || !ok {
		t.Fatalf("GetSpan(full): ok=%v err=%v", ok, err)
	}
	if gotFull.PayloadEncAlg != "xor-v1" || gotFull.PayloadKeyID != "kms-1" || gotFull.InputText != "secret prompt" {
		t.Fatalf("encrypted span mismatch: %+v", gotFull)
	}
}

func TestTraceStore_CallerPayloadStrippedCannotBypassTier1(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{
		RawPayloadTTL: 14 * 24 * time.Hour,
		MetadataTTL:   90 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	now := time.Now().UTC()
	_, err = ts.WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:         "t-bypass",
		SpanID:          "s-bypass",
		StartNs:         now.Add(-20 * 24 * time.Hour).UnixNano(),
		PayloadStripped: true,
		InputText:       "must still be stripped",
		ErrorMessage:    "verbose error dump",
		ErrorType:       "rate_limit",
	}})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	before, ok, err := ts.GetSpan(ctx, "t-bypass", "s-bypass")
	if err != nil || !ok {
		t.Fatalf("GetSpan(before): ok=%v err=%v", ok, err)
	}
	if before.PayloadStripped {
		t.Fatalf("expected PayloadStripped cleared on fresh write with non-empty payload")
	}

	pr, err := ts.Prune(ctx, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pr.StrippedPayloads != 1 {
		t.Fatalf("StrippedPayloads = %d, want 1", pr.StrippedPayloads)
	}
	after, ok, err := ts.GetSpan(ctx, "t-bypass", "s-bypass")
	if err != nil || !ok {
		t.Fatalf("GetSpan(after): ok=%v err=%v", ok, err)
	}
	if !after.PayloadStripped || after.InputText != "" || after.ErrorMessage != "" || after.ErrorType != "rate_limit" {
		t.Fatalf("unexpected span after Tier-1 prune: %+v", after)
	}
}

func TestOpenTraceStore_RetentionTierValidation(t *testing.T) {
	cases := []struct {
		name string
		opts traces.TraceStoreOptions
	}{
		{
			name: "equal_explicit",
			opts: traces.TraceStoreOptions{
				RawPayloadTTL: 30 * 24 * time.Hour,
				MetadataTTL:   30 * 24 * time.Hour,
			},
		},
		{
			name: "inverted_explicit",
			opts: traces.TraceStoreOptions{
				RawPayloadTTL: 60 * 24 * time.Hour,
				MetadataTTL:   30 * 24 * time.Hour,
			},
		},
		{
			name: "default_raw_exceeds_explicit_metadata",
			opts: traces.TraceStoreOptions{
				MetadataTTL: 7 * 24 * time.Hour,
			},
		},
		{
			name: "explicit_raw_equals_default_metadata",
			opts: traces.TraceStoreOptions{
				RawPayloadTTL: traces.DefaultMetadataTTL,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), tc.opts)
			if err == nil {
				_ = ts.Close()
				t.Fatalf("expected retention validation error for %+v", tc.opts)
			}
			if !strings.Contains(err.Error(), "RawPayloadTTL") || !strings.Contains(err.Error(), "MetadataTTL") {
				t.Fatalf("expected clear retention error mentioning RawPayloadTTL and MetadataTTL, got: %v", err)
			}
		})
	}
}

func TestTraceStore_InspectStorageHygienePreservesScanError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	snap := ts.InspectStorageHygiene(canceledCtx)
	if snap.ScanError == "" {
		t.Fatalf("expected ScanError to be populated on canceled directory scan, got %+v", snap)
	}
}

func TestTraceStore_ConcurrentWriteSpans(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	const (
		workers       = 8
		batchesPerWkr = 12
		spansPerBatch = 4
	)
	now := time.Now().UTC().Truncate(time.Millisecond)
	var wg sync.WaitGroup
	errCh := make(chan error, workers*batchesPerWkr)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for b := 0; b < batchesPerWkr; b++ {
				batch := make([]traces.SpanRecord, 0, spansPerBatch)
				for s := 0; s < spansPerBatch; s++ {
					batch = append(batch, traces.SpanRecord{
						TraceID:    fmt.Sprintf("trace-w%d-b%d", worker, b),
						SpanID:     fmt.Sprintf("span-%d", s),
						SessionID:  fmt.Sprintf("sess-%d", worker),
						AgentID:    fmt.Sprintf("agent-%d", worker),
						Client:     "agy",
						OpName:     "execute_tool",
						ToolName:   "search_code",
						Status:     "ok",
						StartNs:    now.Add(time.Duration(worker*1000+b*10+s) * time.Microsecond).UnixNano(),
						DurationMs: 5,
					})
				}
				res, err := ts.WriteSpans(context.Background(), batch)
				if err != nil {
					errCh <- fmt.Errorf("worker %d batch %d: %w", worker, b, err)
					return
				}
				if res.Accepted != spansPerBatch {
					errCh <- fmt.Errorf("worker %d batch %d: accepted=%d want=%d", worker, b, res.Accepted, spansPerBatch)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestTraceStore_ConcurrentWriteSpansCompactAndQueries_ZeroErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Millisecond)

	// Seed an initial batch so queries and rollups always see data immediately.
	seed := make([]traces.SpanRecord, 0, 32)
	for i := 0; i < 32; i++ {
		seed = append(seed, traces.SpanRecord{
			TraceID:      fmt.Sprintf("trace-seed-%02d", i%8),
			SpanID:       fmt.Sprintf("span-seed-%02d", i),
			SessionID:    "sess-seed",
			AgentID:      "agent-seed",
			Client:       "agy",
			Repo:         "snissn/treedb-repo-mcp",
			OpName:       "execute_tool",
			ToolName:     "search_code",
			Status:       "ok",
			StartNs:      base.Add(time.Duration(i) * time.Millisecond).UnixNano(),
			DurationMs:   12,
			InputTokens:  100,
			OutputTokens: 50,
		})
	}
	if _, err := ts.WriteSpans(ctx, seed); err != nil {
		t.Fatalf("seed WriteSpans: %v", err)
	}
	if err := ts.SyncDurable(); err != nil {
		t.Fatalf("seed SyncDurable: %v", err)
	}

	queue := traces.NewIngestQueue(ts, traces.IngestQueueOptions{
		Capacity:      2048,
		BatchSize:     16,
		FlushInterval: 5 * time.Millisecond,
	})

	const (
		directWriters = 4
		queueWriters  = 2
		queryWorkers  = 2
		batchesPerWkr = 16
		spansPerBatch = 4
	)
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	reportErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	stopCompactor := make(chan struct{})
	var compactorWG sync.WaitGroup
	compactorWG.Add(1)
	go func() {
		defer compactorWG.Done()
		for {
			select {
			case <-stopCompactor:
				return
			default:
				if _, err := ts.CompactIfNeeded(ctx); err != nil {
					reportErr(fmt.Errorf("CompactIfNeeded: %w", err))
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()

	// Direct WriteSpans goroutines.
	for w := 0; w < directWriters; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for b := 0; b < batchesPerWkr; b++ {
				batch := make([]traces.SpanRecord, 0, spansPerBatch)
				for s := 0; s < spansPerBatch; s++ {
					batch = append(batch, traces.SpanRecord{
						TraceID:      fmt.Sprintf("trace-dw%d-b%d", worker, b),
						SpanID:       fmt.Sprintf("span-%d", s),
						SessionID:    fmt.Sprintf("sess-dw-%d", worker),
						AgentID:      fmt.Sprintf("agent-dw-%d", worker),
						Client:       "agy",
						Repo:         "snissn/treedb-repo-mcp",
						OpName:       "execute_tool",
						ToolName:     "search_code",
						Status:       "ok",
						StartNs:      base.Add(time.Duration(1000+worker*1000+b*10+s) * time.Microsecond).UnixNano(),
						DurationMs:   7,
						InputTokens:  10,
						OutputTokens: 5,
					})
				}
				res, err := ts.WriteSpans(ctx, batch)
				if err != nil {
					reportErr(fmt.Errorf("direct writer %d batch %d: %w", worker, b, err))
					return
				}
				if res.Accepted != spansPerBatch {
					reportErr(fmt.Errorf("direct writer %d batch %d: accepted=%d want=%d", worker, b, res.Accepted, spansPerBatch))
					return
				}
			}
		}(w)
	}

	// Async IngestQueue producer goroutines.
	for w := 0; w < queueWriters; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for b := 0; b < batchesPerWkr; b++ {
				batch := make([]traces.SpanRecord, 0, spansPerBatch)
				for s := 0; s < spansPerBatch; s++ {
					batch = append(batch, traces.SpanRecord{
						TraceID:      fmt.Sprintf("trace-qw%d-b%d", worker, b),
						SpanID:       fmt.Sprintf("span-%d", s),
						SessionID:    fmt.Sprintf("sess-qw-%d", worker),
						AgentID:      fmt.Sprintf("agent-qw-%d", worker),
						Client:       "agy",
						Repo:         "snissn/treedb-repo-mcp",
						OpName:       "execute_tool",
						ToolName:     "find_symbol",
						Status:       "ok",
						StartNs:      base.Add(time.Duration(50000+worker*1000+b*10+s) * time.Microsecond).UnixNano(),
						DurationMs:   9,
						InputTokens:  20,
						OutputTokens: 8,
					})
				}
				if _, _, err := queue.Enqueue(batch); err != nil {
					reportErr(fmt.Errorf("queue writer %d batch %d: %w", worker, b, err))
					return
				}
				time.Sleep(time.Millisecond)
			}
		}(w)
	}

	// Concurrent query & rollup reader goroutines.
	for r := 0; r < queryWorkers; r++ {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := ts.ListTraces(ctx, traces.ListTracesQuery{Limit: 10}); err != nil {
					reportErr(fmt.Errorf("reader %d ListTraces iter %d: %w", reader, i, err))
					return
				}
				if _, err := ts.ComputeRollups(ctx, traces.RollupQuery{
					SinceNs: base.Add(-time.Hour).UnixNano(),
					UntilNs: base.Add(time.Hour).UnixNano(),
				}); err != nil {
					reportErr(fmt.Errorf("reader %d ComputeRollups iter %d: %w", reader, i, err))
					return
				}
				if _, _, err := ts.GetSpan(ctx, "trace-seed-00", "span-seed-00"); err != nil {
					reportErr(fmt.Errorf("reader %d GetSpan iter %d: %w", reader, i, err))
					return
				}
			}
		}(r)
	}

	wg.Wait()
	if err := queue.Shutdown(ctx); err != nil {
		reportErr(fmt.Errorf("queue Shutdown: %w", err))
	}
	close(stopCompactor)
	compactorWG.Wait()

	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	qStats := queue.Stats()
	if qStats.FailedSpans != 0 || qStats.DroppedSpans != 0 {
		t.Fatalf("unexpected ingest queue failures/drops: %+v", qStats)
	}
	wantQueueFlushed := int64(queueWriters * batchesPerWkr * spansPerBatch)
	if qStats.FlushedSpans != wantQueueFlushed {
		t.Fatalf("queue FlushedSpans=%d, want %d (stats=%+v)", qStats.FlushedSpans, wantQueueFlushed, qStats)
	}
}

func TestTraceStore_InspectStorageHygiene_MetadataOnlyOnLargeDB(t *testing.T) {
	ctx := context.Background()
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:   "trace-hygiene-01",
		SpanID:    "span-hygiene-01",
		StartNs:   now,
		InputText: "hygiene test",
	}}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	smallSnap := ts.InspectStorageHygiene(ctx)
	if smallSnap.CompactPlanError != "" || !smallSnap.HasCompactPlan {
		t.Fatalf("small TraceStore.InspectStorageHygiene failed: %+v", smallSnap)
	}
	if smallSnap.CompactPlanMetadataFastPath {
		t.Fatalf("expected small traces-db (< 64 MiB) to use exact plan, got MetadataFastPath=true: %+v", smallSnap)
	}

	// Sparse-pad dbDir to >= 64 MiB so InspectStorageHygiene takes TreeDB's O(1)
	// MetadataOnly fast path.
	padPath := filepath.Join(smallSnap.DBDir, ".test_hygiene_size_pad")
	f, err := os.Create(padPath)
	if err != nil {
		t.Fatalf("create sparse pad file: %v", err)
	}
	if err := f.Truncate(store.HygieneMetadataOnlyThresholdBytes); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse pad file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close sparse pad file: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(padPath) })

	largeSnap := ts.InspectStorageHygiene(ctx)
	if largeSnap.TotalBytes < store.HygieneMetadataOnlyThresholdBytes {
		t.Fatalf("expected TotalBytes >= %d, got %d", store.HygieneMetadataOnlyThresholdBytes, largeSnap.TotalBytes)
	}
	if largeSnap.CompactPlanError != "" || !largeSnap.HasCompactPlan {
		t.Fatalf("large TraceStore.InspectStorageHygiene failed: %+v", largeSnap)
	}
	if !largeSnap.CompactPlanMetadataFastPath {
		t.Fatalf("expected large traces-db (>= 64 MiB) to use MetadataFastPath, got %+v", largeSnap)
	}
}

func TestOpenTraceStore_DropsLegacyTraceTotals(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, tc := range []struct {
		name            string
		disableColumnar bool
		profile         treedb.Profile
	}{
		{name: "durable", disableColumnar: false, profile: treedb.ProfileCommandWALDurable},
		{name: "no_wal_fast", disableColumnar: true, profile: treedb.ProfileNoWALFast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "traces-db")
			opts := traces.TraceStoreOptions{DisableColumnar: tc.disableColumnar}

			ts, err := traces.OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore initial: %v", err)
			}
			seed := []traces.SpanRecord{
				{
					TraceID: "tr-legacy-1", SpanID: "sp-1", Repo: "org/repo", Client: "codex",
					Model: "gpt-5", OpName: "chat", Status: "ok",
					StartNs: now.Add(-2 * time.Hour).UnixNano(), DurationMs: 40,
					InputTokens: 100, OutputTokens: 25, CostUSD: 0.05,
				},
				{
					TraceID: "tr-legacy-1", SpanID: "sp-2", Repo: "org/repo", Client: "codex",
					Model: "gpt-5", OpName: "chat", Status: "error", ErrorType: "timeout", ErrorMessage: "upstream timeout",
					StartNs: now.Add(-time.Hour).UnixNano(), DurationMs: 120,
					InputTokens: 200, OutputTokens: 10, CostUSD: 0.02,
				},
				{
					TraceID: "tr-legacy-2", SpanID: "sp-3", Repo: "org/repo", Client: "claude",
					Model: "claude-sonnet-4-6", OpName: "chat", Status: "ok",
					StartNs: now.Add(-10 * time.Minute).UnixNano(), DurationMs: 80,
					InputTokens: 300, OutputTokens: 50, CostUSD: 0.08,
				},
			}
			if _, err := ts.WriteSpans(ctx, seed); err != nil {
				t.Fatalf("WriteSpans: %v", err)
			}
			if err := ts.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable: %v", err)
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close initial: %v", err)
			}

			// Inject a legacy "trace_totals" collection and ".totals_clean_v1" marker
			// as an older daemon version would have left on disk.
			dbDir := filepath.Join(dir, "db")
			tdbOpts := treedb.OptionsForSemantic(tc.profile, dbDir)
			tdbOpts.IndexOuterLeavesInValueLog = true
			tdbOpts.ValueLog.PointerThreshold = 512
			backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(tdbOpts)
			if err != nil {
				t.Fatalf("OpenBackendWithCachedLeafLog seed legacy: %v", err)
			}
			mgr := collections.NewCollectionManager(backend)
			if _, err := mgr.CreateCollection(&collections.CollectionMeta{
				Name:    "trace_totals",
				Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1},
			}); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("CreateCollection(trace_totals): %v", err)
			}
			legacyCol, err := mgr.OpenCollection("trace_totals")
			if err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("OpenCollection(trace_totals): %v", err)
			}
			if _, err := doccodec.InsertBatchJSON(
				legacyCol,
				[][]byte{[]byte("m:0000499000"), []byte("h:0000499000")},
				[][]byte{[]byte(`{"v":2,"hour":499000,"until":1796403600000000000}`), []byte(`{"v":2,"hour":499000,"until":1796403600000000000,"spans":1,"data":""}`)},
			); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("InsertBatchJSON legacy trace_totals: %v", err)
			}
			if err := mgr.FlushAll(); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("FlushAll legacy trace_totals: %v", err)
			}
			if err := backend.Checkpoint(); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("Checkpoint legacy trace_totals: %v", err)
			}
			if err := mgr.Close(); err != nil {
				_ = closeDB()
				t.Fatalf("mgr.Close legacy: %v", err)
			}
			if err := closeDB(); err != nil {
				t.Fatalf("closeDB legacy: %v", err)
			}

			legacyMarker := filepath.Join(dir, ".totals_clean_v1")
			if err := os.WriteFile(legacyMarker, []byte("legacy-marker\n"), 0o600); err != nil {
				t.Fatalf("WriteFile legacy marker: %v", err)
			}

			// Reopen TraceStore: must drop legacy "trace_totals" and delete ".totals_clean_v1".
			ts, err = traces.OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore upgrade: %v", err)
			}
			if _, err := os.Stat(legacyMarker); !errors.Is(err, os.ErrNotExist) {
				_ = ts.Close()
				t.Fatalf("expected %s to be removed on OpenTraceStore, stat err=%v", legacyMarker, err)
			}

			// Existing spans, rollups, and timeseries must remain completely intact.
			for _, sp := range seed {
				got, ok, err := ts.GetSpan(ctx, sp.TraceID, sp.SpanID)
				if err != nil || !ok || got.InputTokens != sp.InputTokens {
					_ = ts.Close()
					t.Fatalf("GetSpan(%s/%s): ok=%v got=%+v err=%v", sp.TraceID, sp.SpanID, ok, got, err)
				}
			}
			roll, err := ts.ComputeRollups(ctx, traces.RollupQuery{Window: 7 * 24 * time.Hour})
			if err != nil {
				_ = ts.Close()
				t.Fatalf("ComputeRollups after upgrade: %v", err)
			}
			if !roll.Complete || roll.TotalSpans != 3 || roll.TotalTraces != 2 || roll.ErrorSpans != 1 || roll.InputTokens != 600 {
				_ = ts.Close()
				t.Fatalf("ComputeRollups mismatch after upgrade: %+v", roll)
			}
			series, err := ts.ComputeTimeseries(ctx, traces.TimeseriesQuery{
				RollupQuery: traces.RollupQuery{Window: 24 * time.Hour},
				Step:        "hour",
			})
			if err != nil {
				_ = ts.Close()
				t.Fatalf("ComputeTimeseries after upgrade: %v", err)
			}
			var tsSpans int64
			for _, s := range series.Series {
				for _, pt := range s.Points {
					tsSpans += pt.Spans
				}
			}
			if !series.Complete || tsSpans != 3 {
				_ = ts.Close()
				t.Fatalf("ComputeTimeseries mismatch after upgrade: complete=%v spans=%d", series.Complete, tsSpans)
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close after upgrade: %v", err)
			}

			// Confirm the legacy "trace_totals" collection is absent from the catalog.
			backend, closeDB, err = treedb.OpenBackendWithCachedLeafLog(tdbOpts)
			if err != nil {
				t.Fatalf("OpenBackendWithCachedLeafLog verify: %v", err)
			}
			mgr = collections.NewCollectionManager(backend)
			dropped, err := mgr.DropCollection("trace_totals")
			_ = mgr.Close()
			_ = closeDB()
			if err != nil {
				t.Fatalf("DropCollection(trace_totals) verify: %v", err)
			}
			if dropped {
				t.Fatalf("expected legacy trace_totals collection to have already been dropped during OpenTraceStore")
			}

			// Idempotent reopen when neither legacy artifact exists.
			ts2, err := traces.OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore idempotent reopen: %v", err)
			}
			if err := ts2.Close(); err != nil {
				t.Fatalf("Close idempotent reopen: %v", err)
			}
		})
	}
}

func TestOpenTraceStore_DropsLegacyTraceSummaries(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, tc := range []struct {
		name            string
		disableColumnar bool
		profile         treedb.Profile
	}{
		{name: "durable", disableColumnar: false, profile: treedb.ProfileCommandWALDurable},
		{name: "no_wal_fast", disableColumnar: true, profile: treedb.ProfileNoWALFast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "traces-db")
			opts := traces.TraceStoreOptions{DisableColumnar: tc.disableColumnar}

			ts, err := traces.OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore initial: %v", err)
			}
			seed := []traces.SpanRecord{
				{
					TraceID: "tr-sum-1", SpanID: "sp-1", Repo: "org/repo", Client: "codex",
					Model: "gpt-5", OpName: "chat", Status: "ok",
					StartNs: now.Add(-2 * time.Hour).UnixNano(), DurationMs: 40,
					InputTokens: 100, OutputTokens: 25, CostUSD: 0.05,
				},
				{
					TraceID: "tr-sum-1", SpanID: "sp-2", ParentSpanID: "sp-1", Repo: "org/repo", Client: "codex",
					Model: "gpt-5", OpName: "execute_tool", ToolName: "search_code", Status: "error", ErrorType: "timeout",
					StartNs: now.Add(-time.Hour).UnixNano(), DurationMs: 120,
					InputTokens: 200, OutputTokens: 10, CostUSD: 0.02,
				},
				{
					TraceID: "tr-sum-2", SpanID: "sp-3", Repo: "org/repo", Client: "claude",
					Model: "claude-sonnet-4-6", OpName: "chat", Status: "ok",
					StartNs: now.Add(-10 * time.Minute).UnixNano(), DurationMs: 80,
					InputTokens: 300, OutputTokens: 50, CostUSD: 0.08,
				},
			}
			if _, err := ts.WriteSpans(ctx, seed); err != nil {
				t.Fatalf("WriteSpans: %v", err)
			}
			if err := ts.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable: %v", err)
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close initial: %v", err)
			}

			// Inject a legacy "trace_summaries" collection and ".summaries_clean_v1"
			// sentinel as an older daemon version would have left on disk.
			dbDir := filepath.Join(dir, "db")
			tdbOpts := treedb.OptionsForSemantic(tc.profile, dbDir)
			tdbOpts.IndexOuterLeavesInValueLog = true
			tdbOpts.ValueLog.PointerThreshold = 512
			backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(tdbOpts)
			if err != nil {
				t.Fatalf("OpenBackendWithCachedLeafLog seed legacy: %v", err)
			}
			mgr := collections.NewCollectionManager(backend)
			if _, err := mgr.CreateCollection(&collections.CollectionMeta{
				Name:    "trace_summaries",
				Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1},
			}); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("CreateCollection(trace_summaries): %v", err)
			}
			legacyCol, err := mgr.OpenCollection("trace_summaries")
			if err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("OpenCollection(trace_summaries): %v", err)
			}
			if _, err := doccodec.InsertBatchJSON(
				legacyCol,
				[][]byte{[]byte("m:state"), []byte("s:tr-sum-1")},
				[][]byte{[]byte(`{"v":3,"ready":true}`), []byte(`{"v":3,"trace_id":"tr-sum-1","span_count":2,"status":"error"}`)},
			); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("InsertBatchJSON legacy trace_summaries: %v", err)
			}
			if err := mgr.FlushAll(); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("FlushAll legacy trace_summaries: %v", err)
			}
			if err := backend.Checkpoint(); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("Checkpoint legacy trace_summaries: %v", err)
			}
			if err := mgr.Close(); err != nil {
				_ = closeDB()
				t.Fatalf("mgr.Close legacy: %v", err)
			}
			if err := closeDB(); err != nil {
				t.Fatalf("closeDB legacy: %v", err)
			}

			legacyMarker := filepath.Join(dir, ".summaries_clean_v1")
			if err := os.WriteFile(legacyMarker, []byte("12345 67890\n"), 0o600); err != nil {
				t.Fatalf("WriteFile legacy marker: %v", err)
			}

			// Reopen TraceStore: must drop legacy "trace_summaries" and delete ".summaries_clean_v1".
			ts, err = traces.OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore upgrade: %v", err)
			}
			if _, err := os.Stat(legacyMarker); !errors.Is(err, os.ErrNotExist) {
				_ = ts.Close()
				t.Fatalf("expected %s to be removed on OpenTraceStore, stat err=%v", legacyMarker, err)
			}

			// Existing spans and native ListTraces must remain completely intact.
			listed, err := ts.ListTraces(ctx, traces.ListTracesQuery{Limit: 10})
			if err != nil {
				_ = ts.Close()
				t.Fatalf("ListTraces after upgrade: %v", err)
			}
			if len(listed.Traces) != 2 || listed.Traces[0].TraceID != "tr-sum-2" || listed.Traces[1].TraceID != "tr-sum-1" {
				_ = ts.Close()
				t.Fatalf("ListTraces mismatch after upgrade: %+v", listed.Traces)
			}
			if listed.Traces[1].SpanCount != 2 || listed.Traces[1].InputTokens != 300 || listed.Traces[1].Status != "error" {
				_ = ts.Close()
				t.Fatalf("ListTraces tr-sum-1 metadata mismatch: %+v", listed.Traces[1])
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close after upgrade: %v", err)
			}
			// Confirm Close does not recreate ".summaries_clean_v1".
			if _, err := os.Stat(legacyMarker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s not to be recreated on Close, stat err=%v", legacyMarker, err)
			}

			// Confirm the legacy "trace_summaries" collection is absent from the catalog.
			backend, closeDB, err = treedb.OpenBackendWithCachedLeafLog(tdbOpts)
			if err != nil {
				t.Fatalf("OpenBackendWithCachedLeafLog verify: %v", err)
			}
			mgr = collections.NewCollectionManager(backend)
			dropped, err := mgr.DropCollection("trace_summaries")
			_ = mgr.Close()
			_ = closeDB()
			if err != nil {
				t.Fatalf("DropCollection(trace_summaries) verify: %v", err)
			}
			if dropped {
				t.Fatalf("expected legacy trace_summaries collection to have already been dropped during OpenTraceStore")
			}

			// Idempotent reopen when neither legacy artifact exists.
			ts2, err := traces.OpenTraceStore(dir, opts)
			if err != nil {
				t.Fatalf("OpenTraceStore idempotent reopen: %v", err)
			}
			if err := ts2.Close(); err != nil {
				t.Fatalf("Close idempotent reopen: %v", err)
			}
		})
	}
}
