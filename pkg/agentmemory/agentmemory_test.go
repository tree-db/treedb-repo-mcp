package agentmemory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/snissn/treedb-repo-mcp/pkg/agentmemory"
)

func TestEmbeddedAgentMemoryEngineAndMCPHandler(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "mem")

	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 64,
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !eng.HasVectors() {
		t.Fatalf("expected HasVectors()=true")
	}

	mv, err := eng.Retain(ctx, agentmemory.RetainInput{
		Namespace: "global",
		Kind:      "decision",
		Title:     "Zero-container embedded memory",
		Body:      "TreeDB embeds hybrid vector search and 2-hop graph traversal in a single Go binary.",
		Entities:  []string{"TreeDB", "Go"},
		Relations: []agentmemory.RelationInput{{Src: "TreeDB", Relation: "written_in", Dst: "Go"}},
	})
	if err != nil {
		t.Fatalf("Retain: %v", err)
	}

	promoted, err := eng.UpdateVerification(ctx, mv.ID, "owner_confirmed")
	if err != nil || promoted.VerificationStatus != "owner_confirmed" {
		t.Fatalf("UpdateVerification: %+v err=%v", promoted, err)
	}

	if _, err := eng.Handoff(ctx, agentmemory.HandoffInput{
		Branch:  "main",
		Summary: "Embedded pkg/agentmemory ready for callers.",
	}); err != nil {
		t.Fatalf("Handoff: %v", err)
	}

	pack, err := eng.Pack(ctx, agentmemory.PackOptions{
		Query:     "embedded hybrid vector graph",
		Branch:    "main",
		MaxTokens: 600,
	})
	if err != nil || pack.Handoff == nil || len(pack.Memories) == 0 || pack.EstimatedTokens > 600 {
		t.Fatalf("Pack: %+v err=%v", pack, err)
	}

	// Verify embeddable Streamable HTTP MCP handler
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	eng.MCPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MCPHandler status=%d body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Result.Tools) != 8 {
		t.Fatalf("expected 8 tools from MCPHandler, got %d err=%v", len(env.Result.Tools), err)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify persistence
	eng2, err := agentmemory.Open(agentmemory.Options{
		DataDir: dataDir,
		Embedding: agentmemory.EmbeddingConfig{
			Provider:   "hashing",
			Model:      "hashing-test",
			Dimensions: 64,
		},
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer eng2.Close()

	g, err := eng2.QueryGraph(ctx, agentmemory.GraphQueryOptions{Entity: "TreeDB", Hops: 1})
	if err != nil || len(g.Edges) == 0 {
		t.Fatalf("QueryGraph after reopen: edges=%d err=%v", len(g.Edges), err)
	}
}
