package store

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections"
	backenddb "github.com/snissn/gomap/TreeDB/db"
)

func TestShouldRetryColumnAssetGC(t *testing.T) {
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
			name: "joined plan stale and recoverable root set stale",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, backenddb.ErrRecoverableRootSetStale),
			want: true,
		},
		{
			name:  "partial deletion blocks retry",
			stats: collections.ColumnAssetGCStats{SegmentsDeleted: 1},
			err:   collections.ErrColumnAssetGCPlanStale,
			want:  false,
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
