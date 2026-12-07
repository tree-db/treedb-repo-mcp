package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	ingestcontracts "github.com/snissn/treedb-repo-mcp/internal/ingest/contracts"
)

func openTestContractsStore(t *testing.T, dataDir string, readOnly bool) *Store {
	t.Helper()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	st, err := Open(cfg, readOnly)
	if err != nil {
		t.Fatalf("store.Open(ro=%v): %v", readOnly, err)
	}
	return st
}

func TestHTTPContractsStore_CRUDIncrementalEvictionAndSecondaryIndexes(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st := openTestContractsStore(t, dataDir, false)
	defer st.Close()

	// Empty store reads return empty slices without error.
	if got, err := st.ScanAllContracts("", 0); err != nil || len(got) != 0 {
		t.Fatalf("empty ScanAllContracts = (%d, %v), want (0, nil)", len(got), err)
	}

	routesV1 := []HTTPContract{
		{
			ContractID: "http::GET::/api/users/{param}",
			Method:     "GET",
			Path:       "/api/users/{param}",
			Role:       ingestcontracts.RoleProvider,
			Framework:  "net/http",
			Lang:       "go",
			FilePath:   "server/routes.go",
			Line:       12,
			SymbolName: "GetUser",
			Confidence: 0.95,
		},
		{
			ContractID: "http::ANY::/api/health",
			Method:     "ANY",
			Path:       "/api/health",
			Role:       ingestcontracts.RoleProvider,
			Framework:  "net/http",
			Lang:       "go",
			FilePath:   "server/routes.go",
			Line:       15,
			SymbolName: "Health",
			Confidence: 0.90,
		},
	}
	clientV1 := []HTTPContract{
		{
			ContractID: "http::GET::/api/users/{param}",
			Method:     "GET",
			Path:       "/api/users/{param}",
			Role:       ingestcontracts.RoleConsumer,
			Framework:  "fetch",
			Lang:       "typescript",
			FilePath:   "web/client.ts",
			Line:       24,
			SymbolName: "fetchUser",
			Confidence: 0.70,
		},
	}

	if err := st.ReplaceFileContractsBatch(map[string][]HTTPContract{
		"server/routes.go": routesV1,
		"web/client.ts":    clientV1,
	}); err != nil {
		t.Fatalf("ReplaceFileContractsBatch: %v", err)
	}

	// Primary lookup by file path.
	fileRecs, err := st.ListFileContracts("server/routes.go")
	if err != nil || len(fileRecs) != 2 {
		t.Fatalf("ListFileContracts(server/routes.go) = (%d, %v), want 2", len(fileRecs), err)
	}

	// Secondary lookup by ContractID (both roles, then filtered by role).
	byIDAll, err := st.LookupContractsByID("http::GET::/api/users/{param}", "")
	if err != nil || len(byIDAll) != 2 {
		t.Fatalf("LookupContractsByID(all) = (%d, %v), want 2", len(byIDAll), err)
	}
	byIDProv, err := st.LookupContractsByID("http::GET::/api/users/{param}", ingestcontracts.RoleProvider)
	if err != nil || len(byIDProv) != 1 || byIDProv[0].FilePath != "server/routes.go" {
		t.Fatalf("LookupContractsByID(provider) = (%+v, %v), want 1 from server/routes.go", byIDProv, err)
	}
	byIDCons, err := st.LookupContractsByID("http::GET::/api/users/{param}", ingestcontracts.RoleConsumer)
	if err != nil || len(byIDCons) != 1 || byIDCons[0].FilePath != "web/client.ts" {
		t.Fatalf("LookupContractsByID(consumer) = (%+v, %v), want 1 from web/client.ts", byIDCons, err)
	}

	// Secondary lookup by exact path and by path prefix.
	byPath, err := st.LookupContractsByPath("/api/health", "")
	if err != nil || len(byPath) != 1 || byPath[0].Method != "ANY" {
		t.Fatalf("LookupContractsByPath(/api/health) = (%+v, %v), want 1 ANY", byPath, err)
	}
	byPrefix, err := st.ScanContractsByPathPrefix("/api", "", 0)
	if err != nil || len(byPrefix) != 3 {
		t.Fatalf("ScanContractsByPathPrefix(/api) = (%d, %v), want 3", len(byPrefix), err)
	}
	// Ensure /ap does NOT falsely match /api.
	byWrongPrefix, err := st.ScanContractsByPathPrefix("/ap", "", 0)
	if err != nil || len(byWrongPrefix) != 0 {
		t.Fatalf("ScanContractsByPathPrefix(/ap) = (%d, %v), want 0", len(byWrongPrefix), err)
	}

	// Incremental update: replace server/routes.go dropping /api/health and adding POST /api/users.
	routesV2 := []HTTPContract{
		{
			ContractID: "http::POST::/api/users",
			Method:     "POST",
			Path:       "/api/users",
			Role:       ingestcontracts.RoleProvider,
			Framework:  "net/http",
			Lang:       "go",
			FilePath:   "server/routes.go",
			Line:       20,
			SymbolName: "CreateUser",
			Confidence: 0.95,
		},
	}
	if err := st.ReplaceFileContracts("server/routes.go", routesV2); err != nil {
		t.Fatalf("ReplaceFileContracts(v2): %v", err)
	}

	// Stale secondary entries from v1 must be evicted.
	if stale, err := st.LookupContractsByPath("/api/health", ""); err != nil || len(stale) != 0 {
		t.Fatalf("expected /api/health evicted, got (%+v, %v)", stale, err)
	}
	if staleProv, err := st.LookupContractsByID("http::GET::/api/users/{param}", ingestcontracts.RoleProvider); err != nil || len(staleProv) != 0 {
		t.Fatalf("expected old GET provider evicted, got (%+v, %v)", staleProv, err)
	}
	// New v2 entry must be present, and web/client.ts must remain untouched.
	if added, err := st.LookupContractsByID("http::POST::/api/users", ingestcontracts.RoleProvider); err != nil || len(added) != 1 {
		t.Fatalf("expected new POST /api/users provider, got (%+v, %v)", added, err)
	}
	if kept, err := st.LookupContractsByID("http::GET::/api/users/{param}", ingestcontracts.RoleConsumer); err != nil || len(kept) != 1 {
		t.Fatalf("expected consumer kept, got (%+v, %v)", kept, err)
	}

	// Full file eviction.
	if err := st.DeleteFileContracts("web/client.ts"); err != nil {
		t.Fatalf("DeleteFileContracts: %v", err)
	}
	if all, err := st.ScanAllContracts("", 0); err != nil || len(all) != 1 || all[0].ContractID != "http::POST::/api/users" {
		t.Fatalf("ScanAllContracts after delete = (%+v, %v), want only POST /api/users", all, err)
	}

	// Reopen read-only and verify persistence.
	if err := st.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	ro := openTestContractsStore(t, dataDir, true)
	defer ro.Close()
	persisted, err := ro.LookupContractsByID("http::POST::/api/users", ingestcontracts.RoleProvider)
	if err != nil || len(persisted) != 1 || persisted[0].SymbolName != "CreateUser" {
		t.Fatalf("RO LookupContractsByID = (%+v, %v), want persisted CreateUser", persisted, err)
	}
}

func TestHTTPContractsStore_UnreadableManifestNotEvictedOrOverwritten(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st := openTestContractsStore(t, dataDir, false)
	defer st.Close()

	initial := []HTTPContract{
		{
			ContractID: "http::GET::/api/items",
			Method:     "GET",
			Path:       "/api/items",
			Role:       ingestcontracts.RoleProvider,
			Framework:  "net/http",
			Lang:       "go",
			FilePath:   "server/items.go",
			Line:       10,
			Confidence: 0.95,
		},
	}
	if err := st.ReplaceFileContracts("server/items.go", initial); err != nil {
		t.Fatalf("initial ReplaceFileContracts: %v", err)
	}

	// Corrupt the primary manifest JSON while leaving secondary indexes intact.
	col, err := st.ensureContractsCollection(false)
	if err != nil || col == nil {
		t.Fatalf("ensureContractsCollection: (%v, %v)", col, err)
	}
	corruptDoc := contractWrapBSON([]byte("{not-valid-json"))
	if _, err := col.UpdateBatch([]collections.UpdateBatchItem{{
		DocumentID: contractFileKey("server/items.go"),
		Update: func([]byte) ([]byte, bool, error) {
			return corruptDoc, true, nil
		},
	}}); err != nil {
		t.Fatalf("corrupt manifest UpdateBatch: %v", err)
	}

	// Eviction must fail before deleting the manifest or leaving secondary keys orphaned.
	if err := st.DeleteFileContracts("server/items.go"); err == nil {
		t.Fatalf("expected DeleteFileContracts to fail on corrupt manifest")
	}
	// Manifest must still exist (not deleted).
	if _, found, gErr := contractGetInto(col, contractFileKey("server/items.go")); gErr != nil || !found {
		t.Fatalf("expected corrupt manifest to remain untouched, got found=%v err=%v", found, gErr)
	}
	// Replacement must also fail before overwriting the manifest.
	if err := st.ReplaceFileContracts("server/items.go", []HTTPContract{{
		Method:     "POST",
		Path:       "/api/items",
		Role:       ingestcontracts.RoleProvider,
		Framework:  "net/http",
		Lang:       "go",
		FilePath:   "server/items.go",
		Line:       20,
		Confidence: 0.95,
	}}); err == nil {
		t.Fatalf("expected ReplaceFileContracts to fail on corrupt manifest")
	}
	// No new POST secondary entry should have been written.
	if got, err := st.LookupContractsByID("http::POST::/api/items", ingestcontracts.RoleProvider); err != nil || len(got) != 0 {
		t.Fatalf("expected no partial write on corrupt manifest replace, got (%+v, %v)", got, err)
	}
}

func TestHTTPContractsStore_ReplaceRollbackOnBatchFailure(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st := openTestContractsStore(t, dataDir, false)
	defer st.Close()

	v1 := []HTTPContract{
		{
			ContractID: "http::GET::/v1/old",
			Method:     "GET",
			Path:       "/v1/old",
			Role:       ingestcontracts.RoleProvider,
			Framework:  "net/http",
			Lang:       "go",
			FilePath:   "api/routes.go",
			Line:       10,
			Confidence: 0.95,
		},
	}
	v2 := []HTTPContract{
		{
			ContractID: "http::POST::/v1/new",
			Method:     "POST",
			Path:       "/v1/new",
			Role:       ingestcontracts.RoleProvider,
			Framework:  "net/http",
			Lang:       "go",
			FilePath:   "api/routes.go",
			Line:       20,
			Confidence: 0.95,
		},
	}

	if err := st.ReplaceFileContracts("api/routes.go", v1); err != nil {
		t.Fatalf("seed v1: %v", err)
	}

	assertV1Intact := func(t *testing.T, phase string) {
		t.Helper()
		fileRecs, err := st.ListFileContracts("api/routes.go")
		if err != nil || len(fileRecs) != 1 || fileRecs[0].ContractID != "http::GET::/v1/old" {
			t.Fatalf("[%s] manifest out of sync: got (%+v, %v)", phase, fileRecs, err)
		}
		if oldByID, err := st.LookupContractsByID("http::GET::/v1/old", ingestcontracts.RoleProvider); err != nil || len(oldByID) != 1 {
			t.Fatalf("[%s] old ID index out of sync: got (%+v, %v)", phase, oldByID, err)
		}
		if oldByPath, err := st.LookupContractsByPath("/v1/old", ingestcontracts.RoleProvider); err != nil || len(oldByPath) != 1 {
			t.Fatalf("[%s] old path index out of sync: got (%+v, %v)", phase, oldByPath, err)
		}
		if newByID, err := st.LookupContractsByID("http::POST::/v1/new", ingestcontracts.RoleProvider); err != nil || len(newByID) != 0 {
			t.Fatalf("[%s] leaked new ID index entry: got (%+v, %v)", phase, newByID, err)
		}
		if newByPath, err := st.LookupContractsByPath("/v1/new", ingestcontracts.RoleProvider); err != nil || len(newByPath) != 0 {
			t.Fatalf("[%s] leaked new path index entry: got (%+v, %v)", phase, newByPath, err)
		}
	}

	boom := errors.New("injected batch failure")

	// Phase 1: Insert failure.
	err := st.replaceFileContractsBatchWithOps(map[string][]HTTPContract{"api/routes.go": v2}, &contractBatchOps{
		insert: func([][]byte, [][]byte) error { return boom },
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected insert boom error, got %v", err)
	}
	assertV1Intact(t, "insert-failure")

	// Phase 2: Update failure after insert succeeded.
	err = st.replaceFileContractsBatchWithOps(map[string][]HTTPContract{"api/routes.go": v2}, &contractBatchOps{
		update: func([]collections.UpdateBatchItem) ([]collections.UpdateBatchResult, error) { return nil, boom },
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected update boom error, got %v", err)
	}
	assertV1Intact(t, "update-failure")

	// Phase 3: Delete failure after insert + update succeeded.
	err = st.replaceFileContractsBatchWithOps(map[string][]HTTPContract{"api/routes.go": v2}, &contractBatchOps{
		del: func([][]byte) (int, error) { return 0, boom },
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected delete boom error, got %v", err)
	}
	assertV1Intact(t, "delete-failure")
}

func TestHTTPContractsStore_StreamingScanAllowsNestedLookup(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st := openTestContractsStore(t, dataDir, false)
	defer st.Close()

	if err := st.ReplaceFileContracts("api/routes.go", []HTTPContract{
		{Method: "GET", Path: "/v1/users/{param}", Role: ingestcontracts.RoleProvider, Framework: "net/http", Lang: "go", FilePath: "api/routes.go", Line: 1, Confidence: 0.95},
		{Method: "GET", Path: "/v1/users/{param}", Role: ingestcontracts.RoleConsumer, Framework: "fetch", Lang: "typescript", FilePath: "api/routes.go", Line: 2, Confidence: 0.70},
	}); err != nil {
		t.Fatalf("ReplaceFileContracts: %v", err)
	}

	seen := 0
	if err := st.ScanContractsFunc(ingestcontracts.RoleConsumer, func(c HTTPContract) (bool, error) {
		seen++
		provs, err := st.LookupContractsByPath(c.Path, ingestcontracts.RoleProvider)
		if err != nil || len(provs) != 1 {
			t.Fatalf("nested LookupContractsByPath(%q) = (%+v, %v)", c.Path, provs, err)
		}
		return true, nil
	}); err != nil {
		t.Fatalf("ScanContractsFunc: %v", err)
	}
	if seen != 1 {
		t.Fatalf("expected 1 streamed consumer, got %d", seen)
	}
}

func TestHTTPContractsStore_RoundTripsRoutingFlags(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	st := openTestContractsStore(t, dataDir, false)
	defer st.Close()

	if err := st.ReplaceFileContracts("api/express.js", []HTTPContract{
		{
			Method:              "GET",
			Path:                "/users",
			Role:                ingestcontracts.RoleProvider,
			Framework:           "express",
			Lang:                "javascript",
			FilePath:            "api/express.js",
			Line:                2,
			Confidence:          0.95,
			NoImplicitHead:      true,
			CaseSensitive:       true,
			StrictTrailingSlash: true,
		},
	}); err != nil {
		t.Fatalf("ReplaceFileContracts: %v", err)
	}

	got, err := st.LookupContractsByPath("/users", ingestcontracts.RoleProvider)
	if err != nil || len(got) != 1 {
		t.Fatalf("LookupContractsByPath(/users) = (%+v, %v)", got, err)
	}
	if !got[0].NoImplicitHead || !got[0].CaseSensitive || !got[0].StrictTrailingSlash {
		t.Fatalf("expected routing flags to round-trip as true, got %+v", got[0])
	}
}
