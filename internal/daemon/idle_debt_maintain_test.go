package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestDaemon_RunMaintenance_CompactsIdleRepoOnStorageDebt(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "db")
	cfg := config.Config{
		DataDir:       dataDir,
		RepoDir:       t.TempDir(),
		DisableGitHub: true,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Generate > 1 MiB reclaimable churn in sync_state without setting dirtyWrites.
	// Checkpoint counts needed to exceed idleDebtBloatMinBytes vary slightly by
	// page/compression layout, so loop up to a bounded cap until the threshold is crossed.
	baseTime := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	var before store.StorageHygieneSnapshot
	for i := 0; i < 2000; i++ {
		if err := st.PutSyncState("github", store.SyncStateRecord{
			GitHubRepo:             "snissn/idle-repo",
			IssuesCount:            i,
			SyncedAt:               baseTime.Add(time.Duration(i) * time.Minute),
			BotConfigFingerprint:   fmt.Sprintf("fp-%04d", i),
			ChunkConfigFingerprint: "chunk-fp",
		}); err != nil {
			t.Fatalf("PutSyncState(%d): %v", i, err)
		}
		if (i+1)%20 == 0 {
			if err := st.Checkpoint(); err != nil {
				t.Fatalf("Checkpoint(%d): %v", i, err)
			}
			before = st.InspectStorageHygiene(ctx)
			if before.CompactReclaimableBytes >= idleDebtBloatMinBytes {
				break
			}
		}
	}
	if before.CompactReclaimableBytes < idleDebtBloatMinBytes {
		if err := st.Checkpoint(); err != nil {
			t.Fatalf("final Checkpoint: %v", err)
		}
		before = st.InspectStorageHygiene(ctx)
	}
	if before.CompactReclaimableBytes < idleDebtBloatMinBytes {
		t.Fatalf("expected >= %d bytes reclaimable debt before idle maintenance, got %d", idleDebtBloatMinBytes, before.CompactReclaimableBytes)
	}

	d, err := New(st, Options{})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	d.idleDebtCheckInterval = time.Hour
	d.idleDebtMinBytes = 1 << 20
	// Explicitly keep dirtyWrites == false (simulating an idle repo).
	d.stateMu.Lock()
	d.dirtyWrites = false
	d.stateMu.Unlock()

	d.runMaintenance(ctx)

	d.stateMu.Lock()
	maintained := !d.lastMaintain.IsZero()
	d.stateMu.Unlock()
	if !maintained {
		t.Fatalf("expected idle runMaintenance to compact repo with %d bytes debt (ratio=%.2fx)", before.CompactReclaimableBytes, float64(before.TotalBytes)/float64(max(1, before.TotalBytes-before.CompactReclaimableBytes)))
	}

	after := st.InspectStorageHygiene(ctx)
	if after.CompactReclaimableBytes >= before.CompactReclaimableBytes {
		t.Fatalf("expected idle maintenance to reduce reclaimable debt: before=%d after=%d", before.CompactReclaimableBytes, after.CompactReclaimableBytes)
	}

	// Second call within idleDebtCheckInterval must be throttled (no-op).
	d.stateMu.Lock()
	prevMaintain := d.lastMaintain
	d.stateMu.Unlock()
	d.runMaintenance(ctx)
	d.stateMu.Lock()
	if !d.lastMaintain.Equal(prevMaintain) {
		d.stateMu.Unlock()
		t.Fatalf("expected second idle runMaintenance within interval to be throttled")
	}
	d.stateMu.Unlock()
}
