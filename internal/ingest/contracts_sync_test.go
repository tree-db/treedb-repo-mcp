package ingest_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/contracts"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestSyncRepo_HTTPContractsLifecycle(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	serverPath := filepath.Join(repoDir, "server.go")
	clientPath := filepath.Join(repoDir, "client.ts")

	serverV1 := `package api

func registerRoutes(r Router) {
	r.GET("/api/v1/users/:id", GetUser)
	r.POST("/api/v1/orders", CreateOrder)
}
`
	clientV1 := "export async function loadUser(id: string) {\n\treturn fetch(`/api/v1/users/${id}`);\n}\n"
	if err := os.WriteFile(serverPath, []byte(serverV1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clientPath, []byte(clientV1), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Initial SyncRepo extracts both provider and consumer contracts.
	stats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo initial: %v", err)
	}
	if stats.FilesIndexed != 2 {
		t.Fatalf("expected 2 files indexed, got %+v", stats)
	}

	serverContracts, err := st.ListFileContracts("server.go")
	if err != nil {
		t.Fatalf("ListFileContracts(server.go): %v", err)
	}
	if len(serverContracts) != 2 {
		t.Fatalf("expected 2 contracts for server.go, got %d: %+v", len(serverContracts), serverContracts)
	}

	usersID := contracts.CanonicalContractID("GET", "/api/v1/users/{param}")
	provHits, err := st.LookupContractsByID(usersID, contracts.RoleProvider)
	if err != nil {
		t.Fatalf("LookupContractsByID provider: %v", err)
	}
	if len(provHits) != 1 || provHits[0].FilePath != "server.go" {
		t.Fatalf("expected 1 provider hit for %s, got %+v", usersID, provHits)
	}

	consHits, err := st.LookupContractsByID(usersID, contracts.RoleConsumer)
	if err != nil {
		t.Fatalf("LookupContractsByID consumer: %v", err)
	}
	if len(consHits) != 1 || consHits[0].FilePath != "client.ts" {
		t.Fatalf("expected 1 consumer hit for %s, got %+v", usersID, consHits)
	}

	// 2. Unchanged re-sync is a no-op and preserves contracts.
	stats2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo unchanged: %v", err)
	}
	if stats2.FilesIndexed != 0 || stats2.FilesUnchanged != 2 {
		t.Fatalf("expected unchanged re-sync (0 indexed, 2 unchanged), got %+v", stats2)
	}

	// 3. Edit server.go to replace /api/v1/users/:id with /api/v2/accounts/:id.
	serverV2 := `package api

func registerRoutes(r Router) {
	r.GET("/api/v2/accounts/:id", GetAccount)
}
`
	if err := os.WriteFile(serverPath, []byte(serverV2), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo after edit: %v", err)
	}

	oldProv, err := st.LookupContractsByID(usersID, contracts.RoleProvider)
	if err != nil {
		t.Fatalf("LookupContractsByID old provider: %v", err)
	}
	if len(oldProv) != 0 {
		t.Fatalf("expected stale provider %s evicted after edit, got %+v", usersID, oldProv)
	}
	ordersID := contracts.CanonicalContractID("POST", "/api/v1/orders")
	oldOrders, err := st.LookupContractsByID(ordersID, contracts.RoleProvider)
	if err != nil {
		t.Fatalf("LookupContractsByID old orders: %v", err)
	}
	if len(oldOrders) != 0 {
		t.Fatalf("expected stale orders route evicted after edit, got %+v", oldOrders)
	}

	newID := contracts.CanonicalContractID("GET", "/api/v2/accounts/{param}")
	newProv, err := st.LookupContractsByID(newID, contracts.RoleProvider)
	if err != nil {
		t.Fatalf("LookupContractsByID new provider: %v", err)
	}
	if len(newProv) != 1 || newProv[0].FilePath != "server.go" {
		t.Fatalf("expected new provider %s after edit, got %+v", newID, newProv)
	}

	// 4. Edit server.go to have zero routes -> evicts all contracts for server.go.
	if err := os.WriteFile(serverPath, []byte("package api\n\nfunc noop() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo after clearing routes: %v", err)
	}
	if got, err := st.ListFileContracts("server.go"); err != nil || len(got) != 0 {
		t.Fatalf("expected 0 contracts for server.go after clearing routes, got %+v (err=%v)", got, err)
	}
	if got, err := st.LookupContractsByID(newID, contracts.RoleProvider); err != nil || len(got) != 0 {
		t.Fatalf("expected %s secondary index evicted, got %+v (err=%v)", newID, got, err)
	}

	// 5. Delete client.ts -> evicts consumer contracts cleanly.
	if err := os.Remove(clientPath); err != nil {
		t.Fatal(err)
	}
	statsDel, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo after delete: %v", err)
	}
	if statsDel.FilesDeleted != 1 {
		t.Fatalf("expected 1 deleted file, got %+v", statsDel)
	}
	if got, err := st.ListFileContracts("client.ts"); err != nil || len(got) != 0 {
		t.Fatalf("expected 0 contracts for deleted client.ts, got %+v (err=%v)", got, err)
	}
	if got, err := st.LookupContractsByID(usersID, contracts.RoleConsumer); err != nil || len(got) != 0 {
		t.Fatalf("expected consumer %s evicted after delete, got %+v (err=%v)", usersID, got, err)
	}
	if all, err := st.ScanAllContracts("", 0); err != nil || len(all) != 0 {
		t.Fatalf("expected 0 total contracts remaining, got %+v (err=%v)", all, err)
	}

	// 6. Simulate interrupted sync: persisted contract exists while metadata records ContractCount=0.
	// Reprocessing an edited zero-route file must still evict the stale contract.
	if err := st.ReplaceFileContracts("server.go", []store.HTTPContract{
		{Method: "GET", Path: "/api/stale", Role: contracts.RoleProvider, Framework: "net/http", Lang: "go", FilePath: "server.go", Line: 1, Confidence: 0.95},
	}); err != nil {
		t.Fatalf("seed stale contract: %v", err)
	}
	if err := os.WriteFile(serverPath, []byte("package api\n\nfunc noop2() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo after stale seed: %v", err)
	}
	if got, err := st.ListFileContracts("server.go"); err != nil || len(got) != 0 {
		t.Fatalf("expected stale contract evicted despite prev ContractCount=0, got %+v (err=%v)", got, err)
	}
}
