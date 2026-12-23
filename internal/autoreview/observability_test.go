package autoreview

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestParseStrictFindingDelta(t *testing.T) {
	t.Parallel()

	// Valid single raw object
	d, err := ParseStrictFindingDelta([]byte(`  {"review_confirmed":true,"remove":[{"id":"f1","reason":"false positive"}]}  `))
	if err != nil || !d.ReviewConfirmed || len(d.Remove) != 1 {
		t.Fatalf("expected valid strict raw delta, got %+v err=%v", d, err)
	}

	// Valid single fenced object with no surrounding prose
	fenced := "```json\n{\"review_confirmed\":true,\"summary\":\"clean\"}\n```"
	d2, err := ParseStrictFindingDelta([]byte(fenced))
	if err != nil || !d2.ReviewConfirmed || d2.Summary != "clean" {
		t.Fatalf("expected valid strict fenced delta, got %+v err=%v", d2, err)
	}

	// Reject multi-object prose truncation (#688 PRRT_kwDOV7_xSs7HRBMl)
	for _, bad := range []string{
		`Example: {"review_confirmed":true} Final: {"remove"`,
		`Here is the delta: {"review_confirmed":true}`,
		"```json\n{\"review_confirmed\":true}\n```\ntrailing note",
		`{"review_confirmed":true}{"review_confirmed":false}`,
		`{"remove"`,
		``,
	} {
		if _, err := ParseStrictFindingDelta([]byte(bad)); err == nil {
			t.Fatalf("expected ParseStrictFindingDelta to reject %q", bad)
		}
	}
}

func TestPiHarness_TracePersistenceHeadersAndTelemetry(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	mcpDumpPath := filepath.Join(tmp, "mcp_dump.json")
	counterPath := filepath.Join(tmp, "calls.txt")
	fakePi := filepath.Join(tmp, "fake-pi")
	script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
if [ -n "$PI_CODING_AGENT_DIR" ] && [ -f "$PI_CODING_AGENT_DIR/mcp.json" ] && [ $n -eq 1 ]; then
  cp "$PI_CODING_AGENT_DIR/mcp.json" %q
fi
cat >/dev/null
if [ $n -eq 1 ]; then
  echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}'
  echo '{"type":"message_end","timestamp":"2026-12-22T01:00:01Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":1000,"usage":{"input":500,"output":120,"cacheRead":300,"reasoning":40},"content":[{"type":"toolCall","id":"t1","name":"mcp__treedb__review_context","arguments":{}},{"type":"text","text":"{\"summary\":\"Initial.\",\"findings\":[{\"path\":\"a.go\",\"line\":1,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}]}}'
else
  echo '{"type":"message_end","timestamp":"2026-12-22T01:00:03Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":400,"usage":{"input":100,"output":40,"cacheRead":80,"reasoning":15},"content":[{"type":"text","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"disproved\"}],\"review_confirmed\":true}"}]}}'
fi
`, counterPath, counterPath, counterPath, mcpDumpPath)
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	traceID := traces.DeriveTraceID("autoreview:tree-db/demo#77@abcdef:0")
	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Bin:               fakePi,
		Provider:          "openai-codex",
		Model:             "gpt-6.2-sol",
		Effort:            "medium",
		MaxFollowupRounds: 1,
		MCPBaseURL:        "http://127.0.0.1:7337/mcp",
		MCPProfile:        "review",
		TraceStore:        ts,
		RealHome:          realHome,
		Timeout:           5 * time.Second,
	}

	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 77,
		HeadSHA:  strings.Repeat("a", 40),
		TraceID:  traceID,
	})
	if err != nil {
		t.Fatalf("Review: %v", err)
	}

	// Verify telemetry breakdown populated across initial + follow-up round.
	if out.Provider != "openai-codex" || out.Effort != "medium" || out.TraceID != traceID {
		t.Fatalf("unexpected metadata: provider=%q effort=%q traceID=%q", out.Provider, out.Effort, out.TraceID)
	}
	if out.FollowupRounds != 1 || out.Turns != 2 || out.ToolCalls != 1 || out.RemovedCount != 1 {
		t.Fatalf("unexpected counts: rounds=%d turns=%d tools=%d removed=%d", out.FollowupRounds, out.Turns, out.ToolCalls, out.RemovedCount)
	}
	if out.CacheReadTokens != 380 || out.ReasoningTokens != 55 {
		t.Fatalf("unexpected token breakdown: cacheRead=%d reasoning=%d", out.CacheReadTokens, out.ReasoningTokens)
	}

	// Verify mcp.json contains X-TreeDB-Trace-ID and W3C traceparent.
	rawMCP, err := os.ReadFile(mcpDumpPath)
	if err != nil {
		t.Fatalf("read mcp_dump.json: %v", err)
	}
	var mcpCfg struct {
		MCPServers map[string]struct {
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(rawMCP, &mcpCfg); err != nil {
		t.Fatalf("unmarshal mcp.json: %v", err)
	}
	hdrs := mcpCfg.MCPServers["treedb"].Headers
	if hdrs["X-TreeDB-Trace-ID"] != traceID {
		t.Fatalf("expected X-TreeDB-Trace-ID=%q, got %q", traceID, hdrs["X-TreeDB-Trace-ID"])
	}
	if !strings.HasPrefix(hdrs["traceparent"], "00-"+traceID+"-") || !strings.HasSuffix(hdrs["traceparent"], "-01") {
		t.Fatalf("unexpected traceparent header: %q", hdrs["traceparent"])
	}

	// Verify spans persisted in traces-db under the single review root span
	// referenced by the traceparent correlation header.
	wantRootID := traces.DeriveRootSpanID("autoreview:" + traceID)
	// Also write a synthetic correlated server-side MCP span using the header parent ID.
	if _, err := ts.WriteSpans(context.Background(), []traces.SpanRecord{{
		TraceID:      traceID,
		SpanID:       "0123456789abcdef",
		ParentSpanID: wantRootID,
		Client:       "treedb-mcp",
		OpName:       "execute_tool",
		ToolName:     "review_context",
		Status:       "ok",
		StartNs:      time.Now().UTC().UnixNano(),
	}}); err != nil {
		t.Fatalf("WriteSpans mcp span: %v", err)
	}
	spans, err := ts.ListByTraceID(context.Background(), traceID)
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(spans) != 5 {
		t.Fatalf("expected 5 persisted spans (root + round0 chat + tool + round1 chat + mcp tool), got %d", len(spans))
	}
	tree, found, err := ts.GetTraceTree(context.Background(), traceID, nil)
	if err != nil || !found || tree == nil {
		t.Fatalf("GetTraceTree: found=%v err=%v", found, err)
	}
	if len(tree.Roots) != 1 || tree.Roots[0].Span.SpanID != wantRootID || tree.Roots[0].Span.OpName != "autoreview" {
		t.Fatalf("expected single autoreview root span %s, got %d roots: %+v", wantRootID, len(tree.Roots), tree.Roots)
	}
	if len(tree.Roots[0].Children) != 3 {
		t.Fatalf("expected 3 children under root (round0 chat, round1 chat, correlated mcp tool), got %d", len(tree.Roots[0].Children))
	}
	// Synthetic root span MUST keep token counters zero so GetTraceTree and
	// trace rollups do not double-count usage recorded on child Pi chat spans.
	rootSp := tree.Roots[0].Span
	if rootSp.InputTokens != 0 || rootSp.OutputTokens != 0 || rootSp.CacheReadTokens != 0 || rootSp.ReasoningTokens != 0 {
		t.Fatalf("expected zero token counters on synthetic autoreview root span, got in=%d out=%d cache=%d rsn=%d",
			rootSp.InputTokens, rootSp.OutputTokens, rootSp.CacheReadTokens, rootSp.ReasoningTokens)
	}
	if tree.InputTokens != 600 || tree.OutputTokens != 160 || tree.CacheReadTokens != 380 || tree.ReasoningTokens != 55 {
		t.Fatalf("expected trace tree token totals from child spans only (in=600 out=160 cache=380 rsn=55), got in=%d out=%d cache=%d rsn=%d",
			tree.InputTokens, tree.OutputTokens, tree.CacheReadTokens, tree.ReasoningTokens)
	}

	// Verify failed follow-up round still accumulates completed turn usage and
	// TraceStore==nil leaves out.TraceID empty.
	cntFailFU := filepath.Join(tmp, "calls-fail-fu.txt")
	fakePiFailFU := filepath.Join(tmp, "fake-pi-fail-fu")
	failFUScript := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ $n -eq 1 ]; then
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-6.2-sol","stopReason":"stop","usage":{"input":100,"output":20},"content":[{"type":"text","text":"{\"summary\":\"Init.\",\"findings\":[{\"path\":\"a.go\",\"line\":1,\"severity\":\"medium\",\"title\":\"T\",\"body\":\"B\"}]}"}]}}'
else
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-6.2-sol","stopReason":"error","errorMessage":"HTTP 503","usage":{"input":40,"output":10,"cacheRead":15,"reasoning":5},"content":[]}}'
  exit 1
fi
`, cntFailFU, cntFailFU, cntFailFU)
	if err := os.WriteFile(fakePiFailFU, []byte(failFUScript), 0o755); err != nil {
		t.Fatal(err)
	}
	rNoTS := &CLIRunner{
		Runner:             config.AutoReviewRunnerPi,
		Bin:                fakePiFailFU,
		Provider:           "openai-codex",
		Model:              "gpt-6.2-sol",
		MaxFollowupRounds:  1,
		RealHome:           realHome,
		Timeout:            5 * time.Second,
		followUpRetryDelay: -1,
	}
	failOut, fErr := rNoTS.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 78, TraceID: traceID})
	if fErr == nil {
		t.Fatalf("expected error from failed follow-up round")
	}
	if failOut.TraceID != "" {
		t.Fatalf("expected empty TraceID when TraceStore is nil, got %q", failOut.TraceID)
	}
	rawFailFUCalls, _ := os.ReadFile(cntFailFU)
	if strings.TrimSpace(string(rawFailFUCalls)) != "3" {
		t.Fatalf("expected 3 calls (initial + follow-up attempt + 1 retry), got %q", strings.TrimSpace(string(rawFailFUCalls)))
	}
	if failOut.InputTokens != 210 || failOut.OutputTokens != 50 || failOut.CacheReadTokens != 30 || failOut.ReasoningTokens != 10 || failOut.Turns != 3 || failOut.FollowupRounds != 0 {
		t.Fatalf("expected failed follow-up + retry billable usage accumulated without incrementing FollowupRounds, got %+v", failOut)
	}

	// Verify failed initial Pi run preserves billable usage too.
	fakePiFailInit := filepath.Join(tmp, "fake-pi-fail-init")
	failInitScript := `#!/bin/sh
cat >/dev/null
echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-6.2-sol","stopReason":"error","errorMessage":"HTTP 503","usage":{"input":70,"output":12,"cacheRead":8,"reasoning":3},"content":[]}}'
exit 1
`
	if err := os.WriteFile(fakePiFailInit, []byte(failInitScript), 0o755); err != nil {
		t.Fatal(err)
	}
	rFailInit := &CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Bin:      fakePiFailInit,
		Provider: "openai-codex",
		Model:    "gpt-6.2-sol",
		RealHome: realHome,
		Timeout:  5 * time.Second,
	}
	initFailOut, initErr := rFailInit.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 79, TraceID: traceID})
	if initErr == nil {
		t.Fatalf("expected error from failed initial Pi run")
	}
	if initFailOut.InputTokens != 78 || initFailOut.OutputTokens != 15 || initFailOut.CacheReadTokens != 8 || initFailOut.ReasoningTokens != 3 || initFailOut.Turns != 1 {
		t.Fatalf("expected failed initial Pi billable usage preserved, got %+v", initFailOut)
	}

	// Verify non-Pi runner never publishes TraceID even when TraceStore != nil.
	fakeCmd := filepath.Join(tmp, "fake-cmd")
	if err := os.WriteFile(fakeCmd, []byte("#!/bin/sh\ncat >/dev/null\necho '{\"summary\":\"ok\",\"findings\":[]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rNonPi := &CLIRunner{
		Runner:     config.AutoReviewRunnerCommand,
		Bin:        fakeCmd,
		TraceStore: ts,
		Timeout:    5 * time.Second,
	}
	nonPiOut, npErr := rNonPi.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 80, TraceID: traceID})
	if npErr != nil {
		t.Fatalf("non-pi Review failed: %v", npErr)
	}
	if nonPiOut.TraceID != "" {
		t.Fatalf("expected empty TraceID for non-Pi runner that wrote no spans, got %q", nonPiOut.TraceID)
	}
}

func TestStore_Summarize_UncappedOver500AndRollups(t *testing.T) {
	t.Parallel()

	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Now().UTC()
	for i := 1; i <= 510; i++ {
		sha := fmt.Sprintf("%040x", i)
		runner, provider, model, effort := "pi", "openai-codex", "gpt-6.2-sol", "medium"
		status := StatusCompleted
		findings := 2
		removed := 1
		if i > 400 {
			runner, provider, model, effort = "codex", "openai", "gpt-5-codex", "high"
			if i%2 == 0 {
				status = StatusFailed
				findings = 0
				removed = 0
			} else {
				findings = 3
				removed = 0
			}
		}
		pr := (i % 50) + 1
		claim, err := st.TryClaim("tree-db/demo", pr, sha, ClaimOptions{
			Mode:     config.AutoReviewModeComment,
			Runner:   runner,
			Provider: provider,
			Model:    model,
			Effort:   effort,
			Now:      now,
		})
		if err != nil || !claim.Claimed {
			t.Fatalf("TryClaim %d: claimed=%v err=%v", i, claim.Claimed, err)
		}
		if _, err := st.MarkResult(claim.Record.ID, ResultUpdate{
			Status:          status,
			Runner:          runner,
			Provider:        provider,
			Model:           model,
			Effort:          effort,
			FollowupRounds:  1,
			Turns:           3,
			ToolCalls:       4,
			FindingsCount:   findings,
			RemovedCount:    removed,
			InputTokens:     1000,
			OutputTokens:    200,
			CacheReadTokens: 300,
			ReasoningTokens: 50,
			DurationMs:      1000,
			TraceID:         traces.DeriveTraceID(claim.Record.ID),
			Now:             now,
		}); err != nil {
			t.Fatalf("MarkResult %d: %v", i, err)
		}
	}

	summary, err := st.Summarize(ListFilter{})
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if summary.Counts.Total != 510 {
		t.Fatalf("expected uncapped total=510, got %d", summary.Counts.Total)
	}
	if len(summary.ByRunnerModel) != 2 {
		t.Fatalf("expected 2 runner/model rollups, got %d", len(summary.ByRunnerModel))
	}
	g0 := summary.ByRunnerModel[0]
	if g0.Runner != "pi" || g0.Total != 400 || g0.Succeeded != 400 || g0.SuccessRate != 1.0 || g0.TotalRemoved != 400 || g0.TotalCacheReadTokens != 400*300 {
		t.Fatalf("unexpected pi rollup: %+v", g0)
	}
	g1 := summary.ByRunnerModel[1]
	if g1.Runner != "codex" || g1.Total != 110 || g1.Succeeded != 55 || g1.Failed != 55 || g1.SuccessRate != 0.5 {
		t.Fatalf("unexpected codex rollup: %+v", g1)
	}
}
