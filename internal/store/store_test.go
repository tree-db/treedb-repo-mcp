package store_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func assertSummaryMatchesStatus(t *testing.T, label string, got store.IndexStorageSummary, col *collections.Collection) {
	t.Helper()
	want, err := col.TextIndexStatus(store.TextIndexName)
	if err != nil {
		t.Fatalf("%s: TextIndexStatus(%s): %v", label, col.Meta().Name, err)
	}
	if got.Collection != col.Meta().Name {
		t.Fatalf("%s: collection mismatch got=%q want=%q", label, got.Collection, col.Meta().Name)
	}
	if got.LiveDocuments != want.LiveDocuments ||
		got.DeletedDocuments != want.DeletedDocuments ||
		got.PostingBlocks != want.PostingBlocks ||
		got.SealedPostingBlocks != want.SealedPostingBlocks ||
		got.MicroPostingBlocks != want.MicroPostingBlocks ||
		got.DeltaPostingBlocks != want.DeltaPostingBlocks ||
		got.StalePostings != want.StalePostings ||
		got.RootGeneration != want.RootGeneration {
		t.Fatalf("%s (%s): summary mismatch\ngot:  %+v\nwant: live=%d del=%d blocks=%d sealed=%d micro=%d delta=%d stale=%d gen=%d",
			label, col.Meta().Name, got,
			want.LiveDocuments, want.DeletedDocuments, want.PostingBlocks,
			want.SealedPostingBlocks, want.MicroPostingBlocks, want.DeltaPostingBlocks,
			want.StalePostings, want.RootGeneration)
	}
}

func findSummary(t *testing.T, summaries []store.IndexStorageSummary, name string) store.IndexStorageSummary {
	t.Helper()
	for _, s := range summaries {
		if s.Collection == name {
			return s
		}
	}
	t.Fatalf("collection %q not found in summaries: %+v", name, summaries)
	return store.IndexStorageSummary{}
}

func TestStorageSummariesO1Parity(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-o1")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	cols := []*collections.Collection{st.RepoChunks, st.RepoSymbols, st.GHItems, st.GHComments, st.AgentMemories, st.Facts}
	checkAll := func(label string) []store.IndexStorageSummary {
		t.Helper()
		summaries, err := st.StorageSummaries()
		if err != nil {
			t.Fatalf("%s: StorageSummaries: %v", label, err)
		}
		if len(summaries) != len(cols) {
			t.Fatalf("%s: expected %d summaries, got %d", label, len(cols), len(summaries))
		}
		for i, col := range cols {
			assertSummaryMatchesStatus(t, label, summaries[i], col)
		}
		return summaries
	}

	// 1. Empty store parity
	checkAll("empty")

	// 2. Insert documents into repo_chunks
	ids := make([][]byte, 5)
	docs := make([][]byte, 5)
	for i := 0; i < 5; i++ {
		path := fmt.Sprintf("docs/doc_%d.md", i)
		ids[i] = []byte(fmt.Sprintf("%s#0", path))
		raw, err := json.Marshal(map[string]any{
			"path":          path,
			"title":         fmt.Sprintf("Document %d", i),
			"heading":       "Section",
			"body":          fmt.Sprintf("quantum lattice waveguide sample_%d sharedterm", i),
			"chunk_parent":  path,
			"chunk_ordinal": 0,
			"meta": map[string]any{
				"top_dir":     "docs",
				"sub_dir":     "docs",
				"ext":         "md",
				"lang":        "markdown",
				"start_line":  1,
				"end_line":    5,
				"chunk_count": 1,
				"updated_at":  int64(1700000000 + i),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = raw
	}
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	afterInsert := findSummary(t, checkAll("after_insert"), store.ColRepoChunks)
	if afterInsert.LiveDocuments != 5 {
		t.Fatalf("expected 5 live docs after insert, got %+v", afterInsert)
	}
	if afterInsert.DeletedDocuments != 0 {
		t.Fatalf("expected 0 deleted docs after insert, got %+v", afterInsert)
	}
	if afterInsert.MicroPostingBlocks == 0 {
		t.Fatalf("expected micro posting blocks after insert, got %+v", afterInsert)
	}

	// 3. Delete 2 documents and verify DeletedDocuments > 0 and StalePostings > 0
	if _, err := st.RepoChunks.DeleteBatch(ids[:2]); err != nil {
		t.Fatalf("DeleteBatch: %v", err)
	}

	afterDelete := findSummary(t, checkAll("after_delete"), store.ColRepoChunks)
	if afterDelete.LiveDocuments != 3 {
		t.Fatalf("expected 3 live docs after delete, got %+v", afterDelete)
	}
	if afterDelete.DeletedDocuments == 0 {
		t.Fatalf("expected DeletedDocuments > 0 after delete, got %+v", afterDelete)
	}
	if afterDelete.StalePostings == 0 {
		t.Fatalf("expected StalePostings > 0 after delete, got %+v", afterDelete)
	}
	genBeforeMaintain := afterDelete.RootGeneration

	// 4. Maintain seals micro blocks, purges tombstones/stale postings, advances RootGeneration
	mStats, err := st.Maintain(ctx, true, false)
	if err != nil {
		t.Fatalf("Maintain: %v", err)
	}
	if mStats.IndexesRewritten == 0 {
		t.Fatalf("expected Maintain to rewrite index, got %+v", mStats)
	}

	afterMaintain := findSummary(t, checkAll("after_maintain"), store.ColRepoChunks)
	if afterMaintain.LiveDocuments != 3 {
		t.Fatalf("expected 3 live docs after maintain, got %+v", afterMaintain)
	}
	if afterMaintain.DeletedDocuments != 0 {
		t.Fatalf("expected 0 deleted docs after maintain, got %+v", afterMaintain)
	}
	if afterMaintain.MicroPostingBlocks != 0 {
		t.Fatalf("expected MicroPostingBlocks == 0 after maintain, got %+v", afterMaintain)
	}
	if afterMaintain.StalePostings != 0 {
		t.Fatalf("expected StalePostings == 0 after maintain, got %+v", afterMaintain)
	}
	if afterMaintain.SealedPostingBlocks == 0 {
		t.Fatalf("expected SealedPostingBlocks > 0 after maintain, got %+v", afterMaintain)
	}
	if afterMaintain.RootGeneration <= genBeforeMaintain {
		t.Fatalf("expected RootGeneration to advance (%d -> %d)", genBeforeMaintain, afterMaintain.RootGeneration)
	}

	// 5. Reopen read-only and verify O(1) StorageSummaries parity persists on disk
	err = st.Close()
	st = nil
	if err != nil {
		t.Fatalf("close RW store: %v", err)
	}
	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO store: %v", err)
	}
	defer roSt.Close()

	roSummaries, err := roSt.StorageSummaries()
	if err != nil {
		t.Fatalf("RO StorageSummaries: %v", err)
	}
	roCols := []*collections.Collection{roSt.RepoChunks, roSt.RepoSymbols, roSt.GHItems, roSt.GHComments}
	for i, col := range roCols {
		assertSummaryMatchesStatus(t, "reopen_ro", roSummaries[i], col)
	}
	roRepo := findSummary(t, roSummaries, store.ColRepoChunks)
	if roRepo != afterMaintain {
		t.Fatalf("RO summary mismatch after reopen:\ngot:  %+v\nwant: %+v", roRepo, afterMaintain)
	}
}

func TestMaintainCommandWALWithEmbeddings(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	files := map[string]string{
		"docs/waveguide.md": "# Waveguide\n\nPhotonic lattice modes propagate with reciprocal dispersion.\n",
		"docs/bell.md":      "# Bell Witness\n\nElastic electron carrier produces durable correlation records.\n",
		"src/engine.go":     "package engine\n\n// RunSimulation advances deterministic lattice dynamics.\nfunc RunSimulation() int { return 42 }\n",
	}
	for rel, body := range files {
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-cmdwal")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 64,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open CommandWAL store with embeddings: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	persisted, ok, err := backenddb.LoadPersistedDurabilityProfile(cfg.DBDir())
	if err != nil || !ok || string(persisted) != string(treedb.ProfileCommandWALDurable) {
		t.Fatalf("expected persisted ProfileCommandWALDurable, got profile=%q ok=%v err=%v", persisted, ok, err)
	}

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	beforeSummaries, err := st.StorageSummaries()
	if err != nil {
		t.Fatalf("StorageSummaries before maintain: %v", err)
	}
	beforeRepo := findSummary(t, beforeSummaries, store.ColRepoChunks)
	if beforeRepo.LiveDocuments < 3 || beforeRepo.MicroPostingBlocks == 0 {
		t.Fatalf("expected unsealed micro blocks before maintain, got %+v", beforeRepo)
	}

	// Maintain(force=true, compact=true) MUST run MaintainTextIndexes under CommandWAL!
	mStats, err := st.Maintain(ctx, true, true)
	if err != nil {
		t.Fatalf("Maintain under CommandWAL failed: %v", err)
	}
	if mStats.IndexesRewritten == 0 {
		t.Fatalf("expected Maintain under CommandWAL to rewrite text indexes (IndexesRewritten > 0), got %+v", mStats)
	}

	afterSummaries, err := st.StorageSummaries()
	if err != nil {
		t.Fatalf("StorageSummaries after maintain: %v", err)
	}
	afterRepo := findSummary(t, afterSummaries, store.ColRepoChunks)
	if afterRepo.MicroPostingBlocks != 0 {
		t.Fatalf("expected MicroPostingBlocks == 0 after CommandWAL maintain, got %+v", afterRepo)
	}
	if afterRepo.SealedPostingBlocks == 0 {
		t.Fatalf("expected SealedPostingBlocks > 0 after CommandWAL maintain, got %+v", afterRepo)
	}
	if afterRepo.StalePostings != 0 {
		t.Fatalf("expected StalePostings == 0 after CommandWAL maintain, got %+v", afterRepo)
	}

	// Verify lexical, vector, and hybrid search all work cleanly after CommandWAL maintain
	verifySearches := func(label string, s *store.Store) {
		t.Helper()
		eng := search.NewEngine(s)
		for _, mode := range []string{"lexical", "vector", "hybrid"} {
			res, err := eng.SearchCode(ctx, search.CodeOptions{
				Query: "elastic electron carrier",
				Mode:  mode,
				TopK:  5,
			})
			if err != nil {
				t.Fatalf("%s: SearchCode mode=%s failed: %v", label, mode, err)
			}
			if len(res.Hits) == 0 {
				t.Fatalf("%s: SearchCode mode=%s returned 0 hits", label, mode)
			}
			if mode == "lexical" && res.Hits[0].Path != "docs/bell.md" {
				t.Fatalf("%s: expected docs/bell.md first in lexical search, got %+v", label, res.Hits)
			}
		}
		phRes, err := eng.PhraseSearch(ctx, search.PhraseOptions{
			Phrase: "elastic electron",
			Slop:   0,
			TopK:   5,
		})
		if err != nil || len(phRes.Hits) != 1 || phRes.Hits[0].Path != "docs/bell.md" || len(phRes.Notes) != 0 {
			t.Fatalf("%s: PhraseSearch failed: res=%+v err=%v", label, phRes, err)
		}
	}

	verifySearches("before_reopen", st)

	// Close and reopen RW and RO to verify durability & recovery under CommandWAL
	err = st.Close()
	st = nil
	if err != nil {
		t.Fatalf("close store: %v", err)
	}

	rwReopen, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen RW CommandWAL store: %v", err)
	}
	defer func() {
		if rwReopen != nil {
			_ = rwReopen.Close()
		}
	}()
	verifySearches("after_rw_reopen", rwReopen)
	rwSummaries, err := rwReopen.StorageSummaries()
	if err != nil {
		t.Fatalf("RW reopen StorageSummaries: %v", err)
	}
	if got := findSummary(t, rwSummaries, store.ColRepoChunks); got.MicroPostingBlocks != 0 || got.SealedPostingBlocks == 0 {
		t.Fatalf("expected sealed blocks preserved after RW reopen, got %+v", got)
	}
	err = rwReopen.Close()
	rwReopen = nil
	if err != nil {
		t.Fatalf("close RW reopen store: %v", err)
	}

	roReopen, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO CommandWAL store: %v", err)
	}
	defer roReopen.Close()
	verifySearches("after_ro_reopen", roReopen)
}

func TestMaintainPurgesOversizedDocMapBlockTombstones(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-oversized-docmap")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open RW lexical store: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	if st.HasEmbedder() {
		t.Fatalf("expected lexical-only store without embedder")
	}

	const (
		totalDocs  = 140
		deleteDocs = 5
		updateDocs = 5
	)
	expectedLive := uint64(totalDocs - deleteDocs)

	makeGHItemDoc := func(i int, extraToken string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"kind":          "pr",
			"number":        i + 1,
			"title":         fmt.Sprintf("PR %04d oversized docmap witness", i),
			"labels_text":   "treedb regression",
			"files_changed": fmt.Sprintf("TreeDB/collections/file_%04d.go", i),
			"body":          fmt.Sprintf("sharedtoken docuniq%04d %s rewrite pointerization", i, extraToken),
			"chunk_parent":  fmt.Sprintf("pr:%d", i+1),
			"chunk_ordinal": 0,
			"meta": map[string]any{
				"kind":       "pr",
				"number":     int64(i + 1),
				"state":      "open",
				"author":     "mikers",
				"is_bot":     false,
				"labels":     []string{"treedb", "regression"},
				"created_at": int64(1700000000 + i),
				"updated_at": int64(1700000000 + i),
			},
		})
		if err != nil {
			t.Fatalf("marshal gh_item doc %d: %v", i, err)
		}
		return raw
	}

	// Insert 140 documents with realistic ~58-byte IDs so the first 128-entry
	// docMap block exceeds 4 KiB (~7.5 KiB).
	ids := make([][]byte, totalDocs)
	docs := make([][]byte, totalDocs)
	for i := 0; i < totalDocs; i++ {
		ids[i] = []byte(fmt.Sprintf("gh_item:pr:%04d:chunk:000:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", i))
		extra := "liveinitialtoken"
		if i < deleteDocs+updateDocs {
			extra = "staleversiontoken"
		}
		docs[i] = makeGHItemDoc(i, extra)
	}
	if _, err := doccodec.InsertBatchJSON(st.GHItems, ids, docs); err != nil {
		t.Fatalf("InsertBatch(%d gh_items): %v", totalDocs, err)
	}

	// Flush/maintain once to seal posting blocks and materialize the >4 KiB docMap block.
	firstStats, err := st.Maintain(ctx, true, true)
	if err != nil {
		t.Fatalf("initial Maintain: %v", err)
	}
	if firstStats.IndexesRewritten == 0 {
		t.Fatalf("expected initial Maintain to rewrite index, got %+v", firstStats)
	}
	afterFirstSummaries, err := st.StorageSummaries()
	if err != nil {
		t.Fatalf("StorageSummaries after initial maintain: %v", err)
	}
	afterFirst := findSummary(t, afterFirstSummaries, store.ColGHItems)
	assertSummaryMatchesStatus(t, "after_initial_maintain", afterFirst, st.GHItems)
	if afterFirst.LiveDocuments != totalDocs || afterFirst.DeletedDocuments != 0 || afterFirst.MicroPostingBlocks != 0 || afterFirst.StalePostings != 0 {
		t.Fatalf("unexpected gh_items summary after initial maintain: %+v", afterFirst)
	}

	// Delete 5 docs and update 5 docs in the first 128-ordinal block (10 mutated docs),
	// creating tombstones inside the >4 KiB docMap block and stale postings across both deletes and updates.
	if _, err := st.GHItems.DeleteBatch(ids[:deleteDocs]); err != nil {
		t.Fatalf("DeleteBatch(%d gh_items): %v", deleteDocs, err)
	}
	for i := deleteDocs; i < deleteDocs+updateDocs; i++ {
		updatedDoc := makeGHItemDoc(i, "updatedversiontoken")
		if _, _, err := doccodec.UpdateJSON(st.GHItems, ids[i], updatedDoc); err != nil {
			t.Fatalf("Update(gh_item %d): %v", i, err)
		}
	}

	beforeSecondSummaries, err := st.StorageSummaries()
	if err != nil {
		t.Fatalf("StorageSummaries before second maintain: %v", err)
	}
	beforeSecond := findSummary(t, beforeSecondSummaries, store.ColGHItems)
	assertSummaryMatchesStatus(t, "before_second_maintain", beforeSecond, st.GHItems)
	if beforeSecond.LiveDocuments != expectedLive {
		t.Fatalf("expected %d live docs before second maintain, got %+v", expectedLive, beforeSecond)
	}
	if beforeSecond.DeletedDocuments != deleteDocs {
		t.Fatalf("expected %d deleted docs before second maintain, got %+v", deleteDocs, beforeSecond)
	}
	if beforeSecond.StalePostings == 0 {
		t.Fatalf("expected StalePostings > 0 before second maintain, got %+v", beforeSecond)
	}

	// Maintain with force+compact must pointerize the rewritten >4 KiB docMap block
	// and purge all tombstones and stale postings.
	mStats, err := st.Maintain(ctx, true, true)
	if err != nil {
		t.Fatalf("second Maintain: %v", err)
	}
	if mStats.IndexesRewritten == 0 {
		t.Fatalf("expected second Maintain IndexesRewritten > 0, got %+v", mStats)
	}

	afterSecondSummaries, err := st.StorageSummaries()
	if err != nil {
		t.Fatalf("StorageSummaries after second maintain: %v", err)
	}
	afterSecond := findSummary(t, afterSecondSummaries, store.ColGHItems)
	assertSummaryMatchesStatus(t, "after_second_maintain", afterSecond, st.GHItems)
	if afterSecond.DeletedDocuments != 0 {
		t.Fatalf("expected DeletedDocuments == 0 after maintain, got %+v", afterSecond)
	}
	if afterSecond.MicroPostingBlocks != 0 {
		t.Fatalf("expected MicroPostingBlocks == 0 after maintain, got %+v", afterSecond)
	}
	if afterSecond.StalePostings != 0 {
		t.Fatalf("expected StalePostings == 0 after maintain, got %+v", afterSecond)
	}
	if afterSecond.LiveDocuments != expectedLive {
		t.Fatalf("expected LiveDocuments == %d after maintain, got %+v", expectedLive, afterSecond)
	}
	if afterSecond.SealedPostingBlocks == 0 {
		t.Fatalf("expected SealedPostingBlocks > 0 after maintain, got %+v", afterSecond)
	}
	if afterSecond.RootGeneration <= beforeSecond.RootGeneration {
		t.Fatalf("expected RootGeneration to advance (%d -> %d)", beforeSecond.RootGeneration, afterSecond.RootGeneration)
	}

	// Close RW store and reopen RO to verify durable search results and zero deleted docs.
	err = st.Close()
	st = nil
	if err != nil {
		t.Fatalf("close RW store: %v", err)
	}

	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO store: %v", err)
	}
	defer func() {
		if roSt != nil {
			_ = roSt.Close()
		}
	}()

	roSummaries, err := roSt.StorageSummaries()
	if err != nil {
		t.Fatalf("RO StorageSummaries: %v", err)
	}
	roGH := findSummary(t, roSummaries, store.ColGHItems)
	assertSummaryMatchesStatus(t, "ro_reopen", roGH, roSt.GHItems)
	if roGH != afterSecond {
		t.Fatalf("RO gh_items summary mismatch:\ngot:  %+v\nwant: %+v", roGH, afterSecond)
	}

	wantLive := make(map[string]struct{}, expectedLive)
	for i := deleteDocs; i < totalDocs; i++ {
		wantLive[string(ids[i])] = struct{}{}
	}
	deletedSet := make(map[string]struct{}, deleteDocs)
	for i := 0; i < deleteDocs; i++ {
		deletedSet[string(ids[i])] = struct{}{}
	}
	wantUpdated := make(map[string]struct{}, updateDocs)
	for i := deleteDocs; i < deleteDocs+updateDocs; i++ {
		wantUpdated[string(ids[i])] = struct{}{}
	}

	resp, err := roSt.GHItems.SearchText(collections.TextSearchOptions{
		IndexName:        store.TextIndexName,
		Query:            "sharedtoken",
		TopK:             totalDocs + 10,
		CandidateLimit:   totalDocs * 2,
		IncludeDocuments: true,
	})
	if err != nil {
		t.Fatalf("RO SearchText(sharedtoken): %v", err)
	}
	if len(resp.Results) != int(expectedLive) {
		t.Fatalf("RO SearchText(sharedtoken): got %d results, want %d", len(resp.Results), expectedLive)
	}
	seen := make(map[string]struct{}, len(resp.Results))
	for _, r := range resp.Results {
		id := string(r.DocumentID)
		if _, isDel := deletedSet[id]; isDel {
			t.Fatalf("RO SearchText(sharedtoken) returned deleted doc %q", id)
		}
		if _, ok := wantLive[id]; !ok {
			t.Fatalf("RO SearchText(sharedtoken) returned unexpected doc %q", id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("RO SearchText(sharedtoken) returned duplicate doc %q", id)
		}
		if len(r.Document) == 0 {
			t.Fatalf("RO SearchText(sharedtoken) returned empty document for %q", id)
		}
		if _, isUpd := wantUpdated[id]; isUpd {
			if !bytes.Contains(r.Document, []byte("updatedversiontoken")) {
				t.Fatalf("RO SearchText(sharedtoken) returned stale body for updated doc %q", id)
			}
		}
		seen[id] = struct{}{}
	}
	if len(seen) != len(wantLive) {
		t.Fatalf("RO SearchText(sharedtoken): matched %d distinct docs, want %d", len(seen), len(wantLive))
	}

	updResp, err := roSt.GHItems.SearchText(collections.TextSearchOptions{
		IndexName:      store.TextIndexName,
		Query:          "updatedversiontoken",
		TopK:           totalDocs,
		CandidateLimit: totalDocs,
	})
	if err != nil {
		t.Fatalf("RO SearchText(updatedversiontoken): %v", err)
	}
	if len(updResp.Results) != updateDocs {
		t.Fatalf("RO SearchText(updatedversiontoken): got %d results, want %d", len(updResp.Results), updateDocs)
	}
	seenUpdated := make(map[string]struct{}, updateDocs)
	for _, r := range updResp.Results {
		id := string(r.DocumentID)
		if _, ok := wantUpdated[id]; !ok {
			t.Fatalf("RO SearchText(updatedversiontoken): unexpected doc %q", id)
		}
		if _, dup := seenUpdated[id]; dup {
			t.Fatalf("RO SearchText(updatedversiontoken): duplicate doc %q", id)
		}
		seenUpdated[id] = struct{}{}
	}

	staleResp, err := roSt.GHItems.SearchText(collections.TextSearchOptions{
		IndexName:      store.TextIndexName,
		Query:          "staleversiontoken",
		TopK:           totalDocs,
		CandidateLimit: totalDocs,
	})
	if err != nil {
		t.Fatalf("RO SearchText(staleversiontoken): %v", err)
	}
	if len(staleResp.Results) != 0 {
		t.Fatalf("RO SearchText(staleversiontoken): expected 0 hits after tombstone purge, got %d", len(staleResp.Results))
	}

	for i := 0; i < deleteDocs; i++ {
		delResp, err := roSt.GHItems.SearchText(collections.TextSearchOptions{
			IndexName:      store.TextIndexName,
			Query:          fmt.Sprintf("docuniq%04d", i),
			TopK:           10,
			CandidateLimit: 32,
		})
		if err != nil {
			t.Fatalf("RO SearchText(docuniq%04d): %v", i, err)
		}
		if len(delResp.Results) != 0 {
			t.Fatalf("RO SearchText(docuniq%04d): expected 0 hits for deleted doc, got %d", i, len(delResp.Results))
		}
	}
	// Confirm the docuniq%04d token format resolves live docs (both updated in block 0 and tail in block 1).
	for _, idx := range []int{deleteDocs, totalDocs - 1} {
		liveResp, err := roSt.GHItems.SearchText(collections.TextSearchOptions{
			IndexName:      store.TextIndexName,
			Query:          fmt.Sprintf("docuniq%04d", idx),
			TopK:           10,
			CandidateLimit: 32,
		})
		if err != nil {
			t.Fatalf("RO SearchText(docuniq%04d): %v", idx, err)
		}
		if len(liveResp.Results) != 1 || string(liveResp.Results[0].DocumentID) != string(ids[idx]) {
			t.Fatalf("RO SearchText(docuniq%04d): got %d results, want single hit %q", idx, len(liveResp.Results), string(ids[idx]))
		}
	}
}

func TestStoreQueryEmbedDoesNotBlockOnBulkIngest(t *testing.T) {
	bulkEntered := make(chan struct{})
	releaseBulk := make(chan struct{})
	var queryCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.Input) > 1 {
			close(bulkEntered)
			select {
			case <-releaseBulk:
			case <-r.Context().Done():
				return
			}
		} else {
			queryCalls.Add(1)
		}
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 0, 0, 0}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-query-concurrency")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 4,
		BaseURL:    srv.URL,
		Model:      "test-4d",
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	bulkDone := make(chan error, 1)
	go func() {
		_, err := st.EmbedTexts(context.Background(), [][]byte{[]byte("bulk-1"), []byte("bulk-2")})
		bulkDone <- err
	}()

	select {
	case <-bulkEntered:
	case <-time.After(5 * time.Second):
		t.Fatalf("bulk EmbedTexts did not enter HTTP handler")
	}

	queryCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	vec, err := st.EmbedQuery(queryCtx, "live query while bulk ingest is blocked")
	if err != nil {
		close(releaseBulk)
		t.Fatalf("EmbedQuery blocked or failed while EmbedTexts was in-flight: %v", err)
	}
	if len(vec) != 4 || queryCalls.Load() != 1 {
		close(releaseBulk)
		t.Fatalf("unexpected EmbedQuery result len=%d calls=%d", len(vec), queryCalls.Load())
	}

	close(releaseBulk)
	if err := <-bulkDone; err != nil {
		t.Fatalf("bulk EmbedTexts failed after release: %v", err)
	}
}

func TestStoreRejectsMissingQuantizedIndex(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-legacy-no-quantized")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 8,
	}

	// Manually create legacy collections that have embedding_graph without QuantizedIndexes.
	dbDir := cfg.DBDir()
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := treedb.OptionsFor(treedb.ProfileCommandWALDurable, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open legacy backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	legacyColStore := func() *collections.ColumnStoreConfig {
		return &collections.ColumnStoreConfig{
			Enabled:                 true,
			RetainedPayload:         collections.ColumnRetainedPayloadNonColumn,
			RetainedPayloadEncoding: collections.ColumnRetainedPayloadEncodingJSON,
			Columns: []collections.ColumnStoreColumn{
				{Name: "embedding", Path: "embedding", Owner: collections.TypedStorageOwnerColumnPart, ValueType: collections.ColumnStoreValueFloat32Vector, VectorDims: 8},
			},
		}
	}
	legacyVec := []collections.VectorIndexDefinition{{
		Name:       store.VectorIndexName,
		Field:      "embedding",
		Dimensions: 8,
		Metric:     collections.VectorMetricCosine,
		Strategy:   collections.VectorIndexStrategyColumnGraph,
	}}
	for _, name := range []string{store.ColRepoChunks, store.ColGHItems, store.ColGHComments} {
		if _, err := mgr.CreateCollection(&collections.CollectionMeta{
			Name: name,
			Options: collections.CollectionOptions{
				DocumentFormat: collections.DocumentFormatJSON,
				ColumnStore:    legacyColStore(),
			},
			VectorIndexes: legacyVec,
		}); err != nil {
			t.Fatalf("create legacy %s: %v", name, err)
		}
	}
	for _, name := range []string{store.ColRepoFilesMeta, store.ColSyncState} {
		if _, err := mgr.CreateCollection(&collections.CollectionMeta{
			Name:    name,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		}); err != nil {
			t.Fatalf("create legacy %s: %v", name, err)
		}
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeFn(); err != nil {
		t.Fatal(err)
	}

	for _, ro := range []bool{false, true} {
		st, err := store.Open(cfg, ro)
		if err == nil {
			_ = st.Close()
			t.Fatalf("store.Open(readOnly=%v) succeeded on DB missing quantized index; want fail-closed error", ro)
		}
		if !strings.Contains(err.Error(), store.VectorQuantizedIndexName) || !strings.Contains(strings.ToLower(err.Error()), "rebuild") {
			t.Fatalf("store.Open(readOnly=%v) error=%q missing actionable quantized-index rebuild hint", ro, err.Error())
		}
	}
}

func TestStoreInsertBatchWithVectorsReopenAndExcludeEmbedding(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-insert-batch-vectors")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 16,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	ids := make([][]byte, 8)
	docs := make([][]byte, 8)
	texts := make([][]byte, 8)
	for i := 0; i < 8; i++ {
		path := fmt.Sprintf("docs/sample_%d.md", i)
		id := fmt.Sprintf("%s#0", path)
		ids[i] = []byte(id)
		body := fmt.Sprintf("quantum photonic sample_%d elastic electron", i)
		texts[i] = []byte(body)
		raw, err := json.Marshal(map[string]any{
			"id":            id,
			"path":          path,
			"title":         fmt.Sprintf("Sample %d", i),
			"heading":       "Section",
			"body":          body,
			"chunk_parent":  path,
			"chunk_ordinal": 0,
			"meta": map[string]any{
				"top_dir":     "docs",
				"sub_dir":     "docs",
				"ext":         "md",
				"lang":        "markdown",
				"start_line":  1,
				"end_line":    4,
				"chunk_count": 1,
				"updated_at":  int64(1700000000 + i),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = raw
	}
	vecs, err := st.EmbedTexts(ctx, texts)
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, ids, docs, vecs); err != nil {
		t.Fatalf("InsertBatchWithVectors: %v", err)
	}
	if err := st.RebuildVectorIndexesContext(ctx, st.RepoChunks); err != nil {
		t.Fatalf("RebuildVectorIndexesContext: %v", err)
	}

	verifyStore := func(label string, s *store.Store) {
		t.Helper()
		view, err := s.RepoChunks.OpenCollectionReadView()
		if err != nil {
			t.Fatalf("%s OpenCollectionReadView: %v", label, err)
		}
		defer view.Close()
		fetched, err := view.FetchDocumentsByID(ids[:2], collections.DocumentFetchOptions{
			ExcludePaths: []string{"embedding"},
		})
		if err != nil {
			t.Fatalf("%s FetchDocumentsByID: %v", label, err)
		}
		if len(fetched.Results) != 2 || !fetched.Results[0].Found {
			t.Fatalf("%s unexpected FetchDocumentsByID results: %+v", label, fetched.Results)
		}
		if bytes.Contains(fetched.Results[0].Document, []byte(`"embedding"`)) {
			t.Fatalf("%s expected embedding excluded from projected fetch, got %s", label, string(fetched.Results[0].Document))
		}

		// Verify scalar_u8 quantized_rerank plane is live and serves zero-alloc prepared traversal.
		qVec, err := s.EmbedQuery(ctx, "quantum photonic sample_3 elastic electron")
		if err != nil {
			t.Fatalf("%s EmbedQuery: %v", label, err)
		}
		var buf collections.VectorIndexSearchBuffer
		defer buf.Reset()
		vResp, err := s.RepoChunks.SearchVectorIndexWithBuffer(collections.VectorIndexSearchOptions{
			IndexName:                 store.VectorIndexName,
			Query:                     qVec,
			QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
			QuantizedIndexName:        store.VectorQuantizedIndexName,
			QuantizedRerankCandidates: 8,
			TopK:                      4,
			EfSearch:                  8,
			StatsMode:                 collections.VectorIndexSearchStatsModeProduction,
		}, &buf)
		if err != nil {
			t.Fatalf("%s SearchVectorIndexWithBuffer(quantized_rerank): %v", label, err)
		}
		if len(vResp.Results) == 0 || vResp.Stats.QuantizedScoreCalls == 0 || vResp.Stats.QuantizedRerankExactScoreCalls == 0 {
			t.Fatalf("%s expected quantized_rerank results & counters > 0, got results=%d stats=%+v", label, len(vResp.Results), vResp.Stats)
		}
	}

	verifyStore("rw_initial", st)
	if err := st.Close(); err != nil {
		t.Fatalf("close RW: %v", err)
	}
	st = nil

	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO: %v", err)
	}
	defer roSt.Close()
	verifyStore("ro_reopen", roSt)
}

func TestStoreRejectsLegacyRetainedFullColumnStore(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-legacy-retained-full")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 8,
	}

	// Create a legacy DB using ColumnRetainedPayloadFull + updated_at column/SortKey.
	dbDir := cfg.DBDir()
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := treedb.OptionsFor(treedb.ProfileCommandWALDurable, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open legacy backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	legacyColStore := func() *collections.ColumnStoreConfig {
		return &collections.ColumnStoreConfig{
			Enabled:                 true,
			RetainedPayload:         collections.ColumnRetainedPayloadFull,
			RetainedPayloadEncoding: collections.ColumnRetainedPayloadEncodingJSON,
			Columns: []collections.ColumnStoreColumn{
				{Name: "updated_at", Path: "meta.updated_at", ValueType: collections.ColumnStoreValueInt64},
				{Name: "embedding", Path: "embedding", Owner: collections.TypedStorageOwnerColumnPart, ValueType: collections.ColumnStoreValueFloat32Vector, VectorDims: 8},
			},
			SortKey: []collections.ColumnSortKey{{Column: "updated_at"}},
		}
	}
	legacyVec := []collections.VectorIndexDefinition{{
		Name:       store.VectorIndexName,
		Field:      "embedding",
		Dimensions: 8,
		Metric:     collections.VectorMetricCosine,
		Strategy:   collections.VectorIndexStrategyColumnGraph,
		QuantizedIndexes: []collections.QuantizedVectorIndexDefinition{{
			Name:    store.VectorQuantizedIndexName,
			Codec:   collections.QuantizedVectorCodecScalarU8,
			Version: 1,
		}},
	}}
	for _, name := range []string{store.ColRepoChunks, store.ColGHItems, store.ColGHComments} {
		if _, err := mgr.CreateCollection(&collections.CollectionMeta{
			Name: name,
			Options: collections.CollectionOptions{
				DocumentFormat: collections.DocumentFormatJSON,
				ColumnStore:    legacyColStore(),
			},
			VectorIndexes: legacyVec,
		}); err != nil {
			t.Fatalf("create legacy %s: %v", name, err)
		}
	}
	for _, name := range []string{store.ColRepoFilesMeta, store.ColSyncState} {
		if _, err := mgr.CreateCollection(&collections.CollectionMeta{
			Name:    name,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		}); err != nil {
			t.Fatalf("create legacy %s: %v", name, err)
		}
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeFn(); err != nil {
		t.Fatal(err)
	}

	for _, ro := range []bool{false, true} {
		st, err := store.Open(cfg, ro)
		if err == nil {
			_ = st.Close()
			t.Fatalf("store.Open(readOnly=%v) succeeded on legacy ColumnRetainedPayloadFull DB; want fail-closed error", ro)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "rebuild data dir") {
			t.Fatalf("store.Open(readOnly=%v) error=%q missing actionable rebuild data dir hint", ro, err.Error())
		}
	}
}

func TestStoreOpenAICompatBase64EncodingFormat(t *testing.T) {
	ctx := context.Background()
	wantVec := []float32{0.6, 0.8, 0.0, 0.0}
	var seenBase64Requests atomic.Int32

	encodeFloat32Base64 := func(vec []float32) string {
		buf := make([]byte, len(vec)*4)
		for i, v := range vec {
			binary.LittleEndian.PutUint32(buf[i*4:(i+1)*4], math.Float32bits(v))
		}
		return base64.StdEncoding.EncodeToString(buf)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model          string   `json:"model"`
			Input          []string `json:"input"`
			EncodingFormat string   `json:"encoding_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.EncodingFormat != config.EncodingFormatBase64 {
			http.Error(w, fmt.Sprintf("expected encoding_format=base64, got %q", req.EncodingFormat), http.StatusBadRequest)
			return
		}
		seenBase64Requests.Add(1)
		encoded := encodeFloat32Base64(wantVec)
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": encoded}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-base64")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:       "openai_compat",
		Dimensions:     4,
		BaseURL:        srv.URL,
		Model:          "test-base64-4d",
		Normalize:      true,
		EncodingFormat: config.EncodingFormatBase64,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store with base64 encoding_format: %v", err)
	}
	defer st.Close()

	vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte("alpha"), []byte("beta")})
	if err != nil {
		t.Fatalf("EmbedTexts(base64): %v", err)
	}
	if len(vecs) != 2 || len(vecs[0]) != 4 {
		t.Fatalf("unexpected vecs shape: %+v", vecs)
	}
	for d, want := range wantVec {
		if math.Abs(float64(vecs[0][d]-want)) > 1e-5 {
			t.Fatalf("EmbedTexts vec[0][%d]=%v want %v", d, vecs[0][d], want)
		}
	}

	qVec, err := st.EmbedQuery(ctx, "gamma")
	if err != nil {
		t.Fatalf("EmbedQuery(base64): %v", err)
	}
	for d, want := range wantVec {
		if math.Abs(float64(qVec[d]-want)) > 1e-5 {
			t.Fatalf("EmbedQuery qVec[%d]=%v want %v", d, qVec[d], want)
		}
	}
	if got := seenBase64Requests.Load(); got != 2 {
		t.Fatalf("expected 2 base64 HTTP requests (bulk + query), got %d", got)
	}
}

func TestStoreRejectsChunkSizeExceedingEmbedderContext(t *testing.T) {
	// 1. Direct EmbeddingConfig.MaxContextTokens=512 rejects ChunkSizeRunes=3000 on write open.
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-ctx-budget")
	cfg.DisableGitHub = true
	cfg.ChunkSizeRunes = 3000
	cfg.Embedding = config.EmbeddingConfig{
		Provider:         "openai_compat",
		Dimensions:       384,
		BaseURL:          "http://127.0.0.1:9999/v1",
		Model:            "bge-small-en-v1.5",
		MaxContextTokens: 512,
	}

	st, err := store.Open(cfg, false)
	if err == nil {
		_ = st.Close()
		t.Fatalf("expected store.Open(cfg, false) to fail closed when ChunkSizeRunes=3000 exceeds 512-token context budget")
	}
	if !strings.Contains(err.Error(), "context window") && !strings.Contains(err.Error(), "chunk size") {
		t.Fatalf("expected actionable context-window error, got: %v", err)
	}

	// 2. Also rejects for hashing provider when MaxContextTokens=512 is set.
	cfgHash := cfg
	cfgHash.DataDir = filepath.Join(t.TempDir(), "data-ctx-budget-hash")
	cfgHash.Embedding = config.EmbeddingConfig{
		Provider:         "hashing",
		Dimensions:       32,
		MaxContextTokens: 512,
	}
	if stH, err := store.Open(cfgHash, false); err == nil {
		_ = stH.Close()
		t.Fatalf("expected store.Open to fail closed for hashing + MaxContextTokens=512 + ChunkSizeRunes=3000")
	}

	// 3. Compatible chunk size (<= 512*2.5 - 256 = 1024 runes) opens cleanly.
	cfgOK := cfg
	cfgOK.DataDir = filepath.Join(t.TempDir(), "data-ctx-budget-ok")
	cfgOK.ChunkSizeRunes = 1000
	cfgOK.ChunkOverlapRunes = 100
	stOK, err := store.Open(cfgOK, false)
	if err != nil {
		t.Fatalf("expected compatible ChunkSizeRunes=1000 with MaxContextTokens=512 to open, got: %v", err)
	}
	_ = stOK.Close()
}

func TestStoreReadOnlyAllowsDefaultChunkSize(t *testing.T) {
	cfgRW, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgRW.DataDir = filepath.Join(t.TempDir(), "data-ro-ctx")
	cfgRW.DisableGitHub = true
	cfgRW.ChunkSizeRunes = 1000
	cfgRW.ChunkOverlapRunes = 100
	cfgRW.Embedding = config.EmbeddingConfig{
		Provider:         "hashing",
		Dimensions:       32,
		MaxContextTokens: 512,
	}

	stRW, err := store.Open(cfgRW, false)
	if err != nil {
		t.Fatalf("open RW store: %v", err)
	}
	if err := stRW.Close(); err != nil {
		t.Fatalf("close RW store: %v", err)
	}

	// Read-only CLI invocations (query / status) often use default --chunk-size=3000
	// alongside --embed-max-tokens=512 and must NOT fail closed.
	cfgRO := cfgRW
	cfgRO.ChunkSizeRunes = 3000
	stRO, err := store.Open(cfgRO, true)
	if err != nil {
		t.Fatalf("expected read-only store.Open with default ChunkSizeRunes=3000 to succeed, got: %v", err)
	}
	defer stRO.Close()
}

func TestDurabilityProfileExplicitCommandWALDurableAndValidation(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data-explicit-wal")

	// 1. Explicit command_wal_durable in lexical-only mode persists ProfileCommandWALDurable.
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.DurabilityProfile = config.DurabilityProfileCommandWALDurable

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open explicit command_wal_durable lexical store: %v", err)
	}
	persisted, ok, err := backenddb.LoadPersistedDurabilityProfile(cfg.DBDir())
	if err != nil || !ok || string(persisted) != string(treedb.ProfileCommandWALDurable) {
		_ = st.Close()
		t.Fatalf("expected persisted ProfileCommandWALDurable in flat layout %q, got profile=%q ok=%v err=%v", cfg.DBDir(), persisted, ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close explicit command_wal_durable store: %v", err)
	}

	// 2. Reopening with auto preserves ProfileCommandWALDurable cleanly.
	cfgAuto := cfg
	cfgAuto.DurabilityProfile = config.DurabilityProfileAuto
	stAuto, err := store.Open(cfgAuto, false)
	if err != nil {
		t.Fatalf("reopen persisted command_wal_durable store with auto: %v", err)
	}
	if err := stAuto.Close(); err != nil {
		t.Fatalf("close reopened auto store: %v", err)
	}

	// 3. Reopening a persisted ProfileCommandWALDurable store with explicit no_wal_fast fails closed.
	cfgNoWAL := cfg
	cfgNoWAL.DurabilityProfile = config.DurabilityProfileNoWALFast
	if stBad, err := store.Open(cfgNoWAL, false); err == nil {
		_ = stBad.Close()
		t.Fatalf("expected error reopening persisted ProfileCommandWALDurable store with explicit no_wal_fast")
	}

	// 4. Invalid durability profile fails closed.
	cfgInvalid := cfg
	cfgInvalid.DataDir = filepath.Join(t.TempDir(), "data-invalid-profile")
	cfgInvalid.DurabilityProfile = "invalid_profile"
	if stBad, err := store.Open(cfgInvalid, false); err == nil {
		_ = stBad.Close()
		t.Fatalf("expected error for invalid durability_profile")
	}

	// 5. Explicit no_wal_fast with embeddings enabled fails closed.
	cfgConflict := cfg
	cfgConflict.DataDir = filepath.Join(t.TempDir(), "data-conflict-profile")
	cfgConflict.DurabilityProfile = config.DurabilityProfileNoWALFast
	cfgConflict.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}
	if stBad, err := store.Open(cfgConflict, false); err == nil {
		_ = stBad.Close()
		t.Fatalf("expected error for no_wal_fast with embeddings enabled")
	}

	// 6. Auto defaults fresh lexical-only stores to ProfileCommandWALDurable.
	cfgDefault := cfg
	cfgDefault.DataDir = filepath.Join(t.TempDir(), "data-auto-default-wal")
	cfgDefault.DurabilityProfile = config.DurabilityProfileAuto
	stDefault, err := store.Open(cfgDefault, false)
	if err != nil {
		t.Fatalf("open auto default lexical store: %v", err)
	}
	persistedDefault, okDefault, err := backenddb.LoadPersistedDurabilityProfile(cfgDefault.DBDir())
	if err != nil || !okDefault || string(persistedDefault) != string(treedb.ProfileCommandWALDurable) {
		_ = stDefault.Close()
		t.Fatalf("expected auto default to persist ProfileCommandWALDurable, got profile=%q ok=%v err=%v", persistedDefault, okDefault, err)
	}
	if err := stDefault.Close(); err != nil {
		t.Fatalf("close auto default store: %v", err)
	}

	// 7. Reopening a persisted ProfileNoWALFast lexical-only store with auto preserves ProfileNoWALFast.
	cfgLegacy := cfg
	cfgLegacy.DataDir = filepath.Join(t.TempDir(), "data-legacy-nowal")
	cfgLegacy.DurabilityProfile = config.DurabilityProfileNoWALFast
	stLegacy, err := store.Open(cfgLegacy, false)
	if err != nil {
		t.Fatalf("open explicit no_wal_fast store: %v", err)
	}
	if err := stLegacy.Close(); err != nil {
		t.Fatalf("close explicit no_wal_fast store: %v", err)
	}
	cfgLegacyAuto := cfgLegacy
	cfgLegacyAuto.DurabilityProfile = config.DurabilityProfileAuto
	stLegacyAuto, err := store.Open(cfgLegacyAuto, false)
	if err != nil {
		t.Fatalf("reopen persisted no_wal_fast store with auto: %v", err)
	}
	persistedLegacy, okLegacy, err := backenddb.LoadPersistedDurabilityProfile(cfgLegacy.DBDir())
	if err != nil || !okLegacy || string(persistedLegacy) != string(treedb.ProfileNoWALFast) {
		_ = stLegacyAuto.Close()
		t.Fatalf("expected auto reopen to preserve ProfileNoWALFast, got profile=%q ok=%v err=%v", persistedLegacy, okLegacy, err)
	}
	if err := stLegacyAuto.Close(); err != nil {
		t.Fatalf("close reopened legacy no_wal_fast store: %v", err)
	}
}

func allGoroutineStacks() string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, len(buf)*2)
	}
}

func TestStorePreservesDefaultVlogGenerationPolicy(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data-default-vlog-gen")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.DurabilityProfile = config.DurabilityProfileCommandWALDurable

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if stacks := allGoroutineStacks(); !strings.Contains(stacks, "vlogGenerationLoop") {
		_ = st.Close()
		t.Fatalf("expected default TreeDB generational policy to spawn vlogGenerationLoop goroutine")
	}

	body := strings.Repeat("alpha beta gamma delta epsilon ", 64)
	ids := make([][]byte, 20)
	docs := make([][]byte, 20)
	for i := range ids {
		path := fmt.Sprintf("src/file_%02d.go", i)
		ids[i] = []byte(fmt.Sprintf("%s#0", path))
		raw, err := json.Marshal(map[string]any{
			"path":          path,
			"title":         path,
			"heading":       "pkg",
			"body":          body,
			"chunk_parent":  path,
			"chunk_ordinal": 0,
			"meta": map[string]any{
				"top_dir": "src", "sub_dir": "src", "ext": "go", "lang": "go",
				"start_line": 1, "end_line": 10, "chunk_count": 1, "updated_at": int64(1700000000 + i),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		docs[i] = raw
	}
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatch: %v", err)
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		_ = st.Close()
		t.Fatalf("Maintain: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Pre-seed a stale rewrite_stage_pending state file (snissn/gomap#5942) and
	// verify reopening with default generational policy succeeds and closes cleanly.
	statePath := filepath.Join(cfg.DBDir(), "vlog_generation_state.json")
	staleState := `{"rewrite_source_file_ids":["1"],"rewrite_stage_pending":true,"rewrite_stage_observed_unix_nano":1}`
	if err := os.WriteFile(statePath, []byte(staleState), 0o600); err != nil {
		t.Fatalf("seed stale vlog_generation_state.json: %v", err)
	}

	st2, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen store with stale vlog_generation_state.json: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := st2.Close(); err != nil {
		t.Fatalf("close reopened store: %v", err)
	}
}

func TestStoreCloseIdempotentAndSyncStateCache(t *testing.T) {
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-close-cache")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	if _, ok, err := st.GetSyncState("repo"); err != nil || ok {
		t.Fatalf("expected missing repo sync state, got ok=%v err=%v", ok, err)
	}
	want := store.SyncStateRecord{
		RepoDir:       repoDir,
		HeadSHA:       "deadbeef",
		FilesIndexed:  7,
		ChunksIndexed: 11,
	}
	if err := st.PutSyncState("repo", want); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	got, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || got.HeadSHA != "deadbeef" || got.FilesIndexed != 7 || got.ChunksIndexed != 11 {
		t.Fatalf("GetSyncState after PutSyncState mismatch: got=%+v ok=%v err=%v", got, ok, err)
	}

	// Concurrent GetSyncState/PutSyncState must remain race-free and coherent.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				rec := want
				rec.FilesIndexed = id*100 + i
				if err := st.PutSyncState("concurrent", rec); err != nil {
					errCh <- err
					return
				}
				if _, _, err := st.GetSyncState("concurrent"); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Get/PutSyncState failed: %v", err)
	}
	if got, ok, err := st.GetSyncState("concurrent"); err != nil || !ok || got.HeadSHA != "deadbeef" {
		t.Fatalf("post-race GetSyncState mismatch: got=%+v ok=%v err=%v", got, ok, err)
	}

	// Concurrent Close must serialize cleanly and remain idempotent.
	var closeWG sync.WaitGroup
	closeErrs := make(chan error, 4)
	for g := 0; g < 4; g++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			closeErrs <- st.Close()
		}()
	}
	closeWG.Wait()
	close(closeErrs)
	for err := range closeErrs {
		if err != nil {
			t.Fatalf("concurrent Close failed: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("repeat Close must be idempotent, got: %v", err)
	}
}

func TestStoreEmptiedVectorCollectionMaintainAndGC(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	filePath := filepath.Join(repoDir, "doc.md")
	if err := os.WriteFile(filePath, []byte("# Title\n\nAlpha beta gamma vector content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-emptied-vec")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 64,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("initial Maintain: %v", err)
	}
	eng := search.NewEngine(st)
	res, err := eng.SearchCode(ctx, search.CodeOptions{Query: "alpha vector", Mode: "hybrid", TopK: 5})
	if err != nil || len(res.Hits) == 0 {
		t.Fatalf("initial hybrid search expected hit, got hits=%d err=%v", len(res.Hits), err)
	}

	// Delete all repo files, re-sync, and maintain with compaction.
	if err := os.Remove(filePath); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("post-delete SyncRepo: %v", err)
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("post-delete Maintain(compact=true) failed: %v", err)
	}
	resAfter, err := eng.SearchCode(ctx, search.CodeOptions{Query: "alpha vector", Mode: "hybrid", TopK: 5})
	if err != nil || len(resAfter.Hits) != 0 {
		t.Fatalf("post-delete hybrid search expected 0 hits, got hits=%d err=%v", len(resAfter.Hits), err)
	}
}

func TestStoreRepoEdgesV1ToV2UpgradeAndBackfill(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	srcPath := filepath.Join(repoDir, "pkg/engine.go")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcPath, []byte(`package pkg

func Entry() {
	Helper()
}

func Helper() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-edges-v1-v2")
	cfg.DisableGitHub = true
	// Use explicit no_wal_fast because step 2 mutates catalog indexes via
	// DropAllIndexes to synthesize a legacy v1 repo_edges schema.
	cfg.DurabilityProfile = config.DurabilityProfileNoWALFast

	// 1. Create store, verify ColRepoEdges is registered in CollectionName, and sync once.
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if got := st.CollectionName(st.RepoEdges); got != store.ColRepoEdges {
		t.Fatalf("CollectionName(RepoEdges) = %q, want %q", got, store.ColRepoEdges)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close initial store: %v", err)
	}

	// 2. Rewrite repo_edges to legacy v1 schema (6 scalar indexes, per-edge doc) and
	//    mark repo_files_meta with edges_version="v1".
	rawOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, cfg.DBDir())
	rawOpts.IndexOuterLeavesInValueLog = true
	rawOpts.ValueLog.PointerThreshold = 512
	rawOpts.BackgroundCheckpointInterval = -1
	rawOpts.BackgroundCheckpointIdleDuration = -1
	rawOpts.BackgroundIndexVacuumInterval = -1
	rawOpts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(rawOpts)
	if err != nil {
		t.Fatalf("open raw backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	edgesCol, err := mgr.OpenCollection(store.ColRepoEdges)
	if err != nil {
		t.Fatalf("open raw repo_edges: %v", err)
	}
	if _, err := edgesCol.DropAllIndexes(); err != nil {
		t.Fatalf("drop v2 indexes: %v", err)
	}
	if _, err := edgesCol.DeleteBatch([][]byte{[]byte("pkg/engine.go#0")}); err != nil {
		t.Fatalf("delete v2 doc: %v", err)
	}
	v1Indexes := []collections.IndexDefinition{
		{Name: "callee_name", Field: "callee_name", ValueType: collections.IndexValueString},
		{Name: "callee_lower", Field: "callee_lower", ValueType: collections.IndexValueString},
		{Name: "caller_name", Field: "caller_name", ValueType: collections.IndexValueString},
		{Name: "caller_lower", Field: "caller_lower", ValueType: collections.IndexValueString},
		{Name: "kind", Field: "kind", ValueType: collections.IndexValueString},
		{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
	}
	for _, idx := range v1Indexes {
		if _, err := edgesCol.CreateIndex(idx); err != nil {
			t.Fatalf("create legacy v1 index %q: %v", idx.Name, err)
		}
	}
	legacyEdgeDoc, err := json.Marshal(map[string]any{
		"id":                    "pkg/engine.go#0",
		"caller_name":           "Entry",
		"caller_lower":          "entry",
		"caller_qualified_name": "Entry",
		"caller_kind":           "func",
		"callee_name":           "Helper",
		"callee_lower":          "helper",
		"callee_qualified_name": "Helper",
		"kind":                  "calls",
		"lang":                  "go",
		"path":                  "pkg/engine.go",
		"top_dir":               "pkg",
		"line":                  4,
		"chunk_parent":          "pkg/engine.go",
		"chunk_ordinal":         0,
		"chunk_kind":            "chunk",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doccodec.InsertJSON(edgesCol, []byte("pkg/engine.go#0"), legacyEdgeDoc); err != nil {
		t.Fatalf("insert legacy v1 edge doc: %v", err)
	}
	metaCol, err := mgr.OpenCollection(store.ColRepoFilesMeta)
	if err != nil {
		t.Fatalf("open raw repo_files_meta: %v", err)
	}
	curMeta, err := doccodec.GetJSON(metaCol, []byte("pkg/engine.go"))
	if err != nil {
		t.Fatalf("get repo_files_meta pkg/engine.go: %v", err)
	}
	var m ingest.RepoFileMeta
	if err := json.Unmarshal(curMeta, &m); err != nil {
		t.Fatalf("unmarshal repo_files_meta pkg/engine.go: %v", err)
	}
	m.EdgesVersion = "v1"
	rawMeta, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal downgraded repo_files_meta: %v", err)
	}
	if _, _, err := doccodec.UpdateJSON(metaCol, []byte("pkg/engine.go"), rawMeta); err != nil {
		t.Fatalf("downgrade repo_files_meta edges_version to v1: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatalf("flush raw manager: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("close raw manager: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close raw backend: %v", err)
	}

	// 3. Read-only open against untouched legacy v1 store must still serve CodeGraph queries.
	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("open legacy v1 store RO: %v", err)
	}
	roEng := search.NewEngine(roSt)
	roRes, err := roEng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "Helper", Mode: "callers"})
	if err != nil {
		t.Fatalf("RO CodeGraph on legacy v1 store: %v", err)
	}
	if len(roRes.Callers) != 1 || roRes.Callers[0].CallerName != "Entry" {
		t.Fatalf("expected 1 legacy v1 caller Entry, got %+v", roRes.Callers)
	}
	if err := roSt.Close(); err != nil {
		t.Fatalf("close RO store: %v", err)
	}

	// 3b. A rejected RW open (e.g. mismatched embedder/column-store config) must NOT mutate legacy v1 repo_edges.
	badCfg := cfg
	badCfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 64,
	}
	if badSt, badErr := store.Open(badCfg, false); badErr == nil {
		_ = badSt.Close()
		t.Fatalf("expected RW open with mismatched embedder config to fail")
	}
	roStCheck, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen legacy v1 store RO after rejected RW open: %v", err)
	}
	if len(roStCheck.RepoEdges.Meta().Indexes) != 6 {
		_ = roStCheck.Close()
		t.Fatalf("expected rejected RW open to preserve 6 legacy v1 indexes, got %d", len(roStCheck.RepoEdges.Meta().Indexes))
	}
	roCheckRes, err := search.NewEngine(roStCheck).CodeGraph(ctx, search.CodeGraphOptions{Symbol: "Helper", Mode: "callers"})
	_ = roStCheck.Close()
	if err != nil || len(roCheckRes.Callers) != 1 || roCheckRes.Callers[0].CallerName != "Entry" {
		t.Fatalf("expected legacy v1 callers intact after rejected RW open, got %+v err=%v", roCheckRes.Callers, err)
	}

	// 4. RW open must auto-upgrade repo_edges from v1 to v2 (3 indexes, old v1 docs purged)
	//    and mark EdgesBackfillPending=true in sync_state["repo"].
	rwSt, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open RW store for v1->v2 upgrade: %v", err)
	}
	defer rwSt.Close()

	gotIdxs := rwSt.RepoEdges.Meta().Indexes
	if len(gotIdxs) != 3 {
		t.Fatalf("expected exactly 3 v2 indexes (callees, caller_lower, chunk_parent) after upgrade, got %d: %+v", len(gotIdxs), gotIdxs)
	}
	if rawLegacy, err := rwSt.RepoEdges.Get([]byte("pkg/engine.go#0")); err != nil || len(rawLegacy) != 0 {
		t.Fatalf("expected legacy v1 doc purged on upgrade, got len=%d err=%v", len(rawLegacy), err)
	}
	recBeforeBackfill, ok, err := rwSt.GetSyncState("repo")
	if err != nil || !ok || !recBeforeBackfill.EdgesBackfillPending {
		t.Fatalf("expected EdgesBackfillPending=true after v1->v2 upgrade, got ok=%v rec=%+v err=%v", ok, recBeforeBackfill, err)
	}
	rwEng := search.NewEngine(rwSt)
	preBackfillRes, err := rwEng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "Helper", Mode: "callers"})
	if err != nil {
		t.Fatalf("CodeGraph before backfill: %v", err)
	}
	foundBackfillNote := false
	for _, note := range preBackfillRes.Notes {
		if strings.Contains(note, "backfill") {
			foundBackfillNote = true
		}
	}
	if !foundBackfillNote {
		t.Fatalf("expected backfill pending note in CodeGraph response, got notes=%v", preBackfillRes.Notes)
	}

	// 5. Incremental SyncRepo must backfill v2 packed edges without re-chunking and clear EdgesBackfillPending.
	backfillStats, err := ingest.SyncRepo(ctx, rwSt, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("backfill SyncRepo: %v", err)
	}
	if backfillStats.ChunksWritten != 0 {
		t.Fatalf("expected 0 chunks rewritten during edge backfill, got %d", backfillStats.ChunksWritten)
	}
	if backfillStats.EdgesWritten == 0 {
		t.Fatalf("expected EdgesWritten > 0 during v2 backfill, got 0")
	}
	recAfterBackfill, ok, err := rwSt.GetSyncState("repo")
	if err != nil || !ok || recAfterBackfill.EdgesBackfillPending {
		t.Fatalf("expected EdgesBackfillPending=false after full SyncRepo, got ok=%v rec=%+v err=%v", ok, recAfterBackfill, err)
	}

	v2Res, err := rwEng.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "Helper", Mode: "callers"})
	if err != nil {
		t.Fatalf("v2 CodeGraph after backfill: %v", err)
	}
	if len(v2Res.Callers) != 1 || v2Res.Callers[0].CallerName != "Entry" {
		t.Fatalf("expected 1 v2 caller Entry after backfill, got %+v", v2Res.Callers)
	}

	// 6. Also verify upgrading a brand-new raw legacy v1 repo_edges collection created with
	//    AllowArrayValuesInIndex=false works via MultiKey=true on callees.
	cfg2, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg2.DataDir = filepath.Join(t.TempDir(), "data-edges-v1-noarray")
	cfg2.DisableGitHub = true
	if err := os.MkdirAll(cfg2.DBDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	rawOpts2 := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, cfg2.DBDir())
	rawOpts2.IndexOuterLeavesInValueLog = true
	rawOpts2.ValueLog.PointerThreshold = 512
	rawOpts2.BackgroundCheckpointInterval = -1
	rawOpts2.BackgroundCheckpointIdleDuration = -1
	rawOpts2.BackgroundIndexVacuumInterval = -1
	rawOpts2.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff
	b2, close2, err := treedb.OpenBackendWithCachedLeafLog(rawOpts2)
	if err != nil {
		t.Fatalf("open raw backend 2: %v", err)
	}
	mgr2 := collections.NewCollectionManager(b2)
	if _, err := mgr2.CreateCollection(&collections.CollectionMeta{
		Name: store.ColRepoEdges,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatJSON,
			AllowArrayValuesInIndex: false,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
		Indexes: v1Indexes,
	}); err != nil {
		t.Fatalf("create raw legacy v1 repo_edges: %v", err)
	}
	if err := mgr2.FlushAll(); err != nil {
		t.Fatal(err)
	}
	if err := mgr2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := close2(); err != nil {
		t.Fatal(err)
	}

	st2, err := store.Open(cfg2, false)
	if err != nil {
		t.Fatalf("open upgraded store from AllowArrayValuesInIndex=false v1: %v", err)
	}
	defer st2.Close()
	if _, err := ingest.SyncRepo(ctx, st2, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo on upgraded AllowArrayValuesInIndex=false store: %v", err)
	}
	eng2 := search.NewEngine(st2)
	res2, err := eng2.CodeGraph(ctx, search.CodeGraphOptions{Symbol: "Helper", Mode: "callers"})
	if err != nil {
		t.Fatalf("CodeGraph on upgraded AllowArrayValuesInIndex=false store: %v", err)
	}
	if len(res2.Callers) != 1 || res2.Callers[0].CallerName != "Entry" {
		t.Fatalf("expected 1 caller Entry on upgraded store, got %+v", res2.Callers)
	}
}

func TestOpenForSyncAndNeedsStorageCompaction(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "alpha.go"), []byte(`package pkg

func AlphaEntry() string {
	return "alpha_unique_token"
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "beta.go"), []byte(`package pkg

func BetaEntry() string {
	return "beta_unique_token"
}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-open-for-sync")
	cfg.DisableGitHub = true

	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	if st.ReadOnly() {
		t.Fatalf("expected OpenForSync store to be read-write")
	}

	needs, err := st.NeedsStorageCompaction()
	if err != nil {
		t.Fatalf("NeedsStorageCompaction (empty): %v", err)
	}
	if needs {
		t.Fatalf("expected NeedsStorageCompaction=false on empty store")
	}

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	needs, err = st.NeedsStorageCompaction()
	if err != nil {
		t.Fatalf("NeedsStorageCompaction (fresh sync): %v", err)
	}
	if needs {
		t.Fatalf("expected NeedsStorageCompaction=false after fresh cold sync")
	}

	if err := st.CompactStorage(ctx); err != nil {
		t.Fatalf("CompactStorage: %v", err)
	}

	// Deleting a file introduces tombstones/stale postings so NeedsStorageCompaction must become true.
	if err := os.Remove(filepath.Join(repoDir, "pkg", "beta.go")); err != nil {
		t.Fatal(err)
	}
	delStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("delete SyncRepo: %v", err)
	}
	if delStats.FilesDeleted != 1 {
		t.Fatalf("expected FilesDeleted=1, got %d", delStats.FilesDeleted)
	}
	needs, err = st.NeedsStorageCompaction()
	if err != nil {
		t.Fatalf("NeedsStorageCompaction (after delete): %v", err)
	}
	if !needs {
		t.Fatalf("expected NeedsStorageCompaction=true after file deletion")
	}

	mStats2, err := st.Maintain(ctx, true, true)
	if err != nil {
		t.Fatalf("Maintain(full): %v", err)
	}
	if !mStats2.StorageCompacted {
		t.Fatalf("expected StorageCompacted=true when compact=true")
	}
	needs, err = st.NeedsStorageCompaction()
	if err != nil {
		t.Fatalf("NeedsStorageCompaction (after full maintain): %v", err)
	}
	if needs {
		t.Fatalf("expected NeedsStorageCompaction=false after full Maintain")
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close sync store: %v", err)
	}

	// Reopen read-only and verify remaining document is searchable and CompactStorage fails closed.
	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO: %v", err)
	}
	defer roSt.Close()
	if err := roSt.CompactStorage(ctx); err == nil {
		t.Fatalf("expected CompactStorage on read-only store to fail")
	}
	eng := search.NewEngine(roSt)
	res, err := eng.SearchCode(ctx, search.CodeOptions{Query: "alpha_unique_token", TopK: 5})
	if err != nil {
		t.Fatalf("SearchCode after OpenForSync: %v", err)
	}
	if len(res.Hits) == 0 {
		t.Fatalf("expected hit for alpha_unique_token after OpenForSync")
	}
}

func TestIsReopenRequiredError(t *testing.T) {
	if store.IsReopenRequiredError(nil) {
		t.Fatal("expected false for nil error")
	}
	if store.IsReopenRequiredError(errors.New("transient 503")) {
		t.Fatal("expected false for unrelated error")
	}
	if !store.IsReopenRequiredError(backenddb.ErrRecoveryRequired) {
		t.Fatal("expected true for backenddb.ErrRecoveryRequired")
	}
	if !store.IsReopenRequiredError(fmt.Errorf("wrapped: %w", backenddb.ErrRecoveryRequired)) {
		t.Fatal("expected true for wrapped backenddb.ErrRecoveryRequired")
	}
	if !store.IsReopenRequiredError(errors.New("collectionwal: recovery required: command wal post-append failure; reopen required")) {
		t.Fatal("expected true for collectionwal recovery required error string")
	}
	if !store.IsReopenRequiredError(errors.New("COMMAND WAL FAILURE; REOPEN REQUIRED")) {
		t.Fatal("expected case-insensitive match for reopen required")
	}
}

func TestStoreWarmupVectorIndex(t *testing.T) {
	ctx := context.Background()

	var nilStore *store.Store
	if err := nilStore.WarmupVectorIndex(ctx); err != nil {
		t.Fatalf("nil Store.WarmupVectorIndex: %v", err)
	}

	// Non-embedder store skips cleanly.
	noEmbCfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	noEmbCfg.DataDir = filepath.Join(t.TempDir(), "no-emb")
	noEmbCfg.DisableGitHub = true
	noEmbSt, err := store.Open(noEmbCfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := noEmbSt.WarmupVectorIndex(ctx); err != nil {
		_ = noEmbSt.Close()
		t.Fatalf("non-embedder WarmupVectorIndex: %v", err)
	}
	_ = noEmbSt.Close()

	for _, vMode := range []string{config.VectorModeQuantizedRerank, config.VectorModeExact} {
		t.Run("vector_mode_"+vMode, func(t *testing.T) {
			repoDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(repoDir, "doc.md"), []byte("# Warmup\n\nVector warmup probe document.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.DefaultConfig(repoDir)
			if err != nil {
				t.Fatal(err)
			}
			cfg.DataDir = filepath.Join(t.TempDir(), "emb-"+vMode)
			cfg.DisableGitHub = true
			cfg.Embedding = config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 16,
				VectorMode: vMode,
			}
			st, err := store.Open(cfg, false)
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer st.Close()

			// 1. LiveDocuments == 0 must skip cleanly without error.
			if err := st.WarmupVectorIndex(ctx); err != nil {
				t.Fatalf("WarmupVectorIndex on empty store: %v", err)
			}

			// 2. Stage 1 lexical-first (EmbeddingPending("repo")) must skip cleanly.
			if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{SkipEmbeddings: true}); err != nil {
				t.Fatalf("Stage 1 SyncRepo: %v", err)
			}
			if !st.EmbeddingPending("repo") {
				t.Fatal("expected EmbeddingPending(\"repo\") == true after Stage 1")
			}
			if err := st.WarmupVectorIndex(ctx); err != nil {
				t.Fatalf("WarmupVectorIndex during EmbeddingPending: %v", err)
			}

			// 3. Stage 2 embeddings before Maintain (ErrVectorIndexSearchUnavailable) must tolerate error.
			if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{SkipEmbeddings: false}); err != nil {
				t.Fatalf("Stage 2 SyncRepo: %v", err)
			}
			if err := st.WarmupVectorIndex(ctx); err != nil {
				t.Fatalf("WarmupVectorIndex before Maintain: %v", err)
			}

			// 4. After Maintain, WarmupVectorIndex succeeds cleanly via SearchVectorIndexWithBuffer.
			if _, err := st.Maintain(ctx, true, false); err != nil {
				t.Fatalf("Maintain: %v", err)
			}
			if err := st.WarmupVectorIndex(ctx); err != nil {
				t.Fatalf("WarmupVectorIndex after Maintain: %v", err)
			}

			// 5. Canceled context fails closed immediately.
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			if err := st.WarmupVectorIndex(canceledCtx); !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		})
	}
}

func TestSyncStateRecordSourceKindPersistence(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corpusDir, "guide.md"), []byte("# Guide\n\nCorpus persistence test.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		RepoDir:       corpusDir,
		DataDir:       filepath.Join(t.TempDir(), "data"),
		DisableGitHub: true,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		_ = st.Close()
		t.Fatalf("GetSyncState(RW): ok=%v err=%v", ok, err)
	}
	if rec.SourceKind != config.SourceKindCorpus {
		_ = st.Close()
		t.Fatalf("RW SourceKind = %q, want %q", rec.SourceKind, config.SourceKindCorpus)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}

	ro, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("store.Open RO: %v", err)
	}
	defer ro.Close()
	roRec, ok, err := ro.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState(RO): ok=%v err=%v", ok, err)
	}
	if roRec.SourceKind != config.SourceKindCorpus {
		t.Fatalf("RO SourceKind = %q, want %q", roRec.SourceKind, config.SourceKindCorpus)
	}
}

func TestSyncStateRecordMatchesEmbeddingLegacyFingerprintlessProviderCheck(t *testing.T) {
	legacyOpenAI := store.SyncStateRecord{
		EmbedProvider: "openai_compat",
		EmbedModel:    "BAAI/bge-m3",
		EmbedDims:     1024,
	}
	sameProvider := config.EmbeddingConfig{
		Provider:   "openai_compat",
		Model:      "baai/bge-m3",
		Dimensions: 1024,
		BaseURL:    "http://192.168.0.171:8089/v1",
	}
	if !legacyOpenAI.MatchesEmbedding(sameProvider) {
		t.Fatal("expected fingerprintless legacy record to match same provider with canonical model/dims")
	}
	diffProvider := config.EmbeddingConfig{
		Provider:   "managed_llama",
		Model:      "BAAI/bge-m3",
		Dimensions: 1024,
	}
	if legacyOpenAI.MatchesEmbedding(diffProvider) {
		t.Fatal("expected fingerprintless legacy openai_compat record NOT to match managed_llama with differing default normalization")
	}
	legacyManagedUpper := store.SyncStateRecord{
		EmbedProvider: "managed_llama",
		EmbedModel:    "Model.gguf",
		EmbedDims:     768,
	}
	managedLower := config.EmbeddingConfig{
		Provider:   "managed_llama",
		Model:      "model.gguf",
		Dimensions: 768,
	}
	if legacyManagedUpper.MatchesEmbedding(managedLower) {
		t.Fatal("expected fingerprintless managed_llama Model.gguf NOT to match model.gguf")
	}
	managedUpper := managedLower
	managedUpper.Model = "Model.gguf"
	if !legacyManagedUpper.MatchesEmbedding(managedUpper) {
		t.Fatal("expected fingerprintless managed_llama Model.gguf to match exact Model.gguf")
	}
}
