package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"
)

func TestShouldRetryColumnAssetGC(t *testing.T) {
	invalidCandidateErr := errors.New("invalid root publication candidate")
	cases := []struct {
		name  string
		stats collections.ColumnAssetGCStats
		err   error
		want  bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "pure recoverable root set stale",
			err:  backenddb.ErrRecoverableRootSetStale,
			want: true,
		},
		{
			name: "pure plan stale",
			err:  collections.ErrColumnAssetGCPlanStale,
			want: true,
		},
		{
			name: "wrapped plan stale",
			err:  fmt.Errorf("%w: committed root changed for collection=\"agent_memories\"", collections.ErrColumnAssetGCPlanStale),
			want: true,
		},
		{
			name: "joined plan stale and recoverable root set stale",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, backenddb.ErrRecoverableRootSetStale),
			want: true,
		},
		{
			name: "joined plan stale, recoverable root set stale, and invalid root publication candidate",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.Join(backenddb.ErrRecoverableRootSetStale, invalidCandidateErr)),
			want: true,
		},
		{
			name:  "partial deletion with pure stale plan allows fresh-plan retry",
			stats: collections.ColumnAssetGCStats{SegmentsDeleted: 1},
			err:   errors.Join(collections.ErrColumnAssetGCPlanStale, errors.Join(backenddb.ErrRecoverableRootSetStale, invalidCandidateErr)),
			want:  true,
		},
		{
			name:  "partial deletion with joined sync OS error blocks retry",
			stats: collections.ColumnAssetGCStats{SegmentsDeleted: 1},
			err:   errors.Join(collections.ErrColumnAssetGCPlanStale, &os.PathError{Op: "sync", Path: "/tmp/segments", Err: syscall.EIO}),
			want:  false,
		},
		{
			name: "standalone invalid root publication candidate without stale sentinel blocks retry",
			err:  invalidCandidateErr,
			want: false,
		},
		{
			name: "joined unknown error blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.New("unexpected gc failure")),
			want: false,
		},
		{
			name: "wrapped joined unknown error blocks retry",
			err:  fmt.Errorf("gc: %w", errors.Join(collections.ErrColumnAssetGCPlanStale, errors.New("unexpected gc failure"))),
			want: false,
		},
		{
			name: "joined commit ambiguous blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, collections.ErrCommitAmbiguous),
			want: false,
		},
		{
			name: "joined reachability incomplete blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, collections.ErrColumnAssetReachabilityIncomplete),
			want: false,
		},
		{
			name: "joined closed blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, backenddb.ErrClosed),
			want: false,
		},
		{
			name: "joined read-only blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, backenddb.ErrReadOnly),
			want: false,
		},
		{
			name: "joined recovery required blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, backenddb.ErrRecoveryRequired),
			want: false,
		},
		{
			name: "joined context canceled blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, context.Canceled),
			want: false,
		},
		{
			name: "joined os.PathError sync error blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, &os.PathError{Op: "sync", Path: "/tmp/segments", Err: syscall.EIO}),
			want: false,
		},
		{
			name: "joined syscall.Errno blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, syscall.EIO),
			want: false,
		},
		{
			name: "joined os.ErrClosed blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, os.ErrClosed),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldRetryColumnAssetGC(tc.stats, tc.err); got != tc.want {
				t.Fatalf("shouldRetryColumnAssetGC(%+v, %v) = %t, want %t", tc.stats, tc.err, got, tc.want)
			}
		})
	}
}

func TestGCColumnAssetsWithRetry_RetriesStalePlanIdentityChanged(t *testing.T) {
	staleErr := errors.Join(
		collections.ErrColumnAssetGCPlanStale,
		errors.Join(backenddb.ErrRecoverableRootSetStale, errors.New("invalid root publication candidate")),
	)

	t.Run("eventual_success", func(t *testing.T) {
		st := &Store{}
		attempts := 0
		st.columnAssetGCFn = func(_ context.Context, _ *collections.Collection, opts collections.ColumnAssetGCOptions) (collections.ColumnAssetGCStats, error) {
			attempts++
			if !opts.TruncateUnpublishedTails {
				t.Fatalf("expected TruncateUnpublishedTails=true")
			}
			if opts.MaxStalePlanRetries != 0 {
				t.Fatalf("expected single end-to-end budget (MaxStalePlanRetries=0), got %d", opts.MaxStalePlanRetries)
			}
			if attempts == 1 {
				return collections.ColumnAssetGCStats{}, staleErr
			}
			return collections.ColumnAssetGCStats{
				SegmentsDeleted:  2,
				SegmentsEligible: 2,
				Plan:             collections.ColumnAssetReachabilityPlan{Complete: true},
			}, nil
		}

		stats, _, err := st.gcColumnAssetsWithRetry(context.Background(), nil)
		if err != nil {
			t.Fatalf("gcColumnAssetsWithRetry: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 attempts (1 stale + 1 success), got %d", attempts)
		}
		if stats.SegmentsDeleted != 2 {
			t.Fatalf("expected SegmentsDeleted=2, got %d", stats.SegmentsDeleted)
		}
	})

	t.Run("persistent_churn_bounded", func(t *testing.T) {
		st := &Store{}
		attempts := 0
		st.columnAssetGCFn = func(_ context.Context, _ *collections.Collection, opts collections.ColumnAssetGCOptions) (collections.ColumnAssetGCStats, error) {
			attempts++
			if opts.MaxStalePlanRetries != 0 {
				t.Fatalf("expected MaxStalePlanRetries=0, got %d", opts.MaxStalePlanRetries)
			}
			return collections.ColumnAssetGCStats{}, staleErr
		}

		_, _, err := st.gcColumnAssetsWithRetry(context.Background(), nil)
		if !errors.Is(err, collections.ErrColumnAssetGCPlanStale) {
			t.Fatalf("expected ErrColumnAssetGCPlanStale, got %v", err)
		}
		if attempts != columnAssetGCMaxRetryAttempts {
			t.Fatalf("expected bounded %d attempts under persistent churn, got %d", columnAssetGCMaxRetryAttempts, attempts)
		}
	})

	t.Run("joined_close_error_not_retried", func(t *testing.T) {
		st := &Store{}
		attempts := 0
		joinedIOErr := errors.Join(staleErr, &os.PathError{Op: "close", Path: "/tmp/seg", Err: syscall.EIO})
		st.columnAssetGCFn = func(_ context.Context, _ *collections.Collection, _ collections.ColumnAssetGCOptions) (collections.ColumnAssetGCStats, error) {
			attempts++
			return collections.ColumnAssetGCStats{}, joinedIOErr
		}

		_, _, err := st.gcColumnAssetsWithRetry(context.Background(), nil)
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("expected joined syscall.EIO to surface immediately, got %v", err)
		}
		if attempts != 1 {
			t.Fatalf("expected 1 attempt without retrying joined I/O error, got %d", attempts)
		}
	})

	t.Run("forward_progress_resets_stalled_budget", func(t *testing.T) {
		st := &Store{}
		attempts := 0
		const progressStalePasses = columnAssetGCMaxRetryAttempts + 4
		st.columnAssetGCFn = func(_ context.Context, _ *collections.Collection, opts collections.ColumnAssetGCOptions) (collections.ColumnAssetGCStats, error) {
			attempts++
			if opts.MaxStalePlanRetries != 0 {
				t.Fatalf("expected MaxStalePlanRetries=0, got %d", opts.MaxStalePlanRetries)
			}
			if attempts <= progressStalePasses {
				return collections.ColumnAssetGCStats{
					SegmentsDeleted:  16,
					BytesDeleted:     1600,
					SegmentsEligible: 16 * (progressStalePasses - attempts + 1),
				}, staleErr
			}
			return collections.ColumnAssetGCStats{
				SegmentsDeleted:  4,
				BytesDeleted:     400,
				SegmentsEligible: 4,
				BytesEligible:    400,
				Plan:             collections.ColumnAssetReachabilityPlan{Complete: true},
			}, nil
		}

		stats, _, err := st.gcColumnAssetsWithRetry(context.Background(), nil)
		if err != nil {
			t.Fatalf("gcColumnAssetsWithRetry failed despite forward progress: %v (attempts=%d)", err, attempts)
		}
		wantAttempts := progressStalePasses + 1
		if attempts != wantAttempts {
			t.Fatalf("expected %d attempts, got %d", wantAttempts, attempts)
		}
		wantDeleted := progressStalePasses*16 + 4
		wantBytes := int64(progressStalePasses*1600 + 400)
		if stats.SegmentsDeleted != wantDeleted || stats.SegmentsEligible != wantDeleted {
			t.Fatalf("expected deleted=eligible=%d, got deleted=%d eligible=%d", wantDeleted, stats.SegmentsDeleted, stats.SegmentsEligible)
		}
		if stats.BytesDeleted != wantBytes || stats.BytesEligible != wantBytes {
			t.Fatalf("expected bytes deleted=eligible=%d, got deleted=%d eligible=%d", wantBytes, stats.BytesDeleted, stats.BytesEligible)
		}
		if !columnAssetGCStatsClean(stats) {
			t.Fatalf("expected columnAssetGCStatsClean=true after convergence, got %+v", stats)
		}
	})

	t.Run("forward_progress_total_cap_bounded", func(t *testing.T) {
		st := &Store{}
		attempts := 0
		st.columnAssetGCFn = func(_ context.Context, _ *collections.Collection, _ collections.ColumnAssetGCOptions) (collections.ColumnAssetGCStats, error) {
			attempts++
			return collections.ColumnAssetGCStats{
				SegmentsDeleted: 1,
				BytesDeleted:    100,
			}, staleErr
		}

		stats, _, err := st.gcColumnAssetsWithRetry(context.Background(), nil)
		if !errors.Is(err, collections.ErrColumnAssetGCPlanStale) {
			t.Fatalf("expected ErrColumnAssetGCPlanStale, got %v", err)
		}
		if attempts != columnAssetGCMaxProgressPasses {
			t.Fatalf("expected bounded %d total passes, got %d", columnAssetGCMaxProgressPasses, attempts)
		}
		if stats.SegmentsDeleted != columnAssetGCMaxProgressPasses {
			t.Fatalf("expected cumulative SegmentsDeleted=%d, got %d", columnAssetGCMaxProgressPasses, stats.SegmentsDeleted)
		}
	})

	t.Run("stalled_after_progress_still_bounded", func(t *testing.T) {
		st := &Store{}
		attempts := 0
		st.columnAssetGCFn = func(_ context.Context, _ *collections.Collection, _ collections.ColumnAssetGCOptions) (collections.ColumnAssetGCStats, error) {
			attempts++
			if attempts == 2 {
				return collections.ColumnAssetGCStats{
					SegmentsDeleted: 16,
					BytesDeleted:    1600,
				}, staleErr
			}
			return collections.ColumnAssetGCStats{}, staleErr
		}

		stats, _, err := st.gcColumnAssetsWithRetry(context.Background(), nil)
		if !errors.Is(err, collections.ErrColumnAssetGCPlanStale) {
			t.Fatalf("expected ErrColumnAssetGCPlanStale, got %v", err)
		}
		// 1 stalled pass (stalledAttempts=1) + 1 progress pass (resets
		// stalledAttempts from 1 to 0) + 16 stalled passes.
		wantAttempts := 2 + columnAssetGCMaxRetryAttempts
		if attempts != wantAttempts {
			t.Fatalf("expected %d attempts (1 stalled + 1 progress + %d stalled), got %d", wantAttempts, columnAssetGCMaxRetryAttempts, attempts)
		}
		if stats.SegmentsDeleted != 16 {
			t.Fatalf("expected cumulative SegmentsDeleted=16, got %d", stats.SegmentsDeleted)
		}
	})
}

func TestIsRetryableMaintainError(t *testing.T) {
	invalidCandidateErr := errors.New("invalid root publication candidate")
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
			name: "joined plan stale and recoverable root set stale from CompactStorage",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, backenddb.ErrRecoverableRootSetStale),
			want: true,
		},
		{
			name: "joined plan stale, recoverable root set stale, and invalid candidate",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.Join(backenddb.ErrRecoverableRootSetStale, invalidCandidateErr)),
			want: true,
		},
		{
			name: "compact storage audit stale",
			err:  backenddb.ErrCompactStorageAuditStale,
			want: true,
		},
		{
			name: "manifest progress concurrent schema modification",
			err:  errors.New(`collections: concurrent schema modification detected for "agent_memories" [stage=root_descriptor_system_delta diff=manifest_progress]`),
			want: true,
		},
		{
			name: "ErrConcurrentMutation",
			err:  collections.ErrConcurrentMutation,
			want: true,
		},
		{
			name: "joined unknown error with plan stale blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.New("unexpected maintain error")),
			want: false,
		},
		{
			name: "joined OS sync error blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, &os.PathError{Op: "sync", Path: "/tmp/seg", Err: syscall.EIO}),
			want: false,
		},
		{
			name: "joined ErrCommitAmbiguous blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, collections.ErrCommitAmbiguous),
			want: false,
		},
		{
			name: "joined ErrColumnAssetReachabilityIncomplete blocks retry",
			err:  errors.Join(backenddb.ErrCompactStorageAuditStale, collections.ErrColumnAssetReachabilityIncomplete),
			want: false,
		},
		{
			name: "joined ErrClosed blocks retry",
			err:  errors.Join(backenddb.ErrCompactStorageAuditStale, backenddb.ErrClosed),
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

func TestMaintainRetryPolicy(t *testing.T) {
	gcStaleErr := errors.Join(
		collections.ErrColumnAssetGCPlanStale,
		errors.Join(backenddb.ErrRecoverableRootSetStale, errors.New("invalid root publication candidate")),
	)
	if isGC, got, _ := maintainRetryPolicy(gcStaleErr); !isGC || got != columnAssetGCMaxRetryAttempts {
		t.Fatalf("maintainRetryPolicy(gcStaleErr) = (isGC=%t, maxAttempts=%d), want (true, %d)", isGC, got, columnAssetGCMaxRetryAttempts)
	}
	for _, err := range []error{
		collections.ErrConcurrentMutation,
		backenddb.ErrCompactStorageAuditStale,
		errors.Join(collections.ErrColumnAssetGCPlanStale, errors.New("unexpected maintain error")),
	} {
		if isGC, got, _ := maintainRetryPolicy(err); isGC || got != maxMaintainNonGCAttempts {
			t.Fatalf("maintainRetryPolicy(%v) = (isGC=%t, maxAttempts=%d), want (false, %d)", err, isGC, got, maxMaintainNonGCAttempts)
		}
	}

	t.Run("gc_failures_do_not_exhaust_non_gc_budget_or_backoff", func(t *testing.T) {
		type waitCall struct {
			isGC    bool
			attempt int
		}
		var waits []waitCall
		calls := 0
		_, err := runMaintainRetryLoop(context.Background(), func(context.Context) (collections.TextIndexMaintenanceManagerStats, error) {
			calls++
			if calls <= 7 {
				return collections.TextIndexMaintenanceManagerStats{}, gcStaleErr
			}
			if calls == 8 {
				return collections.TextIndexMaintenanceManagerStats{}, collections.ErrConcurrentMutation
			}
			return collections.TextIndexMaintenanceManagerStats{}, nil
		}, func(isGC bool, _ context.Context, classAttempt int) error {
			waits = append(waits, waitCall{isGC: isGC, attempt: classAttempt})
			return nil
		})
		if err != nil {
			t.Fatalf("expected recovery after 7 GC stale + 1 ErrConcurrentMutation, got %v (calls=%d)", err, calls)
		}
		if calls != 9 {
			t.Fatalf("expected 9 calls, got %d", calls)
		}
		if len(waits) != 8 {
			t.Fatalf("expected 8 waits, got %d: %+v", len(waits), waits)
		}
		last := waits[len(waits)-1]
		if last.isGC || last.attempt != 0 {
			t.Fatalf("expected first non-GC wait to use classAttempt=0, got %+v", last)
		}
	})

	t.Run("non_gc_cap_still_enforced_after_gc_failures", func(t *testing.T) {
		calls := 0
		_, err := runMaintainRetryLoop(context.Background(), func(context.Context) (collections.TextIndexMaintenanceManagerStats, error) {
			calls++
			if calls <= 7 {
				return collections.TextIndexMaintenanceManagerStats{}, gcStaleErr
			}
			return collections.TextIndexMaintenanceManagerStats{}, collections.ErrConcurrentMutation
		}, func(bool, context.Context, int) error { return nil })
		if !errors.Is(err, collections.ErrConcurrentMutation) {
			t.Fatalf("expected ErrConcurrentMutation, got %v", err)
		}
		wantCalls := 7 + maxMaintainNonGCAttempts
		if calls != wantCalls {
			t.Fatalf("expected %d calls (7 GC + %d non-GC), got %d", wantCalls, maxMaintainNonGCAttempts, calls)
		}
	})

	t.Run("overall_attempt_cap_enforced_across_classes", func(t *testing.T) {
		calls := 0
		_, err := runMaintainRetryLoop(context.Background(), func(context.Context) (collections.TextIndexMaintenanceManagerStats, error) {
			calls++
			if calls <= 10 {
				return collections.TextIndexMaintenanceManagerStats{}, gcStaleErr
			}
			return collections.TextIndexMaintenanceManagerStats{}, collections.ErrConcurrentMutation
		}, func(bool, context.Context, int) error { return nil })
		if !errors.Is(err, collections.ErrConcurrentMutation) {
			t.Fatalf("expected ErrConcurrentMutation, got %v", err)
		}
		if calls != maxMaintainTotalAttempts {
			t.Fatalf("expected overall cap %d calls, got %d", maxMaintainTotalAttempts, calls)
		}
	})
}

func TestCanEvacuateUnknownColumnSegments(t *testing.T) {
	validUnknown := collections.ColumnAssetReachabilitySegmentEntry{
		FileID:         1,
		Status:         collections.ColumnAssetReachabilitySegmentUnknown,
		ProtectedBytes: 512,
		UnknownBytes:   64,
	}
	cases := []struct {
		name string
		plan collections.ColumnAssetReachabilityPlan
		want bool
	}{
		{
			name: "eligible single canonical unknown segment with protected bytes",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{
					{FileID: 2, Status: collections.ColumnAssetReachabilitySegmentProtected, ProtectedBytes: 1024},
					validUnknown,
				},
			},
			want: true,
		},
		{
			name: "complete plan returns false",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       true,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "zero unknown segments returns false",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 0},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "foreign non-canonical segment (FileID 0) fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{
					{FileID: 0, Status: collections.ColumnAssetReachabilitySegmentUnknown, ProtectedBytes: 512, UnknownBytes: 64},
				},
			},
			want: false,
		},
		{
			name: "unreferenced unknown segment (ProtectedBytes 0) fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{
					{FileID: 1, Status: collections.ColumnAssetReachabilitySegmentUnknown, ProtectedBytes: 0, UnknownBytes: 64},
				},
			},
			want: false,
		},
		{
			name: "missing segment fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1, Missing: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "uncertain refs fail closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Refs:           collections.ColumnAssetReachabilityRefStats{Uncertain: 1},
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "out-of-bounds refs fail closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1, OutOfBoundsRefs: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "quarantine segment mismatch fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1, QuarantineSegmentMismatches: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "unconvertible pins fail closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:        false,
				Segments:        collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				MappedResources: collections.ColumnAssetReachabilityMappedResourceStats{UnconvertiblePins: 1},
				SegmentEntries:  []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "missing segment entries fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
			},
			want: false,
		},
		{
			name: "mismatched unknown entry count fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 2},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canEvacuateUnknownColumnSegments(tc.plan); got != tc.want {
				t.Fatalf("canEvacuateUnknownColumnSegments() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestStore_RebuildVectorIndexesContext_HealsUnknownSegmentsAndFailsClosedOnForeignFile(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		DataDir: filepath.Join(t.TempDir(), "gh-store"),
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

	insertGHItem := func(id, title, body string) {
		t.Helper()
		doc := []byte(fmt.Sprintf(`{"id":%q,"kind":"issue","number":1,"state":"open","title":%q,"body":%q,"author":"alice"}`, id, title, body))
		vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(title + "\n" + body)})
		if err != nil {
			t.Fatalf("EmbedTexts(%s): %v", id, err)
		}
		if err := st.InsertBatchWithVectors(st.GHItems, [][]byte{[]byte(id)}, [][]byte{doc}, vecs); err != nil {
			t.Fatalf("InsertBatchWithVectors(%s): %v", id, err)
		}
	}

	segDir := filepath.Join(cfg.DBDir(), "column_assets", ColGHItems, "column-assets", "assets", "segments")
	seg000001 := filepath.Join(segDir, "segment-000001.tca")

	// Seed initial docs, build vector index, and compact so segment-000001.tca is clean/evacuated.
	for i := 0; i < 4; i++ {
		insertGHItem(fmt.Sprintf("issue:%d", i), fmt.Sprintf("Issue %d", i), fmt.Sprintf("initial body %d", i))
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("initial ForceRebuildVectorIndexesContext: %v", err)
	}
	if _, err := st.Maintain(ctx, false, true); err != nil {
		t.Fatalf("initial Maintain: %v", err)
	}

	// (a) Unpublished trailing bytes on a live non-owned canonical segment:
	// Insert an incremental doc, discover a live canonical segment whose
	// reachability plan flags trailing bytes (shared segment-000001.tca prior
	// to tree-db/treedb#851, or a non-owned live segment such as a vector-index
	// segment post-#851 where isolated write segments are ownership-protected),
	// append unpublished trailing bytes, and verify ForceRebuildVectorIndexesContext
	// heals it cleanly via TruncateUnpublishedTails: true.
	insertGHItem("issue:tail", "Tail Issue", "incremental body before unpublished tail")
	dryBeforeTail, err := st.GHItems.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true})
	if err != nil {
		t.Fatalf("dry-run before tail append: %v", err)
	}
	candidates := make([]collections.ColumnAssetReachabilitySegmentEntry, 0, len(dryBeforeTail.Plan.SegmentEntries))
	for _, entry := range dryBeforeTail.Plan.SegmentEntries {
		if entry.FileID == 1 && entry.Status == collections.ColumnAssetReachabilitySegmentProtected && entry.ProtectedBytes > 0 {
			candidates = append(candidates, entry)
		}
	}
	for _, entry := range dryBeforeTail.Plan.SegmentEntries {
		if entry.FileID != 1 && entry.FileID != 0 && entry.Status == collections.ColumnAssetReachabilitySegmentProtected && entry.ProtectedBytes > 0 {
			candidates = append(candidates, entry)
		}
	}
	const tailPayload = "unpublished-trailing-append-bytes-from-interrupted-write"
	var (
		tailSegPath  string
		tailOrigSize int64
		dryTail      collections.ColumnAssetGCStats
	)
	for _, candidate := range candidates {
		f, err := os.OpenFile(candidate.Path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatalf("open %s for tail append: %v", candidate.Path, err)
		}
		if _, err := f.Write([]byte(tailPayload)); err != nil {
			_ = f.Close()
			t.Fatalf("append unpublished tail to %s: %v", candidate.Path, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close %s: %v", candidate.Path, err)
		}
		probe, err := st.GHItems.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true})
		if err != nil {
			_ = os.Truncate(candidate.Path, candidate.Bytes)
			t.Fatalf("dry-run after tail append to %s: %v", candidate.Path, err)
		}
		if !probe.Plan.Complete && probe.Plan.Segments.Unknown == 1 {
			tailSegPath = candidate.Path
			tailOrigSize = candidate.Bytes
			dryTail = probe
			break
		}
		if err := os.Truncate(candidate.Path, candidate.Bytes); err != nil {
			t.Fatalf("restore %s after owned-segment probe: %v", candidate.Path, err)
		}
	}
	if tailSegPath == "" {
		t.Fatalf("expected at least one live canonical segment to report unknown_segments=1 after tail append (candidates=%d)", len(candidates))
	}
	if dryTail.Plan.Complete || dryTail.Plan.Segments.Unknown != 1 {
		t.Fatalf("expected unknown_segments=1 after tail append to %s, got complete=%t segments=%+v", tailSegPath, dryTail.Plan.Complete, dryTail.Plan.Segments)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext should heal unpublished tail on %s: %v", tailSegPath, err)
	}
	if info, statErr := os.Stat(tailSegPath); statErr == nil && info.Size() != tailOrigSize {
		t.Fatalf("expected %s truncated to %d bytes after tail heal, got %d", tailSegPath, tailOrigSize, info.Size())
	} else if statErr != nil && !os.IsNotExist(statErr) {
		t.Fatalf("stat %s after tail heal: %v", tailSegPath, statErr)
	}
	snap := st.InspectStorageHygiene(ctx)
	if snap.UnknownColumnSegments != 0 || snap.IncompleteColumnReachability != 0 || snap.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected clean hygiene after tail heal, got unknown=%d incomplete=%d reclaimable=%d",
			snap.UnknownColumnSegments, snap.IncompleteColumnReachability, snap.ReclaimableColumnSegments)
	}
	if raw, err := st.GHItems.Get([]byte("issue:tail")); err != nil || len(raw) == 0 {
		t.Fatalf("expected issue:tail readable after tail heal, len=%d err=%v", len(raw), err)
	}

	// (b) Pre-poisoned dead prefix in canonical segment-000001.tca:
	// First force-evacuate/ensure segment-000001.tca is absent, write dead
	// prefix bytes into segment-000001.tca, then insert a live doc.
	// - Pre-tree-db/treedb#851 (v0.1.24): the insert appends after the dead
	//   prefix in segment-000001.tca (unknown_segments=1, protected_bytes>0),
	//   requiring forced evacuation self-heal.
	// - Post-tree-db/treedb#851: direct-view writes use isolated O_EXCL
	//   segments so segment-000001.tca stays unreferenced (reclaimable=1,
	//   unknown=0) and is reclaimed directly by ColumnAssetGC. Dead-prefix
	//   evacuation on a non-direct-view collection is covered on both v0.1.24
	//   and post-#851 TreeDB by
	//   TestStore_GCColumnAssets_EvacuatesLegacyDeadPrefixSegment below (and
	//   vector-graph evacuation post-#851 by treedb's
	//   TestCompactStorage_SelfHealsPrePoisonedSharedSegment000001).
	if _, err := st.GHItems.ColumnStoreCompact(ctx, collections.ColumnStoreCompactOptions{Force: true}); err != nil {
		t.Fatalf("ColumnStoreCompact(Force) before dead-prefix test: %v", err)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext before dead-prefix test: %v", err)
	}
	if _, err := os.Stat(seg000001); !os.IsNotExist(err) {
		t.Fatalf("expected %s absent after forced evacuation, got err=%v", seg000001, err)
	}
	if err := os.WriteFile(seg000001, []byte("dead-prefix-bytes-from-prior-generation-0123456789"), 0o600); err != nil {
		t.Fatalf("write dead prefix to %s: %v", seg000001, err)
	}
	insertGHItem("issue:prefix", "Prefix Issue", "live doc appended after dead prefix in segment-000001")
	dryPrefix, err := st.GHItems.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true})
	if err != nil {
		t.Fatalf("dry-run after dead prefix: %v", err)
	}
	var seg1Entry collections.ColumnAssetReachabilitySegmentEntry
	foundSeg1 := false
	for _, entry := range dryPrefix.Plan.SegmentEntries {
		if entry.FileID == 1 {
			seg1Entry = entry
			foundSeg1 = true
			break
		}
	}
	if !foundSeg1 {
		t.Fatalf("expected segment-000001.tca in dry-run plan after dead prefix, got %+v", dryPrefix.Plan.SegmentEntries)
	}
	if seg1Entry.ProtectedBytes > 0 {
		if dryPrefix.Plan.Complete || dryPrefix.Plan.Segments.Unknown != 1 || seg1Entry.Status != collections.ColumnAssetReachabilitySegmentUnknown {
			t.Fatalf("expected shared segment-000001.tca unknown_segments=1 after dead prefix, got complete=%t segments=%+v entry=%+v",
				dryPrefix.Plan.Complete, dryPrefix.Plan.Segments, seg1Entry)
		}
	} else {
		if !dryPrefix.Plan.Complete || dryPrefix.Plan.Segments.Unknown != 0 || dryPrefix.Plan.Segments.Reclaimable != 1 || seg1Entry.Status != collections.ColumnAssetReachabilitySegmentReclaimable {
			t.Fatalf("expected isolated unreferenced segment-000001.tca reclaimable=1 after dead prefix, got complete=%t segments=%+v entry=%+v",
				dryPrefix.Plan.Complete, dryPrefix.Plan.Segments, seg1Entry)
		}
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext should heal/reclaim dead-prefix segment-000001: %v", err)
	}
	if _, err := os.Stat(seg000001); !os.IsNotExist(err) {
		t.Fatalf("expected %s deleted after heal/reclaim, got err=%v", seg000001, err)
	}
	snap = st.InspectStorageHygiene(ctx)
	if snap.UnknownColumnSegments != 0 || snap.IncompleteColumnReachability != 0 || snap.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected clean hygiene after dead-prefix heal, got unknown=%d incomplete=%d reclaimable=%d",
			snap.UnknownColumnSegments, snap.IncompleteColumnReachability, snap.ReclaimableColumnSegments)
	}
	if raw, err := st.GHItems.Get([]byte("issue:prefix")); err != nil || len(raw) == 0 {
		t.Fatalf("expected issue:prefix readable after evacuation heal, len=%d err=%v", len(raw), err)
	}
	qVec, err := st.EmbedTexts(ctx, [][]byte{[]byte("Prefix Issue\nlive doc appended after dead prefix")})
	if err != nil {
		t.Fatalf("EmbedTexts query: %v", err)
	}
	vRes, err := st.GHItems.SearchVectorIndex(collections.VectorIndexSearchOptions{
		IndexName:          VectorIndexName,
		Query:              qVec[0],
		TopK:               3,
		EfSearch:           16,
		QueryMode:          collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName: VectorQuantizedIndexName,
	})
	if err != nil || len(vRes.Results) == 0 {
		t.Fatalf("expected vector search working after evacuation heal, results=%d err=%v", len(vRes.Results), err)
	}

	// (c) Fail-closed negative control: foreign non-canonical file MUST NOT be
	// deleted or silently ignored.
	foreignPath := filepath.Join(segDir, "unknown-injected.tca")
	if err := os.WriteFile(foreignPath, []byte("foreign-untracked-file"), 0o600); err != nil {
		t.Fatalf("write foreign file: %v", err)
	}
	err = st.ForceRebuildVectorIndexesContext(ctx, st.GHItems)
	if !errors.Is(err, collections.ErrColumnAssetReachabilityIncomplete) {
		t.Fatalf("expected ErrColumnAssetReachabilityIncomplete for foreign file, got %v", err)
	}
	if _, statErr := os.Stat(foreignPath); statErr != nil {
		t.Fatalf("foreign file %s must remain untouched on fail-closed error: %v", foreignPath, statErr)
	}
}

func TestStore_GCColumnAssets_EvacuatesLegacyDeadPrefixSegment(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		DataDir: filepath.Join(t.TempDir(), "legacy-store"),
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

	// Use a legacy non-direct-view ColumnStore schema (no TypedStorageOwnerColumnPart
	// fixed-width/vector column) so normal writes still append to shared
	// segment-000001.tca even when tree-db/treedb#851 isolated writes are enabled.
	// Note: column_graph VectorIndex collections always require a non-nullable
	// TypedStorageOwnerColumnPart float32_vector column, which forces isolated
	// writes post-#851; therefore this fixture omits VectorIndexes and calls
	// gcColumnAssets directly to keep deterministic end-to-end coverage of
	// forced compaction, durable fallback advancement, and GC retry across
	// both v0.1.24 and post-#851 TreeDB releases.
	const legacyColName = "legacy_dead_prefix"
	if _, err := st.Manager().CreateCollection(&collections.CollectionMeta{
		Name: legacyColName,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatJSON,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
			ColumnStore: &collections.ColumnStoreConfig{
				Enabled:         true,
				RetainedPayload: collections.ColumnRetainedPayloadNonColumn,
				Columns: []collections.ColumnStoreColumn{
					{
						Name:      "kind",
						Path:      "kind",
						Owner:     collections.TypedStorageOwnerRowAsset,
						ValueType: collections.ColumnStoreValueString,
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("CreateCollection(%s): %v", legacyColName, err)
	}
	legacyCol, err := st.Manager().OpenCollection(legacyColName)
	if err != nil {
		t.Fatalf("OpenCollection(%s): %v", legacyColName, err)
	}

	insertLegacy := func(id, title, body string) {
		t.Helper()
		raw, err := json.Marshal(struct {
			ID    string `json:"id"`
			Kind  string `json:"kind"`
			Title string `json:"title"`
			Body  string `json:"body"`
		}{
			ID:    id,
			Kind:  "issue",
			Title: title,
			Body:  body,
		})
		if err != nil {
			t.Fatalf("json.Marshal(%s): %v", id, err)
		}
		if _, err := legacyCol.InsertBatch([][]byte{[]byte(id)}, [][]byte{raw}); err != nil {
			t.Fatalf("InsertBatch(%s): %v", id, err)
		}
	}

	segDir := filepath.Join(cfg.DBDir(), "column_assets", legacyColName, "column-assets", "assets", "segments")
	seg000001 := filepath.Join(segDir, "segment-000001.tca")

	// Seed initial docs, force-compact, advance durable fallback, and GC so
	// segment-000001.tca is absent before injecting the dead prefix.
	for i := 0; i < 4; i++ {
		insertLegacy(fmt.Sprintf("issue:%d", i), fmt.Sprintf("Issue %d", i), fmt.Sprintf("initial body %d", i))
	}
	if _, err := legacyCol.ColumnStoreCompact(ctx, collections.ColumnStoreCompactOptions{Force: true}); err != nil {
		t.Fatalf("initial ColumnStoreCompact(Force): %v", err)
	}
	if err := legacyCol.AdvanceColumnAssetDurableFallback(ctx); err != nil {
		t.Fatalf("initial AdvanceColumnAssetDurableFallback: %v", err)
	}
	if _, err := legacyCol.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{}); err != nil {
		t.Fatalf("initial ColumnAssetGC: %v", err)
	}
	if _, err := os.Stat(seg000001); !os.IsNotExist(err) {
		t.Fatalf("expected %s absent after forced evacuation, got err=%v", seg000001, err)
	}

	// Write dead prefix bytes into segment-000001.tca and insert a live doc
	// whose refs land after the dead prefix.
	if err := os.WriteFile(seg000001, []byte("dead-prefix-bytes-from-prior-generation-0123456789"), 0o600); err != nil {
		t.Fatalf("write dead prefix to %s: %v", seg000001, err)
	}
	insertLegacy("issue:prefix", "Prefix Issue", "live doc appended after dead prefix in segment-000001")

	dryBefore, err := legacyCol.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true})
	if err != nil {
		t.Fatalf("dry-run before evacuation: %v", err)
	}
	var seg1Entry collections.ColumnAssetReachabilitySegmentEntry
	foundSeg1 := false
	for _, entry := range dryBefore.Plan.SegmentEntries {
		if entry.FileID == 1 {
			seg1Entry = entry
			foundSeg1 = true
			break
		}
	}
	if !foundSeg1 {
		t.Fatalf("expected segment-000001.tca in dry-run plan before evacuation, got %+v", dryBefore.Plan.SegmentEntries)
	}
	if dryBefore.Plan.Complete || dryBefore.Plan.Segments.Unknown != 1 || seg1Entry.Status != collections.ColumnAssetReachabilitySegmentUnknown || seg1Entry.ProtectedBytes == 0 {
		t.Fatalf("expected incomplete plan with 1 unknown canonical segment and protected_bytes>0 before evacuation, got complete=%t segments=%+v entry=%+v",
			dryBefore.Plan.Complete, dryBefore.Plan.Segments, seg1Entry)
	}

	// gcColumnAssets must fall back to forced compaction, durable fallback
	// advancement, and GC retry.
	st.maintainMu.Lock()
	err = st.gcColumnAssets(ctx, legacyCol)
	st.maintainMu.Unlock()
	if err != nil {
		t.Fatalf("gcColumnAssets should evacuate legacy dead-prefix segment-000001: %v", err)
	}
	if _, err := os.Stat(seg000001); !os.IsNotExist(err) {
		t.Fatalf("expected %s removed after evacuation heal, got err=%v", seg000001, err)
	}
	dryAfter, err := legacyCol.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true})
	if err != nil {
		t.Fatalf("dry-run after evacuation: %v", err)
	}
	if !dryAfter.Plan.Complete || dryAfter.Plan.Segments.Unknown != 0 || dryAfter.Plan.Segments.Reclaimable != 0 {
		t.Fatalf("expected clean reachability after evacuation heal, got complete=%t segments=%+v",
			dryAfter.Plan.Complete, dryAfter.Plan.Segments)
	}
	raw, err := legacyCol.Get([]byte("issue:prefix"))
	if err != nil || len(raw) == 0 {
		t.Fatalf("expected issue:prefix readable after evacuation heal, len=%d err=%v", len(raw), err)
	}
	var got struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal issue:prefix after evacuation heal: %v", err)
	}
	if got.ID != "issue:prefix" || got.Title != "Prefix Issue" {
		t.Fatalf("unexpected issue:prefix payload after evacuation heal: %+v", got)
	}
}
