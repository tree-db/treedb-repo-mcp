package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections"
	backenddb "github.com/snissn/gomap/TreeDB/db"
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
