package daemon

import (
	"context"
	"testing"
	"time"
)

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
