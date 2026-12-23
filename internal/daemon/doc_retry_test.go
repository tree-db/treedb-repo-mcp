package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestDocRetrySchedule(t *testing.T) {
	d, _ := newReopenTestDaemon(t, true)
	now := time.Unix(1_800_000_000, 0)
	d.nowFn = func() time.Time { return now }
	in := func(dur time.Duration) int64 { return now.Add(dur).Unix() }
	full := func(at int64, err error) func() {
		return func() { d.noteFullSync(ingest.RepoSyncStats{NextRetryAt: at}, err) }
	}
	partial := func(at int64) func() { return func() { d.notePartialSync(at) } }
	for _, tc := range []struct {
		name string
		do   func()
		want int64 // 0 = nothing scheduled
	}{
		{"failed sync, nothing scheduled", full(0, errors.New("x")), 0},
		{"full sync schedules", full(in(time.Hour), nil), in(time.Hour)},
		{"path sync without a retry changes nothing", partial(0), in(time.Hour)},
		{"path sync may not postpone", partial(in(2 * time.Hour)), in(time.Hour)},
		{"path sync brings it forward", partial(in(10 * time.Minute)), in(10 * time.Minute)},
		{"full sync replaces", full(in(6*time.Hour), nil), in(6 * time.Hour)},
		{"still overdue after a full sync", full(in(-time.Minute), nil), in(time.Hour)},
		{"failed sync tries again later", full(0, errors.New("x")), in(time.Hour)},
		{"finished", full(0, nil), 0},
	} {
		tc.do()
		got := int64(0)
		if !d.docRetryAt.IsZero() {
			got = d.docRetryAt.Unix()
		}
		if got != tc.want {
			t.Fatalf("%s: scheduled %d, want %d (seconds from now)", tc.name, got-now.Unix(), tc.want-now.Unix())
		}
	}
}

func TestDocRetryLoop(t *testing.T) {
	d, _ := newReopenTestDaemon(t, true)
	d.docRetryMinDelay = 10 * time.Millisecond
	var clock atomic.Int64
	clock.Store(time.Unix(1_800_000_000, 0).UnixNano())
	d.nowFn = func() time.Time { return time.Unix(0, clock.Load()) }
	var next atomic.Int64 // what a sync reports, seconds from now; 0 = none
	syncs := make(chan ingest.RepoSyncOptions, 100)
	d.syncRepoFn = func(_ context.Context, _ *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		syncs <- opts
		var stats ingest.RepoSyncStats
		if n := next.Load(); n != 0 {
			stats.NextRetryAt = d.now().Unix() + n
		}
		return stats, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); d.runDocRetryLoop(ctx) }()
	quiet := func(step string) {
		t.Helper()
		select {
		case <-syncs:
			t.Fatalf("%s: synced", step)
		case <-time.After(150 * time.Millisecond):
		}
	}
	quiet("nothing scheduled")
	d.notePartialSync(d.now().Unix() + 600)
	quiet("not due")

	// Due: exactly one sync, although its result is overdue again.
	next.Store(-5)
	clock.Add(int64(10 * time.Minute))
	d.wakeDocRetry() // the test moves the clock, the timer does not notice
	select {
	case opts := <-syncs:
		if opts.Logf == nil || opts.SkipEmbeddings {
			t.Fatalf("retry options: %+v", opts)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no retry when due")
	}
	quiet("overdue result")

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("loop does not stop")
	}
}
