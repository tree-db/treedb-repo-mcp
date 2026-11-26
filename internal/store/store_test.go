package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"
	backenddb "github.com/snissn/gomap/TreeDB/db"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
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

	cols := []*collections.Collection{st.RepoChunks, st.GHItems, st.GHComments}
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
	if _, err := st.RepoChunks.InsertBatch(ids, docs); err != nil {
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
	roCols := []*collections.Collection{roSt.RepoChunks, roSt.GHItems, roSt.GHComments}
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

	persisted, ok, err := backenddb.LoadPersistedDurabilityProfile(filepath.Join(cfg.DBDir(), "maindb"))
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
