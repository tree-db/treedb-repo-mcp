package store_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestPreparePortableSnapshotCheckpointsCommandWALDurable(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := config.Config{
		DataDir:           dataDir,
		GitHubRepo:        "acme/checkpoint-demo",
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open RW: %v", err)
	}

	doc := `{"path":"pkg/waveguide.go","title":"waveguide.go","heading":"Solver","body":"func PortableCheckpointSentinel(x int) int { return x + 42 }","chunk_parent":"pkg/waveguide.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":".go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("chunk-1")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "acme/checkpoint-demo",
		HeadSHA:       "abcdef0123456789abcdef0123456789abcdef01",
		FilesIndexed:  1,
		ChunksIndexed: 1,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}

	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}

	// Simulate WAL exclusion (as performed by releasepack) and verify all committed
	// state survived checkpointing into durable index.db + vlog files.
	if err := os.RemoveAll(filepath.Join(cfg.DBDir(), "wal")); err != nil {
		t.Fatalf("remove wal dir: %v", err)
	}
	_ = os.Remove(filepath.Join(cfg.DBDir(), "LOCK"))
	_ = os.Remove(filepath.Join(cfg.DBDir(), "INIT.LOCK"))

	ro, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("store.Open RO after WAL removal: %v", err)
	}
	defer ro.Close()

	// Closed/read-only rejection checks.
	if err := ro.Checkpoint(); err == nil {
		t.Fatalf("expected Checkpoint on read-only store to fail")
	}
	if err := ro.PreparePortableSnapshot(ctx); err == nil {
		t.Fatalf("expected PreparePortableSnapshot on read-only store to fail")
	}

	rec, ok, err := ro.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState RO: ok=%v err=%v", ok, err)
	}
	if rec.HeadSHA != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("HeadSHA = %q, want abcdef0123456789abcdef0123456789abcdef01", rec.HeadSHA)
	}

	eng := search.NewEngine(ro)
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "PortableCheckpointSentinel",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode RO: %v", err)
	}
	if len(resp.Hits) == 0 {
		t.Fatalf("expected lexical search hit after WAL removal, got 0 hits")
	}

	if err := ro.Close(); err != nil {
		t.Fatalf("Close RO: %v", err)
	}
	if err := ro.Checkpoint(); err == nil {
		t.Fatalf("expected Checkpoint on closed store to fail")
	}
	if err := ro.PreparePortableSnapshot(ctx); err == nil {
		t.Fatalf("expected PreparePortableSnapshot on closed store to fail")
	}
}

func TestPreparePortableSnapshotNoWALFastAndClosedRejection(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data-nowal")
	cfg := config.Config{
		DataDir:           dataDir,
		GitHubRepo:        "acme/nowal-demo",
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileNoWALFast,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open RW: %v", err)
	}
	doc := `{"path":"main.go","title":"main.go","heading":"main","body":"func NoWALFastSentinel() {}","chunk_parent":"main.go","meta":{"top_dir":".","sub_dir":".","ext":".go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("chunk-1")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot no_wal_fast: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}
	if err := st.Checkpoint(); err == nil {
		t.Fatalf("expected Checkpoint on closed RW store to fail")
	}
	if err := st.PreparePortableSnapshot(ctx); err == nil {
		t.Fatalf("expected PreparePortableSnapshot on closed RW store to fail")
	}

	// Uninitialized zero-value Store must also fail closed.
	var uninit store.Store
	if err := uninit.Checkpoint(); err == nil {
		t.Fatalf("expected Checkpoint on uninitialized store to fail")
	}
	if err := uninit.PreparePortableSnapshot(ctx); err == nil {
		t.Fatalf("expected PreparePortableSnapshot on uninitialized store to fail")
	}
}
