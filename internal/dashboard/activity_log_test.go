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

func TestKnowledgeBaseVsActivityLogAndPurge(t *testing.T) {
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

	ctx := context.Background()
	alphaMem := md.Repos()[0].ActiveMemory()

	// 1. Add an evergreen Knowledge Base architecture entry + a transient session handoff.
	if _, err := alphaMem.Retain(ctx, memory.RetainInput{
		Kind:               "architecture",
		Title:              "TreeDB Persistent Value Log",
		Body:               "Value log pointers are durable; segments are only deleted by GC when unreachable.",
		VerificationStatus: "owner_confirmed",
	}); err != nil {
		t.Fatalf("Retain KB entry: %v", err)
	}
	if _, err := alphaMem.Handoff(ctx, memory.HandoffInput{
		Branch:        "feat/test",
		TaskRef:       "PR#42",
		Summary:       "Investigating flaky race in flush path",
		SourceAgentID: "agy-alpha",
	}); err != nil {
		t.Fatalf("Handoff: %v", err)
	}

	// 2. Record a task checkpoint + a cooperative lease in ControlStore.
	if _, err := md.ControlStore().RecordTurn(ctx, telemetry.TurnInput{
		AgentID:   "agy-alpha",
		SessionID: "sess-alpha-1234",
		Repo:      "org/alpha",
		Branch:    "feat/test",
		TaskRef:   "PR#42",
		Status:    "working",
		Summary:   "Started PR#42 fix",
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if _, err := md.ControlStore().Coord().AcquireLease(ctx, coord.AcquireLeaseInput{
		Resource: "pr:42",
		Repo:     "org/alpha",
		AgentID:  "agy-alpha",
		Summary:  "Owning PR#42",
		TTLSec:   300,
	}); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	h := New(md)

	// 3. Knowledge Base (/api/memories?repo=org/alpha) MUST return ONLY the evergreen KB entry (NO handoff!).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memories?repo=org/alpha&kind=architecture", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/memories code=%d body=%s", rec.Code, rec.Body.String())
	}
	var memResp struct {
		Memories []memory.MemoryView `json:"memories"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &memResp); err != nil {
		t.Fatal(err)
	}
	if len(memResp.Memories) != 1 || memResp.Memories[0].Kind != "architecture" || memResp.Memories[0].Title != "TreeDB Persistent Value Log" {
		t.Fatalf("expected 1 evergreen KB architecture memory (no handoffs), got %+v", memResp.Memories)
	}

	// 4. Unified Activity Log (/api/activity-log?repo=org/alpha) returns checkpoint + handoff + lease!
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity-log?repo=org/alpha", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/activity-log code=%d body=%s", rec.Code, rec.Body.String())
	}
	var actResp struct {
		Entries []ActivityLogEntry `json:"entries"`
		Counts  map[string]int     `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &actResp); err != nil {
		t.Fatal(err)
	}
	if actResp.Counts["checkpoint"] != 1 || actResp.Counts["handoff"] != 1 || actResp.Counts["lease"] != 1 || len(actResp.Entries) != 3 {
		t.Fatalf("expected 1 checkpoint + 1 handoff + 1 lease in activity log, got counts=%+v entries=%+v", actResp.Counts, actResp.Entries)
	}

	// Filter by type=handoff works cleanly.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity-log?repo=org/alpha&type=handoff", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Investigating flaky race") {
		t.Fatalf("expected handoff in filtered activity log, code=%d body=%s", rec.Code, rec.Body.String())
	}

	// CSV export works.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity-log?repo=org/alpha&format=csv", nil))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("checkpoint")) || !bytes.Contains(rec.Body.Bytes(), []byte("handoff")) {
		t.Fatalf("unexpected activity log CSV: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Purge memories removes all entries cleanly.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/memories/purge", strings.NewReader(`{"confirm":"purge"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deleted":2`) {
		t.Fatalf("POST /api/memories/purge code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 6. Verify HTML markers for Unified Activity Log, Knowledge Base, subagents, and zero CSS motion.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard/operations", nil))
	html := rec.Body.String()
	for _, marker := range []string{"Unified Activity Log", "Knowledge Base", "activityFilterType", "groupAgentsWithSubagents"} {
		if !strings.Contains(html, marker) {
			t.Fatalf("expected %q in /dashboard HTML", marker)
		}
	}
	if strings.Contains(html, "Prune Dead Rows") {
		t.Fatalf("expected Prune Dead Rows button to be removed (dead rows expire automatically)")
	}
	if strings.Contains(html, "@keyframes") || strings.Contains(html, "transition:") {
		t.Fatalf("expected zero CSS motion in /dashboard HTML")
	}
}

func TestHarnessHookSubagentAndExactModelDiscovery(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "treedb-agent-hook.sh"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatal(err)
	}
	defer coordSvc.Close()
	h := NewStandalone(memory.NewService(st), coordSvc)
	ts := httptest.NewServer(h)
	defer ts.Close()

	parentTranscript := filepath.Join(tmp, "parent.jsonl")
	lines := strings.Join([]string{
		`{"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","input_tokens":5000,"cache_read_tokens":20000,"output_tokens":400,"tool_calls":[{"name":"invoke_subagent","args":{"Role":"\"Codebase Auditor\"","TypeName":"\"research\""}}]}`,
		`{"type":"GENERIC","content":"Created the following subagent:\n{\n  \"conversationId\": \"99887766-cccc-dddd-eeee-111111111111\"\n}"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(parentTranscript, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(tmp, "hook-state")
	runHook := func(stdinJSON string) {
		t.Helper()
		cmd := exec.Command("/bin/sh", scriptPath)
		cmd.Stdin = strings.NewReader(stdinJSON)
		cmd.Env = append(os.Environ(),
			"TREEDB_MCP_URL="+ts.URL,
			"TREEDB_HOOK_EVENT=PreInvocation",
			"TREEDB_HOOK_SYNC=1",
			"TREEDB_HOOK_THROTTLE_SEC=0",
			"TREEDB_HOOK_STATE_DIR="+stateDir,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("hook failed: %v out=%s", err, string(out))
		}
	}

	// Parent fires with modelName="auto" -> hook extracts exact model "gemini-4-neon-high" + subagent link!
	runHook(`{"conversationId":"11223344-aaaa-bbbb-cccc-000000000000","hookEventName":"PreInvocation","modelName":"auto","transcriptPath":"` + parentTranscript + `","cwd":"` + tmp + `"}`)
	// Child fires with its own conversationId -> server links child underneath parent with role "Codebase Auditor"!
	runHook(`{"conversationId":"99887766-cccc-dddd-eeee-111111111111","hookEventName":"PreInvocation","modelName":"gemini-4-neon-medium","cwd":"` + tmp + `"}`)

	agents, _ := coordSvc.ListActiveAgents(context.Background(), coord.ActiveAgentsOptions{Limit: 10})
	if len(agents) != 2 {
		t.Fatalf("expected 2 agents (parent + child), got %+v", agents)
	}
	var parent, child *coord.AgentSummary
	for i := range agents {
		switch agents[i].AgentID {
		case "agy-11223344":
			parent = &agents[i]
		case "agy-99887766":
			child = &agents[i]
		}
	}
	if parent == nil || child == nil {
		t.Fatalf("expected cwd-independent IDs agy-11223344 & agy-99887766, got %+v", agents)
	}
	if parent.Model != "gemini-4-neon-high" || parent.SubagentCount != 1 || parent.ActiveSubagentCount != 1 {
		t.Fatalf("expected exact model + 1 active subagent on parent, got %+v", parent)
	}
	if child.ParentAgentID != "agy-11223344" || child.SubagentRole != "Codebase Auditor" {
		t.Fatalf("expected child linked to parent with role Codebase Auditor, got %+v", child)
	}
}
