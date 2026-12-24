package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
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

	// 6. Verify unified app assets for Activity Log, Knowledge Base, subagents, and zero CSS motion.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard code=%d", rec.Code)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{"Activity Log", "Knowledge Base", "/api/activity-log", "subagent_children", "parent_agent_id"} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "Prune Dead Rows") {
		t.Fatalf("expected Prune Dead Rows button to be removed (dead rows expire automatically)")
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") {
		t.Fatalf("expected zero CSS motion in unified dashboard assets")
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

func TestActivityLog_HandoffsSkipDriftAndRespectLimit(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(realGit, append([]string{"-C", repoA}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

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
	runGit("checkout", "-b", "tmp-rebased")
	for i := 0; i < 15; i++ {
		if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte(fmt.Sprintf("# Demo %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "README.md")
		runGit("commit", "-m", fmt.Sprintf("rebased-%d", i))
		sha := runGit("rev-parse", "HEAD")
		if _, err := alphaMem.Retain(ctx, memory.RetainInput{
			Kind:            "fact",
			Tier:            "handoff",
			Title:           fmt.Sprintf("Handoff %02d", i),
			Body:            fmt.Sprintf("Handoff body %02d", i),
			LinkedPaths:     []string{"README.md"},
			LinkedCommitSHA: sha,
			SourceAgentID:   "agy-activity",
			DedupeMode:      "off",
		}); err != nil {
			t.Fatalf("Retain handoff %d: %v", i, err)
		}
	}
	runGit("checkout", "main")
	runGit("branch", "-D", "tmp-rebased")
	runGit("reflog", "expire", "--expire=now", "--all")
	runGit("gc", "--prune=now")

	// Wrap git in PATH AFTER fixture setup so any git diff-tree during
	// GET /api/activity-log is detected immediately.
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(tmp, "diff_tree.log")
	wrapper := fmt.Sprintf("#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"diff-tree\" ]; then\n    echo 1 >> %q\n    break\n  fi\ndone\nexec %q \"$@\"\n", logFile, realGit)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h := New(md)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity-log?type=handoff&window=24h&limit=5", nil))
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
	if len(actResp.Entries) != 5 || actResp.Counts["handoff"] != 5 {
		t.Fatalf("expected 5 handoff entries respecting limit=5, got len=%d counts=%+v", len(actResp.Entries), actResp.Counts)
	}
	if b, err := os.ReadFile(logFile); err == nil && strings.TrimSpace(string(b)) != "" {
		t.Fatalf("expected zero git diff-tree calls during /api/activity-log, got:\n%s", string(b))
	}
}

func TestActivityLog_HandoffsQueryRetainsNewerMatchesWithSmallLimit(t *testing.T) {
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
	memSvc := memory.NewService(st)
	ctx := context.Background()

	// Retain several older handoffs with high BM25 density for "flakyflush".
	for i := 0; i < 4; i++ {
		if _, err := memSvc.Retain(ctx, memory.RetainInput{
			Kind:          "fact",
			Tier:          "handoff",
			Title:         fmt.Sprintf("flakyflush flakyflush old #%d", i),
			Body:          "flakyflush flakyflush flakyflush repeated term for higher BM25 score",
			SourceAgentID: "agy-old",
			DedupeMode:    "off",
		}); err != nil {
			t.Fatalf("Retain older %d: %v", i, err)
		}
	}
	// Ensure strictly newer UpdatedAt (1-second Unix granularity).
	time.Sleep(1100 * time.Millisecond)

	// Retain a newer handoff with a single occurrence of "flakyflush" (lower BM25
	// score than the older dense handoffs, so TopK=1 would drop it unless
	// collectHandoffsForActivityLog keeps TopK >= 100 headroom for q != "").
	newest, err := memSvc.Retain(ctx, memory.RetainInput{
		Kind:          "fact",
		Tier:          "handoff",
		Title:         "Latest checkpoint",
		Body:          "Single mention of flakyflush in latest work",
		SourceAgentID: "agy-new",
		DedupeMode:    "off",
	})
	if err != nil {
		t.Fatalf("Retain newest: %v", err)
	}

	h := NewStandalone(memSvc, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity-log?type=handoff&q=flakyflush&limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/activity-log code=%d body=%s", rec.Code, rec.Body.String())
	}
	var actResp struct {
		Entries []ActivityLogEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &actResp); err != nil {
		t.Fatal(err)
	}
	if len(actResp.Entries) != 1 || actResp.Entries[0].ID != newest.ID {
		t.Fatalf("expected newest matching handoff %q with limit=1 and q!=empty, got %+v", newest.ID, actResp.Entries)
	}
}

func TestHandleListTraces_ForwardsHasMore(t *testing.T) {
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	ctx := context.Background()
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{
		{TraceID: "tr-1", SpanID: "sp-1-a", OpName: "root", Status: "ok", StartNs: 100, DurationMs: 10},
		{TraceID: "tr-1", SpanID: "sp-1-b", OpName: "tool", Status: "ok", StartNs: 90, DurationMs: 5},
	}); err != nil {
		t.Fatalf("WriteSpans 1: %v", err)
	}

	h := NewStandalone(nil, nil)
	h.SetTraceStore(ts)

	// 1 distinct trace with 2 spans, limit=1 -> has_more=false.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/traces?limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/traces code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp1 struct {
		HasMore   bool                  `json:"has_more"`
		Truncated bool                  `json:"truncated"`
		Traces    []traces.TraceSummary `json:"traces"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	if len(resp1.Traces) != 1 || resp1.HasMore || resp1.Truncated {
		t.Fatalf("expected 1 trace with has_more=false truncated=false, got %+v", resp1)
	}

	// Add a 2nd distinct trace -> limit=1 must report has_more=true, truncated=false.
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{
		{TraceID: "tr-2", SpanID: "sp-2-a", OpName: "root", Status: "ok", StartNs: 200, DurationMs: 10},
	}); err != nil {
		t.Fatalf("WriteSpans 2: %v", err)
	}
	h.tracesCache.clear() // bypass 4s /api/traces TTL cache to assert fresh has_more immediately
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/traces?limit=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/traces code=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp2 struct {
		HasMore   bool                  `json:"has_more"`
		Truncated bool                  `json:"truncated"`
		Traces    []traces.TraceSummary `json:"traces"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if len(resp2.Traces) != 1 || resp2.Traces[0].TraceID != "tr-2" || !resp2.HasMore || resp2.Truncated {
		t.Fatalf("expected tr-2 with has_more=true truncated=false, got %+v", resp2)
	}
}

func BenchmarkActivityLog(b *testing.B) {
	tmp := b.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		b.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		b.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repoA, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	runGit(repoA, "add", ".")
	runGit(repoA, "commit", "-m", "init")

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
		b.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		b.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer md.Close()

	ctx := context.Background()
	alphaMem := md.Repos()[0].ActiveMemory()
	// Create 20 distinct commits on a temporary branch, retain 150 historical handoffs
	// referencing them, then delete & prune the branch so the commits are unreachable
	// (mirroring production hubs where rebased commits trigger git diff-tree on every request).
	runGit(repoA, "checkout", "-b", "tmp-rebased")
	rebasedSHAs := make([]string, 20)
	for i := 0; i < len(rebasedSHAs); i++ {
		if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte(fmt.Sprintf("# Demo %d\n", i)), 0o644); err != nil {
			b.Fatal(err)
		}
		runGit(repoA, "add", "README.md")
		runGit(repoA, "commit", "-m", fmt.Sprintf("rebased-%d", i))
		rebasedSHAs[i] = runGit(repoA, "rev-parse", "HEAD")
	}
	for i := 0; i < 150; i++ {
		if _, err := alphaMem.Retain(ctx, memory.RetainInput{
			Kind:            "fact",
			Tier:            "handoff",
			Title:           fmt.Sprintf("Handoff checkpoint %d", i),
			Body:            "Working on task",
			LinkedPaths:     []string{"README.md"},
			LinkedCommitSHA: rebasedSHAs[i%len(rebasedSHAs)],
			SourceAgentID:   "agy-bench",
			DedupeMode:      "off",
		}); err != nil {
			b.Fatalf("Retain handoff %d: %v", i, err)
		}
	}
	runGit(repoA, "checkout", "main")
	runGit(repoA, "branch", "-D", "tmp-rebased")
	runGit(repoA, "reflog", "expire", "--expire=now", "--all")
	runGit(repoA, "gc", "--prune=now")

	h := New(md)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity-log?window=24h&limit=50&type=handoff", nil))
		if rec.Code != http.StatusOK {
			b.Fatalf("GET /api/activity-log code=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}
