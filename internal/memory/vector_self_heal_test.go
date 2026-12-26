package memory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func agentMemoriesSegmentsDir(st *store.Store) string {
	dbDir := st.Config().DBDir()
	root := filepath.Join(dbDir, "column_assets")
	if store.IsLiveNestedMainDBLayout(dbDir) {
		root = filepath.Join(dbDir, "maindb", "column_assets")
	}
	return filepath.Join(root, store.ColAgentMemories, "column-assets", "assets", "segments")
}

func snapshotTCASegmentBytes(t *testing.T, segDir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(segDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", segDir, err)
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".tca") {
			continue
		}
		p := filepath.Join(segDir, e.Name())
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
		out[p] = raw
	}
	return out
}

// isolateAndCorruptVectorIndexAssets forces a fresh out-of-band vector index
// generation, reclaims prior generations, and overwrites ONLY the newly
// written vector-index .tca bytes in-place (keeping exact file lengths and
// leaving base typed-column data bytes intact). It returns a map of original
// base .tca file contents prior to corruption so callers can also simulate
// transient base-part corruption for failure-cooldown tests.
func isolateAndCorruptVectorIndexAssets(t *testing.T, ctx context.Context, st *store.Store) (map[string][]byte, uint64) {
	t.Helper()
	if err := st.Manager().FlushAll(); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}
	segDir := agentMemoriesSegmentsDir(st)
	before := snapshotTCASegmentBytes(t, segDir)

	rbStatus, err := st.AgentMemories.RebuildVectorIndex(store.VectorIndexName)
	if err != nil {
		t.Fatalf("out-of-band RebuildVectorIndex: %v", err)
	}
	genBeforeCorrupt := rbStatus.BaseGraphGeneration
	if err := st.AgentMemories.AdvanceColumnAssetDurableFallback(ctx); err != nil {
		t.Fatalf("AdvanceColumnAssetDurableFallback: %v", err)
	}
	if err := st.AgentMemories.CloseVectorIndexPreparedSearchCache(); err != nil {
		t.Fatalf("CloseVectorIndexPreparedSearchCache: %v", err)
	}
	if _, err := st.AgentMemories.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{
		TruncateUnpublishedTails: true,
	}); err != nil {
		t.Fatalf("ColumnAssetGC: %v", err)
	}

	after := snapshotTCASegmentBytes(t, segDir)
	corruptedAny := false
	baseFiles := make(map[string][]byte, len(after))
	for p, rawAfter := range after {
		rawBefore, existed := before[p]
		if !existed {
			corrupted := bytes.Repeat([]byte{0xff}, len(rawAfter))
			if err := os.WriteFile(p, corrupted, 0o644); err != nil {
				t.Fatalf("WriteFile(%s): %v", p, err)
			}
			corruptedAny = true
			continue
		}
		baseFiles[p] = append([]byte(nil), rawAfter...)
		if len(rawAfter) > len(rawBefore) {
			mut := append([]byte(nil), rawAfter...)
			for i := len(rawBefore); i < len(mut); i++ {
				mut[i] = 0xff
			}
			if err := os.WriteFile(p, mut, 0o644); err != nil {
				t.Fatalf("WriteFile(%s): %v", p, err)
			}
			corruptedAny = true
		}
	}
	if !corruptedAny {
		t.Fatalf("expected RebuildVectorIndex to write vector-index .tca bytes in %s", segDir)
	}
	if err := st.AgentMemories.CloseVectorIndexPreparedSearchCache(); err != nil {
		t.Fatalf("CloseVectorIndexPreparedSearchCache post-corrupt: %v", err)
	}

	// Sanity-check that SearchVectorIndex now fails with ErrVectorIndexSearchUnavailable.
	qVec, err := st.EmbedQuery(ctx, "CommandWAL durability invariant")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	sResp, sErr := st.AgentMemories.SearchVectorIndex(collections.VectorIndexSearchOptions{
		Context:                   ctx,
		IndexName:                 store.VectorIndexName,
		Query:                     qVec,
		TopK:                      5,
		EfSearch:                  32,
		QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName:        store.VectorQuantizedIndexName,
		QuantizedRerankCandidates: 16,
	})
	if sErr == nil || (!errors.Is(sErr, collections.ErrVectorIndexSearchUnavailable) && sResp.Status.State != collections.VectorIndexStateColumnGraphUnavailable) {
		t.Fatalf("expected SearchVectorIndex unavailable/corrupt failure after corruption, got status=%+v err=%v", sResp.Status, sErr)
	}
	return baseFiles, genBeforeCorrupt
}

func hasFallbackNote(notes []string) bool {
	for _, n := range notes {
		if strings.Contains(n, "memory_vector_unavailable_fallback") {
			return true
		}
	}
	return false
}

func TestMemoryRecall_SelfHealsUnavailableVectorIndexOnFirstQuery(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestMemoryStore(t, true)
	svc := memory.NewService(st)

	m1, err := svc.Retain(ctx, memory.RetainInput{
		Namespace:          "global",
		Kind:               "invariant",
		Tier:               "semantic",
		Title:              "TreeDB quantized HNSW vector self-heal",
		Body:               "ColumnStore vector indexes automatically self-heal corrupted or mismatched schema_hash assets on first Recall.",
		Tags:               []string{"treedb", "vector"},
		VerificationStatus: "test_verified",
	})
	if err != nil {
		t.Fatalf("Retain m1: %v", err)
	}
	_, err = svc.Retain(ctx, memory.RetainInput{
		Namespace: "global",
		Kind:      "fact",
		Title:     "Unrelated UI theme note",
		Body:      "Dashboard uses warm cream background palette.",
		Tags:      []string{"ui"},
	})
	if err != nil {
		t.Fatalf("Retain m2: %v", err)
	}

	// 1. Hybrid mode self-heals on first query with 0 fallback notes.
	isolateAndCorruptVectorIndexAssets(t, ctx, st)
	hybResp, err := svc.Recall(ctx, memory.RecallOptions{
		Query:     "quantized HNSW vector self-heal schema_hash",
		Namespace: "global",
		Mode:      "hybrid",
		TopK:      5,
	})
	if err != nil {
		t.Fatalf("Recall(hybrid) on corrupted vector index: %v", err)
	}
	if hybResp.Mode != "hybrid" {
		t.Fatalf("expected Mode=hybrid after self-heal, got %q (notes=%v)", hybResp.Mode, hybResp.Notes)
	}
	if hasFallbackNote(hybResp.Notes) {
		t.Fatalf("expected 0 memory_vector_unavailable_fallback notes after self-heal, got %v", hybResp.Notes)
	}
	if len(hybResp.Memories) == 0 || hybResp.Memories[0].ID != m1.ID {
		t.Fatalf("expected m1 (%s) first in hybrid recall, got %+v", m1.ID, hybResp.Memories)
	}

	// 2. Pure vector mode self-heals on first query without returning an error.
	isolateAndCorruptVectorIndexAssets(t, ctx, st)
	vecResp, err := svc.Recall(ctx, memory.RecallOptions{
		Query:     "quantized HNSW vector self-heal schema_hash",
		Namespace: "global",
		Mode:      "vector",
		TopK:      5,
	})
	if err != nil {
		t.Fatalf("Recall(vector) on corrupted vector index: %v", err)
	}
	if vecResp.Mode != "vector" {
		t.Fatalf("expected Mode=vector after self-heal, got %q (notes=%v)", vecResp.Mode, vecResp.Notes)
	}
	if hasFallbackNote(vecResp.Notes) {
		t.Fatalf("expected 0 fallback notes in vector mode, got %v", vecResp.Notes)
	}
	if len(vecResp.Memories) == 0 || vecResp.Memories[0].ID != m1.ID {
		t.Fatalf("expected m1 (%s) first in vector recall, got %+v", m1.ID, vecResp.Memories)
	}

	// 3. OnlineDeltaActive == true path (where a live 1-row online delta sits
	// atop an active BaseGraphGeneration > 0 whose .tca assets then become
	// corrupt/unavailable on disk, causing SearchVectorIndex to wrap
	// collections.ErrVectorIndexSearchUnavailable) also self-heals on first query.
	seedBaseDoc, err := json.Marshal(map[string]any{
		"id":                  "mem_online_base_seed",
		"namespace":           "global",
		"kind":                "fact",
		"tier":                "semantic",
		"verification_status": "test_verified",
		"title":               "Seed base part before isolating base graph TCA range",
		"tags_text":           "seed",
		"linked_text":         "",
		"observations":        "Advances ColumnStore manifest so RebuildVectorIndex emits isolated vector-only TCA bytes.",
		"body":                "Advances ColumnStore manifest so RebuildVectorIndex emits isolated vector-only TCA bytes.",
		"active":              true,
		"valid_from":          int64(1700000000),
		"updated_at":          int64(1700000000),
	})
	if err != nil {
		t.Fatalf("json.Marshal(seedBaseDoc): %v", err)
	}
	seedBaseVecs, err := st.EmbedTexts(ctx, [][]byte{[]byte("Seed base part before isolating base graph TCA range")})
	if err != nil {
		t.Fatalf("EmbedTexts(seedBase): %v", err)
	}
	if err := st.InsertBatchWithVectors(st.AgentMemories, [][]byte{[]byte("mem_online_base_seed")}, [][]byte{seedBaseDoc}, seedBaseVecs); err != nil {
		t.Fatalf("InsertBatchWithVectors(seedBase): %v", err)
	}
	if err := st.Manager().FlushAll(); err != nil {
		t.Fatalf("FlushAll(seedBase): %v", err)
	}
	segDir := agentMemoriesSegmentsDir(st)
	beforeBaseGraph := snapshotTCASegmentBytes(t, segDir)
	if _, err := st.AgentMemories.RebuildVectorIndex(store.VectorIndexName); err != nil {
		t.Fatalf("RebuildVectorIndex(seedBase): %v", err)
	}
	if err := st.AgentMemories.AdvanceColumnAssetDurableFallback(ctx); err != nil {
		t.Fatalf("AdvanceColumnAssetDurableFallback(seedBase): %v", err)
	}
	if err := st.AgentMemories.CloseVectorIndexPreparedSearchCache(); err != nil {
		t.Fatalf("CloseVectorIndexPreparedSearchCache(seedBase): %v", err)
	}
	if _, err := st.AgentMemories.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{
		TruncateUnpublishedTails: true,
	}); err != nil {
		t.Fatalf("ColumnAssetGC(seedBase): %v", err)
	}
	afterBaseGraph := snapshotTCASegmentBytes(t, segDir)

	// Insert 1 online-delta row while the base graph is still clean so
	// OnlineDeltaActive=true with BaseGraphGeneration > 0 and OnlineDeltaVectors=1.
	deltaDoc, err := json.Marshal(map[string]any{
		"id":                  "mem_online_delta_01",
		"namespace":           "global",
		"kind":                "fact",
		"tier":                "semantic",
		"verification_status": "test_verified",
		"title":               "Online delta entry atop invalid base graph",
		"tags_text":           "delta",
		"linked_text":         "",
		"observations":        "Online delta mutation while base graph assets are corrupt.",
		"body":                "Online delta mutation while base graph assets are corrupt.",
		"active":              true,
		"valid_from":          int64(1700000000),
		"updated_at":          int64(1700000000),
	})
	if err != nil {
		t.Fatalf("json.Marshal(deltaDoc): %v", err)
	}
	deltaVecs, err := st.EmbedTexts(ctx, [][]byte{[]byte("Online delta entry atop invalid base graph")})
	if err != nil {
		t.Fatalf("EmbedTexts(delta): %v", err)
	}
	if err := st.InsertBatchWithVectors(st.AgentMemories, [][]byte{[]byte("mem_online_delta_01")}, [][]byte{deltaDoc}, deltaVecs); err != nil {
		t.Fatalf("InsertBatchWithVectors(delta): %v", err)
	}
	qVec, err := st.EmbedQuery(ctx, "quantized HNSW vector self-heal")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	// Warm the online-delta snapshot once while the base graph is clean so
	// onlineSnap pins baseGraphGeneration > 0 (matching live daemon steady state)
	// rather than falling back to delta-only full rehydration on first open.
	if _, warmErr := st.AgentMemories.SearchVectorIndex(collections.VectorIndexSearchOptions{
		Context:                   ctx,
		IndexName:                 store.VectorIndexName,
		Query:                     qVec,
		TopK:                      5,
		EfSearch:                  32,
		QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName:        store.VectorQuantizedIndexName,
		QuantizedRerankCandidates: 16,
	}); warmErr != nil {
		t.Fatalf("warm online-hybrid SearchVectorIndex: %v", warmErr)
	}

	// Now corrupt ONLY the isolated base-graph vector-index bytes recorded between
	// beforeBaseGraph and afterBaseGraph, leaving all typed-column data parts and
	// the live online-delta buffer intact.
	curSegs := snapshotTCASegmentBytes(t, segDir)
	corruptedBaseGraph := false
	for p, rawAfter := range afterBaseGraph {
		curRaw, ok := curSegs[p]
		if !ok {
			continue
		}
		rawBefore, existed := beforeBaseGraph[p]
		startOff := 0
		if existed {
			startOff = len(rawBefore)
		}
		endOff := len(rawAfter)
		if endOff > startOff && endOff <= len(curRaw) {
			mut := append([]byte(nil), curRaw...)
			for i := startOff; i < endOff; i++ {
				mut[i] = 0xff
			}
			if err := os.WriteFile(p, mut, 0o644); err != nil {
				t.Fatalf("WriteFile(%s): %v", p, err)
			}
			corruptedBaseGraph = true
		}
	}
	if !corruptedBaseGraph {
		t.Fatalf("expected isolated base-graph .tca bytes to corrupt")
	}
	if err := st.AgentMemories.CloseVectorIndexPreparedSearchCache(); err != nil {
		t.Fatalf("CloseVectorIndexPreparedSearchCache(delta): %v", err)
	}
	vsDelta, vsDeltaErr := st.AgentMemories.VectorIndexStatus(store.VectorIndexName)
	if vsDeltaErr != nil || !vsDelta.OnlineDeltaActive || vsDelta.BaseGraphGeneration == 0 {
		t.Fatalf("expected OnlineDeltaActive=true and BaseGraphGeneration>0 before Recall, got status=%+v err=%v", vsDelta, vsDeltaErr)
	}
	deltaResp, deltaSearchErr := st.AgentMemories.SearchVectorIndex(collections.VectorIndexSearchOptions{
		Context:                   ctx,
		IndexName:                 store.VectorIndexName,
		Query:                     qVec,
		TopK:                      5,
		EfSearch:                  32,
		QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName:        store.VectorQuantizedIndexName,
		QuantizedRerankCandidates: 16,
	})
	if deltaSearchErr == nil || (!errors.Is(deltaSearchErr, collections.ErrVectorIndexSearchUnavailable) && deltaResp.Status.State != collections.VectorIndexStateColumnGraphUnavailable) {
		t.Fatalf("expected online-delta SearchVectorIndex unavailable/corrupt error, got status=%+v err=%v", deltaResp.Status, deltaSearchErr)
	}
	deltaHealResp, err := svc.Recall(ctx, memory.RecallOptions{
		Query:     "quantized HNSW vector self-heal schema_hash",
		Namespace: "global",
		Mode:      "hybrid",
		TopK:      5,
	})
	if err != nil {
		t.Fatalf("Recall(hybrid) on online-delta unavailable base graph: %v", err)
	}
	if deltaHealResp.Mode != "hybrid" || hasFallbackNote(deltaHealResp.Notes) {
		t.Fatalf("expected Mode=hybrid with 0 fallback notes on online-delta heal, got mode=%q notes=%v", deltaHealResp.Mode, deltaHealResp.Notes)
	}
}

func TestMemoryRecall_ConcurrentWaitersDeduplicateViaHealEpoch(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestMemoryStore(t, true)
	svc := memory.NewService(st)

	for i := 0; i < 8; i++ {
		_, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "global",
			Kind:      "architecture",
			Title:     fmt.Sprintf("Concurrent vector recall invariant %d", i),
			Body:      fmt.Sprintf("Epoch-deduplicated vector index rebuild ensures single HNSW construction under parallel queries %d.", i),
			Tags:      []string{"concurrency"},
		})
		if err != nil {
			t.Fatalf("Retain(%d): %v", i, err)
		}
	}

	_, genBefore := isolateAndCorruptVectorIndexAssets(t, ctx, st)
	epochBefore := svc.VectorHealEpoch()

	const workers = 12
	startCh := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		mode := "hybrid"
		if w%2 == 1 {
			mode = "vector"
		}
		go func(workerID int, recallMode string) {
			defer wg.Done()
			<-startCh
			res, rErr := svc.Recall(ctx, memory.RecallOptions{
				Query:     "Epoch-deduplicated vector index rebuild single HNSW construction",
				Namespace: "global",
				Mode:      recallMode,
				TopK:      5,
			})
			if rErr != nil {
				errCh <- fmt.Errorf("worker %d (%s): %w", workerID, recallMode, rErr)
				return
			}
			if res.Mode != recallMode {
				errCh <- fmt.Errorf("worker %d: mode=%q want %q (notes=%v)", workerID, res.Mode, recallMode, res.Notes)
				return
			}
			if hasFallbackNote(res.Notes) {
				errCh <- fmt.Errorf("worker %d: unexpected fallback notes %v", workerID, res.Notes)
				return
			}
			if len(res.Memories) == 0 {
				errCh <- fmt.Errorf("worker %d: expected non-empty memories", workerID)
			}
		}(w, mode)
	}
	close(startCh)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	vsAfter, err := st.AgentMemories.VectorIndexStatus(store.VectorIndexName)
	if err != nil || !vsAfter.Loaded || vsAfter.RebuildNeeded {
		t.Fatalf("VectorIndexStatus after concurrent heal: status=%+v err=%v", vsAfter, err)
	}
	if vsAfter.BaseGraphGeneration < genBefore {
		t.Fatalf("expected BaseGraphGeneration >= %d after heal, got %d", genBefore, vsAfter.BaseGraphGeneration)
	}
	if gotEpoch := svc.VectorHealEpoch(); gotEpoch != epochBefore+1 {
		t.Fatalf("expected exactly 1 deduplicated vector rebuild (healEpoch %d -> %d), got %d",
			epochBefore, epochBefore+1, gotEpoch)
	}
}

func TestMemoryMaintain_HealsCorruptAgentMemoriesVectorIndex(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestMemoryStore(t, true)
	svc := memory.NewService(st)

	// Seed agent_memories documents directly via InsertBatchWithVectors without
	// building the vector index so InspectStorageHygiene and NeedsStorageCompaction
	// have 0 debt, isolating s.store.NeedsColumnHygiene(ctx) in maintainIfNeeded.
	const count = 6
	ids := make([][]byte, count)
	docs := make([][]byte, count)
	texts := make([][]byte, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("mem_maint_%02d", i+1)
		title := fmt.Sprintf("Global memory maintenance heal %02d", i+1)
		body := fmt.Sprintf("TryMaintainIfNeeded checks store.NeedsColumnHygiene to heal global-memory vector indexes %02d.", i+1)
		raw, err := json.Marshal(map[string]any{
			"id":                  id,
			"namespace":           "global",
			"kind":                "invariant",
			"tier":                "semantic",
			"verification_status": "test_verified",
			"title":               title,
			"tags_text":           "maintenance",
			"linked_text":         "",
			"observations":        body,
			"body":                body,
			"active":              true,
			"valid_from":          int64(1700000000),
			"updated_at":          int64(1700000000),
		})
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		ids[i] = []byte(id)
		docs[i] = raw
		texts[i] = []byte(title + "\n" + body)
	}
	vecs, err := st.EmbedTexts(ctx, texts)
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	if err := st.InsertBatchWithVectors(st.AgentMemories, ids, docs, vecs); err != nil {
		t.Fatalf("InsertBatchWithVectors: %v", err)
	}
	if err := st.Manager().FlushAll(); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	snap := st.InspectStorageHygiene(ctx)
	if snap.ReclaimableColumnSegments != 0 || snap.CompactReclaimableBytes >= 256<<10 {
		t.Fatalf("expected 0 storage compaction/GC debt before TryMaintainIfNeeded, got %+v", snap)
	}
	if textNeeds, err := st.NeedsStorageCompaction(); err != nil || textNeeds {
		t.Fatalf("expected NeedsStorageCompaction=false, got (%v, %v)", textNeeds, err)
	}

	stats, acquired, err := svc.TryMaintainIfNeeded(ctx)
	if err != nil {
		t.Fatalf("TryMaintainIfNeeded: %v", err)
	}
	if !acquired || !stats.Compacted {
		t.Fatalf("expected TryMaintainIfNeeded acquired=true Compacted=true via NeedsColumnHygiene, got acquired=%v stats=%+v", acquired, stats)
	}

	vs, err := st.AgentMemories.VectorIndexStatus(store.VectorIndexName)
	if err != nil || !vs.Loaded || vs.BaseGraphGeneration == 0 {
		t.Fatalf("expected loaded vector index after TryMaintainIfNeeded, got status=%+v err=%v", vs, err)
	}

	// Second call must be a clean no-op.
	stats2, acquired2, err := svc.TryMaintainIfNeeded(ctx)
	if err != nil {
		t.Fatalf("second TryMaintainIfNeeded: %v", err)
	}
	if !acquired2 || stats2.Compacted {
		t.Fatalf("expected second TryMaintainIfNeeded to be a no-op, got acquired=%v stats=%+v", acquired2, stats2)
	}
}

func TestMemoryRecall_ReadOnlyAndFailureCooldownContract(t *testing.T) {
	ctx := context.Background()

	t.Run("read_only_store_does_not_heal", func(t *testing.T) {
		st, cfg := openTestMemoryStore(t, true)
		svc := memory.NewService(st)
		m1, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "global",
			Kind:      "fact",
			Title:     "ReadOnly vector fallback contract",
			Body:      "ReadOnly stores never mutate disk to self-heal corrupted vector indexes.",
		})
		if err != nil {
			t.Fatalf("Retain: %v", err)
		}
		// Prepare a clean isolated vector-index .tca generation on the writable
		// store, close cleanly so store.Open(cfg, true) passes durable dependency
		// admission, and then corrupt the vector-index .tca bytes while roSt is
		// open read-only.
		segDir := agentMemoriesSegmentsDir(st)
		before := snapshotTCASegmentBytes(t, segDir)
		if _, err := st.AgentMemories.RebuildVectorIndex(store.VectorIndexName); err != nil {
			t.Fatalf("RebuildVectorIndex: %v", err)
		}
		if err := st.AgentMemories.AdvanceColumnAssetDurableFallback(ctx); err != nil {
			t.Fatalf("AdvanceColumnAssetDurableFallback: %v", err)
		}
		if err := st.AgentMemories.CloseVectorIndexPreparedSearchCache(); err != nil {
			t.Fatalf("CloseVectorIndexPreparedSearchCache: %v", err)
		}
		if _, err := st.AgentMemories.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{
			TruncateUnpublishedTails: true,
		}); err != nil {
			t.Fatalf("ColumnAssetGC: %v", err)
		}
		after := snapshotTCASegmentBytes(t, segDir)
		if err := st.Close(); err != nil {
			t.Fatalf("Close writable store: %v", err)
		}

		roSt, err := store.Open(cfg, true)
		if err != nil {
			t.Fatalf("store.Open(readOnly=true): %v", err)
		}
		defer roSt.Close()

		corruptedAny := false
		for p, rawAfter := range after {
			rawBefore, existed := before[p]
			if !existed {
				if err := os.WriteFile(p, bytes.Repeat([]byte{0xff}, len(rawAfter)), 0o644); err != nil {
					t.Fatalf("WriteFile(%s): %v", p, err)
				}
				corruptedAny = true
			} else if len(rawAfter) > len(rawBefore) {
				mut := append([]byte(nil), rawAfter...)
				for i := len(rawBefore); i < len(mut); i++ {
					mut[i] = 0xff
				}
				if err := os.WriteFile(p, mut, 0o644); err != nil {
					t.Fatalf("WriteFile(%s): %v", p, err)
				}
				corruptedAny = true
			}
		}
		if !corruptedAny {
			t.Fatalf("expected vector-index .tca bytes to corrupt for read-only test")
		}
		_ = roSt.AgentMemories.CloseVectorIndexPreparedSearchCache()
		roSvc := memory.NewService(roSt)

		if _, err := roSvc.Recall(ctx, memory.RecallOptions{
			Query:     "ReadOnly vector fallback contract",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		}); err == nil {
			t.Fatalf("expected mode=vector error on read-only store with corrupted vector index, got nil")
		}

		hyb, err := roSvc.Recall(ctx, memory.RecallOptions{
			Query:     "ReadOnly vector fallback contract",
			Namespace: "global",
			Mode:      "hybrid",
			TopK:      5,
		})
		if err != nil {
			t.Fatalf("Recall(hybrid) on read-only store: %v", err)
		}
		if hyb.Mode != "lexical" || !hasFallbackNote(hyb.Notes) {
			t.Fatalf("expected lexical fallback with memory_vector_unavailable_fallback note on read-only store, got mode=%q notes=%v", hyb.Mode, hyb.Notes)
		}
		if len(hyb.Memories) == 0 || hyb.Memories[0].ID != m1.ID {
			t.Fatalf("expected lexical fallback to return m1 (%s), got %+v", m1.ID, hyb.Memories)
		}
	})

	t.Run("failure_cooldown_30s_via_SetNowFunc", func(t *testing.T) {
		st, _ := openTestMemoryStore(t, true)
		svc := memory.NewService(st)
		m1, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "global",
			Kind:      "invariant",
			Title:     "Thirty second vector heal cooldown",
			Body:      "Failed vector rebuilds arm a 30s clock-injectable cooldown before retrying ForceRebuildVectorIndexesContext.",
		})
		if err != nil {
			t.Fatalf("Retain: %v", err)
		}

		baseFiles, _ := isolateAndCorruptVectorIndexAssets(t, ctx, st)
		if len(baseFiles) == 0 {
			t.Fatalf("expected at least one base typed-column .tca segment")
		}
		// Corrupt the base typed-column .tca file(s) in-place too so that the
		// initial ForceRebuildVectorIndexesContext attempt at t0 fails.
		for p, orig := range baseFiles {
			if err := os.WriteFile(p, bytes.Repeat([]byte{0xee}, len(orig)), 0o644); err != nil {
				t.Fatalf("corrupt base .tca %s: %v", p, err)
			}
		}

		var nowNano atomic.Int64
		t0 := time.Date(2026, 12, 26, 9, 30, 0, 0, time.UTC)
		nowNano.Store(t0.UnixNano())
		svc.SetNowFunc(func() time.Time {
			return time.Unix(0, nowNano.Load())
		})

		// At t0, rebuild fails and arms the 30s cooldown.
		if _, err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Thirty second vector heal cooldown",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		}); err == nil {
			t.Fatalf("expected mode=vector failure at t0 when base .tca is unreadable, got nil")
		}

		// Restore base typed-column .tca file(s) immediately so a rebuild WOULD
		// succeed if attempted, proving queries inside [t0, t0+30s) skip rebuild.
		for p, orig := range baseFiles {
			if err := os.WriteFile(p, orig, 0o644); err != nil {
				t.Fatalf("restore base .tca %s: %v", p, err)
			}
		}

		// At t0 + 15s (< 30s cooldown), both vector and hybrid modes must skip rebuild.
		nowNano.Store(t0.Add(15 * time.Second).UnixNano())
		if _, err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Thirty second vector heal cooldown",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		}); err == nil {
			t.Fatalf("expected mode=vector to remain in cooldown at t0+15s, got nil")
		}
		hybCooldown, err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Thirty second vector heal cooldown",
			Namespace: "global",
			Mode:      "hybrid",
			TopK:      5,
		})
		if err != nil {
			t.Fatalf("Recall(hybrid) during cooldown at t0+15s: %v", err)
		}
		if hybCooldown.Mode != "lexical" || !hasFallbackNote(hybCooldown.Notes) {
			t.Fatalf("expected lexical fallback during cooldown at t0+15s, got mode=%q notes=%v", hybCooldown.Mode, hybCooldown.Notes)
		}

		// At t0 + 31s (>= 30s cooldown), self-heal runs, rebuilds cleanly, and
		// returns full hybrid + vector results with 0 fallback notes.
		nowNano.Store(t0.Add(31 * time.Second).UnixNano())
		hybHealed, err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Thirty second vector heal cooldown",
			Namespace: "global",
			Mode:      "hybrid",
			TopK:      5,
		})
		if err != nil {
			t.Fatalf("Recall(hybrid) post-cooldown at t0+31s: %v", err)
		}
		if hybHealed.Mode != "hybrid" || hasFallbackNote(hybHealed.Notes) {
			t.Fatalf("expected self-healed Mode=hybrid with 0 fallback notes at t0+31s, got mode=%q notes=%v", hybHealed.Mode, hybHealed.Notes)
		}
		if len(hybHealed.Memories) == 0 || hybHealed.Memories[0].ID != m1.ID {
			t.Fatalf("expected m1 (%s) first after post-cooldown heal, got %+v", m1.ID, hybHealed.Memories)
		}
	})

	t.Run("canceled_waiter_unblocks_immediately_and_does_not_arm_cooldown", func(t *testing.T) {
		st, _ := openTestMemoryStore(t, true)
		svc := memory.NewService(st)
		m1, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "global",
			Kind:      "invariant",
			Title:     "Context-cancellable vector heal lock",
			Body:      "Canceled Recall waiters unblock immediately without waiting for active vector rebuilds or poisoning cooldown.",
		})
		if err != nil {
			t.Fatalf("Retain: %v", err)
		}
		isolateAndCorruptVectorIndexAssets(t, ctx, st)

		leaderEntered := make(chan struct{})
		releaseLeader := make(chan struct{})
		svc.SetVectorHealBlockHookForTest(func(_ context.Context) {
			close(leaderEntered)
			<-releaseLeader
		})
		defer svc.SetVectorHealBlockHookForTest(nil)

		// Cancel leader after it acquires healSem so we also prove leader cancellation
		// does NOT start the shared 30s failure cooldown.
		leaderCtx, cancelLeader := context.WithCancel(ctx)
		defer cancelLeader()
		leaderDone := make(chan error, 1)
		go func() {
			_, lErr := svc.Recall(leaderCtx, memory.RecallOptions{
				Query:     "Context-cancellable vector heal lock",
				Namespace: "global",
				Mode:      "hybrid",
				TopK:      5,
			})
			leaderDone <- lErr
		}()

		<-leaderEntered

		// Follower arrives while leader holds healSem; canceling followerCtx must
		// return context.Canceled immediately while leader is still blocked!
		followerCtx, cancelFollower := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancelFollower()
		_, fErr := svc.Recall(followerCtx, memory.RecallOptions{
			Query:     "Context-cancellable vector heal lock",
			Namespace: "global",
			Mode:      "hybrid",
			TopK:      5,
		})
		if !errors.Is(fErr, context.DeadlineExceeded) && !errors.Is(fErr, context.Canceled) {
			close(releaseLeader)
			t.Fatalf("expected follower Recall to fail immediately with context error while heal lock held, got %v", fErr)
		}

		// Now cancel leader and release hook: leader must return context.Canceled
		// WITHOUT starting the 30s shared failure cooldown.
		cancelLeader()
		close(releaseLeader)
		if lErr := <-leaderDone; !errors.Is(lErr, context.Canceled) {
			t.Fatalf("expected canceled leader Recall to return context.Canceled, got %v", lErr)
		}
		svc.SetVectorHealBlockHookForTest(nil)

		// Immediate live Recall (0s elapsed, inside any 30s cooldown if one had been
		// mistakenly armed) must self-heal and succeed with Mode=hybrid.
		healedResp, err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Context-cancellable vector heal lock",
			Namespace: "global",
			Mode:      "hybrid",
			TopK:      5,
		})
		if err != nil {
			t.Fatalf("Recall after canceled leader/follower: %v", err)
		}
		if healedResp.Mode != "hybrid" || hasFallbackNote(healedResp.Notes) {
			t.Fatalf("expected immediate heal (no poisoned cooldown), got mode=%q notes=%v", healedResp.Mode, healedResp.Notes)
		}
		if len(healedResp.Memories) == 0 || healedResp.Memories[0].ID != m1.ID {
			t.Fatalf("expected m1 (%s), got %+v", m1.ID, healedResp.Memories)
		}
	})

	t.Run("pre_search_epoch_prevents_duplicate_rebuild_and_stale_retry_cannot_clear_newer_cooldown", func(t *testing.T) {
		st, _ := openTestMemoryStore(t, true)
		svc := memory.NewService(st)
		_, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "global",
			Kind:      "invariant",
			Title:     "Pre-search heal epoch and attempt-scoped retry cooldown",
			Body:      "Pausing between failed SearchVectorIndex and tryHealMemoryVectorIndex reuses completed heal without rebuilding twice.",
		})
		if err != nil {
			t.Fatalf("Retain: %v", err)
		}
		_, _ = isolateAndCorruptVectorIndexAssets(t, ctx, st)

		// 1. Deterministic interleaving: Caller B fails SearchVectorIndex, pauses
		// before tryHealMemoryVectorIndex while Caller A completes the rebuild, and
		// then resumes — healEpoch must advance by exactly 1 (not 2).
		epochStart := svc.VectorHealEpoch()
		var hookArmed atomic.Bool
		hookArmed.Store(true)
		bPaused := make(chan struct{})
		allowB := make(chan struct{})
		svc.SetVectorPostFailedSearchHookForTest(func(_ context.Context) {
			if hookArmed.CompareAndSwap(true, false) {
				close(bPaused)
				<-allowB
			}
		})
		defer svc.SetVectorPostFailedSearchHookForTest(nil)

		bErrCh := make(chan error, 1)
		go func() {
			res, bErr := svc.Recall(ctx, memory.RecallOptions{
				Query:     "Pre-search heal epoch and attempt-scoped retry cooldown",
				Namespace: "global",
				Mode:      "vector",
				TopK:      5,
			})
			if bErr == nil && res.Mode != "vector" {
				bErr = fmt.Errorf("unexpected mode %q", res.Mode)
			}
			bErrCh <- bErr
		}()

		<-bPaused
		// Caller A runs and heals the index while Caller B is paused post-search.
		aRes, aErr := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Pre-search heal epoch and attempt-scoped retry cooldown",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		})
		if aErr != nil || aRes.Mode != "vector" {
			close(allowB)
			t.Fatalf("Caller A Recall failed: mode=%q err=%v", aRes.Mode, aErr)
		}
		if got := svc.VectorHealEpoch(); got != epochStart+1 {
			close(allowB)
			t.Fatalf("expected healEpoch=%d after Caller A, got %d", epochStart+1, got)
		}

		// Resume Caller B: it must reuse Caller A's epoch and NOT trigger a 2nd rebuild.
		close(allowB)
		if bErr := <-bErrCh; bErr != nil {
			t.Fatalf("Caller B Recall failed: %v", bErr)
		}
		if got := svc.VectorHealEpoch(); got != epochStart+1 {
			t.Fatalf("expected healEpoch to remain %d (no duplicate rebuild), got %d", epochStart+1, got)
		}
		svc.SetVectorPostFailedSearchHookForTest(nil)

		// 2. Stale retry result cannot clear a newer failed rebuild's cooldown:
		// Corrupt vector assets again, pause Caller 1 right after its successful
		// post-heal retry SearchVectorIndex, corrupt base+vector .tca so Caller 2's
		// subsequent rebuild attempt fails and arms cooldown, then let Caller 1
		// finish — Caller 2's newer cooldown MUST remain intact!
		_, _ = isolateAndCorruptVectorIndexAssets(t, ctx, st)
		var retryHookArmed atomic.Bool
		retryHookArmed.Store(true)
		retryPaused := make(chan struct{})
		releaseRetry := make(chan struct{})
		svc.SetVectorPostRetrySearchHookForTest(func(_ context.Context) {
			if retryHookArmed.CompareAndSwap(true, false) {
				close(retryPaused)
				<-releaseRetry
			}
		})
		defer svc.SetVectorPostRetrySearchHookForTest(nil)

		c1Done := make(chan error, 1)
		go func() {
			_, c1Err := svc.Recall(ctx, memory.RecallOptions{
				Query:     "Pre-search heal epoch and attempt-scoped retry cooldown",
				Namespace: "global",
				Mode:      "vector",
				TopK:      5,
			})
			c1Done <- c1Err
		}()
		<-retryPaused

		// Corrupt vector + base .tca so Caller 2 triggers a newer failed heal attempt.
		baseFiles2, _ := isolateAndCorruptVectorIndexAssets(t, ctx, st)
		for p, orig := range baseFiles2 {
			if err := os.WriteFile(p, bytes.Repeat([]byte{0xdd}, len(orig)), 0o644); err != nil {
				close(releaseRetry)
				t.Fatalf("corrupt base .tca %s: %v", p, err)
			}
		}
		if _, c2Err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Pre-search heal epoch and attempt-scoped retry cooldown",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		}); c2Err == nil {
			close(releaseRetry)
			t.Fatalf("expected Caller 2 rebuild failure when base .tca is corrupt")
		}

		// Restore base .tca files, then release Caller 1's stale successful retry.
		for p, orig := range baseFiles2 {
			if err := os.WriteFile(p, orig, 0o644); err != nil {
				close(releaseRetry)
				t.Fatalf("restore base .tca %s: %v", p, err)
			}
		}
		close(releaseRetry)
		if c1Err := <-c1Done; c1Err != nil {
			t.Fatalf("Caller 1 Recall failed: %v", c1Err)
		}

		// Because Caller 2's failed attempt is newer than Caller 1's attempt,
		// Caller 1's delayed completion must NOT have cleared Caller 2's 30s cooldown!
		if _, c3Err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Pre-search heal epoch and attempt-scoped retry cooldown",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		}); c3Err == nil {
			t.Fatalf("expected Caller 2's newer 30s cooldown to remain armed after Caller 1's stale retry finished")
		}
	})

	t.Run("post_rebuild_cleanup_error_still_retries_published_vector_graph", func(t *testing.T) {
		st, _ := openTestMemoryStore(t, true)
		svc := memory.NewService(st)
		m1, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "global",
			Kind:      "invariant",
			Title:     "Post-rebuild cleanup error resilience",
			Body:      "When RebuildVectorIndex publishes a healthy graph but post-rebuild ColumnAssetGC fails closed, Recall still searches the rebuilt graph.",
		})
		if err != nil {
			t.Fatalf("Retain: %v", err)
		}
		isolateAndCorruptVectorIndexAssets(t, ctx, st)

		// Inject a foreign unreferenced .tca file so RebuildVectorIndex succeeds
		// (publishing a fresh healthy graph!), while post-rebuild ColumnAssetGC
		// returns ErrColumnAssetReachabilityIncomplete.
		segDir := agentMemoriesSegmentsDir(st)
		foreignPath := filepath.Join(segDir, "foreign-cleanup-err.tca")
		if err := os.WriteFile(foreignPath, []byte("foreign-bytes"), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", foreignPath, err)
		}
		defer os.Remove(foreignPath)

		res, err := svc.Recall(ctx, memory.RecallOptions{
			Query:     "Post-rebuild cleanup error resilience",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		})
		if err != nil {
			t.Fatalf("expected Recall(vector) to succeed using newly rebuilt graph despite post-rebuild GC error, got %v", err)
		}
		if res.Mode != "vector" || len(res.Memories) == 0 || res.Memories[0].ID != m1.ID {
			t.Fatalf("expected Mode=vector with m1 (%s), got mode=%q memories=%+v", m1.ID, res.Mode, res.Memories)
		}
		foundCleanupNote := false
		for _, n := range res.Notes {
			if strings.Contains(n, "memory_vector_heal_cleanup_warning") {
				foundCleanupNote = true
				break
			}
		}
		if !foundCleanupNote {
			t.Fatalf("expected memory_vector_heal_cleanup_warning note, got %v", res.Notes)
		}
	})

	t.Run("deduplicated_async_rebuild_honors_recall_and_maintain_deadlines_and_rechecks_after_scheduled_maintain", func(t *testing.T) {
		st, _ := openTestMemoryStore(t, true)
		svc := memory.NewService(st)
		m1, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "global",
			Kind:      "invariant",
			Title:     "Async deduplicated repair and scheduled maintain recheck",
			Body:      "Recall honors deadlines during in-flight vector rebuilds, avoids duplicate rebuilds after Maintain, and skips foreign-file GC alerts.",
		})
		if err != nil {
			t.Fatalf("Retain: %v", err)
		}

		// 1. Healthy graph + foreign .tca file must stay alert-only in TryMaintainIfNeeded
		// (Compacted=false) rather than scheduling futile maintenance on every sweep.
		if _, err := st.Maintain(ctx, true, true); err != nil {
			t.Fatalf("initial Maintain: %v", err)
		}
		segDir := agentMemoriesSegmentsDir(st)
		foreignPath := filepath.Join(segDir, "foreign-alert-only.tca")
		if err := os.WriteFile(foreignPath, []byte("foreign-alert"), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", foreignPath, err)
		}
		mStats, acquired, err := svc.TryMaintainIfNeeded(ctx)
		if err != nil || !acquired || mStats.Compacted {
			_ = os.Remove(foreignPath)
			t.Fatalf("expected TryMaintainIfNeeded to ignore unrepairable foreign-file GC alert (acquired=%v compacted=%v err=%v)", acquired, mStats.Compacted, err)
		}
		_ = os.Remove(foreignPath)

		// 2. Scheduled Store.Maintain repairs a broken vector graph while Recall
		// is paused post-failed-search: Recall must recheck SearchVectorIndex after
		// acquiring maintainMu and succeed with 0 Recall-triggered forced rebuilds.
		isolateAndCorruptVectorIndexAssets(t, ctx, st)
		var postFailArmed atomic.Bool
		postFailArmed.Store(true)
		recallPaused := make(chan struct{})
		releaseRecall := make(chan struct{})
		var releaseRecallOnce sync.Once
		closeReleaseRecall := func() {
			releaseRecallOnce.Do(func() {
				close(releaseRecall)
			})
		}
		defer func() {
			closeReleaseRecall()
			svc.SetVectorPostFailedSearchHookForTest(nil)
		}()
		svc.SetVectorPostFailedSearchHookForTest(func(_ context.Context) {
			if postFailArmed.CompareAndSwap(true, false) {
				close(recallPaused)
				<-releaseRecall
			}
		})

		recallResCh := make(chan error, 1)
		go func() {
			res, rErr := svc.Recall(ctx, memory.RecallOptions{
				Query:     "Async deduplicated repair and scheduled maintain recheck",
				Namespace: "global",
				Mode:      "vector",
				TopK:      5,
			})
			if rErr == nil && (res.Mode != "vector" || len(res.Memories) == 0 || res.Memories[0].ID != m1.ID) {
				rErr = fmt.Errorf("unexpected Recall result mode=%q memories=%+v", res.Mode, res.Memories)
			}
			recallResCh <- rErr
		}()
		select {
		case <-recallPaused:
		case rErr := <-recallResCh:
			t.Fatalf("Recall returned before invoking post-failed-search hook: %v", rErr)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for Recall to reach post-failed-search hook")
		}

		if _, err := st.Maintain(ctx, true, false); err != nil {
			t.Fatalf("scheduled Maintain: %v", err)
		}
		rebuildsBefore := st.RecallVectorRebuildCount()
		closeReleaseRecall()
		select {
		case rErr := <-recallResCh:
			if rErr != nil {
				t.Fatalf("Recall after scheduled Maintain failed: %v", rErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for Recall after scheduled Maintain")
		}
		svc.SetVectorPostFailedSearchHookForTest(nil)
		if got := st.RecallVectorRebuildCount(); got != rebuildsBefore {
			t.Fatalf("expected 0 redundant Recall vector rebuilds after scheduled Maintain repaired graph, got delta=%d", got-rebuildsBefore)
		}

		// 3. In-flight deduplicated rebuild holding maintainMu must NOT block an
		// expiring Recall context, Store.Maintain, or RebuildVectorIndexesContext
		// past their deadlines, and finishes repairing cleanly in the background.
		// Start a background-context leader Recall and wait for inRebuild before
		// issuing the short-deadline follower so slow CI runners can never expire
		// before flight creation.
		isolateAndCorruptVectorIndexAssets(t, ctx, st)
		inRebuild := make(chan struct{})
		releaseRebuild := make(chan struct{})
		var releaseRebuildOnce sync.Once
		closeReleaseRebuild := func() {
			releaseRebuildOnce.Do(func() {
				close(releaseRebuild)
			})
		}
		defer func() {
			closeReleaseRebuild()
			st.SetRecallVectorRepairInRebuildHookForTest(nil)
		}()
		var rebuildHookArmed atomic.Bool
		rebuildHookArmed.Store(true)
		st.SetRecallVectorRepairInRebuildHookForTest(func(_ context.Context) {
			if rebuildHookArmed.CompareAndSwap(true, false) {
				close(inRebuild)
				<-releaseRebuild
			}
		})

		leaderErrCh := make(chan error, 1)
		go func() {
			res, lErr := svc.Recall(ctx, memory.RecallOptions{
				Query:     "Async deduplicated repair and scheduled maintain recheck",
				Namespace: "global",
				Mode:      "vector",
				TopK:      5,
			})
			if lErr == nil && (res.Mode != "vector" || len(res.Memories) == 0 || res.Memories[0].ID != m1.ID) {
				lErr = fmt.Errorf("unexpected leader Recall result mode=%q memories=%+v", res.Mode, res.Memories)
			}
			leaderErrCh <- lErr
		}()
		select {
		case <-inRebuild:
		case lErr := <-leaderErrCh:
			t.Fatalf("leader Recall returned before entering in-rebuild hook: %v", lErr)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for leader Recall to enter in-rebuild hook")
		}

		// Joining Recall (even via a second Service sharing the same Store!) must
		// unblock immediately when its short deadline expires while the leader is
		// still blocked inside inRebuild.
		svc2 := memory.NewService(st)
		shortRecallCtx, cancelShortRecall := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancelShortRecall()
		shortDone := make(chan error, 1)
		go func() {
			_, sErr := svc2.Recall(shortRecallCtx, memory.RecallOptions{
				Query:     "Async deduplicated repair and scheduled maintain recheck",
				Namespace: "global",
				Mode:      "vector",
				TopK:      5,
			})
			shortDone <- sErr
		}()
		select {
		case shortErr := <-shortDone:
			if !errors.Is(shortErr, context.DeadlineExceeded) && !errors.Is(shortErr, context.Canceled) {
				t.Fatalf("expected joining Recall deadline to return context error during in-flight rebuild, got %v", shortErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("joining Recall blocked past its deadline while rebuild hook was held")
		}

		// Fleet sweep and explicit vector rebuild callers (Store.Maintain &
		// Store.RebuildVectorIndexesContext) must also honor their deadline while
		// Recall repair holds maintainMu.
		sweepCtx, cancelSweep := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancelSweep()
		if _, mErr := st.Maintain(sweepCtx, false, false); !errors.Is(mErr, context.DeadlineExceeded) {
			t.Fatalf("expected Store.Maintain to honor sweep deadline while maintainMu held, got %v", mErr)
		}
		rebuildCtx, cancelRebuild := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancelRebuild()
		if rbErr := st.RebuildVectorIndexesContext(rebuildCtx, st.AgentMemories); !errors.Is(rbErr, context.DeadlineExceeded) {
			t.Fatalf("expected Store.RebuildVectorIndexesContext to honor deadline while maintainMu held, got %v", rbErr)
		}

		// Let the deduplicated background repair complete; both leader and
		// subsequent callers across Services must succeed with 1 total rebuild.
		closeReleaseRebuild()
		select {
		case lErr := <-leaderErrCh:
			if lErr != nil {
				t.Fatalf("leader Recall failed after releasing rebuild hook: %v", lErr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for leader Recall to finish")
		}
		finalRes, err := svc2.Recall(ctx, memory.RecallOptions{
			Query:     "Async deduplicated repair and scheduled maintain recheck",
			Namespace: "global",
			Mode:      "vector",
			TopK:      5,
		})
		if err != nil {
			t.Fatalf("Recall after async repair completed: %v", err)
		}
		if finalRes.Mode != "vector" || len(finalRes.Memories) == 0 || finalRes.Memories[0].ID != m1.ID {
			t.Fatalf("expected Mode=vector with m1, got mode=%q memories=%+v", finalRes.Mode, finalRes.Memories)
		}
		if got := st.RecallVectorRebuildCount() - rebuildsBefore; got != 1 {
			t.Fatalf("expected exactly 1 deduplicated Recall vector rebuild, got %d", got)
		}
		if svc2.VectorHealEpoch() != svc.VectorHealEpoch() {
			t.Fatalf("expected shared Store VectorHealEpoch across services (%d vs %d)", svc2.VectorHealEpoch(), svc.VectorHealEpoch())
		}
	})
}
