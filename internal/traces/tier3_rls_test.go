package traces

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"
)

func TestTraceStore_Tier3EncryptionAtRest_FailClosedReopen(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-db")

	key := bytes.Repeat([]byte{0xA5}, 32)
	ring, err := treedb.NewSingleKeyRing(1, key)
	if err != nil {
		t.Fatalf("NewSingleKeyRing: %v", err)
	}

	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		EncryptionKeyRing: ring,
		EnableBM25:        true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore(encrypted): %v", err)
	}

	const sentinel = "TIER3-TOP-SECRET-SENTINEL-99421"
	now := time.Now().UTC().UnixNano()
	res, err := ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID:    "tr-enc-1",
			SpanID:     "sp-enc-1",
			TenantID:   "tenant-alpha",
			AgentID:    "agent-1",
			Model:      "gpt-5",
			OpName:     "chat",
			Status:     "ok",
			StartNs:    now,
			DurationMs: 42,
			InputText:  "prompt containing " + sentinel + " " + strings.Repeat("padding-data ", 64),
			OutputText: "response referencing " + sentinel,
		},
	})
	if err != nil || res.Accepted != 1 {
		t.Fatalf("PutSpans: res=%+v err=%v", res, err)
	}
	if err := ts.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify plaintext sentinel does not appear in raw value-log, commit-log, or column-asset files.
	dbDir := filepath.Join(dir, "db")
	checkedFiles := 0
	err = filepath.WalkDir(dbDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".log" && ext != ".tca" {
			return nil
		}
		checkedFiles++
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return rErr
		}
		if bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("plaintext sentinel leaked in encrypted on-disk file %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%s): %v", dbDir, err)
	}
	if checkedFiles == 0 {
		t.Fatalf("expected at least one .log/.tca file in %s", dbDir)
	}

	// Reopening without the EncryptionKeyRing must fail closed.
	if badTS, err := OpenTraceStore(dir, TraceStoreOptions{EnableBM25: true}); err == nil {
		_ = badTS.Close()
		t.Fatalf("expected OpenTraceStore without EncryptionKeyRing to fail closed")
	}

	// Reopening with the correct EncryptionKeyRing must read back spans, trees, and rollups.
	ts2, err := OpenTraceStore(dir, TraceStoreOptions{
		EncryptionKeyRing: ring,
		EnableBM25:        true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore(reopen): %v", err)
	}
	defer ts2.Close()

	got, found, err := ts2.GetSpan(ctx, "tr-enc-1", "sp-enc-1")
	if err != nil || !found {
		t.Fatalf("GetSpan after reopen: found=%v err=%v", found, err)
	}
	if !strings.Contains(got.InputText, sentinel) {
		t.Fatalf("GetSpan InputText missing sentinel after decrypt: %q", got.InputText)
	}
	rollups, err := ts2.ComputeRollups(ctx, RollupQuery{Window: 30 * 24 * time.Hour})
	if err != nil {
		t.Fatalf("ComputeRollups after reopen: %v", err)
	}
	if rollups.TotalSpans != 1 {
		t.Fatalf("ComputeRollups TotalSpans=%d, want 1", rollups.TotalSpans)
	}
}

func TestTraceStore_EngineRLS_EndToEndDefenseInDepth(t *testing.T) {
	key := bytes.Repeat([]byte{0x5A}, 32)
	ring, err := treedb.NewSingleKeyRing(1, key)
	if err != nil {
		t.Fatalf("NewSingleKeyRing: %v", err)
	}

	cases := []struct {
		name string
		opts TraceStoreOptions
	}{
		{
			name: "plaintext_bm25_columnar_engine_rls",
			opts: TraceStoreOptions{
				EnableEngineRLS: true,
				EnableBM25:      true,
				RawPayloadTTL:   24 * time.Hour,
				MetadataTTL:     7 * 24 * time.Hour,
			},
		},
		{
			name: "tier3_encrypted_columnar_engine_rls",
			opts: TraceStoreOptions{
				EncryptionKeyRing: ring,
				EnableEngineRLS:   true,
				EnableBM25:        true,
				RawPayloadTTL:     24 * time.Hour,
				MetadataTTL:       7 * 24 * time.Hour,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := filepath.Join(t.TempDir(), "traces-db")
			ts, err := OpenTraceStore(dir, tc.opts)
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			if !ts.EngineRLSEnabled() {
				t.Fatalf("expected EngineRLSEnabled() == true")
			}

			// Direct unauthenticated collection access must fail closed at the TreeDB engine boundary.
			if _, err := ts.spansCollection().Get(SpanKey("tr-a", "sp-a1")); !errors.Is(err, collections.ErrRLSMissingPrincipal) {
				t.Fatalf("direct unauthenticated spansCol.Get err=%v, want ErrRLSMissingPrincipal", err)
			}

			now := time.Now().UTC()
			// Cross-tenant write with an explicit tenant-a principal must be rejected by the engine.
			ctxTenantA := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-a"})
			if _, err := ts.WriteSpans(ctxTenantA, []SpanRecord{
				{
					TraceID:  "tr-cross",
					SpanID:   "sp-cross",
					TenantID: "tenant-b",
					StartNs:  now.UnixNano(),
				},
			}); !errors.Is(err, collections.ErrRLSDenied) {
				t.Fatalf("cross-tenant PutSpans err=%v, want ErrRLSDenied", err)
			}

			// Seed spans for tenant-a and tenant-b (including an old span for Prune).
			spans := []SpanRecord{
				{
					TraceID:      "tr-a",
					SpanID:       "sp-a1",
					TenantID:     "tenant-a",
					AgentID:      "agent-a",
					Model:        "gpt-5",
					OpName:       "chat",
					Status:       "error",
					ErrorType:    "rate_limit",
					ErrorMessage: "alpha-secret-error-needle",
					StartNs:      now.Add(-10 * time.Minute).UnixNano(),
					DurationMs:   50,
					InputText:    "alpha-secret-prompt-needle",
				},
				{
					TraceID:      "tr-b",
					SpanID:       "sp-b1",
					TenantID:     "tenant-b",
					AgentID:      "agent-b",
					Model:        "gpt-5",
					OpName:       "chat",
					Status:       "error",
					ErrorType:    "timeout",
					ErrorMessage: "beta-secret-error-needle",
					StartNs:      now.Add(-5 * time.Minute).UnixNano(),
					DurationMs:   80,
					InputText:    "beta-secret-prompt-needle",
				},
				{
					TraceID:   "tr-a-old",
					SpanID:    "sp-a-old",
					TenantID:  "tenant-a",
					StartNs:   now.Add(-48 * time.Hour).UnixNano(),
					InputText: "old-payload-to-strip",
				},
				{
					TraceID:  "tr-b-expired",
					SpanID:   "sp-b-expired",
					TenantID: "tenant-b",
					StartNs:  now.Add(-10 * 24 * time.Hour).UnixNano(),
				},
			}
			if res, err := ts.WriteSpans(ctx, spans); err != nil || res.Accepted != len(spans) {
				t.Fatalf("PutSpans: res=%+v err=%v", res, err)
			}
			if err := ts.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable: %v", err)
			}

			scopeA := &SecurityContext{TenantID: "tenant-a"}

			// 1. ListTraces scoped to tenant-a must never return tenant-b traces.
			listRes, err := ts.ListTraces(ctx, ListTracesQuery{Scope: scopeA, Limit: 50})
			if err != nil {
				t.Fatalf("ListTraces(tenant-a): %v", err)
			}
			for _, tr := range listRes.Traces {
				if tr.TraceID == "tr-b" || tr.TraceID == "tr-b-expired" {
					t.Fatalf("ListTraces(tenant-a) leaked tenant-b trace %q", tr.TraceID)
				}
			}
			if len(listRes.Traces) != 2 {
				t.Fatalf("ListTraces(tenant-a) got %d traces, want 2", len(listRes.Traces))
			}

			// 2. BM25 search scoped to tenant-a must not return tenant-b's needle.
			bm25Res, err := ts.ListTraces(ctx, ListTracesQuery{Scope: scopeA, Query: "beta-secret-prompt-needle", Limit: 10})
			if err != nil {
				t.Fatalf("ListTraces(BM25 cross-tenant): %v", err)
			}
			if len(bm25Res.Traces) != 0 {
				t.Fatalf("BM25 search leaked %d cross-tenant traces", len(bm25Res.Traces))
			}
			bm25Own, err := ts.ListTraces(ctx, ListTracesQuery{Scope: scopeA, Query: "alpha-secret-prompt-needle", Limit: 10})
			if err != nil || len(bm25Own.Traces) != 1 || bm25Own.Traces[0].TraceID != "tr-a" {
				t.Fatalf("BM25 own-tenant search got %+v err=%v, want tr-a", bm25Own.Traces, err)
			}

			// 3. GetTraceTree scoped to tenant-a must not reveal tenant-b's trace.
			if tree, found, err := ts.GetTraceTree(ctx, "tr-b", scopeA); err != nil || found || tree != nil {
				t.Fatalf("GetTraceTree(tenant-a, tr-b) found=%v err=%v, want false/nil", found, err)
			}
			if tree, found, err := ts.GetTraceTree(ctx, "tr-a", scopeA); err != nil || !found || tree.SpanCount != 1 {
				t.Fatalf("GetTraceTree(tenant-a, tr-a) found=%v err=%v", found, err)
			}

			// 4. ComputeRollups scoped to tenant-a must only aggregate tenant-a spans.
			rollups, err := ts.ComputeRollups(ctx, RollupQuery{Window: 30 * 24 * time.Hour, Scope: scopeA})
			if err != nil {
				t.Fatalf("ComputeRollups(tenant-a): %v", err)
			}
			if rollups.TotalSpans != 2 {
				t.Fatalf("ComputeRollups(tenant-a) TotalSpans=%d, want 2", rollups.TotalSpans)
			}
			for _, eg := range rollups.TopErrors {
				if eg.ErrorType == "timeout" || strings.Contains(eg.SampleMessage, "beta-secret") {
					t.Fatalf("ComputeRollups(tenant-a) leaked tenant-b error group: %+v", eg)
				}
			}

			// 5. Prune must strip Tier-1 expired payload and delete Tier-2 expired span under Engine RLS.
			pr, err := ts.Prune(ctx, now)
			if err != nil {
				t.Fatalf("Prune: %v", err)
			}
			if pr.DeletedSpans != 1 || pr.StrippedPayloads != 1 {
				t.Fatalf("Prune got %+v, want DeletedSpans=1 StrippedPayloads=1", pr)
			}
		})
	}
}
