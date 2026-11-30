package mcpserver_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/mcpserver"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/store"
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

	// 1. tools/list returns exactly the 8 memory tools.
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
	if len(listEnv.Result.Tools) != 8 {
		t.Fatalf("expected exactly 8 memory tools in memory-serve mode, got %d: %+v", len(listEnv.Result.Tools), listEnv.Result.Tools)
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
}
