package mcpserver_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestCodeGraphContractsMode_SingleAndMultiRepo(t *testing.T) {
	ctx := context.Background()

	// Repo 1: Go backend exposing GET /api/v1/users/:id and POST /api/v1/orders
	backendDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(backendDir, "routes.go"), []byte(`package api

func register(r Router) {
	r.GET("/api/v1/users/:id", GetUser)
	r.POST("/api/v1/orders", CreateOrder)
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgBack, err := config.DefaultConfig(backendDir)
	if err != nil {
		t.Fatal(err)
	}
	cfgBack.DataDir = filepath.Join(t.TempDir(), "data-back")
	cfgBack.DisableGitHub = true
	stBack, err := store.Open(cfgBack, false)
	if err != nil {
		t.Fatal(err)
	}
	defer stBack.Close()
	if _, err := ingest.SyncRepo(ctx, stBack, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo backend: %v", err)
	}

	// Repo 2: TypeScript frontend calling /api/v1/users/:id
	frontendDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(frontendDir, "api.ts"), []byte("export async function fetchUser(id: string) {\n\treturn fetch(`/api/v1/users/${id}`);\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgFront, err := config.DefaultConfig(frontendDir)
	if err != nil {
		t.Fatal(err)
	}
	cfgFront.DataDir = filepath.Join(t.TempDir(), "data-front")
	cfgFront.DisableGitHub = true
	stFront, err := store.Open(cfgFront, false)
	if err != nil {
		t.Fatal(err)
	}
	defer stFront.Close()
	if _, err := ingest.SyncRepo(ctx, stFront, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo frontend: %v", err)
	}

	// 1. Single-repo mode="contracts" lookup by path.
	singleSrv := mcpserver.New(stBack, nil)
	txt, isErr := callMCPToolRaw(t, singleSrv, "code_graph", map[string]any{
		"mode":   "contracts",
		"method": "GET",
		"path":   "/api/v1/users/:id",
	})
	if isErr {
		t.Fatalf("single-repo code_graph contracts lookup error: %s", txt)
	}
	var lookupResp search.CodeGraphResponse
	if err := json.Unmarshal([]byte(txt), &lookupResp); err != nil {
		t.Fatalf("unmarshal single-repo lookup: %v\nraw: %s", err, txt)
	}
	if lookupResp.Mode != "contracts" || lookupResp.ContractLookup == nil {
		t.Fatalf("expected ContractLookup response, got %+v", lookupResp)
	}
	if len(lookupResp.ContractLookup.Providers) != 1 || lookupResp.ContractLookup.Providers[0].FilePath != "routes.go" {
		t.Fatalf("expected 1 provider from routes.go, got %+v", lookupResp.ContractLookup.Providers)
	}

	// 2. Multi-repo mode="contracts" bridge report across backend + frontend.
	multiSrv, err := mcpserver.NewMulti([]mcpserver.RepoTarget{
		{Name: "org/backend", Store: stBack},
		{Name: "org/frontend", Store: stFront},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr = callMCPToolRaw(t, multiSrv, "code_graph", map[string]any{
		"mode":        "contracts",
		"repos":       []string{"org/backend", "org/frontend"},
		"path_prefix": "/api/v1",
	})
	if isErr {
		t.Fatalf("multi-repo code_graph contracts error: %s", txt)
	}
	var bridgeResp search.CodeGraphResponse
	if err := json.Unmarshal([]byte(txt), &bridgeResp); err != nil {
		t.Fatalf("unmarshal multi-repo contracts: %v\nraw: %s", err, txt)
	}
	if bridgeResp.Contracts == nil {
		t.Fatalf("expected Contracts report, got %+v", bridgeResp)
	}
	if len(bridgeResp.Contracts.Bridges) != 1 {
		t.Fatalf("expected 1 cross-repo bridge, got %d: %+v", len(bridgeResp.Contracts.Bridges), bridgeResp.Contracts.Bridges)
	}
	b := bridgeResp.Contracts.Bridges[0]
	if !b.CrossRepo || b.Provider.Repo != "org/backend" || b.Consumer.Repo != "org/frontend" {
		t.Fatalf("unexpected bridge: %+v", b)
	}
	if len(bridgeResp.Contracts.UnmatchedProviders) != 1 || bridgeResp.Contracts.UnmatchedProviders[0].Path != "/api/v1/orders" {
		t.Fatalf("expected 1 unmatched provider (/api/v1/orders), got %+v", bridgeResp.Contracts.UnmatchedProviders)
	}

	// 3. Reject non-empty ref in mode="contracts" rather than silently returning HEAD contracts.
	errTxt, isErr := callMCPToolRaw(t, multiSrv, "code_graph", map[string]any{
		"mode":  "contracts",
		"repos": []string{"org/backend", "org/frontend"},
		"ref":   "HEAD~1",
	})
	if !isErr || !strings.Contains(errTxt, "does not support ref") {
		t.Fatalf("expected error rejecting ref in mode=contracts, got isErr=%v txt=%s", isErr, errTxt)
	}
}
