package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"treedb.dev/collections"
	"treedb.dev/collections/chunking"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func openColumnHygieneTestStore(t *testing.T) *store.Store {
	t.Helper()
	cfg := config.Config{
		DataDir: filepath.Join(t.TempDir(), "hygiene-store"),
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 32,
		},
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func makeHygieneGHItemDoc(t *testing.T, id string, number int, title, body string) []byte {
	t.Helper()
	parent := fmt.Sprintf("issue:%d", number)
	doc := map[string]any{
		"id":                      id,
		"kind":                    "issue",
		"number":                  number,
		"title":                   title,
		"labels_text":             "bug",
		"files_changed":           "",
		"body":                    body,
		chunking.MetaFieldParent:  parent,
		chunking.MetaFieldOrdinal: 0,
		chunking.MetaFieldKind:    chunking.KindChunk,
		"meta": map[string]any{
			"kind":       "issue",
			"number":     int64(number),
			"state":      "open",
			"author":     "alice",
			"is_bot":     false,
			"created_at": int64(1700000000 + number),
			"updated_at": int64(1700000000 + number),
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("json.Marshal(gh_item): %v", err)
	}
	return raw
}

func makeHygieneGHCommentDoc(t *testing.T, id string, parentNumber int, body string) []byte {
	t.Helper()
	parent := fmt.Sprintf("comment:issue:%d:%s", parentNumber, id)
	doc := map[string]any{
		"id":                      id,
		"parent_kind":             "issue",
		"parent_number":           parentNumber,
		"parent_title":            fmt.Sprintf("Issue %d", parentNumber),
		"comment_kind":            "issue_comment",
		"review_path":             "",
		"body":                    body,
		chunking.MetaFieldParent:  parent,
		chunking.MetaFieldOrdinal: 0,
		chunking.MetaFieldKind:    chunking.KindChunk,
		"meta": map[string]any{
			"parent_kind":   "issue",
			"parent_number": int64(parentNumber),
			"comment_id":    id,
			"comment_kind":  "issue_comment",
			"author":        "alice",
			"is_bot":        false,
			"created_at":    int64(1700000000 + parentNumber),
			"updated_at":    int64(1700000000 + parentNumber),
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("json.Marshal(gh_comment): %v", err)
	}
	return raw
}

func makeHygieneRepoChunkDoc(t *testing.T, id, path, body string) []byte {
	t.Helper()
	doc := map[string]any{
		"id":                      id,
		"path":                    path,
		"title":                   filepath.Base(path),
		"heading":                 "",
		"body":                    body,
		chunking.MetaFieldParent:  store.EncodeParentID(path),
		chunking.MetaFieldOrdinal: 0,
		chunking.MetaFieldKind:    chunking.KindChunk,
		"meta": map[string]any{
			"top_dir":    "pkg",
			"sub_dir":    "pkg",
			"ext":        "go",
			"lang":       "go",
			"updated_at": int64(1700000000),
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("json.Marshal(repo_chunk): %v", err)
	}
	return raw
}

func searchQuantizedVector(t *testing.T, st *store.Store, col *collections.Collection, queryText string) collections.VectorIndexSearchResponse {
	t.Helper()
	vecs, err := st.EmbedTexts(context.Background(), [][]byte{[]byte(queryText)})
	if err != nil {
		t.Fatalf("EmbedTexts(%q): %v", queryText, err)
	}
	res, err := col.SearchVectorIndex(collections.VectorIndexSearchOptions{
		IndexName:                 store.VectorIndexName,
		Query:                     vecs[0],
		TopK:                      5,
		EfSearch:                  32,
		QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName:        store.VectorQuantizedIndexName,
		QuantizedRerankCandidates: 16,
	})
	if err != nil {
		t.Fatalf("SearchVectorIndex(%s): %v", col.Meta().Name, err)
	}
	return res
}

func TestStore_RebuildVectorIndexesContext_CompactsPerCollectionPartFragmentation(t *testing.T) {
	ctx := context.Background()
	st := openColumnHygieneTestStore(t)

	// Seed 80 initial gh_items so single-doc updates stay well below the 15%
	// tombstone ratio and 1024-vector online_delta rebuild thresholds.
	const seedCount = 80
	ids := make([][]byte, seedCount)
	docs := make([][]byte, seedCount)
	texts := make([][]byte, seedCount)
	for i := 0; i < seedCount; i++ {
		id := fmt.Sprintf("issue:%d#0", i+1)
		title := fmt.Sprintf("Seed issue %d", i+1)
		body := fmt.Sprintf("Seed issue body number %d with baseline content", i+1)
		ids[i] = []byte(id)
		docs[i] = makeHygieneGHItemDoc(t, id, i+1, title, body)
		texts[i] = []byte(title + "\n" + body)
	}
	vecs, err := st.EmbedTexts(ctx, texts)
	if err != nil {
		t.Fatalf("seed EmbedTexts: %v", err)
	}
	if err := st.InsertBatchWithVectors(st.GHItems, ids, docs, vecs); err != nil {
		t.Fatalf("seed InsertBatchWithVectors: %v", err)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("initial ForceRebuildVectorIndexesContext: %v", err)
	}

	initVS, err := st.GHItems.VectorIndexStatus(store.VectorIndexName)
	if err != nil || !initVS.Loaded || initVS.BaseGraphGeneration == 0 {
		t.Fatalf("initial VectorIndexStatus=%+v err=%v", initVS, err)
	}
	initGen := initVS.BaseGraphGeneration

	// Run 20 small incremental update+insert polls (1 delete + 2 inserts per poll),
	// calling RebuildVectorIndexesContext after each poll just like SyncGitHub.
	compactedOnPoll := -1
	var latestID, latestQuery string
	for poll := 0; poll < 20; poll++ {
		updNum := (poll % 8) + 1
		updID := fmt.Sprintf("issue:%d#0", updNum)
		if _, err := st.GHItems.DeleteBatch([][]byte{[]byte(updID)}); err != nil {
			t.Fatalf("poll %d DeleteBatch: %v", poll, err)
		}
		newNum := 1000 + poll
		newID := fmt.Sprintf("issue:%d#0", newNum)
		updBody := fmt.Sprintf("Updated seed issue %d on poll %d marker_upd_%d", updNum, poll, poll)
		newBody := fmt.Sprintf("Fresh incremental issue %d on poll %d marker_new_%d", newNum, poll, poll)
		pDocs := [][]byte{
			makeHygieneGHItemDoc(t, updID, updNum, fmt.Sprintf("Seed issue %d", updNum), updBody),
			makeHygieneGHItemDoc(t, newID, newNum, fmt.Sprintf("Fresh issue %d", newNum), newBody),
		}
		pVecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(updBody), []byte(newBody)})
		if err != nil {
			t.Fatalf("poll %d EmbedTexts: %v", poll, err)
		}
		if err := st.InsertBatchWithVectors(st.GHItems, [][]byte{[]byte(updID), []byte(newID)}, pDocs, pVecs); err != nil {
			t.Fatalf("poll %d InsertBatchWithVectors: %v", poll, err)
		}
		latestID = newID
		latestQuery = newBody

		if err := st.RebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
			t.Fatalf("poll %d RebuildVectorIndexesContext: %v", poll, err)
		}

		vs, err := st.GHItems.VectorIndexStatus(store.VectorIndexName)
		if err != nil {
			t.Fatalf("poll %d VectorIndexStatus: %v", poll, err)
		}
		// Small delta polls (< 10 polls -> liveParts <= 11, mutationParts <= 10)
		// must perform zero HNSW rebuilds.
		if poll < 10 && vs.BaseGraphGeneration != initGen {
			t.Fatalf("poll %d: unexpected early HNSW rebuild (gen %d != %d)", poll, vs.BaseGraphGeneration, initGen)
		}
		if compactedOnPoll < 0 && vs.BaseGraphGeneration != initGen {
			compactedOnPoll = poll
		}
	}

	if compactedOnPoll < 10 {
		t.Fatalf("expected threshold-driven part compaction + serving rebuild once parts reached threshold, compactedOnPoll=%d", compactedOnPoll)
	}

	hygiene := telemetry.InspectStoreStorageHygiene(ctx, "snissn/astra-work", st)
	if len(hygiene.Warnings) != 0 {
		t.Fatalf("expected 0 storage hygiene warnings after 20 incremental polls, got %+v", hygiene.Warnings)
	}
	if hygiene.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected 0 reclaimable column segments, got %d (%d bytes)", hygiene.ReclaimableColumnSegments, hygiene.ReclaimableColumnBytes)
	}
	ts, ok := hygiene.TypedStorageDebt[store.ColGHItems]
	if !ok || ts.LivePartsBefore >= store.DefaultTypedStorageCompactThreshold || ts.MutationPartsBefore >= store.DefaultTypedStorageCompactThreshold {
		t.Fatalf("expected gh_items parts below compaction threshold, got %+v", ts)
	}

	// Verify quantized vector search remains continuously online and finds the latest doc.
	vRes := searchQuantizedVector(t, st, st.GHItems, latestQuery)
	found := false
	for _, r := range vRes.Results {
		if string(r.ID) == latestID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %q in post-compaction vector search results, got %+v", latestID, vRes.Results)
	}
}

func TestStore_RebuildVectorIndexesContext_SoftBudgetCompactsMultiCollectionSegmentSprawl(t *testing.T) {
	ctx := context.Background()
	st := openColumnHygieneTestStore(t)

	// Seed RepoChunks (2 parts), AgentMemories (13 live + 12 mutation parts),
	// GHItems (14 live + 13 mutation parts), and GHComments (14 live + 13
	// mutation parts) WITHOUT hitting >= 16 live or mutation parts on any single
	// collection, pushing DB-wide column_assets segment files above 64.
	seedRepo := func(batch int) {
		ids := make([][]byte, 20)
		docs := make([][]byte, 20)
		texts := make([][]byte, 20)
		for i := 0; i < 20; i++ {
			idx := batch*20 + i
			p := fmt.Sprintf("pkg/file_%03d.go", idx)
			id := fmt.Sprintf("%s#0", store.EncodeParentID(p))
			body := fmt.Sprintf("package pkg\nfunc Helper%03d() int { return %d }\n", idx, idx)
			ids[i] = []byte(id)
			docs[i] = makeHygieneRepoChunkDoc(t, id, p, body)
			texts[i] = []byte(body)
		}
		vecs, err := st.EmbedTexts(ctx, texts)
		if err != nil {
			t.Fatalf("RepoChunks EmbedTexts: %v", err)
		}
		if err := st.InsertBatchWithVectors(st.RepoChunks, ids, docs, vecs); err != nil {
			t.Fatalf("RepoChunks InsertBatchWithVectors: %v", err)
		}
	}
	seedRepo(0)
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext(RepoChunks): %v", err)
	}
	seedRepo(1) // 2 live parts on RepoChunks

	repoVSBefore, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("RepoChunks VectorIndexStatus before: %v", err)
	}

	seedGH := func() {
		ids := make([][]byte, 60)
		itemDocs := make([][]byte, 60)
		cmDocs := make([][]byte, 60)
		texts := make([][]byte, 60)
		for i := 0; i < 60; i++ {
			id := fmt.Sprintf("issue:%d#0", i+1)
			cmID := fmt.Sprintf("cm:%d#0", i+1)
			body := fmt.Sprintf("Initial discussion %d for multi-collection segment budget", i+1)
			ids[i] = []byte(id)
			itemDocs[i] = makeHygieneGHItemDoc(t, id, i+1, fmt.Sprintf("Issue %d", i+1), body)
			cmDocs[i] = makeHygieneGHCommentDoc(t, cmID, i+1, body)
			texts[i] = []byte(body)
		}
		vecs, err := st.EmbedTexts(ctx, texts)
		if err != nil {
			t.Fatalf("seedGH EmbedTexts: %v", err)
		}
		if err := st.InsertBatchWithVectors(st.GHItems, ids, itemDocs, vecs); err != nil {
			t.Fatalf("seedGH GHItems: %v", err)
		}
		cmIDs := make([][]byte, 60)
		for i := 0; i < 60; i++ {
			cmIDs[i] = []byte(fmt.Sprintf("cm:%d#0", i+1))
		}
		if err := st.InsertBatchWithVectors(st.GHComments, cmIDs, cmDocs, vecs); err != nil {
			t.Fatalf("seedGH GHComments: %v", err)
		}
	}
	seedGH()
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems, st.GHComments); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext(GH): %v", err)
	}

	makeMemDoc := func(id, title, body string) []byte {
		raw, err := json.Marshal(map[string]any{
			"id":                  id,
			"namespace":           "repo:tree-db/treedb-repo-mcp",
			"kind":                "fact",
			"tier":                "semantic",
			"verification_status": "unverified",
			"title":               title,
			"tags_text":           "hygiene",
			"linked_text":         "",
			"observations":        body,
			"body":                body,
			"active":              true,
			"valid_from":          int64(1700000000),
			"updated_at":          int64(1700000000),
		})
		if err != nil {
			t.Fatalf("json.Marshal(mem): %v", err)
		}
		return raw
	}
	memSeedIDs := make([][]byte, 20)
	memSeedDocs := make([][]byte, 20)
	memSeedTexts := make([][]byte, 20)
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("mem-%02d", i+1)
		body := fmt.Sprintf("Seed memory %d for multi-collection segment sprawl", i+1)
		memSeedIDs[i] = []byte(id)
		memSeedDocs[i] = makeMemDoc(id, fmt.Sprintf("Memory %d", i+1), body)
		memSeedTexts[i] = []byte(body)
	}
	memSeedVecs, err := st.EmbedTexts(ctx, memSeedTexts)
	if err != nil {
		t.Fatalf("seedMem EmbedTexts: %v", err)
	}
	if err := st.InsertBatchWithVectors(st.AgentMemories, memSeedIDs, memSeedDocs, memSeedVecs); err != nil {
		t.Fatalf("seedMem InsertBatchWithVectors: %v", err)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.AgentMemories); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext(AgentMemories): %v", err)
	}
	for step := 0; step < 12; step++ {
		memID := fmt.Sprintf("mem-%02d", (step%5)+1)
		if _, err := st.AgentMemories.DeleteBatch([][]byte{[]byte(memID)}); err != nil {
			t.Fatalf("mem step %d DeleteBatch: %v", step, err)
		}
		body := fmt.Sprintf("Updated memory step %d", step)
		mVecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(body)})
		if err != nil {
			t.Fatalf("mem step %d EmbedTexts: %v", step, err)
		}
		if err := st.InsertBatchWithVectors(st.AgentMemories, [][]byte{[]byte(memID)}, [][]byte{makeMemDoc(memID, "Memory", body)}, mVecs); err != nil {
			t.Fatalf("mem step %d InsertBatchWithVectors: %v", step, err)
		}
	}

	// Apply 13 small mutations on GHItems and GHComments WITHOUT calling
	// RebuildVectorIndexesContext mid-loop so each stays at 14 live + 13 mutation
	// parts (< 16 threshold individually) while DB-wide .tca segments exceed 64.
	for step := 0; step < 13; step++ {
		n := (step % 6) + 1
		itemID := fmt.Sprintf("issue:%d#0", n)
		cmID := fmt.Sprintf("cm:%d#0", n)
		if _, err := st.GHItems.DeleteBatch([][]byte{[]byte(itemID)}); err != nil {
			t.Fatalf("step %d GHItems DeleteBatch: %v", step, err)
		}
		if _, err := st.GHComments.DeleteBatch([][]byte{[]byte(cmID)}); err != nil {
			t.Fatalf("step %d GHComments DeleteBatch: %v", step, err)
		}
		body := fmt.Sprintf("Mutated body step %d for issue %d", step, n)
		vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(body)})
		if err != nil {
			t.Fatalf("step %d EmbedTexts: %v", step, err)
		}
		if err := st.InsertBatchWithVectors(st.GHItems, [][]byte{[]byte(itemID)}, [][]byte{makeHygieneGHItemDoc(t, itemID, n, fmt.Sprintf("Issue %d", n), body)}, vecs); err != nil {
			t.Fatalf("step %d GHItems InsertBatch: %v", step, err)
		}
		if err := st.InsertBatchWithVectors(st.GHComments, [][]byte{[]byte(cmID)}, [][]byte{makeHygieneGHCommentDoc(t, cmID, n, body)}, vecs); err != nil {
			t.Fatalf("step %d GHComments InsertBatch: %v", step, err)
		}
	}
	if err := st.Manager().FlushAll(); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	segsBefore, err := store.CountDBColumnAssetSegmentFilesContext(ctx, st.Config().DBDir())
	if err != nil {
		t.Fatalf("CountDBColumnAssetSegmentFilesContext before: %v", err)
	}
	if segsBefore <= telemetry.StorageWarnColumnAssetSegmentFiles {
		t.Fatalf("expected DB-wide column_assets segments > %d before hygiene, got %d", telemetry.StorageWarnColumnAssetSegmentFiles, segsBefore)
	}

	// Pass ONLY st.RepoChunks (simulating a single-collection SyncRepo caller):
	// soft-budget expansion must compact the high-churn GHItems / GHComments
	// collections without needlessly rebuilding 2-part RepoChunks!
	if err := st.RebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
		t.Fatalf("RebuildVectorIndexesContext(RepoChunks): %v", err)
	}

	repoVSAfter, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("RepoChunks VectorIndexStatus after: %v", err)
	}
	if repoVSAfter.BaseGraphGeneration != repoVSBefore.BaseGraphGeneration {
		t.Fatalf("expected 2-part RepoChunks BaseGraphGeneration unchanged (%d), got %d",
			repoVSBefore.BaseGraphGeneration, repoVSAfter.BaseGraphGeneration)
	}

	hygieneAfter := telemetry.InspectStoreStorageHygiene(ctx, "tree-db/treedb-repo-mcp", st)
	if len(hygieneAfter.Warnings) != 0 {
		t.Fatalf("expected 0 hygiene warnings after soft-budget compaction (segsBefore=%d -> after=%d), got %+v",
			segsBefore, hygieneAfter.ColumnAssetSegmentFiles, hygieneAfter.Warnings)
	}
	if hygieneAfter.ColumnAssetSegmentFiles > store.DefaultColumnAssetSegmentsSoftBudget {
		t.Fatalf("expected ColumnAssetSegmentFiles <= %d after soft-budget compaction, got %d",
			store.DefaultColumnAssetSegmentsSoftBudget, hygieneAfter.ColumnAssetSegmentFiles)
	}
	if len(searchQuantizedVector(t, st, st.GHItems, "Mutated body step 12").Results) == 0 {
		t.Fatalf("expected post-compaction GHItems quantized search hits")
	}
	if len(searchQuantizedVector(t, st, st.GHComments, "Mutated body step 12").Results) == 0 {
		t.Fatalf("expected post-compaction GHComments quantized search hits")
	}
}

func TestStore_ColumnHygiene_ReclaimsOutOfBandHNSWGenerationsPinnedByPreparedCacheAndFallback(t *testing.T) {
	ctx := context.Background()
	st := openColumnHygieneTestStore(t)

	ids := make([][]byte, 32)
	docs := make([][]byte, 32)
	texts := make([][]byte, 32)
	for i := 0; i < 32; i++ {
		p := fmt.Sprintf("pkg/engine_%02d.go", i)
		id := fmt.Sprintf("%s#0", store.EncodeParentID(p))
		body := fmt.Sprintf("package engine\n// HNSW generation lifecycle test %d\nfunc Run%02d() {}\n", i, i)
		ids[i] = []byte(id)
		docs[i] = makeHygieneRepoChunkDoc(t, id, p, body)
		texts[i] = []byte(body)
	}
	vecs, err := st.EmbedTexts(ctx, texts)
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, ids, docs, vecs); err != nil {
		t.Fatalf("InsertBatchWithVectors: %v", err)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext: %v", err)
	}

	baselineSegs, err := store.CountDBColumnAssetSegmentFilesContext(ctx, st.Config().DBDir())
	if err != nil {
		t.Fatalf("CountDBColumnAssetSegmentFilesContext baseline: %v", err)
	}

	// Warm PreparedSearchCache / OnlineBaseQuantizedView on generation G1.
	if len(searchQuantizedVector(t, st, st.RepoChunks, "HNSW generation lifecycle test 0").Results) == 0 {
		t.Fatalf("expected initial quantized vector search results")
	}

	// Simulate out-of-band / background RebuildVectorIndex twice WITHOUT closing
	// PreparedSearchCache or advancing durable fallback.
	for round := 0; round < 2; round++ {
		if _, err := st.RepoChunks.RebuildVectorIndex(store.VectorIndexName); err != nil {
			t.Fatalf("out-of-band RebuildVectorIndex(%d): %v", round, err)
		}
	}

	bloatedSegs, err := store.CountDBColumnAssetSegmentFilesContext(ctx, st.Config().DBDir())
	if err != nil {
		t.Fatalf("CountDBColumnAssetSegmentFilesContext bloated: %v", err)
	}
	if bloatedSegs <= baselineSegs {
		t.Fatalf("expected out-of-band RebuildVectorIndex to create extra .tca segments (%d <= %d)", bloatedSegs, baselineSegs)
	}

	// CollectionNeedsColumnHygiene must release the stale G1 prepared search pin
	// (since BaseGraphGeneration advanced) and detect the superseded segments,
	// without latching a clean stamp before GC actually runs.
	if !st.CollectionNeedsColumnHygiene(ctx, st.RepoChunks) {
		t.Fatalf("expected CollectionNeedsColumnHygiene=true after out-of-band RebuildVectorIndex")
	}
	if !st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected second NeedsColumnHygiene check to stay true before maintenance executes")
	}

	vsBeforeGC, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("VectorIndexStatus before GC: %v", err)
	}

	// RebuildVectorIndexesContext (force=false, gcAll=false, 0 delta writes so
	// rebuilt=false) must advance durable fallback when segments are retained by
	// recoverable roots and delete all superseded segments.
	if err := st.RebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
		t.Fatalf("RebuildVectorIndexesContext: %v", err)
	}

	vsAfterGC, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("VectorIndexStatus after GC: %v", err)
	}
	if vsAfterGC.BaseGraphGeneration != vsBeforeGC.BaseGraphGeneration {
		t.Fatalf("expected RebuildVectorIndexesContext to reclaim without redundant HNSW rebuild (%d != %d)",
			vsAfterGC.BaseGraphGeneration, vsBeforeGC.BaseGraphGeneration)
	}

	snap := st.InspectStorageHygiene(ctx)
	if snap.ReclaimableColumnSegments != 0 || snap.UnknownColumnSegments != 0 || snap.IncompleteColumnReachability != 0 {
		t.Fatalf("expected 0 reclaimable/unknown/incomplete column segments after hygiene, got reclaimable=%d unknown=%d incomplete=%d",
			snap.ReclaimableColumnSegments, snap.UnknownColumnSegments, snap.IncompleteColumnReachability)
	}
	if snap.ColumnAssetSegmentFiles >= bloatedSegs {
		t.Fatalf("expected segment count to shrink below %d after GC, got %d", bloatedSegs, snap.ColumnAssetSegmentFiles)
	}

	// Re-warm PreparedSearchCache on the current clean generation and verify
	// NeedsColumnHygiene + MaintainColumnHygieneIfNeeded are idempotent no-ops.
	if len(searchQuantizedVector(t, st, st.RepoChunks, "HNSW generation lifecycle test 1").Results) == 0 {
		t.Fatalf("expected post-GC quantized vector search results")
	}
	if st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected NeedsColumnHygiene=false on converged store")
	}
	didWork, err := st.MaintainColumnHygieneIfNeeded(ctx)
	if err != nil {
		t.Fatalf("MaintainColumnHygieneIfNeeded on clean store: %v", err)
	}
	if didWork {
		t.Fatalf("expected MaintainColumnHygieneIfNeeded didWork=false on clean store")
	}
}

func TestStore_RebuildVectorIndexesContext_IsolatesOpportunisticSoftBudgetErrorsFromRequestedSync(t *testing.T) {
	ctx := context.Background()
	st := openColumnHygieneTestStore(t)

	// Push total DB .tca segment files past DefaultColumnAssetSegmentsSoftBudget (80)
	// across GHItems and GHComments so RepoChunks sync pulls GHItems in as an
	// opportunistic softBudgetOnly collection.
	for step := 0; step < 42; step++ {
		itemID := fmt.Sprintf("issue:%d#0", step+1)
		cmID := fmt.Sprintf("cm:%d#0", step+1)
		body := fmt.Sprintf("Soft budget isolation seed step %d", step+1)
		vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(body)})
		if err != nil {
			t.Fatalf("seed step %d EmbedTexts: %v", step, err)
		}
		if err := st.InsertBatchWithVectors(st.GHItems, [][]byte{[]byte(itemID)}, [][]byte{makeHygieneGHItemDoc(t, itemID, step+1, "Issue", body)}, vecs); err != nil {
			t.Fatalf("seed step %d GHItems: %v", step, err)
		}
		if err := st.InsertBatchWithVectors(st.GHComments, [][]byte{[]byte(cmID)}, [][]byte{makeHygieneGHCommentDoc(t, cmID, step+1, body)}, vecs); err != nil {
			t.Fatalf("seed step %d GHComments: %v", step, err)
		}
	}
	if err := st.Manager().FlushAll(); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	// Inject a foreign file inside gh_items's column_assets segments directory so
	// ColumnAssetGC on GHItems fails closed with ErrColumnAssetReachabilityIncomplete.
	ghSegDir := filepath.Join(st.Config().DBDir(), "column_assets", store.ColGHItems, "column-assets", "assets", "segments")
	if err := os.MkdirAll(ghSegDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", ghSegDir, err)
	}
	foreignPath := filepath.Join(ghSegDir, "foreign-unreferenced.tca")
	if err := os.WriteFile(foreignPath, []byte("foreign-payload"), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", foreignPath, err)
	}

	segsBefore, err := store.CountDBColumnAssetSegmentFilesContext(ctx, st.Config().DBDir())
	if err != nil {
		t.Fatalf("CountDBColumnAssetSegmentFilesContext: %v", err)
	}
	if segsBefore <= store.DefaultColumnAssetSegmentsSoftBudget {
		t.Fatalf("expected segsBefore > %d, got %d", store.DefaultColumnAssetSegmentsSoftBudget, segsBefore)
	}

	// Insert RepoChunks documents and run an explicit RepoChunks sync: the
	// unrequested GHItems soft-budget GC error must NOT fail the RepoChunks sync,
	// and RepoChunks must build its base vector graph cleanly.
	ids := make([][]byte, 16)
	docs := make([][]byte, 16)
	texts := make([][]byte, 16)
	for i := 0; i < 16; i++ {
		p := fmt.Sprintf("pkg/iso_%02d.go", i)
		id := fmt.Sprintf("%s#0", store.EncodeParentID(p))
		body := fmt.Sprintf("package iso\nfunc Isolated%02d() int { return %d }\n", i, i)
		ids[i] = []byte(id)
		docs[i] = makeHygieneRepoChunkDoc(t, id, p, body)
		texts[i] = []byte(body)
	}
	vecs, err := st.EmbedTexts(ctx, texts)
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, ids, docs, vecs); err != nil {
		t.Fatalf("InsertBatchWithVectors: %v", err)
	}

	var logged []string
	if err := st.RebuildVectorIndexesContextWithLogf(ctx, func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}, st.RepoChunks); err != nil {
		t.Fatalf("expected requested RepoChunks sync to isolate softBudgetOnly GHItems error, got: %v", err)
	}
	vs, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
	if err != nil || vs.BaseGraphGeneration == 0 {
		t.Fatalf("expected RepoChunks BaseGraphGeneration > 0, got gen=%d err=%v", vs.BaseGraphGeneration, err)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "soft_budget_gc_err") {
		t.Fatalf("expected soft_budget_gc_err diagnostic log when softBudgetOnly collection failed GC, got %v", logged)
	}

	// Direct caller-requested maintenance on GHItems must still fail closed.
	if err := st.RebuildVectorIndexesContext(ctx, st.GHItems); !errors.Is(err, collections.ErrColumnAssetReachabilityIncomplete) {
		t.Fatalf("expected direct RebuildVectorIndexesContext(GHItems) to fail closed with ErrColumnAssetReachabilityIncomplete, got %v", err)
	}

	// Background MaintainColumnHygieneIfNeeded must report the GHItems error
	// while still continuing past GHItems to reclaim superseded RepoChunks HNSW
	// generations in the same sweep.
	if len(searchQuantizedVector(t, st, st.RepoChunks, "Isolated00").Results) == 0 {
		t.Fatalf("expected RepoChunks quantized search hits before out-of-band rebuild")
	}
	if _, err := st.RepoChunks.RebuildVectorIndex(store.VectorIndexName); err != nil {
		t.Fatalf("out-of-band RepoChunks RebuildVectorIndex: %v", err)
	}
	if !st.CollectionNeedsColumnHygiene(ctx, st.RepoChunks) {
		t.Fatalf("expected RepoChunks CollectionNeedsColumnHygiene=true before MaintainColumnHygieneIfNeeded")
	}
	didWork, mErr := st.MaintainColumnHygieneIfNeeded(ctx)
	if !errors.Is(mErr, collections.ErrColumnAssetReachabilityIncomplete) {
		t.Fatalf("expected MaintainColumnHygieneIfNeeded to surface GHItems reachability error, got %v", mErr)
	}
	if !didWork {
		t.Fatalf("expected MaintainColumnHygieneIfNeeded didWork=true after reclaiming RepoChunks assets despite GHItems error")
	}
	if err := os.Remove(foreignPath); err != nil {
		t.Fatalf("Remove(%s): %v", foreignPath, err)
	}
	if _, err := st.MaintainColumnHygieneIfNeeded(ctx); err != nil {
		t.Fatalf("expected clean MaintainColumnHygieneIfNeeded after removing foreign file, got %v", err)
	}
}

func TestStore_ColumnHygiene_DetectsInsertOnlyLivePartFragmentation(t *testing.T) {
	ctx := context.Background()
	st := openColumnHygieneTestStore(t)

	// Insert 18 pure insert-only batches (0 deletes/mutations) into GHItems so
	// PhysicalMutationParts stays 0 while LivePartsBefore reaches 18 (>= 16).
	for batch := 0; batch < 18; batch++ {
		id := fmt.Sprintf("issue:ins-%02d#0", batch+1)
		body := fmt.Sprintf("Insert-only batch %d testing live-part threshold detection", batch+1)
		vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(body)})
		if err != nil {
			t.Fatalf("batch %d EmbedTexts: %v", batch, err)
		}
		if err := st.InsertBatchWithVectors(st.GHItems, [][]byte{[]byte(id)}, [][]byte{makeHygieneGHItemDoc(t, id, batch+1, "InsertOnly", body)}, vecs); err != nil {
			t.Fatalf("batch %d InsertBatchWithVectors: %v", batch, err)
		}
	}
	if err := st.Manager().FlushAll(); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}

	if !st.CollectionNeedsColumnHygiene(ctx, st.GHItems) {
		t.Fatalf("expected CollectionNeedsColumnHygiene=true for 18 insert-only live parts")
	}
	didWork, err := st.MaintainColumnHygieneIfNeeded(ctx)
	if err != nil {
		t.Fatalf("MaintainColumnHygieneIfNeeded: %v", err)
	}
	if !didWork {
		t.Fatalf("expected MaintainColumnHygieneIfNeeded didWork=true for 18 insert-only live parts")
	}
	hygiene := telemetry.InspectStoreStorageHygiene(ctx, "snissn/insert-only", st)
	if store.DefaultColumnAssetSegmentsWarnBudget != telemetry.StorageWarnColumnAssetSegmentFiles {
		t.Fatalf("DefaultColumnAssetSegmentsWarnBudget=%d != telemetry.StorageWarnColumnAssetSegmentFiles=%d",
			store.DefaultColumnAssetSegmentsWarnBudget, telemetry.StorageWarnColumnAssetSegmentFiles)
	}
	if len(hygiene.Warnings) != 0 {
		t.Fatalf("expected 0 storage hygiene warnings after insert-only compaction, got %+v", hygiene.Warnings)
	}
	if ts := hygiene.TypedStorageDebt[store.ColGHItems]; ts.LivePartsBefore >= store.DefaultTypedStorageCompactThreshold {
		t.Fatalf("expected LivePartsBefore < %d after compaction, got %d", store.DefaultTypedStorageCompactThreshold, ts.LivePartsBefore)
	}
}

func TestStore_ColumnHygiene_HealsCorruptOrMissingAgentMemoriesVectorIndex(t *testing.T) {
	ctx := context.Background()
	st := openColumnHygieneTestStore(t)

	makeMemDoc := func(id, title, body string) []byte {
		raw, err := json.Marshal(map[string]any{
			"id":                  id,
			"namespace":           "repo:tree-db/treedb-repo-mcp",
			"kind":                "invariant",
			"tier":                "semantic",
			"verification_status": "test_verified",
			"title":               title,
			"tags_text":           "vector hygiene",
			"linked_text":         "internal/store/store.go",
			"observations":        body,
			"body":                body,
			"active":              true,
			"valid_from":          int64(1700000000),
			"updated_at":          int64(1700000000),
		})
		if err != nil {
			t.Fatalf("json.Marshal(mem): %v", err)
		}
		return raw
	}

	// 1. Seed agent_memories documents WITHOUT building the vector index so
	// ColumnAssetGC has 0 eligible segments while VectorIndexStatus requires a rebuild.
	const seedCount = 12
	ids := make([][]byte, seedCount)
	docs := make([][]byte, seedCount)
	texts := make([][]byte, seedCount)
	for i := 0; i < seedCount; i++ {
		id := fmt.Sprintf("mem-heal-%02d", i+1)
		title := fmt.Sprintf("Vector hygiene invariant %02d", i+1)
		body := fmt.Sprintf("Column hygiene must heal missing or invalid agent_memories vector assets %02d", i+1)
		ids[i] = []byte(id)
		docs[i] = makeMemDoc(id, title, body)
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

	vsBefore, err := st.AgentMemories.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("VectorIndexStatus before hygiene: %v", err)
	}
	if vsBefore.BaseGraphGeneration != 0 || vsBefore.Loaded {
		t.Fatalf("expected unbuilt agent_memories vector graph before hygiene, got %+v", vsBefore)
	}
	snapBefore := st.InspectStorageHygiene(ctx)
	if snapBefore.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected 0 reclaimable column segments before hygiene, got %d", snapBefore.ReclaimableColumnSegments)
	}

	// NeedsColumnHygiene must detect the unbuilt/unhealthy vector index and must
	// NOT latch a clean colHygieneStamp across repeated probes.
	if !st.CollectionNeedsColumnHygiene(ctx, st.AgentMemories) {
		t.Fatalf("expected CollectionNeedsColumnHygiene(AgentMemories)=true when vector index needs rebuild")
	}
	if !st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected second NeedsColumnHygiene=true (must not latch clean stamp while vector index is unhealthy)")
	}

	// 2. A single MaintainColumnHygieneIfNeeded pass must rebuild the vector
	// index and latch the clean colHygieneStamp on that first pass.
	didWork, err := st.MaintainColumnHygieneIfNeeded(ctx)
	if err != nil {
		t.Fatalf("MaintainColumnHygieneIfNeeded: %v", err)
	}
	if !didWork {
		t.Fatalf("expected MaintainColumnHygieneIfNeeded didWork=true to heal agent_memories vector index")
	}
	vsAfter, err := st.AgentMemories.VectorIndexStatus(store.VectorIndexName)
	if err != nil || !vsAfter.Loaded || vsAfter.BaseGraphGeneration == 0 {
		t.Fatalf("expected loaded agent_memories vector index after hygiene, got status=%+v err=%v", vsAfter, err)
	}
	if len(searchQuantizedVector(t, st, st.AgentMemories, "Vector hygiene invariant 01").Results) == 0 {
		t.Fatalf("expected quantized vector search hits on healed agent_memories")
	}
	if st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected immediate NeedsColumnHygiene=false after first MaintainColumnHygieneIfNeeded pass latched clean stamp")
	}
	didWork2, err := st.MaintainColumnHygieneIfNeeded(ctx)
	if err != nil {
		t.Fatalf("second MaintainColumnHygieneIfNeeded: %v", err)
	}
	if didWork2 {
		t.Fatalf("expected second MaintainColumnHygieneIfNeeded didWork=false on clean store")
	}

	// 3. When HasMemoryVectors() == false (embedder dimension mismatch against
	// persisted agent_memories schema on a memory-only store), NeedsColumnHygiene
	// must return false instead of entering an infinite no-op MaintainColumnHygieneIfNeeded loop.
	mismatchDir := filepath.Join(t.TempDir(), "mismatch-hygiene-store")
	st32, err := store.OpenForMemory(config.Config{
		DataDir: mismatchDir,
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 32,
		},
	}, false, false)
	if err != nil {
		t.Fatalf("store.OpenForMemory(32d): %v", err)
	}
	vecs32, err := st32.EmbedTexts(ctx, texts[:4])
	if err != nil {
		_ = st32.Close()
		t.Fatalf("st32.EmbedTexts: %v", err)
	}
	if err := st32.InsertBatchWithVectors(st32.AgentMemories, ids[:4], docs[:4], vecs32); err != nil {
		_ = st32.Close()
		t.Fatalf("st32.InsertBatchWithVectors: %v", err)
	}
	if err := st32.Close(); err != nil {
		t.Fatalf("st32.Close: %v", err)
	}

	st64, err := store.OpenForMemory(config.Config{
		DataDir: mismatchDir,
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 64,
		},
	}, false, false)
	if err != nil {
		t.Fatalf("store.OpenForMemory(64d): %v", err)
	}
	defer st64.Close()
	if !st64.HasEmbedder() || st64.HasMemoryVectors() {
		t.Fatalf("expected HasEmbedder()=true and HasMemoryVectors()=false on 32d->64d mismatch")
	}
	if st64.CollectionNeedsColumnHygiene(ctx, st64.AgentMemories) {
		t.Fatalf("expected CollectionNeedsColumnHygiene(AgentMemories)=false when HasMemoryVectors()=false")
	}
	if st64.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected NeedsColumnHygiene=false when HasMemoryVectors()=false")
	}
	didWorkMismatch, err := st64.MaintainColumnHygieneIfNeeded(ctx)
	if err != nil {
		t.Fatalf("st64.MaintainColumnHygieneIfNeeded: %v", err)
	}
	if didWorkMismatch {
		t.Fatalf("expected didWork=false when HasMemoryVectors()=false")
	}
}
