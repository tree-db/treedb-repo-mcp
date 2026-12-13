package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestStoreAutoRegistersEngineStorageMaintenanceHook(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "global-memory")
	cfg, err := config.DefaultConfig(dir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dir

	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open writable store: %v", err)
	}
	if _, err := st.backend.RunStorageMaintenanceHooks(context.Background()); err != nil {
		_ = st.Close()
		t.Fatalf("RunStorageMaintenanceHooks on writable store: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close writable store: %v", err)
	}

	// ReadOnly store must open cleanly with background storage maintenance disabled.
	stRO, err := Open(cfg, true)
	if err != nil {
		t.Fatalf("Open read-only store: %v", err)
	}
	if err := stRO.Close(); err != nil {
		t.Fatalf("Close read-only store: %v", err)
	}
}
