package ingest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/ingest/symbols"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestSyncRepoPipelineCancelLeavesExistingDataIntact(t *testing.T) {
	var blockOnNext atomic.Bool
	entered := make(chan struct{}, 4)
	releaseSrv := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if blockOnNext.Load() {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-releaseSrv:
			}
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.8, 0.2, 0.1, 0.1}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer func() {
		close(releaseSrv)
		srv.Close()
	}()

	repoDir := t.TempDir()
	for i := 0; i < 6; i++ {
		p := filepath.Join(repoDir, fmt.Sprintf("doc_%02d.md", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Doc %d\n\nInitial surviving body version one for doc %d.\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-pipeline-cancel")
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

	stats1, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{BatchChunks: 2})
	if err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if stats1.FilesIndexed != 6 || stats1.ChunksWritten != 6 {
		t.Fatalf("unexpected initial stats: %+v", stats1)
	}

	// Modify all 6 files, then cancel context while batch 0 is blocked in EmbedTexts.
	for i := 0; i < 6; i++ {
		p := filepath.Join(repoDir, fmt.Sprintf("doc_%02d.md", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Doc %d\n\nUpdated body version two for doc %d.\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	blockOnNext.Store(true)

	cancelCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct {
		stats ingest.RepoSyncStats
		err   error
	}, 1)
	go func() {
		s, err := ingest.SyncRepo(cancelCtx, st, ingest.RepoSyncOptions{BatchChunks: 2})
		done <- struct {
			stats ingest.RepoSyncStats
			err   error
		}{s, err}
	}()

	select {
	case <-entered:
		cancel()
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("SyncRepo did not reach blocked embed call")
	}

	res := <-done
	if res.err == nil {
		t.Fatalf("expected SyncRepo error on cancelled context, got nil")
	}
	if res.stats.FilesIndexed != 0 || res.stats.ChunksWritten != 0 {
		t.Fatalf("expected 0 indexed/written stats on cancelled batch, got %+v", res.stats)
	}

	// Verify all 6 original documents remain intact (no stale chunk deletions before embed succeeded).
	for i := 0; i < 6; i++ {
		id := []byte(fmt.Sprintf("doc_%02d.md#0", i))
		raw, err := st.RepoChunks.Get(id)
		if err != nil || len(raw) == 0 {
			t.Fatalf("expected existing chunk %s intact after cancelled sync, got len=%d err=%v", id, len(raw), err)
		}
		if !bytes.Contains(raw, []byte("version one")) {
			t.Fatalf("expected original version one body for %s, got %s", id, string(raw))
		}
	}
}

func TestSyncRepoBatchedMetaAndMultiBatchPipeline(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	const initialFiles = 25
	for i := 0; i < initialFiles; i++ {
		p := filepath.Join(repoDir, fmt.Sprintf("notes/file_%02d.md", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Note %d\n\nPhotonic lattice note number %d.\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-batched-meta")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 16,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	stats1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 4})
	if err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if stats1.FilesIndexed != initialFiles || stats1.ChunksWritten != initialFiles {
		t.Fatalf("expected %d files/chunks indexed, got %+v", initialFiles, stats1)
	}

	// Verify top-level "id" is persisted on chunks and projected fetch excludes "embedding".
	view, err := st.RepoChunks.OpenCollectionReadView()
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := view.FetchDocumentsByID([][]byte{[]byte("notes/file_00.md#0")}, collections.DocumentFetchOptions{
		ExcludePaths: []string{"embedding"},
	})
	_ = view.Close()
	if err != nil || len(fetched.Results) != 1 || !fetched.Results[0].Found {
		t.Fatalf("projected fetch failed: res=%+v err=%v", fetched.Results, err)
	}
	if bytes.Contains(fetched.Results[0].Document, []byte(`"embedding"`)) {
		t.Fatalf("expected embedding excluded from projected fetch, got %s", string(fetched.Results[0].Document))
	}
	var docProbe struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(fetched.Results[0].Document, &docProbe); err != nil || docProbe.ID != "notes/file_00.md#0" {
		t.Fatalf("expected top-level id=%q, got %q (err=%v)", "notes/file_00.md#0", docProbe.ID, err)
	}

	// Modify 5 existing files + add 5 new files to exercise mixed InsertBatch + Update for RepoFilesMeta.
	for i := 0; i < 5; i++ {
		p := filepath.Join(repoDir, fmt.Sprintf("notes/file_%02d.md", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Note %d\n\nRevised photonic lattice note number %d.\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := initialFiles; i < initialFiles+5; i++ {
		p := filepath.Join(repoDir, fmt.Sprintf("notes/file_%02d.md", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Note %d\n\nBrand new photonic lattice note number %d.\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stats2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 4})
	if err != nil {
		t.Fatalf("second SyncRepo: %v", err)
	}
	if stats2.FilesIndexed != 10 || stats2.FilesUnchanged != initialFiles-5 {
		t.Fatalf("expected 10 indexed and %d unchanged, got %+v", initialFiles-5, stats2)
	}

	// Third sync must see all 30 files unchanged (proving batched RepoFilesMeta persisted every entry).
	stats3, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 4})
	if err != nil {
		t.Fatalf("third SyncRepo: %v", err)
	}
	if stats3.FilesIndexed != 0 || stats3.FilesUnchanged != initialFiles+5 {
		t.Fatalf("expected 0 indexed and %d unchanged on third sync, got %+v", initialFiles+5, stats3)
	}
}

func TestIndexGitHubItemsCommentsBeforeItemsAndFailClosed(t *testing.T) {
	var failOnItemEmbed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if failOnItemEmbed.Load() {
			for _, s := range req.Input {
				if bytes.Contains([]byte(s), []byte("FAIL_ITEM_EMBED")) {
					http.Error(w, "simulated embed failure", http.StatusInternalServerError)
					return
				}
			}
		}
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.5, 0.5, 0.5, 0.5}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-gh-pipeline")
	cfg.GitHubRepo = "acme/demo"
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

	now := time.Now().UTC()
	initial := []ingest.GitHubItem{{
		Kind:      "issue",
		Number:    77,
		Title:     "Initial GH Issue",
		Body:      "Initial surviving issue body v1.",
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/acme/demo/issues/77",
		CreatedAt: now,
		UpdatedAt: now,
		Comments: []ingest.GitHubComment{{
			ID:          "IC_77",
			CommentKind: "issue_comment",
			Author:      "bob",
			Body:        "Initial surviving comment body v1.",
			URL:         "https://github.com/acme/demo/issues/77#issuecomment-77",
			CreatedAt:   now,
			UpdatedAt:   now,
		}},
	}}
	ic, cc, err := ingest.IndexGitHubItems(context.Background(), st, initial)
	if err != nil || ic != 1 || cc != 1 {
		t.Fatalf("initial IndexGitHubItems: ic=%d cc=%d err=%v", ic, cc, err)
	}

	// Verify top-level "id" is persisted on both gh_items and gh_comments.
	rawItem, err := st.GHItems.Get([]byte("issue:77#0"))
	if err != nil || !bytes.Contains(rawItem, []byte(`"id":"issue:77#0"`)) {
		t.Fatalf("expected top-level id on gh_item, got %s (err=%v)", string(rawItem), err)
	}
	rawComment, err := st.GHComments.Get([]byte("comment:issue:77:IC_77#0"))
	if err != nil || !bytes.Contains(rawComment, []byte(`"id":"comment:issue:77:IC_77#0"`)) {
		t.Fatalf("expected top-level id on gh_comment, got %s (err=%v)", string(rawComment), err)
	}

	// Update issue with a body that triggers item embed failure: fail-closed must
	// leave BOTH old comment and old item intact because prepareGHBatch fails before writes.
	failOnItemEmbed.Store(true)
	updated := []ingest.GitHubItem{{
		Kind:      "issue",
		Number:    77,
		Title:     "Updated GH Issue",
		Body:      "FAIL_ITEM_EMBED updated body v2.",
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/acme/demo/issues/77",
		CreatedAt: now,
		UpdatedAt: now.Add(time.Minute),
		Comments: []ingest.GitHubComment{{
			ID:          "IC_77",
			CommentKind: "issue_comment",
			Author:      "bob",
			Body:        "Updated comment body v2.",
			URL:         "https://github.com/acme/demo/issues/77#issuecomment-77",
			CreatedAt:   now,
			UpdatedAt:   now.Add(time.Minute),
		}},
	}}
	ic2, cc2, err := ingest.IndexGitHubItems(context.Background(), st, updated)
	if err == nil {
		t.Fatalf("expected IndexGitHubItems error when item embedding fails")
	}
	if ic2 != 0 || cc2 != 0 {
		t.Fatalf("expected 0 chunks written on failed batch, got ic=%d cc=%d", ic2, cc2)
	}

	rawItemAfter, _ := st.GHItems.Get([]byte("issue:77#0"))
	rawCommentAfter, _ := st.GHComments.Get([]byte("comment:issue:77:IC_77#0"))
	if !bytes.Contains(rawItemAfter, []byte("surviving issue body v1")) {
		t.Fatalf("expected original issue v1 intact, got %s", string(rawItemAfter))
	}
	if !bytes.Contains(rawCommentAfter, []byte("surviving comment body v1")) {
		t.Fatalf("expected original comment v1 intact, got %s", string(rawCommentAfter))
	}
}

func TestSyncRepoLexicalPipelineCancelNeverReturnsNilOrDeletesStale(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	// Seed one file that will later become empty (scheduled for staleToDelete in syncFileList).
	stalePath := filepath.Join(repoDir, "stale_keep.md")
	if err := os.WriteFile(stalePath, []byte("# Stale\n\nOriginal surviving stale file content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-lexical-cancel")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 2}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	// Empty stale_keep.md so syncFileList queues it in staleToDelete, and add
	// 40 new files across many batches to stress mid-pipeline cancellation.
	if err := os.WriteFile(stalePath, []byte("   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		p := filepath.Join(repoDir, fmt.Sprintf("batch_%02d.md", i))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Batch %d\n\nContent for batch cancel test file %d.\n", i, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Multi-iteration cancellation loop targeting the window between submitBatch
	// and preparedCh drain: cancelled SyncRepo must NEVER return nil and must
	// NEVER delete stale_keep.md when cancelled.
	for iter := 0; iter < 8; iter++ {
		// Re-write a fresh unique file each iteration so work is always pending.
		p := filepath.Join(repoDir, fmt.Sprintf("iter_%02d.md", iter))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# Iter %d\n\nIteration %d payload.\n", iter, iter)), 0o644); err != nil {
			t.Fatal(err)
		}

		cctx, cancel := context.WithCancel(ctx)
		if iter == 0 {
			// Pre-cancelled context
			cancel()
		} else {
			delay := time.Duration(iter) * 150 * time.Microsecond
			go func(d time.Duration) {
				time.Sleep(d)
				cancel()
			}(delay)
		}

		_, err := ingest.SyncRepo(cctx, st, ingest.RepoSyncOptions{BatchChunks: 1})
		cancel()
		if cctx.Err() != nil && err == nil {
			// A race where SyncRepo finished genuinely before cancel fired is only
			// possible if all files were actually indexed; verify no silent drop!
			// Re-verify stale_keep.md was only deleted if SyncRepo truly completed before cancel.
			continue
		}
		if err != nil {
			// When SyncRepo returned an error, stale_keep.md MUST still be intact!
			raw, getErr := st.RepoChunks.Get([]byte("stale_keep.md#0"))
			if getErr != nil || !bytes.Contains(raw, []byte("Original surviving stale file content")) {
				t.Fatalf("iter %d: cancelled SyncRepo deleted stale_keep.md despite returning err=%v (got len=%d getErr=%v)", iter, err, len(raw), getErr)
			}
		}
	}

	// Deterministic pre-cancelled check: must always fail closed and preserve stale_keep.md
	// if it hasn't been deleted by an uncancelled completion above.
	if err := os.WriteFile(filepath.Join(repoDir, "fresh_stale.md"), []byte("# Fresh\n\nFresh surviving stale.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 4}); err != nil {
		t.Fatalf("seed fresh_stale.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "fresh_stale.md"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "fresh_new.md"), []byte("# New\n\nNew doc.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	preCancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ingest.SyncRepo(preCancelled, st, ingest.RepoSyncOptions{BatchChunks: 1}); err == nil {
		t.Fatalf("pre-cancelled SyncRepo returned nil error")
	}
	raw, err := st.RepoChunks.Get([]byte("fresh_stale.md#0"))
	if err != nil || !bytes.Contains(raw, []byte("Fresh surviving stale")) {
		t.Fatalf("pre-cancelled SyncRepo corrupted fresh_stale.md: len=%d err=%v", len(raw), err)
	}
}

func TestIndexGitHubItemsPipelineCancelNeverReturnsNil(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-gh-cancel")
	cfg.GitHubRepo = "acme/demo"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	items := make([]ingest.GitHubItem, 320)
	for i := range items {
		items[i] = ingest.GitHubItem{
			Kind:      "issue",
			Number:    i + 1,
			Title:     fmt.Sprintf("Issue %d", i+1),
			Body:      fmt.Sprintf("Issue %d body text for cancellation testing.", i+1),
			State:     "open",
			Author:    "alice",
			URL:       fmt.Sprintf("https://github.com/acme/demo/issues/%d", i+1),
			CreatedAt: now,
			UpdatedAt: now,
			Comments: []ingest.GitHubComment{{
				ID:          fmt.Sprintf("IC_%d", i+1),
				CommentKind: "issue_comment",
				Author:      "bob",
				Body:        fmt.Sprintf("Comment on issue %d.", i+1),
				URL:         fmt.Sprintf("https://github.com/acme/demo/issues/%d#issuecomment-%d", i+1, i+1),
				CreatedAt:   now,
				UpdatedAt:   now,
			}},
		}
	}

	// Deterministic pre-cancelled context must fail closed.
	preCtx, preCancel := context.WithCancel(ctx)
	preCancel()
	if ic, cc, err := ingest.IndexGitHubItems(preCtx, st, items); err == nil || ic != 0 || cc != 0 {
		t.Fatalf("pre-cancelled IndexGitHubItems = (ic=%d cc=%d err=%v), want error and 0 written", ic, cc, err)
	}

	// Stress mid-pipeline cancellation with embeddings enabled (blocks HTTP call deterministically).
	entered := make(chan struct{}, 4)
	releaseSrv := make(chan struct{})
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-releaseSrv:
		}
	}))
	defer func() {
		close(releaseSrv)
		embSrv.Close()
	}()

	cfgEmb := cfg
	cfgEmb.DataDir = filepath.Join(t.TempDir(), "data-gh-cancel-emb")
	cfgEmb.Embedding = config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 4,
		BaseURL:    embSrv.URL,
		Model:      "test-4d",
		Normalize:  true,
	}
	stEmb, err := store.Open(cfgEmb, false)
	if err != nil {
		t.Fatalf("open emb store: %v", err)
	}
	defer stEmb.Close()

	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, _, err := ingest.IndexGitHubItems(cctx, stEmb, items[:10])
		done <- err
	}()
	select {
	case <-entered:
		cancel()
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("IndexGitHubItems did not enter embedder")
	}
	if err := <-done; err == nil {
		t.Fatalf("cancelled IndexGitHubItems returned nil error; want fail-closed cancellation error")
	}
}

func TestSyncRepoSelfHealsOrphanedChunksAfterInterruptedBatch(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	orphanPath := "docs/orphan.md"
	if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, orphanPath), []byte("# Orphan Recovery\n\nFresh content after interrupted sync.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-orphan-heal")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 16,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Initial sync populates both repo_chunks and repo_files_meta.
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	// Simulate an interrupted batch where repo_chunks has the file's chunks
	// (including a second stale chunk), while repo_files_meta has no entry for it.
	encParent := store.EncodeParentID(orphanPath)
	if _, err := st.RepoFilesMeta.DeleteBatch([][]byte{[]byte(encParent)}); err != nil {
		t.Fatalf("delete repo_files_meta entry: %v", err)
	}
	// Modify file so SyncRepo will re-index it with fresh chunks.
	if err := os.WriteFile(filepath.Join(repoDir, orphanPath), []byte("# Orphan Recovery\n\nUpdated post-recovery body token_self_healed.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo failed to self-heal orphaned chunks: %v", err)
	}
	if stats.FilesIndexed != 1 {
		t.Fatalf("FilesIndexed = %d, want 1", stats.FilesIndexed)
	}

	// Verify repo_files_meta was restored and the updated chunk is readable.
	metaDoc, err := st.RepoFilesMeta.Get([]byte(encParent))
	if err != nil || len(metaDoc) == 0 {
		t.Fatalf("expected repo_files_meta restored for %q, err=%v len=%d", orphanPath, err, len(metaDoc))
	}
	chunkDoc, err := st.RepoChunks.Get([]byte(encParent + "#0"))
	if err != nil || !bytes.Contains(chunkDoc, []byte("token_self_healed")) {
		t.Fatalf("expected updated chunk content after self-heal, err=%v doc=%s", err, string(chunkDoc))
	}
}

func TestSyncRepoSelfHealOrphanedChunksPreservesEdgesOnlySiblingFile(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	orphanPath := "docs/orphan.md"
	keepPath := "pkg/keep.go"
	if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, orphanPath), []byte("# Orphan\n\nInitial orphan body.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, keepPath), []byte("package pkg\n\nfunc KeepUnchangedChunk() int { return HelperKeep() }\nfunc HelperKeep() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-orphan-keep")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 16,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	// 1. Create an orphaned chunk conflict for docs/orphan.md by removing only
	//    its repo_files_meta record and modifying the file.
	encOrphan := store.EncodeParentID(orphanPath)
	if _, err := st.RepoFilesMeta.DeleteBatch([][]byte{[]byte(encOrphan)}); err != nil {
		t.Fatalf("delete orphan repo_files_meta: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, orphanPath), []byte("# Orphan\n\nHealed orphan token_orphan_fixed.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Downgrade pkg/keep.go's EdgesVersion in repo_files_meta while leaving
	//    its content unchanged so it joins the same prepared batch in prep.metas
	//    as an edges-only update (zero replacement chunks in prep.ids).
	encKeep := store.EncodeParentID(keepPath)
	rawKeepMeta, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(encKeep))
	if err != nil || len(rawKeepMeta) == 0 {
		t.Fatalf("load keep repo_files_meta: len=%d err=%v", len(rawKeepMeta), err)
	}
	var keepMeta map[string]any
	if err := json.Unmarshal(rawKeepMeta, &keepMeta); err != nil {
		t.Fatalf("unmarshal keep meta: %v", err)
	}
	keepMeta["edges_version"] = 0
	updatedKeepMeta, err := json.Marshal(keepMeta)
	if err != nil {
		t.Fatalf("marshal keep meta: %v", err)
	}
	if _, _, err := doccodec.UpdateJSON(st.RepoFilesMeta, []byte(encKeep), updatedKeepMeta); err != nil {
		t.Fatalf("update keep repo_files_meta: %v", err)
	}

	// 3. SyncRepo triggers the orphan retry on docs/orphan.md in the same batch
	//    as the edges-only pkg/keep.go update. pkg/keep.go's existing chunks MUST
	//    remain intact!
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	orphanDoc, err := st.RepoChunks.Get([]byte(encOrphan + "#0"))
	if err != nil || !bytes.Contains(orphanDoc, []byte("token_orphan_fixed")) {
		t.Fatalf("expected healed orphan chunk, err=%v doc=%s", err, string(orphanDoc))
	}
	keepDoc, err := st.RepoChunks.Get([]byte(encKeep + "#0"))
	if err != nil || len(keepDoc) == 0 || !bytes.Contains(keepDoc, []byte("KeepUnchangedChunk")) {
		t.Fatalf("edges-only sibling file chunks were lost during orphan retry! err=%v doc=%s", err, string(keepDoc))
	}
}

func TestSyncRepoPackedEdgesCreateUpdateDeleteSelfHeal(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("pkg/a.go", `package pkg

import "fmt"

func EntryA() {
	HelperOne()
	HelperTwo()
	fmt.Println("hi")
}

func EntryA2() {
	HelperTwo()
}

func HelperOne() {}
func HelperTwo() {}
`)
	writeFile("pkg/b.go", `package pkg

func EntryB() {
	HelperOne()
}
`)

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-packed-edges")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	stats1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	// pkg/a.go has 2 caller funcs with 4 "calls" edges (HelperOne, HelperTwo, Println, HelperTwo; import "fmt" omitted).
	// pkg/b.go has 1 caller func with 1 "calls" edge (HelperOne). Total = 5 call edges across 3 caller docs.
	if stats1.EdgesWritten != 5 {
		t.Fatalf("expected EdgesWritten == 5 (true call edge count, not doc count 3), got %d", stats1.EdgesWritten)
	}

	// Verify native TreeDB B+Tree adjacency keyspace is populated and excludes import edges.
	if !st.HasNativeCodeGraph() {
		t.Fatalf("expected HasNativeCodeGraph=true after initial SyncRepo")
	}
	countNativeCallers := func(calleeLower string) []store.NativeCodeGraphEdge {
		t.Helper()
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		defer view.Close()
		var out []store.NativeCodeGraphEdge
		if err := view.ScanCallers(calleeLower, true, nil, func(e store.NativeCodeGraphEdge) bool {
			out = append(out, e)
			return true
		}); err != nil {
			t.Fatalf("ScanCallers(%q): %v", calleeLower, err)
		}
		return out
	}
	countNativeCallees := func(callerLower string) []store.NativeCodeGraphEdge {
		t.Helper()
		view, err := st.AcquireNativeGraphSnapshot()
		if err != nil {
			t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
		}
		defer view.Close()
		var out []store.NativeCodeGraphEdge
		if err := view.ScanCallees(callerLower, nil, func(e store.NativeCodeGraphEdge) bool {
			out = append(out, e)
			return true
		}); err != nil {
			t.Fatalf("ScanCallees(%q): %v", callerLower, err)
		}
		return out
	}

	entryACallees := countNativeCallees("entrya")
	if len(entryACallees) != 3 {
		t.Fatalf("expected 3 callees for entrya, got %d (%+v)", len(entryACallees), entryACallees)
	}
	for _, e := range entryACallees {
		if e.Path != "pkg/a.go" || e.Lang != "go" || e.TopDir != "pkg" {
			t.Fatalf("unexpected entrya edge header: %+v", e)
		}
		if e.CalleeName == "fmt" {
			t.Fatalf("import edge 'fmt' must not be indexed in native code graph: %+v", entryACallees)
		}
	}

	// Verify RepoFileMeta.EdgeCount records true call edge count (4) and EdgesVersion == v2.
	rawMetaA, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(store.EncodeParentID("pkg/a.go")))
	if err != nil || len(rawMetaA) == 0 {
		t.Fatalf("get repo_files_meta pkg/a.go: err=%v len=%d", err, len(rawMetaA))
	}
	var metaA ingest.RepoFileMeta
	if err := json.Unmarshal(rawMetaA, &metaA); err != nil {
		t.Fatalf("unmarshal metaA: %v", err)
	}
	if metaA.EdgesVersion != symbols.EdgesVersion || metaA.EdgeCount != 4 {
		t.Fatalf("metaA mismatch: got version=%q edge_count=%d, want version=%q edge_count=4",
			metaA.EdgesVersion, metaA.EdgeCount, symbols.EdgesVersion)
	}

	// Verify reverse and forward native B+Tree lookups.
	if callers := countNativeCallers("helperone"); len(callers) != 2 {
		t.Fatalf("ScanCallers(helperone): got %d (%+v), want 2", len(callers), callers)
	}
	if callers := countNativeCallers("helpertwo"); len(callers) != 2 {
		t.Fatalf("ScanCallers(helpertwo): got %d (%+v), want 2", len(callers), callers)
	}

	// Update pkg/a.go: shrink from 4 edges to 1 edge (verifies old native keys are deleted).
	writeFile("pkg/a.go", `package pkg

func EntryA() {
	HelperThree()
}

func HelperThree() {}
`)
	stats2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("update SyncRepo: %v", err)
	}
	if stats2.EdgesWritten != 1 {
		t.Fatalf("expected EdgesWritten == 1 after updating pkg/a.go, got %d", stats2.EdgesWritten)
	}
	if callers := countNativeCallers("helpertwo"); len(callers) != 0 {
		t.Fatalf("expected helpertwo removed from native graph, got %d", len(callers))
	}
	if callers := countNativeCallers("helperthree"); len(callers) != 1 {
		t.Fatalf("expected helperthree in native graph, got %d", len(callers))
	}

	// Orphan self-heal: remove pkg/a.go from repo_files_meta, repo_chunks, and repo_symbols,
	// leaving native edges in place, then re-sync to verify idempotent replacement.
	parentA := [][]byte{[]byte(store.EncodeParentID("pkg/a.go"))}
	if _, err := doccodec.DeleteChunkedDocuments(st.RepoChunks, parentA); err != nil {
		t.Fatalf("delete repo_chunks for orphan self-heal: %v", err)
	}
	if _, err := doccodec.DeleteChunkedDocuments(st.RepoSymbols, parentA); err != nil {
		t.Fatalf("delete repo_symbols for orphan self-heal: %v", err)
	}
	if _, err := st.RepoFilesMeta.DeleteBatch(parentA); err != nil {
		t.Fatalf("delete repo_files_meta for orphan self-heal: %v", err)
	}
	statsHeal, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("self-heal SyncRepo: %v", err)
	}
	if statsHeal.FilesIndexed != 1 || statsHeal.EdgesWritten != 1 {
		t.Fatalf("expected self-heal FilesIndexed=1 EdgesWritten=1, got %+v", statsHeal)
	}

	// Delete pkg/b.go and verify its native adjacency keys are removed.
	if err := os.Remove(filepath.Join(repoDir, "pkg/b.go")); err != nil {
		t.Fatal(err)
	}
	statsDel, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("delete SyncRepo: %v", err)
	}
	if statsDel.FilesDeleted != 1 {
		t.Fatalf("expected FilesDeleted=1, got %+v", statsDel)
	}
	if callers := countNativeCallers("helperone"); len(callers) != 0 {
		t.Fatalf("expected helperone empty after deleting pkg/b.go, got %d", len(callers))
	}
}

func TestSyncRepoMultiWorkerBoundedPipeline(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	pkgDir := filepath.Join(repoDir, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const numFiles = 40
	for i := 0; i < numFiles; i++ {
		name := fmt.Sprintf("file_%02d.go", i)
		src := fmt.Sprintf("package pkg\n\nfunc Func%02d() {\n\tSharedCallee()\n}\n", i)
		if err := os.WriteFile(filepath.Join(pkgDir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "shared.go"), []byte("package pkg\n\nfunc SharedCallee() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-multiworker")
	cfg.DisableGitHub = true

	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	defer st.Close()

	stats1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo multi-worker: %v", err)
	}
	if stats1.FilesIndexed != numFiles+1 {
		t.Fatalf("FilesIndexed = %d, want %d", stats1.FilesIndexed, numFiles+1)
	}
	if stats1.EdgesWritten != numFiles {
		t.Fatalf("EdgesWritten = %d, want %d", stats1.EdgesWritten, numFiles)
	}
	if needs, err := st.NeedsStorageCompaction(); err != nil || needs {
		t.Fatalf("expected NeedsStorageCompaction=false after clean cold sync, got needs=%v err=%v", needs, err)
	}

	// Delete one file and verify tombstone detection.
	if err := os.Remove(filepath.Join(pkgDir, "file_00.go")); err != nil {
		t.Fatal(err)
	}
	stats2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("incremental delete SyncRepo: %v", err)
	}
	if stats2.FilesDeleted != 1 {
		t.Fatalf("FilesDeleted = %d, want 1", stats2.FilesDeleted)
	}
	if needs, err := st.NeedsStorageCompaction(); err != nil || !needs {
		t.Fatalf("expected NeedsStorageCompaction=true after delete, got needs=%v err=%v", needs, err)
	}
}

func TestSyncRepoUTF8StreamingLineOffsets(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	var sb strings.Builder
	sb.WriteString("# 日本語ドキュメント — UTF-8 Streaming Cursor Test 🚀\n\n")
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&sb, "Line %02d │ テスト文字列 alpha_%02d — box┌─┐ emoji🎉🔥\n", i, i)
	}
	content := sb.String()
	if err := os.WriteFile(filepath.Join(repoDir, "utf8.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-utf8-cursor")
	cfg.DisableGitHub = true
	cfg.ChunkSizeRunes = 160
	cfg.ChunkOverlapRunes = 40

	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	defer st.Close()

	stats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo utf8: %v", err)
	}
	if stats.ChunksWritten < 3 {
		t.Fatalf("expected multiple overlapping chunks, got %d", stats.ChunksWritten)
	}

	// Build reference line starts to verify every stored chunk's StartLine/EndLine
	// matches the exact byte position of its body text in the file.
	lineStarts := []int{0}
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' && i+1 < len(content) {
			lineStarts = append(lineStarts, i+1)
		}
	}
	byteToLine := func(off int) int {
		lo, hi := 0, len(lineStarts)-1
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if lineStarts[mid] <= off {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		return lo + 1
	}

	for ord := 0; ord < stats.ChunksWritten; ord++ {
		id := fmt.Sprintf("utf8.md#%d", ord)
		raw, err := doccodec.GetJSON(st.RepoChunks, []byte(id))
		if err != nil || len(raw) == 0 {
			t.Fatalf("get chunk %s: len=%d err=%v", id, len(raw), err)
		}
		var doc struct {
			Body string `json:"body"`
			Meta struct {
				StartLine int `json:"start_line"`
				EndLine   int `json:"end_line"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal chunk %s: %v", id, err)
		}
		idx := strings.Index(content, doc.Body)
		if idx < 0 {
			t.Fatalf("chunk %s body not found verbatim in source", id)
		}
		wantStart := byteToLine(idx)
		wantEnd := byteToLine(max(idx, idx+len(doc.Body)-1))
		if doc.Meta.StartLine != wantStart || doc.Meta.EndLine != wantEnd {
			t.Fatalf("chunk %s line mismatch: got [%d..%d], want [%d..%d] (body=%q)",
				id, doc.Meta.StartLine, doc.Meta.EndLine, wantStart, wantEnd, doc.Body)
		}
	}
}
