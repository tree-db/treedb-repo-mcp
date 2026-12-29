package doccodec_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

func openTestCollection(t *testing.T, format collections.DocumentFormat) (*collections.Collection, func()) {
	t.Helper()
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, t.TempDir())
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff

	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	meta := &collections.CollectionMeta{
		Name: "docs",
		Options: collections.CollectionOptions{
			DocumentFormat: format,
		},
		Indexes: []collections.IndexDefinition{
			{Name: "tag", Field: "tag", ValueType: collections.IndexValueString},
			{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
		},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:    "lexical",
			Version: collections.TextIndexVersionV2,
			Fields: []collections.TextIndexField{
				{Field: "body", Weight: 1.0},
			},
		}},
	}
	if _, err := mgr.CreateCollection(meta); err != nil {
		_ = mgr.Close()
		_ = closeDB()
		t.Fatalf("create collection: %v", err)
	}
	col, err := mgr.OpenCollection("docs")
	if err != nil {
		_ = mgr.Close()
		_ = closeDB()
		t.Fatalf("open collection: %v", err)
	}
	cleanup := func() {
		_ = mgr.FlushAll()
		_ = mgr.Close()
		_ = closeDB()
	}
	return col, cleanup
}

func TestDocCodecRoundTripBothFormats(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format collections.DocumentFormat
	}{
		{name: "json", format: collections.DocumentFormatJSON},
		{name: "template-v1", format: collections.DocumentFormatTemplateV1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			col, cleanup := openTestCollection(t, tc.format)
			defer cleanup()

			wantT1 := tc.format == collections.DocumentFormatTemplateV1
			if got := doccodec.IsTemplateV1(col); got != wantT1 {
				t.Fatalf("IsTemplateV1 = %v, want %v", got, wantT1)
			}
			if got := doccodec.IsJSON(col); got != !wantT1 {
				t.Fatalf("IsJSON = %v, want %v", got, !wantT1)
			}

			// Single InsertJSON with dotted nested map keys (AckBy/DeliveredBy shape).
			doc0 := []byte(`{"id":"p1#0","tag":"alpha","body":"chiral waveguide alpha","chunk_parent":"p1","chunk_ordinal":0,"chunk_kind":"chunk","ack_by":{"codex-5.4":1700000001,"host.local":1700000002}}`)
			if _, err := doccodec.InsertJSON(col, []byte("p1#0"), doc0); err != nil {
				t.Fatalf("InsertJSON: %v", err)
			}

			// Batch InsertBatchJSON.
			doc1 := []byte(`{"id":"p1#1","tag":"alpha","body":"photonic crystal beta","chunk_parent":"p1","chunk_ordinal":1,"chunk_kind":"chunk"}`)
			doc2 := []byte(`{"id":"p2#0","tag":"beta","body":"superconducting gamma","chunk_parent":"p2","chunk_ordinal":0,"chunk_kind":"chunk"}`)
			if _, err := doccodec.InsertBatchJSON(col, [][]byte{[]byte("p1#1"), []byte("p2#0")}, [][]byte{doc1, doc2}); err != nil {
				t.Fatalf("InsertBatchJSON: %v", err)
			}

			// GetJSON verifies dotted keys round-trip cleanly.
			got0, err := doccodec.GetJSON(col, []byte("p1#0"))
			if err != nil {
				t.Fatalf("GetJSON: %v", err)
			}
			var parsed0 struct {
				Body  string           `json:"body"`
				AckBy map[string]int64 `json:"ack_by"`
			}
			if err := json.Unmarshal(got0, &parsed0); err != nil {
				t.Fatalf("unmarshal GetJSON: %v (raw=%q)", err, string(got0))
			}
			if parsed0.AckBy["codex-5.4"] != 1700000001 || parsed0.AckBy["host.local"] != 1700000002 {
				t.Fatalf("dotted AckBy mismatch: %+v", parsed0.AckBy)
			}

			// UpdateJSON + UpsertJSON + UpdateBatchJSON.
			updated0 := []byte(`{"id":"p1#0","tag":"alpha","body":"chiral waveguide updated","chunk_parent":"p1","chunk_ordinal":0,"chunk_kind":"chunk","ack_by":{"codex-5.4":1700000009}}`)
			if _, _, err := doccodec.UpdateJSON(col, []byte("p1#0"), updated0); err != nil {
				t.Fatalf("UpdateJSON: %v", err)
			}
			if inserted, err := doccodec.UpsertJSON(col, []byte("p3#0"), []byte(`{"id":"p3#0","tag":"gamma","body":"upserted delta","chunk_parent":"p3","chunk_ordinal":0,"chunk_kind":"chunk"}`)); err != nil || !inserted {
				t.Fatalf("UpsertJSON insert: inserted=%v err=%v", inserted, err)
			}
			if inserted, err := doccodec.UpsertJSON(col, []byte("p3#0"), []byte(`{"id":"p3#0","tag":"gamma","body":"upserted delta v2","chunk_parent":"p3","chunk_ordinal":0,"chunk_kind":"chunk"}`)); err != nil || inserted {
				t.Fatalf("UpsertJSON update: inserted=%v err=%v", inserted, err)
			}
			if _, err := doccodec.UpdateBatchJSON(col, [][]byte{[]byte("p2#0")}, [][]byte{[]byte(`{"id":"p2#0","tag":"beta","body":"superconducting gamma v2","chunk_parent":"p2","chunk_ordinal":0,"chunk_kind":"chunk"}`)}); err != nil {
				t.Fatalf("UpdateBatchJSON: %v", err)
			}

			// Reader + GetIntoJSON + ForEachJSON.
			reader, err := doccodec.NewReader(col)
			if err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			var rawBuf []byte
			gotBuf, rawBuf, found, err := reader.GetIntoJSON([]byte("p1#0"), rawBuf)
			if err != nil || !found {
				t.Fatalf("GetIntoJSON: found=%v err=%v", found, err)
			}
			if err := json.Unmarshal(gotBuf, &parsed0); err != nil || parsed0.Body != "chiral waveguide updated" {
				t.Fatalf("GetIntoJSON body=%q err=%v", parsed0.Body, err)
			}
			_ = reader.Close()

			seen := 0
			if err := doccodec.ForEachJSON(col, 2, func(_, doc []byte) error {
				var m map[string]any
				if err := json.Unmarshal(doc, &m); err != nil {
					return err
				}
				seen++
				return nil
			}); err != nil {
				t.Fatalf("ForEachJSON: %v", err)
			}
			if seen != 4 {
				t.Fatalf("ForEachJSON count=%d, want 4", seen)
			}

			// SearchText + MaterializeTextResults + SearchHybrid + MaterializeHybridResults.
			ctx := context.Background()
			fetchOpts := doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col)
			if len(fetchOpts.ExcludePaths) != 1 || fetchOpts.ExcludePaths[0] != "embedding" {
				t.Fatalf("DocumentFetchOptionsExcludingEmbedding(%s) ExcludePaths=%v, want [embedding]", tc.name, fetchOpts.ExcludePaths)
			}
			if gotStrat := doccodec.HybridScalarFilterStrategy(col); gotStrat != collections.HybridScalarFilterStrategyIndexStatePostfilter {
				t.Fatalf("HybridScalarFilterStrategy(%s) = %q, want %q", tc.name, gotStrat, collections.HybridScalarFilterStrategyIndexStatePostfilter)
			}
			tResp, err := col.SearchText(collections.TextSearchOptions{
				IndexName:            "lexical",
				Query:                "waveguide",
				TopK:                 5,
				IncludeDocuments:     true,
				DocumentFetchOptions: fetchOpts,
			})
			if err != nil {
				t.Fatalf("SearchText: %v", err)
			}
			if err := doccodec.MaterializeTextResults(col, tResp.Results); err != nil {
				t.Fatalf("MaterializeTextResults: %v", err)
			}
			if len(tResp.Results) != 1 {
				t.Fatalf("SearchText len=%d, want 1", len(tResp.Results))
			}
			var m map[string]any
			if err := json.Unmarshal(tResp.Results[0].Document, &m); err != nil || m["body"] != "chiral waveguide updated" {
				t.Fatalf("SearchText materialized doc=%q err=%v", string(tResp.Results[0].Document), err)
			}

			hResp, err := col.SearchHybrid(collections.HybridSearchOptions{
				Context:              ctx,
				TopK:                 5,
				IncludeDocuments:     true,
				DocumentFetchOptions: fetchOpts,
				ScalarFilter: &collections.HybridScalarFilter{
					IndexName: "tag",
					Value:     "alpha",
				},
				ScalarFilterStrategy: doccodec.HybridScalarFilterStrategy(col),
				Text: &collections.HybridTextQuery{
					IndexName: "lexical",
					Query:     "waveguide",
				},
			})
			if err != nil {
				t.Fatalf("SearchHybrid: %v", err)
			}
			if err := doccodec.MaterializeHybridResults(col, hResp.Results); err != nil {
				t.Fatalf("MaterializeHybridResults: %v", err)
			}
			if len(hResp.Results) != 1 {
				t.Fatalf("SearchHybrid len=%d, want 1", len(hResp.Results))
			}
			if err := json.Unmarshal(hResp.Results[0].Document, &m); err != nil || m["body"] != "chiral waveguide updated" {
				t.Fatalf("SearchHybrid materialized doc=%q err=%v", string(hResp.Results[0].Document), err)
			}

			// ChunkChildren + DeleteChunkedDocuments.
			children, err := doccodec.ChunkChildren(col, []byte("p1"))
			if err != nil {
				t.Fatalf("ChunkChildren: %v", err)
			}
			if len(children) != 2 || string(children[0]) != "p1#0" || string(children[1]) != "p1#1" {
				t.Fatalf("ChunkChildren got %q, want [p1#0 p1#1]", children)
			}
			deleted, err := doccodec.DeleteChunkedDocuments(col, [][]byte{[]byte("p1")})
			if err != nil || deleted != 2 {
				t.Fatalf("DeleteChunkedDocuments: deleted=%d err=%v", deleted, err)
			}
			afterChildren, err := doccodec.ChunkChildren(col, []byte("p1"))
			if err != nil || len(afterChildren) != 0 {
				t.Fatalf("ChunkChildren after delete: len=%d err=%v", len(afterChildren), err)
			}
		})
	}
}

func TestScanChunkChildIDsByPrefix_SkipsKeysBeforeHash(t *testing.T) {
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, t.TempDir())
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff

	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open backend: %v", err)
	}
	defer closeDB()

	mgr := collections.NewCollectionManager(backend)
	defer mgr.Close()

	// Create a TemplateV1 collection WITHOUT a chunk_parent index so ChunkChildren
	// and DeleteChunkedDocuments exercise scanChunkChildIDsByPrefix.
	meta := &collections.CollectionMeta{
		Name: "no_parent_idx",
		Options: collections.CollectionOptions{
			DocumentFormat: collections.DocumentFormatTemplateV1,
		},
	}
	if _, err := mgr.CreateCollection(meta); err != nil {
		t.Fatalf("create collection: %v", err)
	}
	col, err := mgr.OpenCollection("no_parent_idx")
	if err != nil {
		t.Fatalf("open collection: %v", err)
	}

	// ASCII order: '"' (0x22) < '#' (0x23) < '$' (0x24).
	// Key `p1"sibling` sorts strictly after `p1"` (the start cursor) and strictly
	// before `p1#0` (the first true child). Prefix scanning MUST skip it instead
	// of stopping early.
	ids := [][]byte{
		[]byte(`p1"sibling`),
		[]byte("p1#0"),
		[]byte("p1#1"),
		[]byte("p1$after"),
	}
	docs := [][]byte{
		[]byte(`{"id":"p1\"sibling","kind":"unrelated"}`),
		[]byte(`{"id":"p1#0","kind":"chunk"}`),
		[]byte(`{"id":"p1#1","kind":"chunk"}`),
		[]byte(`{"id":"p1$after","kind":"unrelated"}`),
	}
	if _, err := doccodec.InsertBatchJSON(col, ids, docs); err != nil {
		t.Fatalf("InsertBatchJSON: %v", err)
	}

	children, err := doccodec.ChunkChildren(col, []byte("p1"))
	if err != nil {
		t.Fatalf("ChunkChildren: %v", err)
	}
	if len(children) != 2 || string(children[0]) != "p1#0" || string(children[1]) != "p1#1" {
		t.Fatalf("ChunkChildren got %q, want [p1#0 p1#1]", children)
	}

	deleted, err := doccodec.DeleteChunkedDocuments(col, [][]byte{[]byte("p1")})
	if err != nil || deleted != 2 {
		t.Fatalf("DeleteChunkedDocuments: deleted=%d err=%v, want deleted=2 err=nil", deleted, err)
	}

	// Verify unrelated keys before and after '#' were NOT touched.
	for _, keepID := range [][]byte{[]byte(`p1"sibling`), []byte("p1$after")} {
		raw, err := doccodec.GetJSON(col, keepID)
		if err != nil || len(raw) == 0 {
			t.Fatalf("expected unrelated key %q to remain intact: len=%d err=%v", string(keepID), len(raw), err)
		}
	}
	afterChildren, err := doccodec.ChunkChildren(col, []byte("p1"))
	if err != nil || len(afterChildren) != 0 {
		t.Fatalf("ChunkChildren after delete: len=%d err=%v", len(afterChildren), err)
	}
}

func TestUpdateBatchJSONContext_RLSAtomicBatch(t *testing.T) {
	for _, format := range []collections.DocumentFormat{
		collections.DocumentFormatJSON,
		collections.DocumentFormatTemplateV1,
	} {
		t.Run(string(format), func(t *testing.T) {
			opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, t.TempDir())
			opts.BackgroundCheckpointInterval = -1
			opts.BackgroundCheckpointIdleDuration = -1
			opts.BackgroundIndexVacuumInterval = -1
			opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff

			backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
			if err != nil {
				t.Fatalf("open backend: %v", err)
			}
			defer closeDB()

			mgr := collections.NewCollectionManager(backend)
			defer mgr.Close()

			meta := &collections.CollectionMeta{
				Name:    "rls_batch_" + string(format),
				Options: collections.CollectionOptions{DocumentFormat: format},
			}
			if _, err := mgr.CreateCollection(meta); err != nil {
				t.Fatalf("CreateCollection: %v", err)
			}
			col, err := mgr.OpenCollection(meta.Name)
			if err != nil {
				t.Fatalf("OpenCollection: %v", err)
			}
			ids := [][]byte{[]byte("a1"), []byte("a2"), []byte("b1")}
			docs := [][]byte{
				[]byte(`{"id":"a1","tenant_id":"tenant-a","v":"1"}`),
				[]byte(`{"id":"a2","tenant_id":"tenant-a","v":"1"}`),
				[]byte(`{"id":"b1","tenant_id":"tenant-b","v":"1"}`),
			}
			if _, err := doccodec.InsertBatchJSON(col, ids, docs); err != nil {
				t.Fatalf("InsertBatchJSON: %v", err)
			}
			col.SetRLSPolicy(collections.RLSPolicy{Enabled: true, TenantField: "tenant_id"})

			ctxBypass := collections.WithPrincipal(context.Background(), collections.Principal{AllowBypass: true})
			ctxA := collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-a"})

			// Bypass updates multiple documents atomically in a single UpdateBatchContext call.
			if err := doccodec.UpdateBatchJSONContext(ctxBypass, col,
				[][]byte{[]byte("a1"), []byte("a2")},
				[][]byte{
					[]byte(`{"id":"a1","tenant_id":"tenant-a","v":"2"}`),
					[]byte(`{"id":"a2","tenant_id":"tenant-a","v":"2"}`),
				},
			); err != nil {
				t.Fatalf("UpdateBatchJSONContext(bypass): %v", err)
			}
			if stats := col.LastUpdateStats(); stats.Matched != 2 || stats.Modified != 2 {
				t.Fatalf("expected single atomic batch of 2 updates, got stats=%+v", stats)
			}

			// Tenant-scoped caller updates its own rows and skips hidden b1 without modifying it.
			// Place hidden b1 and a missing ID BEFORE a1 with a brand-new JSON shape so
			// TemplateV1 verifies each replacement carries its own template definition.
			if err := doccodec.UpdateBatchJSONContext(ctxA, col,
				[][]byte{[]byte("missing"), []byte("b1"), []byte("a1")},
				[][]byte{
					[]byte(`{"id":"missing","tenant_id":"tenant-a","brand_new_shape":"x","v":"3"}`),
					[]byte(`{"id":"b1","tenant_id":"tenant-a","brand_new_shape":"hijack","v":"hijack"}`),
					[]byte(`{"id":"a1","tenant_id":"tenant-a","brand_new_shape":"ok","v":"3"}`),
				},
			); err != nil {
				t.Fatalf("UpdateBatchJSONContext(tenant-a): %v", err)
			}
			if stats := col.LastUpdateStats(); stats.Matched != 1 || stats.Modified != 1 {
				t.Fatalf("expected tenant-a matched=1 modified=1, got stats=%+v", stats)
			}
			rawB1, err := doccodec.GetJSONContext(ctxBypass, col, []byte("b1"))
			if err != nil {
				t.Fatalf("GetJSONContext(b1): %v", err)
			}
			var obj map[string]any
			if err := json.Unmarshal(rawB1, &obj); err != nil || obj["v"] != "1" {
				t.Fatalf("hidden tenant-b row mutated: %q err=%v", string(rawB1), err)
			}

			// Canceled contexts must fail without mutating rows on both RLS-bypass
			// and non-RLS paths.
			canceledBypass, cancelBypass := context.WithCancel(ctxBypass)
			cancelBypass()
			if err := doccodec.UpdateBatchJSONContext(canceledBypass, col,
				[][]byte{[]byte("a1")},
				[][]byte{[]byte(`{"id":"a1","tenant_id":"tenant-a","v":"canceled"}`)},
			); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on RLS bypass path, got %v", err)
			}
			col.SetRLSPolicy(collections.RLSPolicy{})
			canceledNoRLS, cancelNoRLS := context.WithCancel(context.Background())
			cancelNoRLS()
			if err := doccodec.UpdateBatchJSONContext(canceledNoRLS, col,
				[][]byte{[]byte("a1")},
				[][]byte{[]byte(`{"id":"a1","tenant_id":"tenant-a","v":"canceled-norls"}`)},
			); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on non-RLS path, got %v", err)
			}
		})
	}
}

func TestForEachJSONWithMaterializeError_SkipsCorruptTemplateV1(t *testing.T) {
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, t.TempDir())
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff

	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open backend: %v", err)
	}
	defer closeDB()

	mgr := collections.NewCollectionManager(backend)
	defer mgr.Close()

	meta := &collections.CollectionMeta{
		Name: "t1_corrupt_scan",
		Options: collections.CollectionOptions{
			DocumentFormat: collections.DocumentFormatTemplateV1,
		},
	}
	if _, err := mgr.CreateCollection(meta); err != nil {
		t.Fatalf("CreateCollection: %v", err)
	}
	col, err := mgr.OpenCollection("t1_corrupt_scan")
	if err != nil {
		t.Fatalf("OpenCollection: %v", err)
	}

	for _, id := range []string{"doc-1", "doc-2", "doc-3"} {
		if _, err := doccodec.InsertJSON(col, []byte(id), []byte(`{"id":"`+id+`","body":"ok"}`)); err != nil {
			t.Fatalf("InsertJSON(%s): %v", id, err)
		}
	}

	// Inject corrupt TD1D bytes for doc-2 before TemplateV1 materialization.
	doccodec.SetForEachRawTransformForTest(func(id, raw []byte) []byte {
		if bytes.Equal(id, []byte("doc-2")) {
			return []byte("TD1D\xff\xff\xff\xff")
		}
		return raw
	})
	defer doccodec.SetForEachRawTransformForTest(nil)

	// Strict ForEachJSON aborts on the corrupt middle row.
	if err := doccodec.ForEachJSON(col, 64, func(_, _ []byte) error { return nil }); err == nil {
		t.Fatalf("expected strict ForEachJSON to fail on corrupt TemplateV1 row")
	}

	// Best-effort policy skips doc-2 and visits readable rows on both sides.
	var seen, skipped []string
	if err := doccodec.ForEachJSONWithMaterializeError(col, 64, func(id []byte, _ error) error {
		skipped = append(skipped, string(id))
		return nil
	}, func(id, _ []byte) error {
		seen = append(seen, string(id))
		return nil
	}); err != nil {
		t.Fatalf("ForEachJSONWithMaterializeError skip policy: %v", err)
	}
	if len(skipped) != 1 || skipped[0] != "doc-2" {
		t.Fatalf("skipped = %v, want [doc-2]", skipped)
	}
	if len(seen) != 2 || seen[0] != "doc-1" || seen[1] != "doc-3" {
		t.Fatalf("seen = %v, want [doc-1 doc-3]", seen)
	}

	// Returning a sentinel error from onMaterializeErr aborts immediately with that error.
	sentinel := errors.New("abort-on-corrupt")
	if err := doccodec.ForEachJSONWithMaterializeError(col, 64, func(_ []byte, _ error) error {
		return sentinel
	}, func(_, _ []byte) error { return nil }); !errors.Is(err, sentinel) {
		t.Fatalf("ForEachJSONWithMaterializeError abort err = %v, want %v", err, sentinel)
	}

	// ForEachJSONBounded charges every raw row (including corrupt doc-2) against maxRows
	// BEFORE TemplateV1 materialization, returning truncated=true when row 3 exists.
	var boundedSeen, boundedSkipped []string
	truncated, err := doccodec.ForEachJSONBounded(col, 64, 2, func(id []byte, _ error) error {
		boundedSkipped = append(boundedSkipped, string(id))
		return nil
	}, func(id, _ []byte) error {
		boundedSeen = append(boundedSeen, string(id))
		return nil
	})
	if err != nil {
		t.Fatalf("ForEachJSONBounded(maxRows=2): %v", err)
	}
	if !truncated {
		t.Fatalf("expected truncated=true for maxRows=2 over 3 docs")
	}
	if len(boundedSeen) != 1 || boundedSeen[0] != "doc-1" || len(boundedSkipped) != 1 || boundedSkipped[0] != "doc-2" {
		t.Fatalf("bounded(maxRows=2) seen=%v skipped=%v, want seen=[doc-1] skipped=[doc-2]", boundedSeen, boundedSkipped)
	}
	// Exact capacity (maxRows=3 over 3 docs) finishes with truncated=false.
	truncated3, err := doccodec.ForEachJSONBounded(col, 64, 3, func(_ []byte, _ error) error { return nil }, func(_, _ []byte) error { return nil })
	if err != nil || truncated3 {
		t.Fatalf("ForEachJSONBounded(maxRows=3) truncated=%v err=%v, want false nil", truncated3, err)
	}
}
