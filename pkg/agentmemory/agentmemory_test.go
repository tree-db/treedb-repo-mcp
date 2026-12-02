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
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || len(env.Result.Tools) != 12 {
		t.Fatalf("expected 12 tools from MCPHandler, got %d err=%v", len(env.Result.Tools), err)
	}

	// Verify embedded coordination APIs (leases + messaging) persist across reopen
	acq, err := eng.AcquireLease(ctx, agentmemory.AcquireLeaseInput{
		Resource: "pr:3848",
		AgentID:  "agent-alpha",
		Summary:  "Working on PR 3848",
		TTLSec:   120,
	})
	if err != nil || !acq.Acquired || acq.Lease == nil || acq.Lease.FenceToken != 1 {
		t.Fatalf("AcquireLease: %+v err=%v", acq, err)
	}
	msg, err := eng.SendMessage(ctx, agentmemory.SendMessageInput{
		FromAgentID: "agent-alpha",
		ToAgentID:   "agent-beta",
		Subject:     "Heads up",
		Body:        "Claimed PR 3848",
	})
	if err != nil || msg.ID == "" {
		t.Fatalf("SendMessage: %+v err=%v", msg, err)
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
	leaseAfter, err := eng2.InspectLease(ctx, "pr:3848")
	if err != nil || leaseAfter == nil || leaseAfter.HolderAgentID != "agent-alpha" || leaseAfter.FenceToken != 1 {
		t.Fatalf("InspectLease after reopen: %+v err=%v", leaseAfter, err)
	}
	inboxAfter, err := eng2.Inbox(ctx, agentmemory.InboxOptions{AgentID: "agent-beta"})
	if err != nil || inboxAfter.UnreadCount != 1 {
		t.Fatalf("Inbox after reopen: %+v err=%v", inboxAfter, err)
	}
	if _, err := eng2.AckMessages(ctx, agentmemory.AckInput{AgentID: "agent-beta", MessageID: msg.ID}); err != nil {
		t.Fatalf("AckMessages: %v", err)
	}
}
