package autoreview

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

type nopTestPoster struct{}

func (nopTestPoster) HasPostedReview(context.Context, string, int, string) (bool, error) {
	return false, nil
}

func (nopTestPoster) PostReview(_ context.Context, req PostRequest) (PostResult, error) {
	return PostResult{
		FindingsCount:  len(req.Findings),
		ReportMarkdown: "ok",
	}, nil
}

func TestManager_SinglePassDefaultAndRejectsMultipass(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	fix := newTestGitFixture(t, 1)
	singleCalls := 0

	mgrSingle, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeShadow,
			Allowlist: []string{"org/repo"},
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fix.MirrorDir, nil },
		Runner: fakeRunnerFunc(func(_ context.Context, _ ReviewRequest) (ReviewOutput, error) {
			singleCalls++
			return ReviewOutput{Summary: "single ok"}, nil
		}),
		Poster: nopTestPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager single: %v", err)
	}
	if _, err := mgrSingle.RunOnce(context.Background(), PRCandidate{
		Repo: "org/repo", PRNumber: 1, BaseSHA: fix.BaseSHA, HeadSHA: fix.HeadSHA,
	}); err != nil {
		t.Fatalf("RunOnce single: %v", err)
	}
	if singleCalls != 1 {
		t.Fatalf("singleCalls = %d, want 1", singleCalls)
	}

	// Default runner builds a *CLIRunner configured for single-pass execution.
	mgrDefault, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:           true,
			Mode:              config.AutoReviewModeShadow,
			PipelineMode:      config.AutoReviewPipelineSingle,
			Allowlist:         []string{"org/repo"},
			Runner:            config.AutoReviewRunnerPi,
			RunnerProvider:    "openai-codex",
			RunnerModel:       "gpt-6.2-sol",
			RunnerEffort:      "medium",
			MaxFollowupRounds: 2,
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fix.MirrorDir, nil },
		Poster:          nopTestPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager default CLIRunner: %v", err)
	}
	cli, ok := mgrDefault.runner.(*CLIRunner)
	if !ok {
		t.Fatalf("expected *CLIRunner, got %T", mgrDefault.runner)
	}
	if cli.Runner != config.AutoReviewRunnerPi || cli.MaxFollowupRounds != 2 || cli.Effort != "medium" {
		t.Fatalf("unexpected CLIRunner config: %+v", cli)
	}

	// Retired multipass pipeline_mode fails closed in NewManager.
	if _, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:      true,
			Mode:         config.AutoReviewModeShadow,
			PipelineMode: "multipass",
			Allowlist:    []string{"org/repo"},
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fix.MirrorDir, nil },
		Poster:          nopTestPoster{},
	}); err == nil {
		t.Fatal("expected NewManager to reject retired pipeline_mode=multipass")
	}
}

func TestWritePiTraceSpansWithRetry(t *testing.T) {
	t.Parallel()

	sample := []traces.SpanRecord{{TraceID: traces.DeriveTraceID("retry-test"), SpanID: "0000000000000001"}}

	t.Run("recovers from transient DeadlineExceeded", func(t *testing.T) {
		var calls atomic.Int32
		parentCtx, cancel := context.WithCancel(context.Background())
		cancel() // caller context cancellation must not abort persistence

		res, attempts, err := writePiTraceSpansWithRetry(
			parentCtx,
			func(ctx context.Context, _ []traces.SpanRecord) (traces.WriteResult, error) {
				if ctx.Err() != nil {
					t.Fatalf("expected fresh non-canceled attempt context, got %v", ctx.Err())
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("expected attempt context to carry a deadline")
				}
				n := calls.Add(1)
				if n <= 2 {
					return traces.WriteResult{}, fmt.Errorf("busy writeSem: %w", context.DeadlineExceeded)
				}
				return traces.WriteResult{Accepted: len(sample)}, nil
			},
			sample,
			200*time.Millisecond,
			3,
			5*time.Millisecond,
		)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if attempts != 3 || calls.Load() != 3 || res.Accepted != 1 {
			t.Fatalf("unexpected result: res=%+v attempts=%d calls=%d", res, attempts, calls.Load())
		}
	})

	t.Run("stops after maxRetries on persistent DeadlineExceeded", func(t *testing.T) {
		var calls atomic.Int32
		start := time.Now()
		res, attempts, err := writePiTraceSpansWithRetry(
			context.Background(),
			func(context.Context, []traces.SpanRecord) (traces.WriteResult, error) {
				calls.Add(1)
				return traces.WriteResult{}, context.DeadlineExceeded
			},
			sample,
			25*time.Millisecond,
			3,
			5*time.Millisecond,
		)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if attempts != 4 || calls.Load() != 4 || res.Accepted != 0 {
			t.Fatalf("unexpected exhaustion result: res=%+v attempts=%d calls=%d", res, attempts, calls.Load())
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("persistent timeout retry took too long: %s", elapsed)
		}
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"ErrCommitAmbiguous", fmt.Errorf("%w: %w", collections.ErrCommitAmbiguous, context.DeadlineExceeded)},
		{"collections.ErrRecoveryRequired", fmt.Errorf("%w: %w", collections.ErrRecoveryRequired, context.DeadlineExceeded)},
		{"backenddb.ErrRecoveryRequired", fmt.Errorf("%w: %w", backenddb.ErrRecoveryRequired, context.DeadlineExceeded)},
		{"non-timeout error", errors.New("boom")},
	} {
		t.Run("does not retry "+tc.name, func(t *testing.T) {
			var calls atomic.Int32
			_, attempts, err := writePiTraceSpansWithRetry(
				context.Background(),
				func(context.Context, []traces.SpanRecord) (traces.WriteResult, error) {
					calls.Add(1)
					return traces.WriteResult{}, tc.err
				},
				sample,
				100*time.Millisecond,
				3,
				5*time.Millisecond,
			)
			if !errors.Is(err, tc.err) {
				t.Fatalf("expected %v, got %v", tc.err, err)
			}
			if attempts != 1 || calls.Load() != 1 {
				t.Fatalf("expected exactly 1 attempt for %s, got attempts=%d calls=%d", tc.name, attempts, calls.Load())
			}
		})
	}

	t.Run("does not retry post-insert timeout when Accepted > 0", func(t *testing.T) {
		var calls atomic.Int32
		res, attempts, err := writePiTraceSpansWithRetry(
			context.Background(),
			func(context.Context, []traces.SpanRecord) (traces.WriteResult, error) {
				calls.Add(1)
				return traces.WriteResult{Accepted: 1}, context.DeadlineExceeded
			},
			sample,
			100*time.Millisecond,
			3,
			5*time.Millisecond,
		)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if attempts != 1 || calls.Load() != 1 || res.Accepted != 1 {
			t.Fatalf("unexpected post-insert result: res=%+v attempts=%d calls=%d", res, attempts, calls.Load())
		}
	})
}
