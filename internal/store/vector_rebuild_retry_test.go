package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestIsRetryableVectorIndexRebuildError(t *testing.T) {
	manifestProgressErr := errors.New(`collections: concurrent schema modification detected for "agent_memories" [stage=root_descriptor_system_delta diff=manifest_progress]`)
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "ErrConcurrentMutation",
			err:  collections.ErrConcurrentMutation,
			want: true,
		},
		{
			name: "wrapped ErrConcurrentMutation",
			err:  fmt.Errorf("rebuild: %w", collections.ErrConcurrentMutation),
			want: true,
		},
		{
			name: "manifest progress concurrent schema modification",
			err:  manifestProgressErr,
			want: true,
		},
		{
			name: "real schema diff indexes blocks retry",
			err:  errors.New(`collections: concurrent schema modification detected for "agent_memories" [stage=root_descriptor_system_delta diff=indexes]`),
			want: false,
		},
		{
			name: "real schema diff vector_indexes blocks retry",
			err:  errors.New(`collections: concurrent schema modification detected for "agent_memories" [stage=root_descriptor_system_delta diff=vector_indexes]`),
			want: false,
		},
		{
			name: "plain schema modification without manifest_progress blocks retry",
			err:  errors.New(`collections: concurrent schema modification detected for "agent_memories"`),
			want: false,
		},
		{
			name: "ErrCommitAmbiguous blocks retry",
			err:  errors.Join(manifestProgressErr, collections.ErrCommitAmbiguous),
			want: false,
		},
		{
			name: "ErrClosed blocks retry",
			err:  errors.Join(collections.ErrConcurrentMutation, backenddb.ErrClosed),
			want: false,
		},
		{
			name: "ErrReadOnly blocks retry",
			err:  errors.Join(manifestProgressErr, backenddb.ErrReadOnly),
			want: false,
		},
		{
			name: "ErrRecoveryRequired blocks retry",
			err:  errors.Join(manifestProgressErr, backenddb.ErrRecoveryRequired),
			want: false,
		},
		{
			name: "context canceled blocks retry",
			err:  errors.Join(manifestProgressErr, context.Canceled),
			want: false,
		},
		{
			name: "context deadline exceeded blocks retry",
			err:  errors.Join(manifestProgressErr, context.DeadlineExceeded),
			want: false,
		},
		{
			name: "os.ErrClosed blocks retry",
			err:  errors.Join(manifestProgressErr, os.ErrClosed),
			want: false,
		},
		{
			name: "os.PathError blocks retry",
			err:  errors.Join(manifestProgressErr, &os.PathError{Op: "sync", Path: "/tmp/seg", Err: syscall.EIO}),
			want: false,
		},
		{
			name: "syscall.Errno blocks retry",
			err:  errors.Join(manifestProgressErr, syscall.EIO),
			want: false,
		},
		{
			name: "joined unknown error with ErrConcurrentMutation blocks retry",
			err:  errors.Join(collections.ErrConcurrentMutation, errors.New("unexpected failure")),
			want: false,
		},
		{
			name: "wrapped joined unknown error with ErrConcurrentMutation blocks retry",
			err:  fmt.Errorf("rebuild: %w", errors.Join(collections.ErrConcurrentMutation, errors.New("unexpected failure"))),
			want: false,
		},
		{
			name: "joined io.ErrUnexpectedEOF with ErrConcurrentMutation blocks retry",
			err:  errors.Join(collections.ErrConcurrentMutation, io.ErrUnexpectedEOF),
			want: false,
		},
		{
			name: "joined unknown error with manifest progress blocks retry",
			err:  errors.Join(manifestProgressErr, errors.New("unexpected failure")),
			want: false,
		},
		{
			name: "cross-child substring collision blocks retry",
			err:  errors.Join(errors.New(`collections: concurrent schema modification detected for "agent_memories" [diff=indexes]`), errors.New("diff=manifest_progress")),
			want: false,
		},
		{
			name: "joined ErrConcurrentMutation and manifest progress retries",
			err:  errors.Join(collections.ErrConcurrentMutation, manifestProgressErr),
			want: true,
		},
		{
			name: "wrapped manifest progress retries",
			err:  fmt.Errorf("rebuild: %w", manifestProgressErr),
			want: true,
		},
		{
			name: "pre-apply and rewrite preflight markers joined with ErrConcurrentMutation retry",
			err: errors.Join(
				backenddb.ErrStorageMaintenancePublishPreApplyFailed,
				errors.New("collections: column asset rewrite publish preflight failed"),
				collections.ErrConcurrentMutation,
			),
			want: true,
		},
		{
			name: "standalone ErrStorageMaintenancePublishPreApplyFailed blocks retry",
			err:  backenddb.ErrStorageMaintenancePublishPreApplyFailed,
			want: false,
		},
		{
			name: "pre-apply and preflight markers with unknown error block retry",
			err: errors.Join(
				backenddb.ErrStorageMaintenancePublishPreApplyFailed,
				errors.New("collections: column asset rewrite publish preflight failed"),
				errors.New("unexpected failure"),
			),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableVectorIndexRebuildError(tc.err); got != tc.want {
				t.Fatalf("isRetryableVectorIndexRebuildError(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

type acceptedCommitErrForTest struct{ error }

func (acceptedCommitErrForTest) CommitPublicationAccepted() bool { return true }

func TestIsRetryableMaintainError_OrderedRootPublishConflict(t *testing.T) {
	baseChangedErr := errors.New("durable-root candidate base changed: base=74 current=75")
	orderedPublishErr := errors.New("concurrent modification detected during ordered root publish")
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "durable-root candidate base changed",
			err:  baseChangedErr,
			want: true,
		},
		{
			name: "wrapped durable-root candidate base changed",
			err:  fmt.Errorf("Maintain: %w", baseChangedErr),
			want: true,
		},
		{
			name: "ordered root publish conflict",
			err:  orderedPublishErr,
			want: true,
		},
		{
			name: "ErrConcurrentModification",
			err:  backenddb.ErrConcurrentModification,
			want: true,
		},
		{
			name: "CommitPublicationAccepted blocks retry",
			err:  acceptedCommitErrForTest{error: baseChangedErr},
			want: false,
		},
		{
			name: "ErrCommitAmbiguous blocks retry",
			err:  errors.Join(baseChangedErr, collections.ErrCommitAmbiguous),
			want: false,
		},
		{
			name: "ErrRecoveryRequired blocks retry",
			err:  errors.Join(baseChangedErr, backenddb.ErrRecoveryRequired),
			want: false,
		},
		{
			name: "os.PathError blocks retry",
			err:  errors.Join(baseChangedErr, &os.PathError{Op: "sync", Path: "/tmp/seg", Err: syscall.EIO}),
			want: false,
		},
		{
			name: "context.Canceled blocks retry",
			err:  errors.Join(baseChangedErr, context.Canceled),
			want: false,
		},
		{
			name: "ErrConcurrentMutation retries",
			err:  fmt.Errorf("collections: %w: concurrent root modification detected for collection=\"code_graph_adj\"", collections.ErrConcurrentMutation),
			want: true,
		},
		{
			name: "ErrConcurrentMutation joined with ErrCommitAmbiguous blocks retry",
			err:  errors.Join(collections.ErrConcurrentMutation, collections.ErrCommitAmbiguous),
			want: false,
		},
		{
			name: "ErrConcurrentMutation joined with ErrRecoveryRequired blocks retry",
			err:  errors.Join(collections.ErrConcurrentMutation, backenddb.ErrRecoveryRequired),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableMaintainError(tc.err); got != tc.want {
				t.Fatalf("isRetryableMaintainError(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestStore_RebuildVectorIndexesContext_ConcurrentAutoCompactionAndMaintain(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		DataDir: filepath.Join(t.TempDir(), "mem-store"),
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 16,
		},
	}
	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	insertDoc := func(id, body string) error {
		doc := []byte(fmt.Sprintf(`{"id":%q,"namespace":"global","kind":"invariant","title":%q,"body":%q,"active":true}`, id, id, body))
		vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(body)})
		if err != nil {
			return err
		}
		return st.InsertBatchWithVectors(st.AgentMemories, [][]byte{[]byte(id)}, [][]byte{doc}, vecs)
	}

	// Seed an initial base graph so subsequent deletes cross gomap's 20%
	// online-delta tombstone auto-compaction threshold.
	for i := 0; i < 4; i++ {
		if err := insertDoc(fmt.Sprintf("seed-%d", i), fmt.Sprintf("seed memory body %d", i)); err != nil {
			t.Fatalf("seed insert %d: %v", i, err)
		}
	}
	if err := st.RebuildVectorIndexesContext(ctx, st.AgentMemories); err != nil {
		t.Fatalf("initial RebuildVectorIndexesContext: %v", err)
	}

	// Drive concurrent background CompactVectorIndex (mirroring gomap's
	// maybeTriggerAutoCompaction) and concurrent Maintain alongside foreground
	// delete+insert+RebuildVectorIndexesContext cycles.
	stopCh := make(chan struct{})
	var bgWG sync.WaitGroup
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for {
			select {
			case <-stopCh:
				return
			default:
			}
			_, _ = st.AgentMemories.CompactVectorIndex(ctx, VectorIndexName)
		}
	}()

	maintErrCh := make(chan error, 1)
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		for i := 0; i < 4; i++ {
			select {
			case <-stopCh:
				return
			default:
			}
			if _, err := st.Maintain(ctx, false, true); err != nil {
				// Column store compaction, vector rebuild, and asset GC release
				// locks across prepare/copy/plan phases (tree-db/treedb#1249), so
				// continuous foreground writes + CompactVectorIndex can legitimately
				// exhaust Maintain's bounded optimistic retry budget with a retryable
				// concurrent-mutation / manifest-progress or column-asset GC stale-plan
				// error. Any non-retryable error (I/O, closed, ambiguous, incomplete
				// reachability, or unexpected failure) must still fail the test, and
				// the final Maintain + InspectStorageHygiene pass below verifies clean
				// convergence after concurrent writers stop.
				if isRetryableVectorIndexRebuildError(err) || isRetryableColumnAssetGCError(err) {
					continue
				}
				select {
				case maintErrCh <- err:
				default:
				}
				return
			}
		}
	}()

	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("seed-%d", i%4)
		if err := st.AgentMemories.Delete([]byte(id)); err != nil {
			close(stopCh)
			bgWG.Wait()
			t.Fatalf("Delete(%s) iter %d: %v", id, i, err)
		}
		if err := insertDoc(id, fmt.Sprintf("updated memory body %d", i)); err != nil {
			close(stopCh)
			bgWG.Wait()
			t.Fatalf("insertDoc(%s) iter %d: %v", id, i, err)
		}
		if err := st.RebuildVectorIndexesContext(ctx, st.AgentMemories); err != nil {
			close(stopCh)
			bgWG.Wait()
			t.Fatalf("RebuildVectorIndexesContext iter %d: %v", i, err)
		}
	}

	close(stopCh)
	bgWG.Wait()
	select {
	case err := <-maintErrCh:
		t.Fatalf("concurrent Maintain failed: %v", err)
	default:
	}

	if _, err := st.Maintain(ctx, false, true); err != nil {
		t.Fatalf("final Maintain: %v", err)
	}
	snap := st.InspectStorageHygiene(ctx)
	if snap.ReclaimableColumnSegments != 0 || snap.UnknownColumnSegments != 0 || snap.IncompleteColumnReachability != 0 {
		t.Fatalf("expected clean column-asset hygiene after concurrent compaction/maintain, got reclaimable=%d unknown=%d incomplete=%d",
			snap.ReclaimableColumnSegments, snap.UnknownColumnSegments, snap.IncompleteColumnReachability)
	}
}
