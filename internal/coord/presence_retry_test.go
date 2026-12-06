package coord

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections"
)

func TestIsRetriableRootPublishErrIncludesConcurrentMutation(t *testing.T) {
	if !isRetriableRootPublishErr(collections.ErrConcurrentMutation) {
		t.Fatal("expected collections.ErrConcurrentMutation to be retriable")
	}
	wrapped := fmt.Errorf("coord: upsert presence: %w: buffered root base mismatch for collection=%q root=%q",
		collections.ErrConcurrentMutation, "agent_presence", "agent_presence/primary")
	if !isRetriableRootPublishErr(wrapped) {
		t.Fatalf("expected wrapped ErrConcurrentMutation to be retriable: %v", wrapped)
	}
	if !isRetriableRootPublishErr(errors.New(`collections: buffered root base mismatch for collection="agent_presence"`)) {
		t.Fatal("expected buffered root base mismatch string error to be retriable")
	}
	if isRetriableRootPublishErr(errors.New("unrelated permanent error")) {
		t.Fatal("unexpected retriable classification for permanent error")
	}
}

func TestTouchPresenceConcurrentFlushNoTransientFailure(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	ctx := context.Background()
	const workers = 6
	const iters = 25
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			agentID := fmt.Sprintf("agent-concurrent-%d", w)
			for i := 0; i < iters; i++ {
				if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
					AgentID:   agentID,
					SessionID: fmt.Sprintf("sess-%d", w),
					Repo:      "snissn/gomap",
					TaskRef:   fmt.Sprintf("task-%d-%d", w, i),
				}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d TouchPresence: %w", w, i, err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestTouchPresenceWithExclusiveWriteLockerNoTransientFailure(t *testing.T) {
	svc, closeDB := openTestCoord(t)
	defer closeDB()
	defer svc.Close()

	var fence sync.RWMutex
	svc.SetWriteFence(&fence)
	svc.SetExclusiveWriteLocker(func() func() {
		fence.Lock()
		return fence.Unlock
	})

	ctx := context.Background()
	const workers = 8
	const iters = 30
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			agentID := fmt.Sprintf("agent-excl-%d", w)
			for i := 0; i < iters; i++ {
				if _, err := svc.TouchPresence(ctx, TouchPresenceInput{
					AgentID:   agentID,
					SessionID: fmt.Sprintf("sess-excl-%d", w),
					Repo:      "snissn/treedb-repo-mcp",
					TaskRef:   fmt.Sprintf("task-excl-%d-%d", w, i),
					Summary:   fmt.Sprintf("presence update %d", i),
				}); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d TouchPresence: %w", w, i, err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
