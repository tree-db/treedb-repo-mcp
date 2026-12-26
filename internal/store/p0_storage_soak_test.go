package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func soakUnitVec(seed, dims int) []float32 {
	v := make([]float32, dims)
	var sum float64
	for i := 0; i < dims; i++ {
		val := math.Sin(float64((seed+1)*(i+3))) + 0.35*math.Cos(float64((seed+11)*(i+5)))
		v[i] = float32(val)
		sum += float64(v[i]) * float64(v[i])
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
	return v
}

func makeSoakRepoDoc(t testing.TB, id, path, body string, updatedAt int64) []byte {
	t.Helper()
	parent := store.EncodeParentID(path)
	raw, err := json.Marshal(map[string]any{
		"id":            id,
		"path":          path,
		"title":         filepath.Base(path),
		"heading":       "package soak",
		"body":          body,
		"chunk_parent":  parent,
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"top_dir":     "pkg",
			"sub_dir":     "soak",
			"ext":         "go",
			"lang":        "go",
			"chunk_count": 1,
			"start_line":  1,
			"end_line":    12,
			"updated_at":  updatedAt,
		},
	})
	if err != nil {
		t.Fatalf("marshal repo doc %s: %v", id, err)
	}
	return raw
}

func makeSoakGHCommentDoc(t testing.TB, id string, parentNum int64, author, body string, updatedAt int64) []byte {
	t.Helper()
	parentID := fmt.Sprintf("comment:%s", strings.TrimSuffix(id, "#0"))
	raw, err := json.Marshal(map[string]any{
		"id":            id,
		"parent_title":  fmt.Sprintf("Issue #%d storage soak", parentNum),
		"review_path":   "internal/store/store.go",
		"body":          body,
		"chunk_parent":  parentID,
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"parent_kind":   "issue",
			"parent_number": parentNum,
			"comment_kind":  "issue_comment",
			"author":        author,
			"is_bot":        false,
			"created_at":    updatedAt,
			"updated_at":    updatedAt,
			"chunk_count":   1,
			"url":           fmt.Sprintf("https://github.com/snissn/soak/issues/%d#%s", parentNum, id),
		},
	})
	if err != nil {
		t.Fatalf("marshal gh comment %s: %v", id, err)
	}
	return raw
}

func countCollectionTCASegments(t testing.TB, dbDir, colName string) int {
	t.Helper()
	segDir := filepath.Join(dbDir, "column_assets", colName, "column-assets", "assets", "segments")
	entries, err := os.ReadDir(segDir)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", segDir, err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".tca") {
			n++
		}
	}
	return n
}

func TestShouldRebuildVectorIndex_DeltaAndTombstoneThresholds(t *testing.T) {
	baseDef := collections.VectorIndexDefinition{
		Name:                  store.VectorIndexName,
		OnlineDeltaMaxVectors: store.DefaultOnlineDeltaMaxVectors,
	}
	cases := []struct {
		name     string
		status   collections.VectorIndexStatus
		liveDocs uint64
		force    bool
		want     bool
	}{
		{
			name:   "clean_loaded_no_force",
			status: collections.VectorIndexStatus{Definition: baseDef, Loaded: true, BaseGraphGeneration: 1},
			want:   false,
		},
		{
			name:   "clean_loaded_even_with_force",
			status: collections.VectorIndexStatus{Definition: baseDef, Loaded: true, BaseGraphGeneration: 1},
			force:  true,
			want:   false,
		},
		{
			name:   "first_build_no_base_graph",
			status: collections.VectorIndexStatus{Definition: baseDef, Loaded: false, RebuildNeeded: true, OnlineDeltaActive: true, OnlineDeltaVectors: 5, BaseGraphGeneration: 0},
			want:   true,
		},
		{
			name: "small_delta_below_thresholds_no_rebuild",
			status: collections.VectorIndexStatus{
				Definition:            baseDef,
				Loaded:                false,
				RebuildNeeded:         true,
				State:                 collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:                collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:     true,
				OnlineDeltaVectors:    5,
				OnlineDeltaTombstones: 2,
				BaseGraphGeneration:   3,
			},
			liveDocs: 200,
			want:     false,
		},
		{
			name: "small_delta_with_force_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:          baseDef,
				Loaded:              false,
				RebuildNeeded:       true,
				State:               collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:              collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:   true,
				OnlineDeltaVectors:  5,
				BaseGraphGeneration: 3,
			},
			liveDocs: 200,
			force:    true,
			want:     true,
		},
		{
			name: "delta_hits_1024_threshold_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:          baseDef,
				Loaded:              false,
				RebuildNeeded:       true,
				State:               collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:              collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:   true,
				OnlineDeltaVectors:  store.OnlineDeltaRebuildMinVectors,
				BaseGraphGeneration: 3,
			},
			liveDocs: 2000,
			want:     true,
		},
		{
			name: "tombstone_ratio_15pct_from_liveDocs_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:            baseDef,
				Loaded:                false,
				RebuildNeeded:         true,
				State:                 collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:                collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:     true,
				OnlineDeltaVectors:    30,
				OnlineDeltaTombstones: 30,
				BaseGraphGeneration:   3,
			},
			liveDocs: 200, // baseNodes = 200 + 30 - 30 = 200 -> 30/200 = 0.15 >= 0.15
			want:     true,
		},
		{
			name: "tombstone_ratio_below_15pct_no_rebuild",
			status: collections.VectorIndexStatus{
				Definition:            baseDef,
				Loaded:                false,
				RebuildNeeded:         true,
				State:                 collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:                collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:     true,
				OnlineDeltaVectors:    20,
				OnlineDeltaTombstones: 29,
				BaseGraphGeneration:   3,
			},
			liveDocs: 191, // baseNodes = 191 + 29 - 20 = 200 -> 29/200 = 0.145 < 0.15
			want:     false,
		},
		{
			name:     "delta_overflow_inactive_rebuilds",
			status:   collections.VectorIndexStatus{Definition: baseDef, Loaded: false, RebuildNeeded: true, OnlineDeltaActive: false, BaseGraphGeneration: 3},
			liveDocs: 5000,
			want:     true,
		},
		{
			name: "unknown_liveDocs_does_not_fabricate_100pct_tombstone_rebuild",
			status: collections.VectorIndexStatus{
				Definition:            baseDef,
				Loaded:                false,
				RebuildNeeded:         true,
				State:                 collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:                collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:     true,
				OnlineDeltaVectors:    5,
				OnlineDeltaTombstones: 5,
				BaseGraphGeneration:   3,
			},
			liveDocs: 0,
			want:     false,
		},
		{
			name: "stats_nodes_known_even_when_liveDocs_zero_still_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:            baseDef,
				Loaded:                false,
				RebuildNeeded:         true,
				State:                 collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:                collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:     true,
				OnlineDeltaVectors:    10,
				OnlineDeltaTombstones: 15,
				BaseGraphGeneration:   3,
				Stats:                 collections.VectorIndexStats{Nodes: 100},
			},
			liveDocs: 0,
			want:     true,
		},
		{
			name: "online_delta_unavailable_corrupt_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:          baseDef,
				Loaded:              false,
				RebuildNeeded:       true,
				State:               collections.VectorIndexStateColumnGraphUnavailable,
				Reason:              collections.VectorIndexReasonColumnGraphCorrupt,
				OnlineDeltaActive:   true,
				OnlineDeltaVectors:  2,
				BaseGraphGeneration: 3,
			},
			liveDocs: 200,
			want:     true,
		},
		{
			name: "online_delta_unavailable_state_without_rebuild_flag_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:          baseDef,
				Loaded:              false,
				RebuildNeeded:       false,
				State:               collections.VectorIndexStateColumnGraphUnavailable,
				Reason:              collections.VectorIndexReasonColumnGraphUnsupportedVisibility,
				OnlineDeltaActive:   true,
				OnlineDeltaVectors:  2,
				BaseGraphGeneration: 3,
			},
			liveDocs: 200,
			want:     true,
		},
		{
			name: "online_delta_asset_mismatch_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:          baseDef,
				Loaded:              false,
				RebuildNeeded:       true,
				State:               collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:              collections.VectorIndexReasonColumnGraphAssetMismatch,
				OnlineDeltaActive:   true,
				OnlineDeltaVectors:  3,
				BaseGraphGeneration: 3,
			},
			liveDocs: 200,
			want:     true,
		},
		{
			name: "online_delta_rebuild_needed_reason_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:          baseDef,
				Loaded:              false,
				RebuildNeeded:       true,
				State:               collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:              collections.VectorIndexReasonColumnGraphRebuildNeeded,
				OnlineDeltaActive:   true,
				OnlineDeltaVectors:  1,
				BaseGraphGeneration: 3,
			},
			liveDocs: 200,
			want:     true,
		},
		{
			name: "online_delta_physical_support_missing_rebuilds",
			status: collections.VectorIndexStatus{
				Definition:          baseDef,
				Loaded:              false,
				RebuildNeeded:       true,
				State:               collections.VectorIndexStateColumnGraphRebuildNeeded,
				Reason:              collections.VectorIndexReasonPhysicalColumnAssetSupportMissing,
				OnlineDeltaActive:   true,
				OnlineDeltaVectors:  1,
				BaseGraphGeneration: 3,
			},
			liveDocs: 200,
			want:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := store.ShouldRebuildVectorIndexReason(tc.status, tc.liveDocs, tc.force)
			if got != tc.want {
				t.Fatalf("ShouldRebuildVectorIndexReason(%+v, liveDocs=%d, force=%v) = (%v, %q), want %v", tc.status, tc.liveDocs, tc.force, got, reason, tc.want)
			}
			if reason == "" {
				t.Fatalf("expected non-empty reason for %s", tc.name)
			}
			if gotBool := store.ShouldRebuildVectorIndex(tc.status, tc.liveDocs, tc.force); gotBool != tc.want {
				t.Fatalf("ShouldRebuildVectorIndex(%+v, liveDocs=%d, force=%v) = %v, want %v", tc.status, tc.liveDocs, tc.force, gotBool, tc.want)
			}
		})
	}
}

func TestStore_50PollIncrementalSoak_BoundedStorageAndZeroSpuriousRebuilds(t *testing.T) {
	ctx := context.Background()
	const (
		dims      = 32
		seedCount = 240
		numPolls  = 50
	)

	openSoakStore := func(dataDir string) *store.Store {
		t.Helper()
		cfg := config.Config{
			RepoDir:       t.TempDir(),
			DataDir:       dataDir,
			GitHubRepo:    "snissn/soak",
			DisableGitHub: false,
			DisableWatch:  true,
			Embedding: config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: dims,
			},
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatalf("store.Open(%s): %v", dataDir, err)
		}
		return st
	}

	st := openSoakStore(filepath.Join(t.TempDir(), "soak-data"))
	defer st.Close()

	// 1. Verify ALL 16 non-BSON collections across Store (9), ControlStore (3),
	//    and Coord (4) report DocumentFormatTemplateV1, and only code_graph_adj
	//    stays DocumentFormatBSON!
	ctrlStore, err := telemetry.OpenControlStore(filepath.Join(t.TempDir(), "control"))
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer ctrlStore.Close()

	storeTemplateCols := []*collections.Collection{
		st.RepoChunks, st.RepoSymbols, st.RepoEdges, st.RepoFilesMeta,
		st.GHItems, st.GHComments, st.AgentMemories, st.MemoryEdges, st.SyncState,
	}
	templateV1Count := 0
	for _, col := range storeTemplateCols {
		meta := col.Meta()
		if meta.Options.DocumentFormat != collections.DocumentFormatTemplateV1 {
			t.Fatalf("store collection %q DocumentFormat=%q, want template-v1", meta.Name, meta.Options.DocumentFormat)
		}
		templateV1Count++
	}
	if got := st.CodeGraphAdj.Meta().Options.DocumentFormat; got != collections.DocumentFormatBSON {
		t.Fatalf("code_graph_adj DocumentFormat=%q, want bson", got)
	}
	for _, col := range []*collections.Collection{st.RepoChunks, st.GHItems, st.GHComments, st.AgentMemories} {
		meta := col.Meta()
		cs := meta.Options.ColumnStore
		if cs == nil || !cs.Enabled || cs.RetainedPayloadEncoding != collections.ColumnRetainedPayloadEncodingTemplateV1 {
			t.Fatalf("vector collection %q ColumnStore=%+v, want RetainedPayloadEncoding=template-v1", meta.Name, cs)
		}
		if len(meta.VectorIndexes) == 0 || meta.VectorIndexes[0].OnlineDeltaMaxVectors != store.DefaultOnlineDeltaMaxVectors {
			t.Fatalf("vector collection %q VectorIndexes=%+v, want OnlineDeltaMaxVectors=%d", meta.Name, meta.VectorIndexes, store.DefaultOnlineDeltaMaxVectors)
		}
		if got := doccodec.HybridScalarFilterStrategy(col); got != collections.HybridScalarFilterStrategyIndexStatePostfilter {
			t.Fatalf("collection %q HybridScalarFilterStrategy=%q, want index_state_postfilter", meta.Name, got)
		}
		if fopts := doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col); len(fopts.ExcludePaths) != 1 || fopts.ExcludePaths[0] != "embedding" {
			t.Fatalf("collection %q ExcludePaths=%v, want [embedding]", meta.Name, fopts.ExcludePaths)
		}
	}
	ctrlHealth := ctrlStore.SchemaHealth()
	if len(ctrlHealth.Collections) != 7 {
		t.Fatalf("expected 7 control+coord collections, got %d", len(ctrlHealth.Collections))
	}
	for _, c := range ctrlHealth.Collections {
		if c.DocumentFormat != string(collections.DocumentFormatTemplateV1) {
			t.Fatalf("control/coord collection %q DocumentFormat=%q, want template-v1", c.Name, c.DocumentFormat)
		}
		templateV1Count++
	}
	if templateV1Count != 16 {
		t.Fatalf("expected 16 TemplateV1 collections total, got %d", templateV1Count)
	}

	// 2. Seed initial corpus (240 repo_chunks + 240 gh_comments) and track the
	//    exact live document set so we can build an apples-to-apples fresh bulk
	//    baseline at the end of the 50-poll soak.
	type liveEntry struct {
		doc []byte
		vec []float32
	}
	liveRepo := make(map[string]liveEntry, seedCount+numPolls*2)
	liveGH := make(map[string]liveEntry, seedCount+numPolls*2)

	nowUnix := time.Now().UTC().Unix()
	repoIDs := make([][]byte, seedCount)
	repoDocs := make([][]byte, seedCount)
	repoTexts := make([][]byte, seedCount)
	ghIDs := make([][]byte, seedCount)
	ghDocs := make([][]byte, seedCount)
	ghTexts := make([][]byte, seedCount)

	for i := 0; i < seedCount; i++ {
		rPath := fmt.Sprintf("pkg/seed_%04d.go", i)
		rID := fmt.Sprintf("%s#0", store.EncodeParentID(rPath))
		rBody := fmt.Sprintf("package soak\n// SeedSolver%04d computes waveguide dispersion matrix mode %d\nfunc SeedSolver%04d() int { return %d }\n", i, i, i, i)
		repoIDs[i] = []byte(rID)
		repoDocs[i] = makeSoakRepoDoc(t, rID, rPath, rBody, nowUnix-int64(seedCount-i))
		repoTexts[i] = []byte(rBody)

		gID := fmt.Sprintf("seed_comment_%04d#0", i)
		gBody := fmt.Sprintf("GitHub review comment %04d discussing storage compaction token_seed_%04d and leaf density.", i, i)
		ghIDs[i] = []byte(gID)
		ghDocs[i] = makeSoakGHCommentDoc(t, gID, int64(100+i%20), "alice", gBody, nowUnix-int64(seedCount-i))
		ghTexts[i] = []byte(gBody)
	}
	repoVecs, err := st.EmbedTexts(ctx, repoTexts)
	if err != nil {
		t.Fatalf("EmbedTexts(repo seed): %v", err)
	}
	ghVecs, err := st.EmbedTexts(ctx, ghTexts)
	if err != nil {
		t.Fatalf("EmbedTexts(gh seed): %v", err)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, repoIDs, repoDocs, repoVecs); err != nil {
		t.Fatalf("seed RepoChunks: %v", err)
	}
	if err := st.InsertBatchWithVectors(st.GHComments, ghIDs, ghDocs, ghVecs); err != nil {
		t.Fatalf("seed GHComments: %v", err)
	}
	for i := 0; i < seedCount; i++ {
		liveRepo[string(repoIDs[i])] = liveEntry{doc: repoDocs[i], vec: repoVecs[i]}
		liveGH[string(ghIDs[i])] = liveEntry{doc: ghDocs[i], vec: ghVecs[i]}
	}

	// Mark repo and github scopes as embedded in sync_state so SearchCode and
	// SearchGitHub exercise full vector/hybrid quantized_rerank paths.
	embCfg := st.Config().Embedding
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		GitHubRepo:       "snissn/soak",
		FilesIndexed:     seedCount,
		ChunksIndexed:    seedCount,
		SyncedAt:         time.Now().UTC(),
		EmbedProvider:    embCfg.Provider,
		EmbedModel:       embCfg.Model,
		EmbedDims:        embCfg.Dimensions,
		EmbedFingerprint: embCfg.Fingerprint(),
	}); err != nil {
		t.Fatalf("PutSyncState(repo): %v", err)
	}
	if err := st.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:       "snissn/soak",
		CommentsCount:    seedCount,
		SyncedAt:         time.Now().UTC(),
		EmbedProvider:    embCfg.Provider,
		EmbedModel:       embCfg.Model,
		EmbedDims:        embCfg.Dimensions,
		EmbedFingerprint: embCfg.Fingerprint(),
	}); err != nil {
		t.Fatalf("PutSyncState(github): %v", err)
	}

	// Build initial quantized HNSW base graphs for both collections.
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("initial Maintain: %v", err)
	}

	repoInitStatus, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
	if err != nil || !repoInitStatus.Loaded || repoInitStatus.BaseGraphGeneration == 0 {
		t.Fatalf("initial RepoChunks VectorIndexStatus=%+v err=%v, want Loaded=true BaseGraphGeneration>0", repoInitStatus, err)
	}
	ghInitStatus, err := st.GHComments.VectorIndexStatus(store.VectorIndexName)
	if err != nil || !ghInitStatus.Loaded || ghInitStatus.BaseGraphGeneration == 0 {
		t.Fatalf("initial GHComments VectorIndexStatus=%+v err=%v, want Loaded=true BaseGraphGeneration>0", ghInitStatus, err)
	}
	initialRepoGen := repoInitStatus.BaseGraphGeneration
	initialGHGen := ghInitStatus.BaseGraphGeneration

	eng := search.NewEngine(st)

	// 3. Run 50 incremental insert/update/delete polls + Maintain(false, true) ticks.
	//    - Polls 0..5 stay under both the 16-part compaction threshold AND the
	//      1024-delta / 15%-tombstone rebuild thresholds -> assert ZERO spurious
	//      full HNSW rebuilds (BaseGraphGeneration unchanged, OnlineDeltaActive=true).
	//    - Across polls 0..49, typed-storage part compaction, serving-continuous
	//      graph refresh, fallback advancement, ColumnAssetGC, and index.db vacuum
	//      all fire automatically via debt-driven Maintain(false, true).
	//    - On EVERY poll, assert SearchCode & SearchGitHub (quantized_rerank +
	//      ScalarFilter with IndexStatePostfilter) immediately find inserted/updated
	//      docs and exclude deleted/superseded docs!
	var prevGenRepo, prevGenGH uint64 = initialRepoGen, initialGHGen
	repoGraphRebuilds := 0
	ghGraphRebuilds := 0

	for poll := 0; poll < numPolls; poll++ {
		ts := nowUnix + int64(poll+1)

		// --- RepoChunks incremental poll: 2 inserts + 1 update + 1 delete (from poll-1) ---
		rNewPath := fmt.Sprintf("pkg/poll_%03d_new.go", poll)
		rNewID := fmt.Sprintf("%s#0", store.EncodeParentID(rNewPath))
		rNewToken := fmt.Sprintf("soak_repo_insert_%03d_unique_xyz", poll)
		rNewBody := fmt.Sprintf("package soak\n// %s freshly inserted on poll %d\nfunc PollNew%03d() string { return %q }\n", rNewToken, poll, poll, rNewToken)
		rNewDoc := makeSoakRepoDoc(t, rNewID, rNewPath, rNewBody, ts)

		rUpdIdx := poll % 10 // keep tombstoned seed doc count <= 10 (< 15% of 240)
		rUpdPath := fmt.Sprintf("pkg/seed_%04d.go", rUpdIdx)
		rUpdID := fmt.Sprintf("%s#0", store.EncodeParentID(rUpdPath))
		rUpdToken := fmt.Sprintf("soak_repo_update_%03d_v2_abc", poll)
		rUpdBody := fmt.Sprintf("package soak\n// %s updated seed %d on poll %d\nfunc SeedSolver%04d() string { return %q }\n", rUpdToken, rUpdIdx, poll, rUpdIdx, rUpdToken)
		rUpdDoc := makeSoakRepoDoc(t, rUpdID, rUpdPath, rUpdBody, ts)

		rBatchVecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(rNewBody), []byte(rUpdBody)})
		if err != nil {
			t.Fatalf("poll %d EmbedTexts(repo): %v", poll, err)
		}

		var rDelIDs [][]byte
		rDelIDs = append(rDelIDs, []byte(rUpdID))
		var deletedRepoPath string
		var deletedRepoToken string
		if poll > 0 {
			prevDelPath := fmt.Sprintf("pkg/poll_%03d_new.go", poll-1)
			prevDelID := fmt.Sprintf("%s#0", store.EncodeParentID(prevDelPath))
			rDelIDs = append(rDelIDs, []byte(prevDelID))
			deletedRepoPath = prevDelPath
			deletedRepoToken = fmt.Sprintf("soak_repo_insert_%03d_unique_xyz", poll-1)
			delete(liveRepo, prevDelID)
		}
		if _, err := st.RepoChunks.DeleteBatch(rDelIDs); err != nil {
			t.Fatalf("poll %d RepoChunks DeleteBatch: %v", poll, err)
		}
		if err := st.InsertBatchWithVectors(
			st.RepoChunks,
			[][]byte{[]byte(rNewID), []byte(rUpdID)},
			[][]byte{rNewDoc, rUpdDoc},
			rBatchVecs,
		); err != nil {
			t.Fatalf("poll %d RepoChunks InsertBatchWithVectors: %v", poll, err)
		}
		liveRepo[rNewID] = liveEntry{doc: rNewDoc, vec: rBatchVecs[0]}
		liveRepo[rUpdID] = liveEntry{doc: rUpdDoc, vec: rBatchVecs[1]}

		// --- GHComments incremental poll: 1 insert + 1 update + 1 delete (from poll-1) ---
		gNewID := fmt.Sprintf("poll_comment_%03d#0", poll)
		gNewToken := fmt.Sprintf("soak_gh_insert_%03d_unique_qrs", poll)
		gNewBody := fmt.Sprintf("Poll %d comment noting %s on quantized rerank online delta.", poll, gNewToken)
		gNewDoc := makeSoakGHCommentDoc(t, gNewID, 105, "alice", gNewBody, ts)

		gUpdIdx := poll % 10
		gUpdID := fmt.Sprintf("seed_comment_%04d#0", gUpdIdx)
		gUpdToken := fmt.Sprintf("soak_gh_update_%03d_v2_tuv", poll)
		gUpdSupersededToken := fmt.Sprintf("token_seed_%04d", gUpdIdx)
		if poll >= 10 {
			gUpdSupersededToken = fmt.Sprintf("soak_gh_update_%03d_v2_tuv", poll-10)
		}
		gUpdBody := fmt.Sprintf("Updated seed comment %d on poll %d with %s marker.", gUpdIdx, poll, gUpdToken)
		gUpdDoc := makeSoakGHCommentDoc(t, gUpdID, int64(100+gUpdIdx%20), "alice", gUpdBody, ts)

		gBatchVecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(gNewBody), []byte(gUpdBody)})
		if err != nil {
			t.Fatalf("poll %d EmbedTexts(gh): %v", poll, err)
		}

		var gDelIDs [][]byte
		gDelIDs = append(gDelIDs, []byte(gUpdID))
		var deletedGHToken string
		if poll > 0 {
			prevGHDelID := fmt.Sprintf("poll_comment_%03d#0", poll-1)
			gDelIDs = append(gDelIDs, []byte(prevGHDelID))
			deletedGHToken = fmt.Sprintf("soak_gh_insert_%03d_unique_qrs", poll-1)
			delete(liveGH, prevGHDelID)
		}
		if _, err := st.GHComments.DeleteBatch(gDelIDs); err != nil {
			t.Fatalf("poll %d GHComments DeleteBatch: %v", poll, err)
		}
		if err := st.InsertBatchWithVectors(
			st.GHComments,
			[][]byte{[]byte(gNewID), []byte(gUpdID)},
			[][]byte{gNewDoc, gUpdDoc},
			gBatchVecs,
		); err != nil {
			t.Fatalf("poll %d GHComments InsertBatchWithVectors: %v", poll, err)
		}
		liveGH[gNewID] = liveEntry{doc: gNewDoc, vec: gBatchVecs[0]}
		liveGH[gUpdID] = liveEntry{doc: gUpdDoc, vec: gBatchVecs[1]}

		// Every incremental poll calls RebuildVectorIndexesContext (mirroring
		// SyncRepo / SyncGitHub / memory_retain). Periodic storage maintenance
		// (Maintain(false, true)) runs every 10 polls (mirroring MaintainInterval)
		// to coalesce fragmented .tca parts, advance durable fallback, run
		// ColumnAssetGC, and vacuum index.db.
		if err := st.RebuildVectorIndexesContext(ctx, st.RepoChunks, st.GHComments); err != nil {
			t.Fatalf("poll %d RebuildVectorIndexesContext: %v", poll, err)
		}

		// Assert ZERO spurious full HNSW rebuilds from RebuildVectorIndexesContext
		// on EVERY small delta-served poll!
		rPreMaint, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
		if err != nil {
			t.Fatalf("poll %d RepoChunks VectorIndexStatus(pre-maintain): %v", poll, err)
		}
		gPreMaint, err := st.GHComments.VectorIndexStatus(store.VectorIndexName)
		if err != nil {
			t.Fatalf("poll %d GHComments VectorIndexStatus(pre-maintain): %v", poll, err)
		}
		if rPreMaint.BaseGraphGeneration != prevGenRepo || !rPreMaint.OnlineDeltaActive {
			t.Fatalf("poll %d: spurious RepoChunks rebuild on small poll! gen=%d (want %d) status=%+v",
				poll, rPreMaint.BaseGraphGeneration, prevGenRepo, rPreMaint)
		}
		if gPreMaint.BaseGraphGeneration != prevGenGH || !gPreMaint.OnlineDeltaActive {
			t.Fatalf("poll %d: spurious GHComments rebuild on small poll! gen=%d (want %d) status=%+v",
				poll, gPreMaint.BaseGraphGeneration, prevGenGH, gPreMaint)
		}

		assertPollSearchVisibility := func(stage string) {
			t.Helper()
			// Verify live quantized_rerank + IndexStatePostfilter queries!
			for _, mode := range []string{"vector", "hybrid"} {
				rNewResp, err := eng.SearchCode(ctx, search.CodeOptions{
					Query: rNewBody,
					Mode:  mode,
					Ext:   "go",
					TopK:  5,
				})
				if err != nil {
					t.Fatalf("poll %d (%s) SearchCode(mode=%s, new): %v", poll, stage, mode, err)
				}
				foundNew := false
				for _, h := range rNewResp.Hits {
					if h.Path == rNewPath {
						foundNew = true
						break
					}
				}
				if !foundNew {
					t.Fatalf("poll %d (%s) SearchCode(mode=%s) missed newly inserted %q (hits=%+v)", poll, stage, mode, rNewPath, rNewResp.Hits)
				}

				rUpdResp, err := eng.SearchCode(ctx, search.CodeOptions{
					Query: rUpdBody,
					Mode:  mode,
					Ext:   "go",
					TopK:  5,
				})
				if err != nil {
					t.Fatalf("poll %d (%s) SearchCode(mode=%s, upd): %v", poll, stage, mode, err)
				}
				foundUpd := false
				for _, h := range rUpdResp.Hits {
					if h.Path == rUpdPath && strings.Contains(strings.ReplaceAll(h.Snippet, "**", ""), rUpdToken) {
						foundUpd = true
						break
					}
				}
				if !foundUpd {
					t.Fatalf("poll %d (%s) SearchCode(mode=%s) missed updated %q token=%s (hits=%+v)", poll, stage, mode, rUpdPath, rUpdToken, rUpdResp.Hits)
				}

				if deletedRepoPath != "" {
					rDelResp, err := eng.SearchCode(ctx, search.CodeOptions{
						Query: deletedRepoToken,
						Mode:  mode,
						Ext:   "go",
						TopK:  5,
					})
					if err != nil {
						t.Fatalf("poll %d (%s) SearchCode(mode=%s, del): %v", poll, stage, mode, err)
					}
					for _, h := range rDelResp.Hits {
						if h.Path == deletedRepoPath {
							t.Fatalf("poll %d (%s) SearchCode(mode=%s) returned deleted doc %q", poll, stage, mode, deletedRepoPath)
						}
					}
				}

				gNewResp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
					Query:  gNewBody,
					Scope:  "comments",
					Author: "alice",
					Mode:   mode,
					TopK:   5,
				})
				if err != nil {
					t.Fatalf("poll %d (%s) SearchGitHub(mode=%s, new): %v", poll, stage, mode, err)
				}
				foundGHNew := false
				for _, h := range gNewResp.Hits {
					if strings.Contains(strings.ReplaceAll(h.Snippet, "**", ""), gNewToken) {
						foundGHNew = true
						break
					}
				}
				if !foundGHNew {
					t.Fatalf("poll %d (%s) SearchGitHub(mode=%s) missed newly inserted comment %q", poll, stage, mode, gNewToken)
				}

				gUpdResp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
					Query:  gUpdBody,
					Scope:  "comments",
					Author: "alice",
					Mode:   mode,
					TopK:   5,
				})
				if err != nil {
					t.Fatalf("poll %d (%s) SearchGitHub(mode=%s, upd): %v", poll, stage, mode, err)
				}
				foundGHUpd := false
				for _, h := range gUpdResp.Hits {
					plain := strings.ReplaceAll(h.Snippet, "**", "")
					if h.ID == gUpdID && strings.Contains(plain, gUpdToken) {
						if strings.Contains(plain, gUpdSupersededToken) {
							t.Fatalf("poll %d (%s) SearchGitHub(mode=%s) returned superseded token %q on %q", poll, stage, mode, gUpdSupersededToken, gUpdID)
						}
						foundGHUpd = true
						break
					}
				}
				if !foundGHUpd {
					t.Fatalf("poll %d (%s) SearchGitHub(mode=%s) missed updated comment %q token=%s (hits=%+v)", poll, stage, mode, gUpdID, gUpdToken, gUpdResp.Hits)
				}
				gSupResp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
					Query:  gUpdSupersededToken,
					Scope:  "comments",
					Author: "alice",
					Mode:   mode,
					TopK:   5,
				})
				if err != nil {
					t.Fatalf("poll %d (%s) SearchGitHub(mode=%s, superseded): %v", poll, stage, mode, err)
				}
				for _, h := range gSupResp.Hits {
					if h.ID == gUpdID && strings.Contains(strings.ReplaceAll(h.Snippet, "**", ""), gUpdSupersededToken) {
						t.Fatalf("poll %d (%s) SearchGitHub(mode=%s) still returned superseded body %q for %q", poll, stage, mode, gUpdSupersededToken, gUpdID)
					}
				}

				if deletedGHToken != "" {
					gDelResp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
						Query:  deletedGHToken,
						Scope:  "comments",
						Author: "alice",
						Mode:   mode,
						TopK:   5,
					})
					if err != nil {
						t.Fatalf("poll %d (%s) SearchGitHub(mode=%s, del): %v", poll, stage, mode, err)
					}
					for _, h := range gDelResp.Hits {
						if strings.Contains(strings.ReplaceAll(h.Snippet, "**", ""), deletedGHToken) {
							t.Fatalf("poll %d (%s) SearchGitHub(mode=%s) returned deleted comment %q", poll, stage, mode, deletedGHToken)
						}
					}
				}
			}
		}

		// Assert live online_delta visibility BEFORE periodic Maintain on EVERY poll!
		assertPollSearchVisibility("pre-maintain")

		// Periodic Maintain(false, true) every 10 polls (and on the final poll).
		ranMaintain := (poll+1)%10 == 0 || poll == numPolls-1
		if ranMaintain {
			if _, err := st.Maintain(ctx, false, true); err != nil {
				t.Fatalf("poll %d Maintain(false, true): %v", poll, err)
			}
		}

		rStat, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
		if err != nil {
			t.Fatalf("poll %d RepoChunks VectorIndexStatus: %v", poll, err)
		}
		gStat, err := st.GHComments.VectorIndexStatus(store.VectorIndexName)
		if err != nil {
			t.Fatalf("poll %d GHComments VectorIndexStatus: %v", poll, err)
		}
		if rStat.BaseGraphGeneration != prevGenRepo {
			repoGraphRebuilds++
			prevGenRepo = rStat.BaseGraphGeneration
		}
		if gStat.BaseGraphGeneration != prevGenGH {
			ghGraphRebuilds++
			prevGenGH = gStat.BaseGraphGeneration
		}

		// During the first 9 polls (between initial build and first periodic
		// Maintain tick), BaseGraphGeneration must remain strictly initialGen!
		if poll < 9 {
			if rStat.BaseGraphGeneration != initialRepoGen || !rStat.OnlineDeltaActive {
				t.Fatalf("poll %d: unexpected RepoChunks gen change! gen=%d (want %d) status=%+v", poll, rStat.BaseGraphGeneration, initialRepoGen, rStat)
			}
			if gStat.BaseGraphGeneration != initialGHGen || !gStat.OnlineDeltaActive {
				t.Fatalf("poll %d: unexpected GHComments gen change! gen=%d (want %d) status=%+v", poll, gStat.BaseGraphGeneration, initialGHGen, gStat)
			}
		}

		if ranMaintain {
			assertPollSearchVisibility("post-maintain")
		}
	}

	// Final steady-state maintenance tick to settle any remaining debt.
	finalMaint, err := st.Maintain(ctx, false, true)
	if err != nil {
		t.Fatalf("final Maintain(false, true): %v", err)
	}
	if finalMaint.StorageCompaction != nil {
		t.Logf("final Maintain StorageCompacted=%v phases=%+v remaining=%+v",
			finalMaint.StorageCompacted, finalMaint.StorageCompaction.Storage.Phases, finalMaint.StorageCompaction.Storage.RemainingDebt)
	} else {
		t.Logf("final Maintain StorageCompacted=%v (nil StorageCompaction)", finalMaint.StorageCompacted)
	}
	if err := st.Checkpoint(); err != nil {
		t.Fatalf("final Checkpoint: %v", err)
	}

	// Build a fresh bulk-loaded reference Store with the EXACT same final live
	// corpus so we verify exact 1.3x column_assets and 1.5x index.db/total bounds.
	freshSt := openSoakStore(filepath.Join(t.TempDir(), "fresh-baseline"))
	defer freshSt.Close()

	fRepoIDs := make([][]byte, 0, len(liveRepo))
	fRepoDocs := make([][]byte, 0, len(liveRepo))
	fRepoVecs := make([][]float32, 0, len(liveRepo))
	for id, e := range liveRepo {
		fRepoIDs = append(fRepoIDs, []byte(id))
		fRepoDocs = append(fRepoDocs, e.doc)
		fRepoVecs = append(fRepoVecs, e.vec)
	}
	if err := freshSt.InsertBatchWithVectors(freshSt.RepoChunks, fRepoIDs, fRepoDocs, fRepoVecs); err != nil {
		t.Fatalf("fresh bulk RepoChunks: %v", err)
	}
	fGHIDs := make([][]byte, 0, len(liveGH))
	fGHDocs := make([][]byte, 0, len(liveGH))
	fGHVecs := make([][]float32, 0, len(liveGH))
	for id, e := range liveGH {
		fGHIDs = append(fGHIDs, []byte(id))
		fGHDocs = append(fGHDocs, e.doc)
		fGHVecs = append(fGHVecs, e.vec)
	}
	if err := freshSt.InsertBatchWithVectors(freshSt.GHComments, fGHIDs, fGHDocs, fGHVecs); err != nil {
		t.Fatalf("fresh bulk GHComments: %v", err)
	}
	if _, err := freshSt.Maintain(ctx, true, true); err != nil {
		t.Fatalf("fresh Maintain: %v", err)
	}
	if err := freshSt.Checkpoint(); err != nil {
		t.Fatalf("fresh Checkpoint: %v", err)
	}

	// Verify bounded storage & hygiene invariants after 50 polls!
	soakUsage := store.ScanDBDirStorageUsage(st.Config().DBDir())
	freshUsage := store.ScanDBDirStorageUsage(freshSt.Config().DBDir())

	repoTCAs := countCollectionTCASegments(t, st.Config().DBDir(), store.ColRepoChunks)
	ghTCAs := countCollectionTCASegments(t, st.Config().DBDir(), store.ColGHComments)
	hygiene := telemetry.InspectStoreStorageHygiene(ctx, "snissn/soak", st)

	colAssetRatio := float64(soakUsage.ColumnAssetsBytes) / math.Max(1, float64(freshUsage.ColumnAssetsBytes))
	indexDBRatio := float64(soakUsage.IndexDBBytes) / math.Max(1, float64(freshUsage.IndexDBBytes))
	totalRatio := float64(soakUsage.TotalBytes) / math.Max(1, float64(freshUsage.TotalBytes))

	t.Logf("50-poll soak stats: repoRebuilds=%d ghRebuilds=%d repoTCAs=%d ghTCAs=%d reclaimableSegs=%d warnings=%d",
		repoGraphRebuilds, ghGraphRebuilds, repoTCAs, ghTCAs, hygiene.ReclaimableColumnSegments, len(hygiene.Warnings))
	t.Logf("50-poll hygiene debt=%+v warnings=%+v", hygiene.CompactDebt, hygiene.Warnings)
	t.Logf("50-poll footprint vs fresh bulk: total=%d/%d (%.2fx) index.db=%d/%d (%.2fx) column_assets=%d/%d (%.2fx) leaf_vlog=%d/%d value_vlog=%d/%d",
		soakUsage.TotalBytes, freshUsage.TotalBytes, totalRatio,
		soakUsage.IndexDBBytes, freshUsage.IndexDBBytes, indexDBRatio,
		soakUsage.ColumnAssetsBytes, freshUsage.ColumnAssetsBytes, colAssetRatio,
		soakUsage.LeafLogBytes, freshUsage.LeafLogBytes,
		soakUsage.ValueLogBytes, freshUsage.ValueLogBytes)

	if repoTCAs > 16 {
		t.Fatalf("repo_chunks .tca segment count=%d > 16", repoTCAs)
	}
	if ghTCAs > 16 {
		t.Fatalf("gh_comments .tca segment count=%d > 16", ghTCAs)
	}
	// Verify at most 1 active HNSW graph generation (0 reclaimable column segments
	// after steady-state maintenance + bounded column_assets bytes <= 1.3x fresh).
	if hygiene.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected 0 reclaimable column_assets segments after steady-state Maintain, got %d (%d bytes)",
			hygiene.ReclaimableColumnSegments, hygiene.ReclaimableColumnBytes)
	}
	if freshUsage.ColumnAssetsBytes > 0 && colAssetRatio > 1.30 {
		t.Fatalf("column_assets bytes=%d exceeds 1.30x fresh bulk=%d (ratio=%.2fx)",
			soakUsage.ColumnAssetsBytes, freshUsage.ColumnAssetsBytes, colAssetRatio)
	}
	if freshUsage.IndexDBBytes > 0 && indexDBRatio > 1.50 {
		t.Fatalf("index.db bytes=%d exceeds 1.50x fresh bulk=%d (ratio=%.2fx)",
			soakUsage.IndexDBBytes, freshUsage.IndexDBBytes, indexDBRatio)
	}
	if runtime.GOOS == "linux" {
		if hygiene.LeafPackUnsupported {
			t.Fatalf("expected leaf-generation-pack to be supported on Linux")
		}
		if freshUsage.TotalBytes > 0 && totalRatio > 1.50 {
			t.Fatalf("total DB bytes=%d exceeds 1.50x fresh bulk=%d (ratio=%.2fx)",
				soakUsage.TotalBytes, freshUsage.TotalBytes, totalRatio)
		}
	} else {
		// On non-Linux platforms (e.g., darwin), gomap marks cross-parent
		// no-replace leaf-generation-pack as unsupported; verify total DB bytes
		// excluding unsupported leaf-pack debt stays <= 1.50x fresh bulk!
		effectiveTotal := soakUsage.TotalBytes
		if hygiene.LeafPackUnsupported && hygiene.CompactDebt.LeafPackBytes > 0 {
			effectiveTotal -= hygiene.CompactDebt.LeafPackBytes
		}
		effectiveRatio := float64(effectiveTotal) / math.Max(1, float64(freshUsage.TotalBytes))
		t.Logf("50-poll darwin effective total (excl unsupported leaf_pack=%d): %d/%d (%.2fx)",
			hygiene.CompactDebt.LeafPackBytes, effectiveTotal, freshUsage.TotalBytes, effectiveRatio)
		if freshUsage.TotalBytes > 0 && effectiveRatio > 1.50 {
			t.Fatalf("effective total DB bytes=%d exceeds 1.50x fresh bulk=%d (ratio=%.2fx)",
				effectiveTotal, freshUsage.TotalBytes, effectiveRatio)
		}
	}
	if len(hygiene.Errors) != 0 {
		t.Fatalf("expected 0 InspectStoreStorageHygiene errors after steady-state Maintain, got %+v", hygiene.Errors)
	}
	if len(hygiene.Warnings) != 0 {
		t.Fatalf("expected 0 InspectStoreStorageHygiene warnings after steady-state Maintain, got %+v", hygiene.Warnings)
	}
	if repoGraphRebuilds >= 10 || ghGraphRebuilds >= 10 {
		t.Fatalf("expected far fewer than 10 HNSW rebuilds across 50 small polls (only when 16-part compaction fires), got repo=%d gh=%d",
			repoGraphRebuilds, ghGraphRebuilds)
	}
}

func TestStore_LegacyJSONVectorDBReopenAndMigrateToTemplateV1(t *testing.T) {
	ctx := context.Background()
	const dims = 16

	dataDir := filepath.Join(t.TempDir(), "legacy-vector-repo")
	cfg := config.Config{
		RepoDir:       t.TempDir(),
		DataDir:       dataDir,
		GitHubRepo:    "snissn/legacy-compat",
		DisableGitHub: false,
		DisableWatch:  true,
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: dims,
		},
	}

	// 1. Create a genuine pre-M-P2 legacy DB: DocumentFormatJSON +
	//    ColumnRetainedPayloadEncodingJSON + OnlineDeltaMaxVectors=0 on all 4
	//    vector collections (matching live DBs on 192.168.0.185 before migration).
	dbDir := cfg.DBDir()
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatalf("mkdir dbDir: %v", err)
	}
	opts := treedb.OptionsForSemantic(treedb.ProfileCommandWALDurable, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff
	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open legacy backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	legacyColStore := func() *collections.ColumnStoreConfig {
		return &collections.ColumnStoreConfig{
			Enabled:                 true,
			RetainedPayload:         collections.ColumnRetainedPayloadNonColumn,
			RetainedPayloadEncoding: collections.ColumnRetainedPayloadEncodingJSON,
			Columns: []collections.ColumnStoreColumn{{
				Name:       "embedding",
				Path:       "embedding",
				Owner:      collections.TypedStorageOwnerColumnPart,
				ValueType:  collections.ColumnStoreValueFloat32Vector,
				VectorDims: dims,
			}},
		}
	}
	legacyVecIndexes := func() []collections.VectorIndexDefinition {
		return []collections.VectorIndexDefinition{{
			Name:                  store.VectorIndexName,
			Field:                 "embedding",
			Dimensions:            dims,
			Metric:                collections.VectorMetricCosine,
			Strategy:              collections.VectorIndexStrategyColumnGraph,
			M:                     24,
			EfConstruction:        200,
			OnlineDeltaMaxVectors: 0,
			QuantizedIndexes: []collections.QuantizedVectorIndexDefinition{{
				Name:    store.VectorQuantizedIndexName,
				Codec:   collections.QuantizedVectorCodecScalarU8,
				Version: 1,
				ScalarU8Calibration: &collections.ScalarU8CalibrationConfig{
					Mode:     collections.ScalarU8CalibrationModePerGranuleAlpha,
					Grouping: collections.ScalarU8CalibrationGroupingStorageLayoutGranule,
					AlphaPolicy: collections.ScalarU8AlphaPolicy{
						Name:        collections.ScalarU8AlphaPolicyAbsQuantile,
						QuantilePPM: collections.ScalarU8AlphaPolicyAbsQuantilePPM999,
					},
				},
			}},
		}}
	}
	for _, m := range []*collections.CollectionMeta{
		{
			Name:    store.ColRepoChunks,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON, ColumnStore: legacyColStore()},
			Indexes: []collections.IndexDefinition{
				{Name: "top_dir", Field: "meta.top_dir", ValueType: collections.IndexValueString},
				{Name: "ext", Field: "meta.ext", ValueType: collections.IndexValueString},
				{Name: "path", Field: "path", ValueType: collections.IndexValueString},
				{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
				{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name: store.TextIndexName, Version: collections.TextIndexVersionV2,
				Analyzer: store.TextAnalyzer, AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions: true,
				Fields:         []collections.TextIndexField{{Field: "title", Weight: 3.0}, {Field: "body", Weight: 1.0}},
			}},
			VectorIndexes: legacyVecIndexes(),
		},
		{
			Name:    store.ColGHItems,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON, AllowArrayValuesInIndex: true, ColumnStore: legacyColStore()},
			Indexes: []collections.IndexDefinition{
				{Name: "kind", Field: "meta.kind", ValueType: collections.IndexValueString},
				{Name: "number", Field: "meta.number", ValueType: collections.IndexValueInt64},
				{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name: store.TextIndexName, Version: collections.TextIndexVersionV2,
				Analyzer: store.TextAnalyzer, AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions: true,
				Fields:         []collections.TextIndexField{{Field: "title", Weight: 3.5}, {Field: "body", Weight: 1.0}},
			}},
			VectorIndexes: legacyVecIndexes(),
		},
		{
			Name:    store.ColGHComments,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON, ColumnStore: legacyColStore()},
			Indexes: []collections.IndexDefinition{
				{Name: "author", Field: "meta.author", ValueType: collections.IndexValueString},
				{Name: "parent_number", Field: "meta.parent_number", ValueType: collections.IndexValueInt64},
				{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name: store.TextIndexName, Version: collections.TextIndexVersionV2,
				Analyzer: store.TextAnalyzer, AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions: true,
				Fields:         []collections.TextIndexField{{Field: "body", Weight: 1.0}},
			}},
			VectorIndexes: legacyVecIndexes(),
		},
		{
			Name:    store.ColAgentMemories,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON, AllowArrayValuesInIndex: true, ColumnStore: legacyColStore()},
			Indexes: []collections.IndexDefinition{
				{Name: "namespace", Field: "namespace", ValueType: collections.IndexValueString},
				{Name: "active", Field: "active", ValueType: collections.IndexValueBool},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name: store.TextIndexName, Version: collections.TextIndexVersionV2,
				Analyzer: store.TextAnalyzer, AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions: true,
				Fields:         []collections.TextIndexField{{Field: "title", Weight: 3.0}, {Field: "body", Weight: 1.0}},
			}},
			VectorIndexes: legacyVecIndexes(),
		},
	} {
		if _, err := mgr.CreateCollection(m); err != nil {
			_ = mgr.Close()
			_ = closeDB()
			t.Fatalf("create legacy %s: %v", m.Name, err)
		}
	}
	if err := mgr.Close(); err != nil {
		_ = closeDB()
		t.Fatalf("close legacy mgr: %v", err)
	}
	if err := closeDB(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// 2. Open legacy JSON vector DB through store.Open — MUST succeed with zero
	//    startup crash, preserve JSON format on existing collections, support
	//    InsertBatchWithVectors, Maintain, and vector/hybrid search!
	stLegacy, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open on legacy JSON vector DB failed: %v", err)
	}
	if !doccodec.IsJSON(stLegacy.RepoChunks) {
		t.Fatalf("expected legacy RepoChunks to remain DocumentFormatJSON on reopen")
	}

	now := time.Now().UTC().Unix()
	doc1Body := "Legacy JSON waveguide dispersion solver alpha_legacy_token."
	doc2Body := "Incremental append on legacy JSON vector DB beta_legacy_delta."
	vecs, err := stLegacy.EmbedTexts(ctx, [][]byte{[]byte(doc1Body), []byte(doc2Body)})
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	doc1 := makeSoakRepoDoc(t, "pkg/legacy1.go#0", "pkg/legacy1.go", doc1Body, now)
	if err := stLegacy.InsertBatchWithVectors(stLegacy.RepoChunks, [][]byte{[]byte("pkg/legacy1.go#0")}, [][]byte{doc1}, vecs[:1]); err != nil {
		t.Fatalf("legacy InsertBatchWithVectors(doc1): %v", err)
	}
	if err := stLegacy.PutSyncState("repo", store.SyncStateRecord{
		GitHubRepo:       cfg.GitHubRepo,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		SyncedAt:         time.Now().UTC(),
		EmbedProvider:    cfg.Embedding.Provider,
		EmbedDims:        cfg.Embedding.Dimensions,
		EmbedFingerprint: cfg.Embedding.Fingerprint(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	if _, err := stLegacy.Maintain(ctx, true, true); err != nil {
		t.Fatalf("legacy Maintain: %v", err)
	}

	// Incremental write onto legacy JSON vector DB (served live via online_delta).
	doc2 := makeSoakRepoDoc(t, "pkg/legacy2.go#0", "pkg/legacy2.go", doc2Body, now+1)
	if err := stLegacy.InsertBatchWithVectors(stLegacy.RepoChunks, [][]byte{[]byte("pkg/legacy2.go#0")}, [][]byte{doc2}, vecs[1:2]); err != nil {
		t.Fatalf("legacy InsertBatchWithVectors(doc2): %v", err)
	}
	engLegacy := search.NewEngine(stLegacy)
	for _, mode := range []string{"vector", "hybrid"} {
		resp, err := engLegacy.SearchCode(ctx, search.CodeOptions{
			Query: doc2Body,
			Mode:  mode,
			Ext:   "go",
			TopK:  5,
		})
		if err != nil || len(resp.Hits) == 0 {
			t.Fatalf("legacy reopened SearchCode(mode=%s) failed: hits=%d err=%v", mode, len(resp.Hits), err)
		}
		foundLegacy2 := false
		for _, h := range resp.Hits {
			if h.Path == "pkg/legacy2.go" {
				foundLegacy2 = true
				break
			}
		}
		if !foundLegacy2 {
			t.Fatalf("legacy reopened SearchCode(mode=%s) missed incremental pkg/legacy2.go (hits=%+v)", mode, resp.Hits)
		}
	}

	decodeStoredEmbedding := func(label string, raw []byte) []float32 {
		t.Helper()
		var parsed struct {
			Embedding []float32 `json:"embedding"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("unmarshal %s embedding: %v", label, err)
		}
		if len(parsed.Embedding) != dims {
			t.Fatalf("%s embedding len=%d, want %d", label, len(parsed.Embedding), dims)
		}
		return parsed.Embedding
	}

	// Verify full reconstructed JSON from legacy DB contains exact vectors so
	// migration preserves vectors with ZERO GPU re-embedding.
	full1, err := stLegacy.RepoChunks.Get([]byte("pkg/legacy1.go#0"))
	if err != nil || !strings.Contains(string(full1), `"embedding"`) {
		t.Fatalf("legacy Get(doc1) missing embedding: len=%d err=%v", len(full1), err)
	}
	full2, err := stLegacy.RepoChunks.Get([]byte("pkg/legacy2.go#0"))
	if err != nil || !strings.Contains(string(full2), `"embedding"`) {
		t.Fatalf("legacy Get(doc2) missing embedding: len=%d err=%v", len(full2), err)
	}
	beforeVec1 := decodeStoredEmbedding("legacy doc1", full1)
	beforeVec2 := decodeStoredEmbedding("legacy doc2", full2)
	if err := stLegacy.Close(); err != nil {
		t.Fatalf("close legacy store: %v", err)
	}

	// 3. Migrate into a fresh TemplateV1 + ColumnRetainedPayloadEncodingTemplateV1
	//    store by copying reconstructed docs (zero re-embedding!) and verify full
	//    TemplateV1 + quantized_rerank + online_delta parity.
	migratedCfg := cfg
	migratedCfg.DataDir = filepath.Join(t.TempDir(), "migrated-templatev1-repo")
	stMig, err := store.Open(migratedCfg, false)
	if err != nil {
		t.Fatalf("store.Open(migrated): %v", err)
	}
	defer stMig.Close()
	if !doccodec.IsTemplateV1(stMig.RepoChunks) {
		t.Fatalf("expected migrated RepoChunks to use DocumentFormatTemplateV1")
	}
	// Insert full docs (carrying preserved embedding vectors) directly as TemplateV1
	// without calling EmbedTexts again.
	var enc collections.TemplateV1Encoder
	t1Doc1, err := enc.EncodeDocumentJSON(full1)
	if err != nil {
		t.Fatalf("encode full1: %v", err)
	}
	t1Doc2, err := enc.EncodeDocumentJSON(full2)
	if err != nil {
		t.Fatalf("encode full2: %v", err)
	}
	if _, err := stMig.RepoChunks.InsertBatchWithTemplateV1Encoder(
		[][]byte{[]byte("pkg/legacy1.go#0"), []byte("pkg/legacy2.go#0")},
		[][]byte{t1Doc1, t1Doc2},
		&enc,
	); err != nil {
		t.Fatalf("InsertBatchWithTemplateV1Encoder(migrated): %v", err)
	}
	if err := stMig.PutSyncState("repo", store.SyncStateRecord{
		GitHubRepo:       cfg.GitHubRepo,
		FilesIndexed:     2,
		ChunksIndexed:    2,
		SyncedAt:         time.Now().UTC(),
		EmbedProvider:    cfg.Embedding.Provider,
		EmbedDims:        cfg.Embedding.Dimensions,
		EmbedFingerprint: cfg.Embedding.Fingerprint(),
	}); err != nil {
		t.Fatalf("PutSyncState(migrated): %v", err)
	}
	if _, err := stMig.Maintain(ctx, true, true); err != nil {
		t.Fatalf("migrated Maintain: %v", err)
	}

	// Compare decoded stored float32 vectors before vs after migration!
	for _, tc := range []struct {
		id   string
		want []float32
	}{
		{id: "pkg/legacy1.go#0", want: beforeVec1},
		{id: "pkg/legacy2.go#0", want: beforeVec2},
	} {
		afterRaw, err := stMig.RepoChunks.Get([]byte(tc.id))
		if err != nil || len(afterRaw) == 0 {
			t.Fatalf("migrated Get(%s): len=%d err=%v", tc.id, len(afterRaw), err)
		}
		afterVec := decodeStoredEmbedding("migrated "+tc.id, afterRaw)
		for i := range tc.want {
			if math.Abs(float64(afterVec[i]-tc.want[i])) > 1e-6 {
				t.Fatalf("migrated %s vector[%d]=%v, want %v (full before=%v after=%v)", tc.id, i, afterVec[i], tc.want[i], tc.want, afterVec)
			}
		}
	}
	engMig := search.NewEngine(stMig)
	for _, want := range []struct {
		query string
		path  string
	}{
		{query: doc1Body, path: "pkg/legacy1.go"},
		{query: doc2Body, path: "pkg/legacy2.go"},
	} {
		for _, mode := range []string{"vector", "hybrid"} {
			resp, err := engMig.SearchCode(ctx, search.CodeOptions{
				Query: want.query,
				Mode:  mode,
				Ext:   "go",
				TopK:  5,
			})
			if err != nil {
				t.Fatalf("migrated SearchCode(mode=%s, %s): %v", mode, want.path, err)
			}
			found := false
			for _, h := range resp.Hits {
				if h.Path == want.path {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("migrated SearchCode(mode=%s) missed %q (hits=%+v)", mode, want.path, resp.Hits)
			}
		}
	}
}

func seedBenchmarkStore(b *testing.B, corpusSize, dims int) (*store.Store, int64) {
	b.Helper()
	ctx := context.Background()
	cfg := config.Config{
		RepoDir:       b.TempDir(),
		DataDir:       filepath.Join(b.TempDir(), "bench-data"),
		GitHubRepo:    "snissn/bench",
		DisableGitHub: true,
		DisableWatch:  true,
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: dims,
		},
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	now := time.Now().UTC().Unix()
	ids := make([][]byte, corpusSize)
	docs := make([][]byte, corpusSize)
	vecs := make([][]float32, corpusSize)
	for i := 0; i < corpusSize; i++ {
		p := fmt.Sprintf("pkg/bench_%04d.go", i)
		id := fmt.Sprintf("%s#0", store.EncodeParentID(p))
		body := fmt.Sprintf("package bench\n// BenchFunc%04d waveguide phonon matrix dispersion solver %d\nfunc BenchFunc%04d() int { return %d }\n", i, i, i, i)
		ids[i] = []byte(id)
		docs[i] = makeSoakRepoDoc(b, id, p, body, now-int64(corpusSize-i))
		vecs[i] = soakUnitVec(i+1, dims)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, ids, docs, vecs); err != nil {
		_ = st.Close()
		b.Fatalf("seed InsertBatchWithVectors: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		GitHubRepo:       cfg.GitHubRepo,
		FilesIndexed:     corpusSize,
		ChunksIndexed:    corpusSize,
		SyncedAt:         time.Now().UTC(),
		EmbedProvider:    cfg.Embedding.Provider,
		EmbedDims:        cfg.Embedding.Dimensions,
		EmbedFingerprint: cfg.Embedding.Fingerprint(),
	}); err != nil {
		_ = st.Close()
		b.Fatalf("PutSyncState: %v", err)
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		_ = st.Close()
		b.Fatalf("initial Maintain: %v", err)
	}
	return st, now
}

// BenchmarkStoreIncrementalPoll compares 5-doc incremental poll latency under
// online_delta (delta-gated RebuildVectorIndexesContext = zero full rebuild)
// against forced full HNSW rebuild (ForceRebuildVectorIndexesContext).
func BenchmarkStoreIncrementalPoll(b *testing.B) {
	ctx := context.Background()
	const (
		corpusSize = 500
		dims       = 64
		pollDocs   = 5
	)

	for _, tc := range []struct {
		name         string
		forceRebuild bool
	}{
		{name: "online_delta", forceRebuild: false},
		{name: "force_full_rebuild", forceRebuild: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			st, now := seedBenchmarkStore(b, corpusSize, dims)
			defer st.Close()

			b.ReportAllocs()
			b.ResetTimer()
			for iter := 0; iter < b.N; iter++ {
				ids := make([][]byte, pollDocs)
				docs := make([][]byte, pollDocs)
				vecs := make([][]float32, pollDocs)
				for j := 0; j < pollDocs; j++ {
					seq := iter*pollDocs + j
					p := fmt.Sprintf("pkg/inc_%06d.go", seq)
					id := fmt.Sprintf("%s#0", store.EncodeParentID(p))
					body := fmt.Sprintf("package bench\n// IncFunc%06d incremental poll doc %d\nfunc IncFunc%06d() int { return %d }\n", seq, seq, seq, seq)
					ids[j] = []byte(id)
					docs[j] = makeSoakRepoDoc(b, id, p, body, now+int64(seq+1))
					vecs[j] = soakUnitVec(corpusSize+seq+1, dims)
				}
				if err := st.InsertBatchWithVectors(st.RepoChunks, ids, docs, vecs); err != nil {
					b.Fatalf("iter %d InsertBatchWithVectors: %v", iter, err)
				}
				if tc.forceRebuild {
					if err := st.ForceRebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
						b.Fatalf("iter %d ForceRebuildVectorIndexesContext: %v", iter, err)
					}
				} else {
					if err := st.RebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
						b.Fatalf("iter %d RebuildVectorIndexesContext: %v", iter, err)
					}
				}
				// Reset delta if approaching threshold in high b.N runs (not timed).
				if !tc.forceRebuild && (iter+1)%100 == 0 {
					b.StopTimer()
					if err := st.ForceRebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
						b.Fatalf("iter %d reset rebuild: %v", iter, err)
					}
					b.StartTimer()
				}
			}
		})
	}
}

// BenchmarkSearchCode_QuantizedRerankOnlineDelta benchmarks quantized_rerank
// vector and hybrid (IndexStatePostfilter + ExcludePaths) SearchCode latency
// over a 500-doc quantized column_graph base + 32 online_delta vectors + 16
// tombstones on DocumentFormatTemplateV1.
func BenchmarkSearchCode_QuantizedRerankOnlineDelta(b *testing.B) {
	ctx := context.Background()
	const (
		corpusSize = 500
		dims       = 64
	)
	st, now := seedBenchmarkStore(b, corpusSize, dims)
	defer st.Close()

	// Add 16 tombstones + 32 online_delta vectors on top of the built base graph.
	delIDs := make([][]byte, 16)
	for i := 0; i < 16; i++ {
		delIDs[i] = []byte(fmt.Sprintf("%s#0", store.EncodeParentID(fmt.Sprintf("pkg/bench_%04d.go", i))))
	}
	if _, err := st.RepoChunks.DeleteBatch(delIDs); err != nil {
		b.Fatalf("DeleteBatch: %v", err)
	}
	deltaIDs := make([][]byte, 32)
	deltaDocs := make([][]byte, 32)
	deltaVecs := make([][]float32, 32)
	for i := 0; i < 32; i++ {
		p := fmt.Sprintf("pkg/delta_%04d.go", i)
		id := fmt.Sprintf("%s#0", store.EncodeParentID(p))
		body := fmt.Sprintf("package bench\n// DeltaFunc%04d waveguide phonon matrix dispersion online delta %d\nfunc DeltaFunc%04d() int { return %d }\n", i, i, i, i)
		deltaIDs[i] = []byte(id)
		deltaDocs[i] = makeSoakRepoDoc(b, id, p, body, now+int64(i+1))
		deltaVecs[i] = soakUnitVec(corpusSize+i+1, dims)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, deltaIDs, deltaDocs, deltaVecs); err != nil {
		b.Fatalf("delta InsertBatchWithVectors: %v", err)
	}

	eng := search.NewEngine(st)
	for _, tc := range []struct {
		name string
		opts search.CodeOptions
	}{
		{
			name: "vector_quantized_rerank_online_delta",
			opts: search.CodeOptions{
				Query: "waveguide phonon matrix dispersion online delta",
				Mode:  "vector",
				TopK:  10,
			},
		},
		{
			name: "hybrid_postfilter_quantized_rerank_online_delta",
			opts: search.CodeOptions{
				Query: "waveguide phonon matrix dispersion online delta",
				Mode:  "hybrid",
				Ext:   "go",
				TopK:  10,
			},
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			// Warm query embedding cache & prepared search caches.
			if resp, err := eng.SearchCode(ctx, tc.opts); err != nil || len(resp.Hits) == 0 {
				b.Fatalf("warmup SearchCode(%s): hits=%d err=%v", tc.name, len(resp.Hits), err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := eng.SearchCode(ctx, tc.opts)
				if err != nil || len(resp.Hits) == 0 {
					b.Fatalf("SearchCode(%s): hits=%d err=%v", tc.name, len(resp.Hits), err)
				}
			}
		})
	}
}
