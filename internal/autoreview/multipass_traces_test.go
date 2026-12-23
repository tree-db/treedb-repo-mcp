package autoreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func setupFakePiHome(t *testing.T, tmp string) string {
	t.Helper()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return realHome
}

func TestMultiPassAndDefender_TracePersistenceAndHierarchy(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	realHome := setupFakePiHome(t, tmp)
	fix := newTestGitFixture(t, 701)

	arStore, err := Open(filepath.Join(tmp, "autoreview-db"))
	if err != nil {
		t.Fatalf("Open autoreview store: %v", err)
	}
	t.Cleanup(func() { _ = arStore.Close() })

	ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	counterPath := filepath.Join(tmp, "calls.txt")
	mcpDumpDir := filepath.Join(tmp, "mcp_dumps")
	if err := os.MkdirAll(mcpDumpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakePi := filepath.Join(tmp, "fake-pi-multipass")
	script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
if [ -n "$PI_CODING_AGENT_DIR" ] && [ -f "$PI_CODING_AGENT_DIR/mcp.json" ]; then
  cp "$PI_CODING_AGENT_DIR/mcp.json" %q/pass-"$n".json
fi
cat >/dev/null
if [ $n -eq 1 ]; then
  echo '{"type":"message_end","timestamp":"2026-12-22T02:00:01Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":300,"usage":{"input":200,"output":50,"cacheRead":100,"reasoning":10},"content":[{"type":"text","text":"{\"change_layers\":[{\"name\":\"Demo\",\"summary\":\"Updates Hello.\",\"files\":[\"added.go\"],\"symbols\":[\"Hello\"]}],\"before_boundary_summary\":\"v1\",\"after_boundary_summary\":\"v2-bug\",\"claim_ledger\":[\"returns v2-bug\"]}"}]}}'
elif [ $n -eq 2 ]; then
  echo '{"type":"tool_execution_start","toolCallId":"p2-t1","toolName":"mcp__treedb__get_file_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"p2-t1","toolName":"mcp__treedb__get_file_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}'
  echo '{"type":"message_end","timestamp":"2026-12-22T02:00:02Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":500,"usage":{"input":400,"output":90,"cacheRead":200,"reasoning":20},"content":[{"type":"toolCall","id":"p2-t1","name":"mcp__treedb__get_file_context","arguments":{}},{"type":"text","text":"{\"schema_version\":2,\"summary\":\"Found bug.\",\"findings\":[{\"path\":\"added.go\",\"line\":5,\"severity\":\"high\",\"category\":\"bug\",\"finding_kind\":\"defect\",\"epistemic\":\"verified_static\",\"title\":\"Buggy return\",\"body\":\"Returns v2-bug.\"}]}"}]}}'
else
  echo '{"type":"tool_execution_start","toolCallId":"p3-t1","toolName":"mcp__treedb__code_graph"}'
  echo '{"type":"tool_execution_end","toolCallId":"p3-t1","toolName":"mcp__treedb__code_graph","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}'
  echo '{"type":"message_end","timestamp":"2026-12-22T02:00:03Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":400,"usage":{"input":300,"output":60,"cacheRead":150,"reasoning":15},"content":[{"type":"toolCall","id":"p3-t1","name":"mcp__treedb__code_graph","arguments":{}},{"type":"text","text":"{\"summary\":\"Upheld bug.\",\"verdicts\":[{\"finding_index\":0,\"verdict\":\"UPHOLD_VERIFIED_STATIC\",\"reason\":\"Confirmed v2-bug.\"}]}"}]}}'
fi
`, counterPath, counterPath, counterPath, mcpDumpDir)
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(ManagerConfig{
		Store: arStore,
		Config: config.AutoReviewConfig{
			Enabled:        true,
			Allowlist:      []string{"tree-db/demo"},
			Mode:           config.AutoReviewModeShadow,
			PipelineMode:   config.AutoReviewPipelineMultipass,
			Runner:         config.AutoReviewRunnerPi,
			RunnerBin:      fakePi,
			RunnerProvider: "openai-codex",
			RunnerModel:    "gpt-6.2-sol",
			MinSeverity:    "low",
		},
		MCPBaseURL: "http://127.0.0.1:7337/mcp",
		RepoDirResolver: func(context.Context, string) (string, error) {
			return fix.MirrorDir, nil
		},
		PassRunnerFactory: func(pass int, pc config.PassConfig) Runner {
			return &CLIRunner{
				Runner:     pc.Runner,
				Bin:        fakePi,
				Provider:   "openai-codex",
				Model:      "gpt-6.2-sol",
				MCPBaseURL: "http://127.0.0.1:7337/mcp",
				MCPProfile: "review",
				RealHome:   realHome,
				Timeout:    5 * time.Second,
			}
		},
		TraceStore: ts,
		Poster:     nopTestPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Verify ManagerConfig.TraceStore was threaded into both defaults.
	mp, ok := mgr.runner.(*MultiPassRunner)
	if !ok {
		t.Fatalf("expected *MultiPassRunner, got %T", mgr.runner)
	}
	if mp.TraceStore != ts {
		t.Fatal("expected MultiPassRunner.TraceStore to equal ManagerConfig.TraceStore")
	}
	def, ok := mp.Pass3.(*DefaultDefender)
	if !ok {
		t.Fatalf("expected *DefaultDefender, got %T", mp.Pass3)
	}
	if def.TraceStore != ts {
		t.Fatal("expected DefaultDefender.TraceStore to equal ManagerConfig.TraceStore")
	}

	rec, err := mgr.RunOnce(context.Background(), PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 701,
		BaseSHA:  fix.BaseSHA,
		HeadSHA:  fix.HeadSHA,
		PRTitle:  "Multipass trace test",
	})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if rec.TraceID == "" {
		t.Fatal("expected ReviewRecord.TraceID to be populated for multipass Pi run")
	}
	traceID := traces.DeriveTraceID(rec.TraceID)
	wantRootID := traces.DeriveRootSpanID("autoreview:" + traceID)

	// Verify all 3 passes emitted identical correlation headers pointing to the single review root.
	for pass := 1; pass <= 3; pass++ {
		rawMCP, err := os.ReadFile(filepath.Join(mcpDumpDir, fmt.Sprintf("pass-%d.json", pass)))
		if err != nil {
			t.Fatalf("read pass-%d mcp.json: %v", pass, err)
		}
		var mcpCfg struct {
			MCPServers map[string]struct {
				Headers map[string]string `json:"headers"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal(rawMCP, &mcpCfg); err != nil {
			t.Fatalf("unmarshal pass-%d mcp.json: %v", pass, err)
		}
		hdrs := mcpCfg.MCPServers["treedb"].Headers
		if hdrs["X-TreeDB-Trace-ID"] != traceID {
			t.Fatalf("pass %d X-TreeDB-Trace-ID=%q, want %q", pass, hdrs["X-TreeDB-Trace-ID"], traceID)
		}
		wantTP := fmt.Sprintf("00-%s-%s-01", traceID, wantRootID)
		if hdrs["traceparent"] != wantTP {
			t.Fatalf("pass %d traceparent=%q, want %q", pass, hdrs["traceparent"], wantTP)
		}
	}

	// Add a correlated server-side MCP span referencing the header parent ID.
	if _, err := ts.WriteSpans(context.Background(), []traces.SpanRecord{{
		TraceID:      traceID,
		SpanID:       "fedcba9876543210",
		ParentSpanID: wantRootID,
		Client:       "treedb-mcp",
		OpName:       "execute_tool",
		ToolName:     "get_file_context",
		Status:       "ok",
		StartNs:      time.Now().UTC().UnixNano(),
	}}); err != nil {
		t.Fatalf("WriteSpans correlated mcp span: %v", err)
	}

	// Expected spans:
	//   1 synthetic autoreview root
	//   + Pass 1: 1 chat
	//   + Pass 2: 1 chat + 1 tool
	//   + Pass 3: 1 chat + 1 tool
	//   + 1 correlated server-side mcp span
	//   = 7 distinct spans
	spans, err := ts.ListByTraceID(context.Background(), traceID)
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(spans) != 7 {
		t.Fatalf("expected 7 distinct persisted spans, got %d", len(spans))
	}
	seenIDs := make(map[string]struct{}, len(spans))
	for _, sp := range spans {
		if _, dup := seenIDs[sp.SpanID]; dup {
			t.Fatalf("duplicate span_id %q detected across multipass trace", sp.SpanID)
		}
		seenIDs[sp.SpanID] = struct{}{}
	}

	tree, found, err := ts.GetTraceTree(context.Background(), traceID, nil)
	if err != nil || !found || tree == nil {
		t.Fatalf("GetTraceTree: found=%v err=%v", found, err)
	}
	if len(tree.Roots) != 1 || tree.Roots[0].Span.SpanID != wantRootID || tree.Roots[0].Span.OpName != "autoreview" {
		t.Fatalf("expected 1 autoreview root span %s, got %d roots: %+v", wantRootID, len(tree.Roots), tree.Roots)
	}
	if len(tree.Roots[0].Children) != 4 {
		t.Fatalf("expected 4 direct children under root (3 pass chats + 1 mcp span), got %d", len(tree.Roots[0].Children))
	}
	rootSp := tree.Roots[0].Span
	if rootSp.InputTokens != 0 || rootSp.OutputTokens != 0 || rootSp.CacheReadTokens != 0 || rootSp.ReasoningTokens != 0 {
		t.Fatalf("expected zero tokens on synthetic autoreview root span, got in=%d out=%d cache=%d rsn=%d",
			rootSp.InputTokens, rootSp.OutputTokens, rootSp.CacheReadTokens, rootSp.ReasoningTokens)
	}
	if tree.InputTokens != 900 || tree.OutputTokens != 200 || tree.CacheReadTokens != 450 || tree.ReasoningTokens != 45 {
		t.Fatalf("expected tree token rollup from child chat turns only (in=900 out=200 cache=450 rsn=45), got in=%d out=%d cache=%d rsn=%d",
			tree.InputTokens, tree.OutputTokens, tree.CacheReadTokens, tree.ReasoningTokens)
	}
}

func TestMultiPass_NonPiFailedPiAndSharedCLIRunnerRace(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	realHome := setupFakePiHome(t, tmp)

	ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	// 1. Non-Pi multipass writes zero root spans and publishes empty TraceID.
	fakeCmd := filepath.Join(tmp, "fake-cmd")
	cmdScript := `#!/bin/sh
cat >/dev/null
if [ ! -f "$0.called" ]; then
  echo 1 > "$0.called"
  echo '{"change_layers":[],"before_boundary_summary":"a","after_boundary_summary":"b","claim_ledger":[]}'
else
  echo '{"schema_version":2,"summary":"clean","findings":[]}'
fi
`
	if err := os.WriteFile(fakeCmd, []byte(cmdScript), 0o755); err != nil {
		t.Fatal(err)
	}
	nonPiTraceID := traces.DeriveTraceID("autoreview:nonpi-multipass")
	mpNonPi := &MultiPassRunner{
		Config: config.AutoReviewConfig{
			PipelineMode: config.AutoReviewPipelineMultipass,
			Runner:       config.AutoReviewRunnerCommand,
		},
		TraceStore: ts,
		RunnerFactory: func(int, config.PassConfig) Runner {
			return &CLIRunner{
				Runner:  config.AutoReviewRunnerCommand,
				Bin:     fakeCmd,
				Timeout: 5 * time.Second,
			}
		},
	}
	_, nonPiOut, err := mpNonPi.ReviewV2(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 702,
		HeadSHA:  strings.Repeat("b", 40),
		TraceID:  nonPiTraceID,
	})
	if err != nil {
		t.Fatalf("non-pi ReviewV2: %v", err)
	}
	if nonPiOut.TraceID != "" {
		t.Fatalf("expected empty TraceID for non-Pi multipass run, got %q", nonPiOut.TraceID)
	}
	if spans, _ := ts.ListByTraceID(context.Background(), nonPiTraceID); len(spans) != 0 {
		t.Fatalf("expected 0 spans for non-Pi multipass run, got %d", len(spans))
	}

	// 2. Failed Pass 1 Pi run persists partial Pi spans + error-status root span.
	fakePiFail := filepath.Join(tmp, "fake-pi-fail")
	failScript := `#!/bin/sh
cat >/dev/null
echo '{"type":"message_end","timestamp":"2026-12-22T02:10:01Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"error","errorMessage":"HTTP 503","usage":{"input":75,"output":12,"cacheRead":9,"reasoning":4},"content":[]}}'
exit 1
`
	if err := os.WriteFile(fakePiFail, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	failTraceID := traces.DeriveTraceID("autoreview:fail-pass1-multipass")
	mpFail := &MultiPassRunner{
		Config: config.AutoReviewConfig{
			PipelineMode:   config.AutoReviewPipelineMultipass,
			Runner:         config.AutoReviewRunnerPi,
			RunnerProvider: "openai-codex",
			RunnerModel:    "gpt-6.2-sol",
		},
		TraceStore: ts,
		RunnerFactory: func(int, config.PassConfig) Runner {
			return &CLIRunner{
				Runner:   config.AutoReviewRunnerPi,
				Bin:      fakePiFail,
				Provider: "openai-codex",
				Model:    "gpt-6.2-sol",
				RealHome: realHome,
				Timeout:  5 * time.Second,
			}
		},
	}
	_, failOut, fErr := mpFail.ReviewV2(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 703,
		HeadSHA:  strings.Repeat("c", 40),
		TraceID:  failTraceID,
	})
	if fErr == nil {
		t.Fatal("expected error from failed Pass 1 Pi run")
	}
	if failOut.TraceID != failTraceID {
		t.Fatalf("expected TraceID=%q preserved on failed Pi pass, got %q", failTraceID, failOut.TraceID)
	}
	failTree, found, err := ts.GetTraceTree(context.Background(), failTraceID, nil)
	if err != nil || !found || failTree == nil || len(failTree.Roots) != 1 {
		t.Fatalf("expected 1 error root span for failed Pi pass, found=%v err=%v", found, err)
	}
	if failTree.Roots[0].Span.Status != "error" || len(failTree.Roots[0].Children) != 1 {
		t.Fatalf("unexpected failed root span status=%q children=%d", failTree.Roots[0].Span.Status, len(failTree.Roots[0].Children))
	}

	// 3. Shared *CLIRunner with TraceStore == nil invoked concurrently across two multipass runs (-race).
	fakePiOK := filepath.Join(tmp, "fake-pi-ok")
	okScript := `#!/bin/sh
prompt=$(cat)
case "$prompt" in
  *'"schema_version": 2'*)
    echo '{"type":"message_end","timestamp":"2026-12-22T02:20:02Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","usage":{"input":20,"output":7},"content":[{"type":"text","text":"{\"schema_version\":2,\"summary\":\"ok\",\"findings\":[]}"}]}}'
    ;;
  *)
    echo '{"type":"message_end","timestamp":"2026-12-22T02:20:01Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","usage":{"input":10,"output":5},"content":[{"type":"text","text":"{\"change_layers\":[],\"before_boundary_summary\":\"a\",\"after_boundary_summary\":\"b\",\"claim_ledger\":[]}"}]}}'
    ;;
esac
`
	if err := os.WriteFile(fakePiOK, []byte(okScript), 0o755); err != nil {
		t.Fatal(err)
	}
	sharedCLI := &CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Bin:      fakePiOK,
		Provider: "openai-codex",
		Model:    "gpt-6.2-sol",
		RealHome: realHome,
		Timeout:  5 * time.Second,
	}
	mpShared := &MultiPassRunner{
		Config: config.AutoReviewConfig{
			PipelineMode:   config.AutoReviewPipelineMultipass,
			Runner:         config.AutoReviewRunnerPi,
			RunnerProvider: "openai-codex",
			RunnerModel:    "gpt-6.2-sol",
		},
		TraceStore: ts,
		RunnerFactory: func(int, config.PassConfig) Runner {
			return sharedCLI
		},
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tid := traces.DeriveTraceID(fmt.Sprintf("autoreview:concurrent-%d", idx))
			_, out, rErr := mpShared.ReviewV2(context.Background(), ReviewRequest{
				Repo:     "tree-db/demo",
				PRNumber: 710 + idx,
				HeadSHA:  fmt.Sprintf("%040x", idx+1),
				TraceID:  tid,
			})
			if rErr != nil {
				errs <- fmt.Errorf("run %d: %w", idx, rErr)
				return
			}
			if out.TraceID != tid {
				errs <- fmt.Errorf("run %d: got TraceID=%q want %q", idx, out.TraceID, tid)
				return
			}
			spans, sErr := ts.ListByTraceID(context.Background(), tid)
			if sErr != nil {
				errs <- sErr
				return
			}
			if len(spans) != 3 {
				errs <- fmt.Errorf("run %d: expected 3 spans (root + pass1 + pass2), got %d", idx, len(spans))
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if sharedCLI.TraceStore != nil {
		t.Fatal("expected shared *CLIRunner.TraceStore to remain nil (shallow copy)")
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

func TestMultiPass_DeferredTraceFlushOffReviewDeadline(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	realHome := setupFakePiHome(t, tmp)
	fix := newTestGitFixture(t, 801)

	ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	counterPath := filepath.Join(tmp, "calls.txt")
	fakePi := filepath.Join(tmp, "fake-pi-deferred")
	script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ $n -eq 1 ]; then
  echo '{"type":"message_end","timestamp":"2026-12-22T02:00:01Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","usage":{"input":10,"output":5},"content":[{"type":"text","text":"{\"change_layers\":[],\"before_boundary_summary\":\"a\",\"after_boundary_summary\":\"b\",\"claim_ledger\":[]}"}]}}'
else
  echo '{"type":"message_end","timestamp":"2026-12-22T02:00:02Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","usage":{"input":20,"output":7},"content":[{"type":"text","text":"{\"schema_version\":2,\"summary\":\"clean\",\"findings\":[]}"}]}}'
fi
`, counterPath, counterPath, counterPath)
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var (
		writeCalls atomic.Int32
		invCalls   atomic.Int32
	)
	collector := &piTraceCollector{
		writeFn: func(wCtx context.Context, store *traces.TraceStore, spans []traces.SpanRecord) (traces.WriteResult, error) {
			writeCalls.Add(1)
			return store.WriteSpans(wCtx, spans)
		},
	}

	mp := &MultiPassRunner{
		Config: config.AutoReviewConfig{
			PipelineMode:   config.AutoReviewPipelineMultipass,
			Runner:         config.AutoReviewRunnerPi,
			RunnerProvider: "openai-codex",
			RunnerModel:    "gpt-6.2-sol",
		},
		TraceStore: ts,
		RunnerFactory: func(pass int, pc config.PassConfig) Runner {
			return &CLIRunner{
				Runner:   pc.Runner,
				Bin:      fakePi,
				Provider: "openai-codex",
				Model:    "gpt-6.2-sol",
				RealHome: realHome,
				Timeout:  5 * time.Second,
			}
		},
		InvariantMatcher: func(ctx context.Context, _ ReviewRequest) ([]TouchedInvariant, error) {
			invCalls.Add(1)
			if got := writeCalls.Load(); got != 0 {
				t.Errorf("expected 0 trace writes before Pass 2 starts, got %d", got)
			}
			if ctx.Err() != nil {
				t.Errorf("expected live review ctx when Pass 2 starts, got %v", ctx.Err())
			}
			return nil, nil
		},
	}

	traceID := traces.DeriveTraceID("autoreview:deferred-801-ok")
	reqCtx, cancel := context.WithTimeout(withPiTraceCollector(context.Background(), collector), 5*time.Second)
	defer cancel()
	_, out, err := mp.ReviewV2(reqCtx, ReviewRequest{
		Repo:     "tree-db/demo",
		RepoDir:  fix.MirrorDir,
		PRNumber: 801,
		BaseSHA:  fix.BaseSHA,
		HeadSHA:  fix.HeadSHA,
		TraceID:  traceID,
	})
	if err != nil {
		t.Fatalf("ReviewV2: %v", err)
	}
	if invCalls.Load() != 1 {
		t.Fatalf("expected InvariantMatcher to run once, got %d", invCalls.Load())
	}
	// Expect 3 write batches flushed on return: Pass 1, Pass 2, and synthetic root.
	if got := writeCalls.Load(); got != 3 {
		t.Fatalf("expected 3 deferred trace writes on ReviewV2 return, got %d", got)
	}
	if out.TraceID != traceID {
		t.Fatalf("expected TraceID=%q when spans persisted, got %q", traceID, out.TraceID)
	}

	// Verify TraceID is cleared when all child and root trace writes fail with Accepted == 0.
	mp.InvariantMatcher = nil
	_ = os.Remove(counterPath)
	failCollector := &piTraceCollector{
		writeFn: func(context.Context, *traces.TraceStore, []traces.SpanRecord) (traces.WriteResult, error) {
			return traces.WriteResult{}, errors.New("trace store down")
		},
	}
	failTID := traces.DeriveTraceID("autoreview:deferred-801-fail-all")
	_, failOut, err := mp.ReviewV2(withPiTraceCollector(context.Background(), failCollector), ReviewRequest{
		Repo:     "tree-db/demo",
		RepoDir:  fix.MirrorDir,
		PRNumber: 802,
		BaseSHA:  fix.BaseSHA,
		HeadSHA:  fix.HeadSHA,
		TraceID:  failTID,
	})
	if err != nil {
		t.Fatalf("ReviewV2 (trace store down): %v", err)
	}
	if failOut.TraceID != "" {
		t.Fatalf("expected empty TraceID when no spans were accepted, got %q", failOut.TraceID)
	}

	// Verify TraceID is preserved when a child span is accepted even if the root span fails.
	_ = os.Remove(counterPath)
	var childOnlyCalls atomic.Int32
	mp.InvariantMatcher = func(ctx context.Context, _ ReviewRequest) ([]TouchedInvariant, error) {
		if got := childOnlyCalls.Load(); got != 0 {
			t.Errorf("expected 0 partial trace writes before Pass 2 starts, got %d", got)
		}
		return nil, nil
	}
	partialCollector := &piTraceCollector{
		writeFn: func(wCtx context.Context, store *traces.TraceStore, spans []traces.SpanRecord) (traces.WriteResult, error) {
			childOnlyCalls.Add(1)
			if len(spans) > 0 && spans[0].OpName == "autoreview" {
				return traces.WriteResult{}, errors.New("root write rejected")
			}
			return store.WriteSpans(wCtx, spans)
		},
	}
	partialTID := traces.DeriveTraceID("autoreview:deferred-801-child-only")
	_, partialOut, err := mp.ReviewV2(withPiTraceCollector(context.Background(), partialCollector), ReviewRequest{
		Repo:     "tree-db/demo",
		RepoDir:  fix.MirrorDir,
		PRNumber: 803,
		BaseSHA:  fix.BaseSHA,
		HeadSHA:  fix.HeadSHA,
		TraceID:  partialTID,
	})
	if err != nil {
		t.Fatalf("ReviewV2 (child accepted, root failed): %v", err)
	}
	if partialOut.TraceID != partialTID {
		t.Fatalf("expected TraceID=%q when child span accepted and root failed, got %q", partialTID, partialOut.TraceID)
	}
}
