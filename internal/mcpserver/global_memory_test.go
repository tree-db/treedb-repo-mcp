package mcpserver_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

func callMCPTool(t *testing.T, srv *mcpserver.Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	rawReq, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	rawResp, err := srv.HandleMessage(context.Background(), rawReq)
	if err != nil {
		t.Fatalf("HandleMessage(%s): %v", name, err)
	}
	var env struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawResp, &env); err != nil {
		t.Fatalf("unmarshal response for %s: %v\nraw=%s", name, err, string(rawResp))
	}
	if env.Error != nil {
		t.Fatalf("RPC error for %s: %s", name, env.Error.Message)
	}
	if len(env.Result.Content) == 0 {
		return "", env.Result.IsError
	}
	return env.Result.Content[0].Text, env.Result.IsError
}

func TestGlobalMemoryDualScopeMCP(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo-alpha")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo-alpha: %v", err)
	}
	embedCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Model:      "hashing-test",
		Dimensions: 64,
	}
	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{
			Embedding: &embedCfg,
		},
	}
	configs := []config.NamedRepoConfig{
		{
			Name:   "snissn/alpha",
			Pinned: true,
			Config: config.Config{
				RepoDir:       repoDir,
				DataDir:       filepath.Join(tmp, "alpha-db"),
				DisableGitHub: true,
				DisableWatch:  true,
				Embedding:     embedCfg,
			},
		},
	}
	md, err := daemon.NewMultiWithRegistry(filepath.Join(tmp, "repos.toml"), reg, configs, "", "", daemon.Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	// 1. Retain a global memory via repo="global"
	txt, isErr := callMCPTool(t, srv, "memory_retain", map[string]any{
		"repo":                "global",
		"kind":                "preference",
		"title":               "Owner style preference",
		"body":                "Keep dashboard zero-motion with high-contrast cream background.",
		"verification_status": "owner_confirmed",
	})
	if isErr {
		t.Fatalf("memory_retain global failed: %s", txt)
	}
	var gm memory.MemoryView
	if err := json.Unmarshal([]byte(txt), &gm); err != nil {
		t.Fatalf("unmarshal global retain: %v\n%s", err, txt)
	}
	if gm.Repo != "global" || gm.Namespace != "global" {
		t.Fatalf("expected repo=global namespace=global, got repo=%q ns=%q", gm.Repo, gm.Namespace)
	}

	// 2. Retain a repo-scoped memory in snissn/alpha
	txt, isErr = callMCPTool(t, srv, "memory_retain", map[string]any{
		"repo":  "snissn/alpha",
		"kind":  "decision",
		"title": "Alpha cache sizing",
		"body":  "Alpha uses 64 MiB default flush threshold for batch throughput.",
	})
	if isErr {
		t.Fatalf("memory_retain alpha failed: %s", txt)
	}

	// 3. Recall specifically from repo="global" (hybrid mode)
	txt, isErr = callMCPTool(t, srv, "memory_recall", map[string]any{
		"repo":  "global",
		"query": "dashboard zero-motion cream background",
		"mode":  "hybrid",
	})
	if isErr {
		t.Fatalf("memory_recall global failed: %s", txt)
	}
	var gRec memory.RecallResponse
	if err := json.Unmarshal([]byte(txt), &gRec); err != nil {
		t.Fatalf("unmarshal global recall: %v\n%s", err, txt)
	}
	if gRec.Mode != "hybrid" {
		t.Fatalf("expected mode=hybrid on global memory store, got %q (notes=%v)", gRec.Mode, gRec.Notes)
	}
	if gRec.UntrustedDataNotice == "" {
		t.Fatalf("expected untrusted_data_notice on global recall")
	}
	if len(gRec.Memories) != 1 || gRec.Memories[0].ID != gm.ID || gRec.Memories[0].Repo != "global" {
		t.Fatalf("expected global memory %s, got %+v", gm.ID, gRec.Memories)
	}

	// 4. Cross-repo memory_recall (omit repo/repos) returns both repo + global memories!
	txt, isErr = callMCPTool(t, srv, "memory_recall", map[string]any{
		"top_k": 10,
	})
	if isErr {
		t.Fatalf("memory_recall fan-out failed: %s", txt)
	}
	var allRec memory.RecallResponse
	if err := json.Unmarshal([]byte(txt), &allRec); err != nil {
		t.Fatalf("unmarshal fan-out recall: %v\n%s", err, txt)
	}
	if len(allRec.Memories) != 2 {
		t.Fatalf("expected 2 memories (1 repo + 1 global) in fan-out recall, got %d: %+v", len(allRec.Memories), allRec.Memories)
	}
	reposSeen := map[string]bool{}
	for _, m := range allRec.Memories {
		reposSeen[m.Repo] = true
	}
	if !reposSeen["global"] || !reposSeen["snissn/alpha"] {
		t.Fatalf("expected both global and snissn/alpha in fan-out recall, got %v", reposSeen)
	}

	// 5. Test memory_link, memory_graph (2-hop), and memory_recall(graph_hops=2) on repo="global"
	txt, isErr = callMCPTool(t, srv, "memory_link", map[string]any{
		"repo":     "global",
		"src":      "host185",
		"relation": "tunnels_to",
		"dst":      "host171",
	})
	if isErr {
		t.Fatalf("memory_link 1 failed: %s", txt)
	}
	var e1 memory.EdgeView
	if err := json.Unmarshal([]byte(txt), &e1); err != nil || e1.Repo != "global" || e1.Relation != "tunnels_to" {
		t.Fatalf("unexpected memory_link 1 response: %s err=%v", txt, err)
	}

	txt, isErr = callMCPTool(t, srv, "memory_link", map[string]any{
		"repo":     "global",
		"src":      "host171",
		"relation": "runs_model",
		"dst":      "baai/bge-m3",
	})
	if isErr {
		t.Fatalf("memory_link 2 failed: %s", txt)
	}

	// Cross-repo + global fan-out memory_graph (omit repo) finds both 1-hop and 2-hop edges!
	txt, isErr = callMCPTool(t, srv, "memory_graph", map[string]any{
		"entity": "host185",
		"hops":   2,
	})
	if isErr {
		t.Fatalf("memory_graph failed: %s", txt)
	}
	var gResp memory.GraphResponse
	if err := json.Unmarshal([]byte(txt), &gResp); err != nil {
		t.Fatalf("unmarshal memory_graph: %v\n%s", err, txt)
	}
	if len(gResp.Edges) < 2 {
		t.Fatalf("expected >=2 edges in 2-hop memory_graph fan-out, got %+v", gResp.Edges)
	}

	// 5b. Test memory_handoff, memory_pack, and memory_consolidate over MCP
	txt, isErr = callMCPTool(t, srv, "memory_handoff", map[string]any{
		"repo":       "snissn/alpha",
		"branch":     "main",
		"summary":    "Alpha cache tuning completed; ready for benchmark.",
		"next_steps": []string{"Run unified-bench"},
	})
	if isErr {
		t.Fatalf("memory_handoff failed: %s", txt)
	}
	txt, isErr = callMCPTool(t, srv, "memory_pack", map[string]any{
		"query":      "cache zero-motion",
		"branch":     "main",
		"max_tokens": 800,
	})
	if isErr {
		t.Fatalf("memory_pack failed: %s", txt)
	}
	var packResp memory.PackResponse
	if err := json.Unmarshal([]byte(txt), &packResp); err != nil {
		t.Fatalf("unmarshal memory_pack: %v\n%s", err, txt)
	}
	if packResp.Handoff == nil || packResp.EstimatedTokens > 800 || packResp.PackedMarkdown == "" {
		t.Fatalf("unexpected memory_pack response: %+v", packResp)
	}
	txt, isErr = callMCPTool(t, srv, "memory_consolidate", map[string]any{
		"repo":    "global",
		"dry_run": true,
	})
	if isErr {
		t.Fatalf("memory_consolidate failed: %s", txt)
	}

	// 6. Invalidate the global memory via repo="global"
	txt, isErr = callMCPTool(t, srv, "memory_invalidate", map[string]any{
		"repo":   "global",
		"id":     gm.ID,
		"reason": "test cleanup",
	})
	if isErr {
		t.Fatalf("memory_invalidate global failed: %s", txt)
	}
	var inv memory.MemoryView
	if err := json.Unmarshal([]byte(txt), &inv); err != nil {
		t.Fatalf("unmarshal invalidate: %v", err)
	}
	if inv.Active || inv.Repo != "global" {
		t.Fatalf("expected invalidated inactive global memory, got %+v", inv)
	}
}
