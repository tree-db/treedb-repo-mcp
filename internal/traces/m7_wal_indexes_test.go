package traces

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

func m7StatUint64(stats map[string]string, key string) uint64 {
	if len(stats) == 0 {
		return 0
	}
	raw := strings.TrimSpace(stats[key])
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func m7CopyCrashDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		name := d.Name()
		if name == "LOCK" || name == ".owner.lock" ||
			strings.HasSuffix(name, ".tmp") || strings.Contains(name, ".tmp.") || strings.HasPrefix(name, ".tmp") {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		in, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		defer in.Close()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			_ = os.Remove(target)
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		return out.Close()
	})
	if err != nil {
		t.Fatalf("m7CopyCrashDir(%q -> %q): %v", src, dst, err)
	}

	crashDBDir := filepath.Join(dst, "db")
	for _, marker := range []string{"index.db", "primary.db"} {
		if _, statErr := os.Stat(filepath.Join(crashDBDir, marker)); statErr == nil {
			if rebindErr := backenddb.RebindDurableRootSnapshotV1(crashDBDir); rebindErr != nil && !errors.Is(rebindErr, backenddb.ErrNamespacePersistenceUnsupported) {
				t.Fatalf("RebindDurableRootSnapshotV1(%q): %v", crashDBDir, rebindErr)
			}
			break
		}
	}
}

func m7HasScalarIndex(col *collections.Collection, name string) bool {
	if col == nil {
		return false
	}
	for _, idx := range col.MetaView().Indexes {
		if idx.Name == name {
			return true
		}
	}
	return false
}

func TestTraceStore_CommandWALSyncBarrierAnd64MiBFlushThreshold(t *testing.T) {
	// 1. Verify 64 MiB FlushThreshold across BM25 / encrypted / profile combinations,
	// 32 MiB DefaultBM25AutoFlushBytes, and coalesced queue batching defaults.
	for _, prof := range []treedb.Profile{treedb.ProfileCommandWALDurable, treedb.ProfileNoWALFast} {
		for _, enableBM25 := range []bool{false, true} {
			for _, withCipher := range []bool{false, true} {
				var cipher PayloadCipher
				if withCipher {
					cipher = &countingStallCipher{}
				}
				tdbOpts := buildTraceStoreTreeDBOptions(prof, filepath.Join(t.TempDir(), "db"), TraceStoreOptions{
					EnableBM25:    enableBM25,
					PayloadCipher: cipher,
				})
				if tdbOpts.FlushThreshold != 64<<20 {
					t.Fatalf("profile=%s bm25=%v cipher=%v FlushThreshold = %d, want %d (64 MiB)",
						prof, enableBM25, withCipher, tdbOpts.FlushThreshold, 64<<20)
				}
			}
		}
	}
	if DefaultBM25AutoFlushBytes != 32<<20 {
		t.Fatalf("DefaultBM25AutoFlushBytes = %d, want %d (32 MiB)", DefaultBM25AutoFlushBytes, 32<<20)
	}
	resolvedBM25Opts := (TraceStoreOptions{EnableBM25: true}).withDefaults()
	if resolvedBM25Opts.AutoFlushBytes != 32<<20 {
		t.Fatalf("EnableBM25 default AutoFlushBytes = %d, want %d (32 MiB)", resolvedBM25Opts.AutoFlushBytes, 32<<20)
	}
	if DefaultIngestBatchSize != 512 {
		t.Fatalf("DefaultIngestBatchSize = %d, want 512", DefaultIngestBatchSize)
	}
	if DefaultIngestFlushInterval != time.Second {
		t.Fatalf("DefaultIngestFlushInterval = %v, want 1s", DefaultIngestFlushInterval)
	}
	qDefaults := (IngestQueueOptions{}).withDefaults()
	if qDefaults.BatchSize != 512 || qDefaults.FlushInterval != time.Second {
		t.Fatalf("IngestQueueOptions defaults = (batch=%d, interval=%v), want (512, 1s)",
			qDefaults.BatchSize, qDefaults.FlushInterval)
	}

	// 2. Verify EnqueueAsync coalesced defaults (batch=256, interval=500ms) and
	// 0 mid-ingest Checkpoint()s across multi-batch durable span writes + auto-flushes.
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		EnableBM25:     true,
		AutoFlushBytes: 4 << 10, // force AutoFlush syncDurableContext on every batch
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = ts.Close()
		}
	}()

	if !ts.backend.CommandWALEnabled() {
		t.Fatal("expected CommandWALEnabled=true under default ProfileCommandWALDurable")
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	if enq, drop, err := ts.EnqueueAsync([]SpanRecord{{
		TraceID:   "m7-async-tr",
		SpanID:    "m7-async-sp",
		Repo:      "tree-db/treedb-repo-mcp",
		Status:    "ok",
		StartNs:   now.UnixNano(),
		InputText: "m7 async queue needle_async_00",
	}}); err != nil || enq != 1 || drop != 0 {
		t.Fatalf("EnqueueAsync = (%d, %d, %v), want (1, 0, nil)", enq, drop, err)
	}
	ts.asyncQueueMu.Lock()
	asyncQ := ts.asyncQueue
	ts.asyncQueueMu.Unlock()
	if asyncQ == nil {
		t.Fatal("expected lazy asyncQueue to be initialized")
	}
	if asyncQ.opts.BatchSize != 256 || asyncQ.opts.FlushInterval != 500*time.Millisecond {
		t.Fatalf("EnqueueAsync options = (batch=%d, interval=%v), want (256, 500ms)",
			asyncQ.opts.BatchSize, asyncQ.opts.FlushInterval)
	}
	waitForQueueDepthZero(t, asyncQ, 3*time.Second)

	ctx := context.Background()
	beforeStats := ts.backend.Stats()
	beforeCkptProofs := m7StatUint64(beforeStats, "treedb.command_wal.cleanup.proof.count_total")

	const batches = 8
	const spansPerBatch = 4
	payload := strings.Repeat("m7-raw-verbatim-payload-", 80) // ~1.9 KiB per field
	wantSpans := make(map[string]SpanRecord, batches*spansPerBatch+1)
	wantSpans["m7-async-tr/m7-async-sp"] = SpanRecord{
		TraceID:   "m7-async-tr",
		SpanID:    "m7-async-sp",
		InputText: "m7 async queue needle_async_00",
	}

	for b := 0; b < batches; b++ {
		batch := make([]SpanRecord, 0, spansPerBatch)
		for i := 0; i < spansPerBatch; i++ {
			idx := b*spansPerBatch + i
			sp := SpanRecord{
				TraceID:        fmt.Sprintf("m7-tr-%02d", b),
				SpanID:         fmt.Sprintf("m7-sp-%02d", idx),
				SessionID:      fmt.Sprintf("m7-sess-%02d", b%3),
				AgentID:        "worker-m7-968",
				Client:         "agy",
				Repo:           "tree-db/treedb-repo-mcp",
				OpName:         "execute_tool",
				ToolName:       "search_code",
				Model:          "gpt-5",
				Status:         "ok",
				StartNs:        now.Add(time.Duration(idx+1) * time.Millisecond).UnixNano(),
				DurationMs:     15 + int64(i),
				InputTokens:    120,
				OutputTokens:   45,
				CostUSD:        0.005,
				InputText:      fmt.Sprintf("m7_prompt_needle_%02d %s", idx, payload),
				OutputText:     fmt.Sprintf("m7_output_needle_%02d %s", idx, payload),
				ToolResultText: fmt.Sprintf("m7_tool_result_%02d %s", idx, payload),
			}
			batch = append(batch, sp)
			wantSpans[sp.TraceID+"/"+sp.SpanID] = sp
		}
		res, err := ts.WriteSpans(ctx, batch)
		if err != nil {
			t.Fatalf("WriteSpans batch %d: %v", b, err)
		}
		if res.Accepted != spansPerBatch {
			t.Fatalf("WriteSpans batch %d Accepted = %d, want %d", b, res.Accepted, spansPerBatch)
		}
		// Explicit SyncDurable (plus repeated idle SyncDurable when durableLSN >= frontier)
		// must also use SyncForStandaloneWriteConcern without falling back to Checkpoint().
		if err := ts.SyncDurable(); err != nil {
			t.Fatalf("SyncDurable batch %d: %v", b, err)
		}
		if err := ts.SyncDurable(); err != nil {
			t.Fatalf("idle SyncDurable batch %d: %v", b, err)
		}
	}

	afterStats := ts.backend.Stats()
	ckptProofDelta := m7StatUint64(afterStats, "treedb.command_wal.cleanup.proof.count_total") - beforeCkptProofs
	if ckptProofDelta != 0 {
		t.Fatalf("expected 0 mid-ingest Checkpoints under CommandWAL SyncForStandaloneWriteConcern barrier, got command_wal.cleanup.proof delta=%d", ckptProofDelta)
	}
	appliedLSN := m7StatUint64(afterStats, "treedb.command_wal.applied_lsn")
	durableLSN := m7StatUint64(afterStats, "treedb.command_wal.durable_wal_lsn")
	if appliedLSN == 0 || durableLSN < appliedLSN {
		t.Fatalf("expected CommandWAL durable_wal_lsn >= applied_lsn > 0 after SyncDurable, got durable=%d applied=%d", durableLSN, appliedLSN)
	}

	// 3. Simulate unclosed SIGKILL crash BEFORE ts.Close() and verify 100% span & payload recovery.
	crashDir := filepath.Join(t.TempDir(), "traces-crash-copy")
	m7CopyCrashDir(t, dir, crashDir)

	recovered, err := OpenTraceStore(crashDir, TraceStoreOptions{EnableBM25: true})
	if err != nil {
		t.Fatalf("OpenTraceStore(crashDir): %v", err)
	}
	defer func() { _ = recovered.Close() }()

	for key, want := range wantSpans {
		parts := strings.SplitN(key, "/", 2)
		got, ok, err := recovered.GetSpan(ctx, parts[0], parts[1])
		if err != nil || !ok {
			t.Fatalf("recovered.GetSpan(%s): ok=%v err=%v", key, ok, err)
		}
		if got.InputText != want.InputText || got.OutputText != want.OutputText || got.ToolResultText != want.ToolResultText {
			t.Fatalf("recovered payload mismatch for %s", key)
		}
	}
	bm25Res, err := recovered.ListTraces(ctx, ListTracesQuery{Query: "m7_prompt_needle_17", Limit: 10})
	if err != nil {
		t.Fatalf("recovered BM25 ListTraces: %v", err)
	}
	if len(bm25Res.Traces) != 1 || bm25Res.Traces[0].TraceID != "m7-tr-04" {
		t.Fatalf("recovered BM25 search = %+v, want m7-tr-04", bm25Res.Traces)
	}
	rollups, err := recovered.ComputeRollups(ctx, RollupQuery{Window: 24 * time.Hour, ForceColumnar: true})
	if err != nil {
		t.Fatalf("recovered ComputeRollups: %v", err)
	}
	if rollups.TotalSpans != len(wantSpans) {
		t.Fatalf("recovered TotalSpans = %d, want %d", rollups.TotalSpans, len(wantSpans))
	}

	// 4. Verify CompactIfNeeded() and Close() preserve full Checkpoint().
	if _, err := ts.CompactIfNeeded(ctx); err != nil {
		t.Fatalf("CompactIfNeeded: %v", err)
	}
	postCompactProofs := m7StatUint64(ts.backend.Stats(), "treedb.command_wal.cleanup.proof.count_total") - beforeCkptProofs
	if postCompactProofs == 0 {
		t.Fatal("expected CompactIfNeeded to execute a full backend Checkpoint()")
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("ts.Close: %v", err)
	}
	closed = true

	// 5. Verify !durableLog (ProfileNoWALFast via DisableColumnar: true) preserves Checkpoint durability.
	noWALDir := filepath.Join(t.TempDir(), "traces-nowal")
	tsNoWAL, err := OpenTraceStore(noWALDir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore(noWALDir): %v", err)
	}
	if tsNoWAL.backend.CommandWALEnabled() {
		_ = tsNoWAL.Close()
		t.Fatal("expected CommandWALEnabled=false for DisableColumnar ProfileNoWALFast store")
	}
	if _, err := tsNoWAL.WriteSpans(ctx, []SpanRecord{{
		TraceID:   "m7-nowal-tr",
		SpanID:    "m7-nowal-sp",
		Status:    "ok",
		StartNs:   now.UnixNano(),
		InputText: "m7 nowal checkpoint span",
	}}); err != nil {
		_ = tsNoWAL.Close()
		t.Fatalf("tsNoWAL.WriteSpans: %v", err)
	}
	if err := tsNoWAL.SyncDurable(); err != nil {
		_ = tsNoWAL.Close()
		t.Fatalf("tsNoWAL.SyncDurable: %v", err)
	}
	noWALCrashDir := filepath.Join(t.TempDir(), "traces-nowal-crash")
	m7CopyCrashDir(t, noWALDir, noWALCrashDir)
	if err := tsNoWAL.Close(); err != nil {
		t.Fatalf("tsNoWAL.Close: %v", err)
	}
	tsNoWALRec, err := OpenTraceStore(noWALCrashDir, TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore(noWALCrashDir): %v", err)
	}
	defer func() { _ = tsNoWALRec.Close() }()
	if got, ok, err := tsNoWALRec.GetSpan(ctx, "m7-nowal-tr", "m7-nowal-sp"); err != nil || !ok || got.InputText != "m7 nowal checkpoint span" {
		t.Fatalf("noWAL recovered GetSpan = (ok=%v, err=%v, input=%q)", ok, err, got.InputText)
	}
}

func TestTraceStore_DropsUnusedStatusIndexAndPreservesQueryFilters(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	for _, disableColumnar := range []bool{false, true} {
		t.Run(fmt.Sprintf("disableColumnar=%v", disableColumnar), func(t *testing.T) {
			// 1. Seed a pre-M7 legacy ColSpans collection that HAS both "status" and
			// "tenant_id" secondary B+Tree indexes on disk.
			dir := filepath.Join(t.TempDir(), "legacy-indexes-traces-db")
			dbDir := filepath.Join(dir, "db")
			if err := os.MkdirAll(dbDir, 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			profile := treedb.ProfileCommandWALDurable
			if disableColumnar {
				profile = treedb.ProfileNoWALFast
			}
			opts := TraceStoreOptions{DisableColumnar: disableColumnar}.withDefaults()
			tdbOpts := buildTraceStoreTreeDBOptions(profile, dbDir, opts)
			backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(tdbOpts)
			if err != nil {
				t.Fatalf("seed OpenBackendWithCachedLeafLog: %v", err)
			}
			mgr := collections.NewCollectionManager(backend)
			legacyMeta := &collections.CollectionMeta{
				Name: ColSpans,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
				Indexes: []collections.IndexDefinition{
					{Name: "trace_id", Field: "trace_id", ValueType: collections.IndexValueString},
					{Name: "session_id", Field: "session_id", ValueType: collections.IndexValueString},
					{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
					{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
					{Name: "model", Field: "model", ValueType: collections.IndexValueString},
					{Name: "tool_name", Field: "tool_name", ValueType: collections.IndexValueString},
					{Name: "status", Field: "status", ValueType: collections.IndexValueString},
					{Name: "start_ns", Field: "start_ns", ValueType: collections.IndexValueInt64},
					{Name: "start_ns_desc", Field: "start_ns_desc", ValueType: collections.IndexValueInt64},
					{Name: "tenant_id", Field: "tenant_id", ValueType: collections.IndexValueString},
				},
			}
			if !disableColumnar {
				legacyMeta.Options.PrimaryLayout = collections.PrimaryLayoutRow
				legacyMeta.Options.ColumnSidecars = &collections.ProjectedColumnSidecarsConfig{
					Columns: spanColumnarColumns(),
				}
			}
			if _, err := mgr.CreateCollection(legacyMeta); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("CreateCollection legacy ColSpans: %v", err)
			}
			legacyCol, err := mgr.OpenCollection(ColSpans)
			if err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("OpenCollection legacy ColSpans: %v", err)
			}
			if !m7HasScalarIndex(legacyCol, "status") || !m7HasScalarIndex(legacyCol, "tenant_id") {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatal("expected seeded legacy ColSpans to have status and tenant_id indexes")
			}

			seedSpans := []SpanRecord{
				{
					TraceID: "m7-alpha-ok", SpanID: "sp-1", SessionID: "sess-a", AgentID: "agent-a",
					Repo: "org/alpha", Client: "agy", Model: "gpt-5", OpName: "chat", Status: "ok",
					StartNs: now.Add(-3 * time.Minute).UnixNano(), StartNsDesc: startNsDesc(now.Add(-3 * time.Minute).UnixNano()),
					DurationMs: 40, InputTokens: 100, OutputTokens: 20, CostUSD: 0.01, TenantID: "tenant-alpha",
				},
				{
					TraceID: "m7-alpha-err", SpanID: "sp-2", SessionID: "sess-a", AgentID: "agent-a",
					Repo: "org/alpha", Client: "agy", Model: "gpt-5", OpName: "execute_tool", ToolName: "search_code",
					Status: "error", ErrorType: "timeout", ErrorMessage: "alpha timeout",
					StartNs: now.Add(-2 * time.Minute).UnixNano(), StartNsDesc: startNsDesc(now.Add(-2 * time.Minute).UnixNano()),
					DurationMs: 90, InputTokens: 150, OutputTokens: 30, CostUSD: 0.02, TenantID: "tenant-alpha",
				},
				{
					TraceID: "m7-beta-err", SpanID: "sp-3", SessionID: "sess-b", AgentID: "agent-b",
					Repo: "org/beta", Client: "codex", Model: "claude-sonnet-4-6", OpName: "chat",
					Status: "ERROR", ErrorType: "rate_limit", ErrorMessage: "beta rate limit",
					StartNs: now.Add(-1 * time.Minute).UnixNano(), StartNsDesc: startNsDesc(now.Add(-1 * time.Minute).UnixNano()),
					DurationMs: 120, InputTokens: 200, OutputTokens: 50, CostUSD: 0.03, TenantID: "tenant-beta",
				},
			}
			seedIDs := make([][]byte, len(seedSpans))
			seedDocs := make([][]byte, len(seedSpans))
			for i := range seedSpans {
				seedIDs[i] = SpanKey(seedSpans[i].TraceID, seedSpans[i].SpanID)
				raw, mErr := marshalSpanForStorage(&seedSpans[i])
				if mErr != nil {
					_ = mgr.Close()
					_ = closeDB()
					t.Fatalf("marshal seed span %d: %v", i, mErr)
				}
				seedDocs[i] = raw
			}
			if _, err := doccodec.InsertBatchJSON(legacyCol, seedIDs, seedDocs); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("InsertBatchJSON seed: %v", err)
			}
			if err := mgr.FlushAll(); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("FlushAll seed: %v", err)
			}
			if err := backend.Checkpoint(); err != nil {
				_ = mgr.Close()
				_ = closeDB()
				t.Fatalf("Checkpoint seed: %v", err)
			}
			if err := mgr.Close(); err != nil {
				_ = closeDB()
				t.Fatalf("mgr.Close seed: %v", err)
			}
			if err := closeDB(); err != nil {
				t.Fatalf("closeDB seed: %v", err)
			}

			// 2. Reopen with EnableEngineRLS=false: must drop both "status" and "tenant_id"
			// while keeping "start_ns_desc" and all other active secondary indexes intact.
			ts, err := OpenTraceStore(dir, TraceStoreOptions{
				DisableColumnar: disableColumnar,
				EnableEngineRLS: false,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore(non-RLS upgrade): %v", err)
			}
			col := ts.spansCollection()
			if m7HasScalarIndex(col, "status") {
				_ = ts.Close()
				t.Fatalf("expected unused 'status' index to be dropped on open, got indexes=%+v", col.MetaView().Indexes)
			}
			if m7HasScalarIndex(col, "tenant_id") {
				_ = ts.Close()
				t.Fatalf("expected non-RLS 'tenant_id' index to be dropped on open, got indexes=%+v", col.MetaView().Indexes)
			}
			for _, keepIdx := range []string{"trace_id", "session_id", "agent_id", "repo", "model", "tool_name", "start_ns", "start_ns_desc"} {
				if !m7HasScalarIndex(col, keepIdx) {
					_ = ts.Close()
					t.Fatalf("expected index %q to be preserved on ColSpans", keepIdx)
				}
			}

			// Verify status and non-RLS tenant_id filters across both default (columnar/indexed)
			// and explicit MaxScanSpans (scanFilteredSpans row-scan post-filter) paths.
			errList, err := ts.ListTraces(ctx, ListTracesQuery{Status: "error", Limit: 10})
			if err != nil {
				_ = ts.Close()
				t.Fatalf("ListTraces(Status=error): %v", err)
			}
			if len(errList.Traces) != 2 || errList.Traces[0].TraceID != "m7-beta-err" || errList.Traces[1].TraceID != "m7-alpha-err" {
				_ = ts.Close()
				t.Fatalf("ListTraces(Status=error) = %+v, want [m7-beta-err, m7-alpha-err]", errList.Traces)
			}
			okList, err := ts.ListTraces(ctx, ListTracesQuery{Status: "OK", MaxScanSpans: 100, Limit: 10})
			if err != nil {
				_ = ts.Close()
				t.Fatalf("ListTraces(Status=OK row-scan): %v", err)
			}
			if len(okList.Traces) != 1 || okList.Traces[0].TraceID != "m7-alpha-ok" {
				_ = ts.Close()
				t.Fatalf("ListTraces(Status=OK row-scan) = %+v, want [m7-alpha-ok]", okList.Traces)
			}

			alphaScope := &SecurityContext{TenantID: "tenant-alpha"}
			for _, maxScan := range []int{0, 100} {
				tList, err := ts.ListTraces(ctx, ListTracesQuery{
					Scope:        alphaScope,
					MaxScanSpans: maxScan,
					Limit:        10,
				})
				if err != nil {
					_ = ts.Close()
					t.Fatalf("ListTraces(non-RLS TenantID, maxScan=%d): %v", maxScan, err)
				}
				if len(tList.Traces) != 2 || tList.Traces[0].TraceID != "m7-alpha-err" || tList.Traces[1].TraceID != "m7-alpha-ok" {
					_ = ts.Close()
					t.Fatalf("ListTraces(non-RLS TenantID, maxScan=%d) = %+v, want [m7-alpha-err, m7-alpha-ok]", maxScan, tList.Traces)
				}
			}
			// Combined selective index (session_id) + non-RLS tenant post-filter.
			combinedList, err := ts.ListTraces(ctx, ListTracesQuery{
				SessionID:    "sess-a",
				Status:       "error",
				Scope:        alphaScope,
				MaxScanSpans: 100,
				Limit:        10,
			})
			if err != nil {
				_ = ts.Close()
				t.Fatalf("ListTraces(combined session+status+tenant): %v", err)
			}
			if len(combinedList.Traces) != 1 || combinedList.Traces[0].TraceID != "m7-alpha-err" {
				_ = ts.Close()
				t.Fatalf("ListTraces(combined) = %+v, want [m7-alpha-err]", combinedList.Traces)
			}
			for _, win := range []time.Duration{time.Hour, 7 * 24 * time.Hour} {
				roll, err := ts.ComputeRollups(ctx, RollupQuery{Window: win, Scope: alphaScope})
				if err != nil {
					_ = ts.Close()
					t.Fatalf("ComputeRollups(non-RLS TenantID, win=%s): %v", win, err)
				}
				if roll.TotalSpans != 2 || roll.ErrorSpans != 1 || roll.InputTokens != 250 {
					_ = ts.Close()
					t.Fatalf("ComputeRollups(non-RLS TenantID, win=%s) = %+v, want 2 spans / 1 err / 250 in", win, roll)
				}
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close(non-RLS): %v", err)
			}

			// 3. Idempotent second non-RLS reopen (already dropped).
			ts2, err := OpenTraceStore(dir, TraceStoreOptions{
				DisableColumnar: disableColumnar,
				EnableEngineRLS: false,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore(idempotent non-RLS reopen): %v", err)
			}
			if m7HasScalarIndex(ts2.spansCollection(), "status") || m7HasScalarIndex(ts2.spansCollection(), "tenant_id") {
				_ = ts2.Close()
				t.Fatal("expected status and tenant_id indexes to remain absent on second non-RLS open")
			}
			if err := ts2.Close(); err != nil {
				t.Fatalf("Close(second non-RLS): %v", err)
			}

			// 4. Reopen with EnableEngineRLS=true: must recreate/backfill "tenant_id"
			// while keeping "status" absent, and serve tenant-enforced RLS queries accurately.
			tsRLS, err := OpenTraceStore(dir, TraceStoreOptions{
				DisableColumnar: disableColumnar,
				EnableEngineRLS: true,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore(EnableEngineRLS=true): %v", err)
			}
			if !tsRLS.EngineRLSEnabled() {
				_ = tsRLS.Close()
				t.Fatal("expected EngineRLSEnabled()=true")
			}
			if m7HasScalarIndex(tsRLS.spansCollection(), "status") {
				_ = tsRLS.Close()
				t.Fatal("expected 'status' index to remain absent under EnableEngineRLS=true")
			}
			if !m7HasScalarIndex(tsRLS.spansCollection(), "tenant_id") {
				_ = tsRLS.Close()
				t.Fatal("expected 'tenant_id' index to be present under EnableEngineRLS=true")
			}

			ctxBeta := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-beta"})
			betaScope := &SecurityContext{TenantID: "tenant-beta"}
			for _, maxScan := range []int{0, 100} {
				rlsList, err := tsRLS.ListTraces(ctxBeta, ListTracesQuery{
					Scope:        betaScope,
					MaxScanSpans: maxScan,
					Limit:        10,
				})
				if err != nil {
					_ = tsRLS.Close()
					t.Fatalf("RLS ListTraces(tenant-beta, maxScan=%d): %v", maxScan, err)
				}
				if len(rlsList.Traces) != 1 || rlsList.Traces[0].TraceID != "m7-beta-err" {
					_ = tsRLS.Close()
					t.Fatalf("RLS ListTraces(tenant-beta, maxScan=%d) = %+v, want [m7-beta-err]", maxScan, rlsList.Traces)
				}
			}
			rlsRoll, err := tsRLS.ComputeRollups(ctxBeta, RollupQuery{Window: 7 * 24 * time.Hour, Scope: betaScope})
			if err != nil {
				_ = tsRLS.Close()
				t.Fatalf("RLS ComputeRollups(tenant-beta): %v", err)
			}
			if rlsRoll.TotalSpans != 1 || rlsRoll.ErrorSpans != 1 || rlsRoll.InputTokens != 200 {
				_ = tsRLS.Close()
				t.Fatalf("RLS ComputeRollups(tenant-beta) = %+v, want 1 span / 1 err / 200 in", rlsRoll)
			}
			if err := tsRLS.Close(); err != nil {
				t.Fatalf("Close(EnableEngineRLS=true): %v", err)
			}
		})
	}
}
