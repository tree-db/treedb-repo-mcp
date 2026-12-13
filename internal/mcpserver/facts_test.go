package mcpserver_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/facts"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestMCPQueryFactsAndProfileGating(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	csvPath := filepath.Join(t.TempDir(), "kpis.csv")
	if err := os.WriteFile(csvPath, []byte("service,p99_ms,owner\ncheckout,42.5,payments\ningest,9.1,storage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      csvPath,
		Namespace: "slo",
		KeyColumn: "service",
	}); err != nil {
		t.Fatalf("SyncFacts: %v", err)
	}

	srv := mcpserver.New(st, nil)

	// 1. Full profile supports query_facts (range + lexical + exact).
	txt, isErr := callMCPToolRaw(t, srv, "query_facts", map[string]any{
		"namespace": "slo",
		"attr":      "p99_ms",
		"min_num":   20,
	})
	if isErr {
		t.Fatalf("query_facts range error: %s", txt)
	}
	var resp search.FactQueryResponse
	if err := json.Unmarshal([]byte(txt), &resp); err != nil {
		t.Fatalf("unmarshal query_facts: %v", err)
	}
	if resp.Mode != "range" || len(resp.Hits) != 1 || resp.Hits[0].SubjectID != "checkout" {
		t.Fatalf("unexpected query_facts range response: %+v", resp)
	}

	txt, isErr = callMCPToolRaw(t, srv, "query_facts", map[string]any{
		"query": "payments",
	})
	if isErr {
		t.Fatalf("query_facts lexical error: %s", txt)
	}
	resp = search.FactQueryResponse{}
	if err := json.Unmarshal([]byte(txt), &resp); err != nil {
		t.Fatalf("unmarshal query_facts lexical: %v", err)
	}
	if resp.Mode != "lexical" || len(resp.Hits) != 1 || resp.Hits[0].SubjectID != "checkout" {
		t.Fatalf("unexpected query_facts lexical response: %+v", resp)
	}

	// 2. code and docs profiles MUST NOT expose or allow query_facts.
	for _, prof := range []string{mcpserver.ProfileCode, mcpserver.ProfileDocs} {
		if err := srv.SetProfile(prof); err != nil {
			t.Fatalf("SetProfile(%s): %v", prof, err)
		}
		if _, isErr := callMCPToolRaw(t, srv, "query_facts", map[string]any{"namespace": "slo"}); !isErr {
			t.Fatalf("expected query_facts to be rejected in %s profile", prof)
		}
	}
}
