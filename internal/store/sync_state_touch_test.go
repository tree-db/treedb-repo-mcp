package store_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestStore_TouchSyncStateAvoidsDiskWritesAndPreservesLastPersistedAt(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "db")
	cfg := config.Config{DataDir: dataDir}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	t0 := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	rec0 := store.SyncStateRecord{
		GitHubRepo:  "snissn/gomap",
		IssuesCount: 42,
		PRsCount:    10,
		LastIssueAt: t0.Add(-time.Hour),
		LastPRAt:    t0.Add(-2 * time.Hour),
		SyncedAt:    t0,
	}
	if err := st.PutSyncState("github", rec0); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	if got := st.LastPersistedSyncStateAt("github"); !got.Equal(t0) {
		t.Fatalf("LastPersistedSyncStateAt=%v want %v", got, t0)
	}

	// TouchSyncState updates the in-memory cache without changing LastPersistedSyncStateAt.
	t1 := t0.Add(5 * time.Minute)
	rec1 := rec0
	rec1.SyncedAt = t1
	if !store.SyncStateEqualExceptSyncedAt(rec0, rec1) {
		t.Fatalf("expected SyncStateEqualExceptSyncedAt == true when only SyncedAt differs")
	}
	recInv := rec0
	recInv.BaseInvalidated = true
	if store.SyncStateEqualExceptSyncedAt(rec0, recInv) {
		t.Fatalf("expected SyncStateEqualExceptSyncedAt == false when BaseInvalidated differs")
	}
	st.TouchSyncState("github", rec1)

	gotMem, ok, err := st.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState after TouchSyncState: ok=%v err=%v", ok, err)
	}
	if !gotMem.SyncedAt.Equal(t1) {
		t.Fatalf("in-memory SyncedAt=%v want %v", gotMem.SyncedAt, t1)
	}
	if got := st.LastPersistedSyncStateAt("github"); !got.Equal(t0) {
		t.Fatalf("LastPersistedSyncStateAt changed after TouchSyncState: got %v want %v", got, t0)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening must still see t0 on disk, proving TouchSyncState performed zero disk writes.
	st2, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen store.Open: %v", err)
	}
	defer st2.Close()

	gotDisk, ok, err := st2.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("reopened GetSyncState: ok=%v err=%v", ok, err)
	}
	if !gotDisk.SyncedAt.Equal(t0) {
		t.Fatalf("reopened disk SyncedAt=%v want %v (TouchSyncState should not write to disk)", gotDisk.SyncedAt, t0)
	}
	if got := st2.LastPersistedSyncStateAt("github"); !got.Equal(t0) {
		t.Fatalf("reopened LastPersistedSyncStateAt=%v want %v", got, t0)
	}
	dirty := false
	if err := st2.PutSyncState("repo", store.SyncStateRecord{
		GitHubRepo:       "snissn/gomap",
		HeadSHA:          "abcdef0123456789abcdef0123456789abcdef01",
		WorkingTreeClean: &dirty,
		BaseInvalidated:  true,
		SyncedAt:         t1,
	}); err != nil {
		t.Fatalf("PutSyncState(repo): %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}
	st3, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen st3: %v", err)
	}
	defer st3.Close()
	gotRepo, ok, err := st3.GetSyncState("repo")
	if err != nil || !ok || !gotRepo.BaseInvalidated || gotRepo.WorkingTreeClean == nil || *gotRepo.WorkingTreeClean {
		t.Fatalf("expected BaseInvalidated=true WorkingTreeClean=false after reopen, got ok=%v err=%v rec=%+v", ok, err, gotRepo)
	}
}
