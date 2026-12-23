package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestDashboardToolCallAnalyticsAPIsAndHTML(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Demo\n"), 0o644)

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/alpha",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoA,
			DataDir: filepath.Join(tmp, "data", "alpha-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer md.Close()

	cs := md.ControlStore()
	_ = cs.RecordEvent(telemetry.EventInput{
		Tool:            "search_code",
		Repo:            "org/alpha",
		AgentID:         "agy-1",
		SessionID:       "mcp_sess_abc",
		ClientName:      "antigravity-cli",
		ClientVersion:   "2.1.0",
		Harness:         "antigravity",
		Model:           "gemini-4-carbon",
		QueryPreview:    "FastIndexLookup",
		ArgsSanitized:   `{"repo":"org/alpha","query":"FastIndexLookup"}`,
		ResponsePreview: `{"hits":[{"path":"engine.go"}]}`,
		RequestBytes:    48,
		ResponseBytes:   320,
		LatencyMs:       14,
		Hits:            2,
	})
	_ = cs.RecordEvent(telemetry.EventInput{
		Tool:            "find_symbol",
		Repo:            "org/alpha",
		AgentID:         "agy-1",
		SessionID:       "mcp_sess_abc",
		ClientName:      "antigravity-cli",
		ClientVersion:   "2.1.0",
		Harness:         "antigravity",
		Model:           "gemini-4-carbon",
		QueryPreview:    "MissingSym",
		ArgsSanitized:   `{"repo":"org/alpha","name":"MissingSym"}`,
		ResponsePreview: `repo "org/missing" not found`,
		RequestBytes:    44,
		ResponseBytes:   60,
		LatencyMs:       9,
		IsError:         true,
		ErrorMsg:        `repo "org/missing" not found`,
	})

	h := New(md)

	// 1. Unified app includes Tool Call Analytics views & containers with zero CSS motion.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard code=%d", rec.Code)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{
		"tool_health",
		"failure_groups",
		"client_breakdown",
		"model_breakdown",
		"/api/sessions/calls",
		"Trace Explorer",
	} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") {
		t.Fatalf("expected zero CSS motion in unified dashboard assets")
	}

	// 2. GET /api/dashboard exposes tool_descriptions, failure_groups, client_breakdown, model_breakdown.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard code=%d", rec.Code)
	}
	var dash map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &dash); err != nil {
		t.Fatalf("decode /api/dashboard: %v", err)
	}
	if descs, ok := dash["tool_descriptions"].(map[string]any); !ok || descs["search_code"] == "" {
		t.Fatalf("expected tool_descriptions in /api/dashboard, got %v", dash["tool_descriptions"])
	}
	ov := dash["overview"].(map[string]any)
	if fg, ok := ov["failure_groups"].([]any); !ok || len(fg) != 1 {
		t.Fatalf("expected 1 failure_group in overview, got %+v", ov["failure_groups"])
	}
	if cb, ok := ov["client_breakdown"].([]any); !ok || len(cb) != 1 {
		t.Fatalf("expected 1 client_breakdown in overview, got %+v", ov["client_breakdown"])
	}
	if mb, ok := ov["model_breakdown"].([]any); !ok || len(mb) != 1 {
		t.Fatalf("expected 1 model_breakdown in overview, got %+v", ov["model_breakdown"])
	}

	// 3. GET /api/events indexed filters (error_type, client_name, model, session_id).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events?error_type=not_found&client_name=antigravity-cli&model=gemini-4-carbon", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/events filtered code=%d", rec.Code)
	}
	var evResp struct {
		Events []telemetry.EventRecord `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &evResp); err != nil {
		t.Fatalf("decode /api/events: %v", err)
	}
	if len(evResp.Events) != 1 || evResp.Events[0].Tool != "find_symbol" {
		t.Fatalf("expected 1 filtered error event, got %+v", evResp.Events)
	}

	// 4. GET /api/sessions + GET /api/sessions/calls chronological trace.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sessions?repo=org/alpha", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions code=%d", rec.Code)
	}
	var sessResp struct {
		Sessions []telemetry.ToolCallSessionSummary `json:"sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sessResp); err != nil {
		t.Fatalf("decode /api/sessions: %v", err)
	}
	if len(sessResp.Sessions) != 1 || sessResp.Sessions[0].SessionID != "mcp_sess_abc" || sessResp.Sessions[0].CallCount != 2 {
		t.Fatalf("unexpected /api/sessions payload: %+v", sessResp.Sessions)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sessions/calls?session_id=mcp_sess_abc", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/calls code=%d", rec.Code)
	}
	var traceResp struct {
		Calls []telemetry.EventRecord `json:"calls"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &traceResp); err != nil {
		t.Fatalf("decode /api/sessions/calls: %v", err)
	}
	if len(traceResp.Calls) != 2 || traceResp.Calls[0].Tool != "search_code" || traceResp.Calls[1].Tool != "find_symbol" {
		t.Fatalf("expected chronological 2-call session trace, got %+v", traceResp.Calls)
	}

	// 5. CSV export includes new token & client columns.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events?format=csv", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("est_resp_tokens")) || !bytes.Contains(rec.Body.Bytes(), []byte("gemini-4-carbon")) {
		t.Fatalf("unexpected CSV export: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHarnessHookScriptLifecycle(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "treedb-agent-hook.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Fatalf("hook script missing: %v", err)
	}

	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	h := NewStandalone(memory.NewService(st), coordSvc)
	ts := httptest.NewServer(h)
	defer ts.Close()

	stateDir := filepath.Join(tmp, "hook-state")
	runHook := func(event, stdinJSON string) string {
		t.Helper()
		cmd := exec.Command("/bin/sh", scriptPath)
		cmd.Stdin = strings.NewReader(stdinJSON)
		cmd.Env = append(os.Environ(),
			"TREEDB_MCP_URL="+ts.URL,
			"TREEDB_HOOK_EVENT="+event,
			"TREEDB_HOOK_SYNC=1",
			"TREEDB_HOOK_THROTTLE_SEC=60",
			"TREEDB_HOOK_STATE_DIR="+stateDir,
			// Set when the tests run inside Claude Code, which changes the Stop reply.
			"CLAUDE_CODE_SESSION_ID=",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("hook %s failed: %v out=%s", event, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// Create a synthetic Antigravity transcript with PLANNER_RESPONSE token/cache usage.
	transcriptPath := filepath.Join(tmp, "transcript.jsonl")
	transcriptLines := strings.Join([]string{
		`{"type":"PLANNER_RESPONSE","input_tokens":10000,"cache_read_tokens":0,"output_tokens":200}`,
		`{"type":"PLANNER_RESPONSE","input_tokens":2000,"cache_read_tokens":18000,"output_tokens":300}`,
	}, "\n") + "\n"
	if err := os.WriteFile(transcriptPath, []byte(transcriptLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. PreInvocation marks the agent active ("working") and reads incremental token cache stats.
	out := runHook("PreInvocation", `{"conversationId":"11223344-aaaa-bbbb","hookEventName":"PreInvocation","modelName":"gemini-4-carbon","transcriptPath":"`+transcriptPath+`","cwd":"`+tmp+`"}`)
	if out != "{}" {
		t.Fatalf("expected {} from PreInvocation, got %q", out)
	}
	agents, sum := coordSvc.ListActiveAgents(context.Background(), coord.ActiveAgentsOptions{Limit: 10})
	if len(agents) != 1 || !agents[0].IsActive || agents[0].Status != "working" || agents[0].Client != "antigravity" || sum.ActiveTotalCount != 1 {
		t.Fatalf("expected 1 active working antigravity agent, got agents=%+v sum=%+v", agents, sum)
	}
	// Total input = (10000+0) + (2000+18000) = 30000; cache_read = 18000 -> 60.0% hit rate; output = 500; total = 30500; 1/2 prompts cached (50.0%).
	if agents[0].TokenInputTotal != 30000 || agents[0].TokenCacheRead != 18000 || agents[0].TokenOutputTotal != 500 || agents[0].TokenTotal != 30500 || agents[0].TokenCacheHitPct != 60.0 || agents[0].LLMCalls != 2 || agents[0].LLMCacheHits != 1 || agents[0].LLMCacheHitPct != 50.0 || agents[0].Model != "gemini-4-carbon" {
		t.Fatalf("unexpected token/cache stats on agent: %+v", agents[0])
	}
	if sum.TokenCacheHitPct != 60.0 || sum.TokenTotal != 30500 || sum.TokenCacheRead != 18000 || sum.LLMCacheHits != 1 || sum.LLMCalls != 2 || sum.LLMCacheHitPct != 50.0 {
		t.Fatalf("unexpected fleet token/cache summary: %+v", sum)
	}

	// Append one more cached turn to transcript and verify incremental seek() updates totals on Stop.
	f, err := os.OpenFile(transcriptPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"PLANNER_RESPONSE","input_tokens":1000,"cache_read_tokens":19000,"output_tokens":100}` + "\n")
	f.Close()

	// 2. Stop with fullyIdle=false (e.g. waiting on a 90s CI timer) MUST keep status="working"!
	out = runHook("Stop", `{"conversationId":"11223344-aaaa-bbbb","hookEventName":"Stop","fullyIdle":false,"terminationReason":"NO_TOOL_CALL","transcriptPath":"`+transcriptPath+`","cwd":"`+tmp+`"}`)
	if out != `{"decision":""}` {
		t.Fatalf("expected {\"decision\":\"\"} from Stop, got %q", out)
	}
	agents, _ = coordSvc.ListActiveAgents(context.Background(), coord.ActiveAgentsOptions{Limit: 10})
	if len(agents) != 1 || !agents[0].IsActive || agents[0].Status != "working" {
		t.Fatalf("expected agent to remain active working while fullyIdle=false, got %+v", agents)
	}

	// 3. Stop with fullyIdle=true transitions immediately to inactive ("idle") bypassing throttle and picks up the appended transcript delta.
	out = runHook("Stop", `{"conversationId":"11223344-aaaa-bbbb","hookEventName":"Stop","fullyIdle":true,"terminationReason":"NO_TOOL_CALL","transcriptPath":"`+transcriptPath+`","cwd":"`+tmp+`"}`)
	if out != `{"decision":""}` {
		t.Fatalf("expected {\"decision\":\"\"} from Stop, got %q", out)
	}
	agents, sum = coordSvc.ListActiveAgents(context.Background(), coord.ActiveAgentsOptions{Limit: 10})
	if len(agents) != 1 || agents[0].IsActive || agents[0].Status != "idle" || sum.InactiveCount != 1 {
		t.Fatalf("expected agent to transition to inactive idle when fullyIdle=true, got agents=%+v sum=%+v", agents, sum)
	}
	// Total input = 30000 + (1000+19000) = 50000; cache_read = 37000 -> 74.0%; output = 600; total = 50600; llm_calls = 3; 2/3 prompts cached (66.7%).
	if agents[0].TokenInputTotal != 50000 || agents[0].TokenCacheRead != 37000 || agents[0].TokenOutputTotal != 600 || agents[0].TokenTotal != 50600 || agents[0].TokenCacheHitPct != 74.0 || agents[0].LLMCalls != 3 || agents[0].LLMCacheHits != 2 || agents[0].LLMCacheHitPct != 66.7 {
		t.Fatalf("expected incremental delta token stats on Stop, got %+v", agents[0])
	}
}
