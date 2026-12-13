package mcpserver_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestMemoryOnlyServerZeroRepo(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 64,
		},
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := mcpserver.NewMemoryOnly(st, memory.NewService(st))

	// 0. initialize returns non-empty MCP instructions for memory-only mode.
	rawInit, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`))
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var initEnv struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawInit, &initEnv); err != nil || initEnv.Result.Instructions == "" {
		t.Fatalf("expected non-empty initialize instructions, got raw=%s err=%v", string(rawInit), err)
	}

	// 1. tools/list returns the 8 memory tools + 4 coordination tools (12 total).
	rawList, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var listEnv struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawList, &listEnv); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listEnv.Result.Tools) != 12 {
		t.Fatalf("expected 12 memory+coordination tools in memory-serve mode, got %d: %+v", len(listEnv.Result.Tools), listEnv.Result.Tools)
	}

	// 2. Repo tools are cleanly rejected.
	txt, isErr := callMCPTool(t, srv, "search_code", map[string]any{"query": "test"})
	if !isErr {
		t.Fatalf("expected search_code to be rejected in memory-only mode, got: %s", txt)
	}

	// 3. Full memory lifecycle works with zero git repo.
	txt, isErr = callMCPTool(t, srv, "memory_retain", map[string]any{
		"title": "User preference",
		"body":  "Prefer concise markdown reports with clickable file links.",
		"kind":  "preference",
		"relations": []map[string]any{
			{"src": "user", "relation": "prefers", "dst": "concise_markdown"},
		},
	})
	if isErr {
		t.Fatalf("memory_retain: %s", txt)
	}

	txt, isErr = callMCPTool(t, srv, "memory_handoff", map[string]any{
		"branch":  "session-1",
		"summary": "Standalone memory-serve verified with zero git repository.",
	})
	if isErr {
		t.Fatalf("memory_handoff: %s", txt)
	}

	txt, isErr = callMCPTool(t, srv, "memory_pack", map[string]any{
		"query":      "markdown preference",
		"branch":     "session-1",
		"max_tokens": 600,
	})
	if isErr {
		t.Fatalf("memory_pack: %s", txt)
	}
	var pack memory.PackResponse
	if err := json.Unmarshal([]byte(txt), &pack); err != nil || pack.Handoff == nil || len(pack.Memories) == 0 {
		t.Fatalf("unexpected memory_pack output: %s err=%v", txt, err)
	}

	// 4. Coordination tools (register_turn, agent_lease, agent_message, agent_activity) work in memory-only mode.
	txt, isErr = callMCPTool(t, srv, "register_turn", map[string]any{
		"agent_id":   "agent-a",
		"session_id": "sess-1",
		"task_ref":   "PR#3848",
		"status":     "working",
		"summary":    "Working on PR 3848",
	})
	if isErr {
		t.Fatalf("register_turn: %s", txt)
	}

	txt, isErr = callMCPTool(t, srv, "agent_lease", map[string]any{
		"action":   "acquire",
		"resource": "snissn/gomap#PR-3848",
		"repo":     "snissn/gomap",
		"agent_id": "agent-a",
		"summary":  "Fixing PR 3848",
		"ttl_sec":  120,
	})
	if isErr {
		t.Fatalf("agent_lease acquire: %s", txt)
	}

	txt, isErr = callMCPTool(t, srv, "agent_message", map[string]any{
		"action":        "send",
		"from_agent_id": "agent-b",
		"to_agent_id":   "agent-a",
		"subject":       "Heads up",
		"body":          "Let me know when PR 3848 is ready for review.",
	})
	if isErr {
		t.Fatalf("agent_message send: %s", txt)
	}

	txt, isErr = callMCPTool(t, srv, "agent_activity", map[string]any{
		"agent_id": "agent-a",
	})
	if isErr {
		t.Fatalf("agent_activity: %s", txt)
	}
	var act map[string]any
	if err := json.Unmarshal([]byte(txt), &act); err != nil {
		t.Fatalf("decode agent_activity: %v", err)
	}
	if int(act["unread_count"].(float64)) != 1 {
		t.Fatalf("expected unread_count=1 in agent_activity, got %s", txt)
	}
}

func TestMemoryOnlyWithCoordSharesInjectedService(t *testing.T) {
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

	memSvc := memory.NewService(st)
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	// Pin the injected coord service clock to a sentinel timestamp; if activeCoord()
	// recreated a second service, it would use wall-clock time instead.
	sentinel := time.Date(2031, 4, 5, 6, 7, 8, 0, time.UTC)
	coordSvc.SetNowFunc(func() time.Time { return sentinel })

	srv := mcpserver.NewMemoryOnlyWithCoord(st, memSvc, coordSvc)
	txt, isErr := callMCPTool(t, srv, "agent_lease", map[string]any{
		"action":   "acquire",
		"resource": "pr:999",
		"agent_id": "agent-injected",
		"ttl_sec":  120,
	})
	if isErr {
		t.Fatalf("agent_lease acquire: %s", txt)
	}
	if !strings.Contains(txt, "2031-04-05T06:07:08Z") {
		t.Fatalf("expected MCP server to reuse injected coord.Service (with sentinel clock), got: %s", txt)
	}
}
