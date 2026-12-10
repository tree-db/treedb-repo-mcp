package daemon

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func newMaintainTestDaemon(t *testing.T, sem chan struct{}) *Daemon {
	t.Helper()
	cfg := config.Config{
		DataDir:       filepath.Join(t.TempDir(), "db"),
		RepoDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	d, err := New(st, Options{
		MaintainSem: sem,
		Logf:        t.Logf,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	return d
}

func TestRunMaintenance_DoesNotStarveOtherReposWhenSyncMuBusy(t *testing.T) {
	ctx := context.Background()
	sem := make(chan struct{}, 1)

	repoA := newMaintainTestDaemon(t, sem)
	repoB := newMaintainTestDaemon(t, sem)

	var aCalls, bCalls atomic.Int32
	repoA.maintainFn = func(ctx context.Context, st *store.Store, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
		aCalls.Add(1)
		return collections.TextIndexMaintenanceManagerStats{}, nil
	}
	repoB.maintainFn = func(ctx context.Context, st *store.Store, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
		bCalls.Add(1)
		return collections.TextIndexMaintenanceManagerStats{}, nil
	}

	repoA.MarkDirtyWrites()
	repoB.MarkDirtyWrites()

	// Hold Repo A's syncMu to simulate a long sync or GPU embedding backfill.
	repoA.syncMu.Lock()
	aUnlocked := false
	defer func() {
		if !aUnlocked {
			repoA.syncMu.Unlock()
		}
	}()

	// Repo A's periodic runMaintenance must skip promptly without holding maintainSem.
	aDone := make(chan struct{})
	go func() {
		defer close(aDone)
		repoA.runMaintenance(ctx)
	}()
	select {
	case <-aDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Repo A runMaintenance blocked while its syncMu was held")
	}
	if got := aCalls.Load(); got != 0 {
		t.Fatalf("expected 0 maintain calls for busy Repo A, got %d", got)
	}

	// Repo B must be able to run maintenance to completion promptly using the shared sem.
	bDone := make(chan struct{})
	go func() {
		defer close(bDone)
		repoB.runMaintenance(ctx)
	}()
	select {
	case <-bDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Repo B runMaintenance starved by Repo A's busy syncMu")
	}
	if got := bCalls.Load(); got != 1 {
		t.Fatalf("expected 1 maintain call for Repo B, got %d", got)
	}
	repoB.stateMu.Lock()
	bDirty := repoB.dirtyWrites
	bMaintained := !repoB.lastMaintain.IsZero()
	repoB.stateMu.Unlock()
	if bDirty || !bMaintained {
		t.Fatalf("expected Repo B maintenance state updated (dirty=%v maintained=%v)", bDirty, bMaintained)
	}

	// Once Repo A's syncMu is released, its next maintenance tick must succeed.
	repoA.syncMu.Unlock()
	aUnlocked = true
	repoA.runMaintenance(ctx)
	if got := aCalls.Load(); got != 1 {
		t.Fatalf("expected 1 maintain call for Repo A after syncMu unlock, got %d", got)
	}
}

func TestAcquireMaintainSlotAndSyncMu_BlockingModeDoesNotHoldSemWhileWaiting(t *testing.T) {
	sem := make(chan struct{}, 1)
	repoA := &Daemon{maintainSem: sem}
	repoB := &Daemon{maintainSem: sem}

	// Hold Repo A's syncMu so blocking acquisition must wait.
	repoA.syncMu.Lock()
	aUnlocked := false
	defer func() {
		if !aUnlocked {
			repoA.syncMu.Unlock()
		}
	}()

	type result struct {
		release func()
		ok      bool
	}
	resCh := make(chan result, 1)
	go func() {
		rel, ok := repoA.acquireMaintainSlotAndSyncMu(context.Background(), false)
		resCh <- result{release: rel, ok: ok}
	}()

	// Repeatedly acquire & release maintainSem on Repo B across multiple retry intervals
	// to prove Repo A does not hold maintainSem while waiting on its own syncMu.
	for i := 0; i < 4; i++ {
		tryCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		relB, ok := repoB.acquireMaintainSlot(tryCtx)
		cancel()
		if !ok {
			t.Fatalf("iteration %d: Repo B failed to acquire maintainSem while Repo A waited on syncMu", i)
		}
		relB()
		time.Sleep(maintainSyncRetryInterval)
	}

	// Repo A must still be waiting while syncMu is held.
	select {
	case res := <-resCh:
		if res.ok && res.release != nil {
			res.release()
		}
		t.Fatalf("Repo A returned early while syncMu was still held (ok=%v)", res.ok)
	default:
	}

	// Unlock Repo A's syncMu; Repo A must now acquire both locks cleanly.
	repoA.syncMu.Unlock()
	aUnlocked = true

	var res result
	select {
	case res = <-resCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Repo A did not acquire maintainSem+syncMu promptly after syncMu unlock")
	}
	if !res.ok || res.release == nil {
		t.Fatalf("expected Repo A acquireMaintainSlotAndSyncMu to succeed, got ok=%v", res.ok)
	}

	// Verify both syncMu and maintainSem are held before release.
	if repoA.syncMu.TryLock() {
		repoA.syncMu.Unlock()
		t.Fatalf("expected Repo A syncMu to be held")
	}
	if len(sem) != 1 {
		t.Fatalf("expected maintainSem to be held (len=1), got len=%d", len(sem))
	}

	// Release and verify both locks are freed.
	res.release()
	if len(sem) != 0 {
		t.Fatalf("expected maintainSem to be released (len=0), got len=%d", len(sem))
	}
	if !repoA.syncMu.TryLock() {
		t.Fatalf("expected Repo A syncMu to be released")
	}
	repoA.syncMu.Unlock()

	// Verify context cancellation while waiting returns false promptly without leaking maintainSem.
	repoA.syncMu.Lock()
	defer repoA.syncMu.Unlock()

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelCh := make(chan bool, 1)
	go func() {
		rel, ok := repoA.acquireMaintainSlotAndSyncMu(cancelCtx, false)
		if ok && rel != nil {
			rel()
		}
		cancelCh <- ok
	}()
	time.Sleep(maintainSyncRetryInterval)
	cancel()

	select {
	case ok := <-cancelCh:
		if ok {
			t.Fatalf("expected canceled acquireMaintainSlotAndSyncMu to return false")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("canceled acquireMaintainSlotAndSyncMu did not return promptly")
	}
	if len(sem) != 0 {
		t.Fatalf("expected maintainSem to remain empty after cancellation, got len=%d", len(sem))
	}
}
