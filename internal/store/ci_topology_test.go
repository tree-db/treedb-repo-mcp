package store_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestStore_CITopologyRoundTripReopen(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "db")
	cfg := config.Config{DataDir: dataDir}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	got, ok, err := st.GetCITopology()
	if err != nil {
		t.Fatalf("initial GetCITopology: %v", err)
	}
	if ok || got != nil {
		t.Fatalf("expected missing ci_topology initially, got ok=%v summary=%+v", ok, got)
	}

	want := store.CITopologySummary{
		SchemaVersion: store.CITopologySchemaVersion,
		UpdatedAtUnix: 1766130000,
		Workflows: []store.CIWorkflowSummary{
			{
				WorkflowPath:        ".github/workflows/ci.yml",
				Name:                "CI",
				Triggers:            []string{"pull_request", "push"},
				PRGated:             true,
				NightlyOrManualOnly: false,
				Commands:            []string{"go vet ./...", "go test -short ./..."},
			},
			{
				WorkflowPath:        ".github/workflows/formal-and-durability-nightly.yml",
				Name:                "Formal and Durability Nightly",
				Triggers:            []string{"schedule", "workflow_dispatch"},
				PRGated:             false,
				NightlyOrManualOnly: true,
				Commands:            []string{"go test -race ./...", "./scripts/power_loss_certify.sh"},
			},
			{
				WorkflowPath: ".github/workflows/broken.yml",
				ParseNote:    "yaml: line 1: did not find expected ',' or ']'",
			},
		},
		Warnings:            []string{".github/workflows/broken.yml: malformed workflow YAML"},
		WorkflowFingerprint: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}

	if err := st.PutCITopology(want); err != nil {
		t.Fatalf("PutCITopology: %v", err)
	}

	got, ok, err = st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology before reopen: ok=%v err=%v", ok, err)
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("before reopen mismatch:\ngot:  %+v\nwant: %+v", *got, want)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify read-only reopen sees the exact persisted record and refuses writes.
	stRO, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO: %v", err)
	}
	gotRO, ok, err := stRO.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology RO reopen: ok=%v err=%v", ok, err)
	}
	if !reflect.DeepEqual(*gotRO, want) {
		t.Fatalf("RO reopen mismatch:\ngot:  %+v\nwant: %+v", *gotRO, want)
	}
	if err := stRO.PutCITopology(want); err == nil {
		t.Fatalf("expected PutCITopology on read-only store to fail")
	}
	if err := stRO.Close(); err != nil {
		t.Fatalf("Close RO: %v", err)
	}

	// Verify RW reopen can delete and deletion persists.
	stRW, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen RW: %v", err)
	}
	if err := stRW.DeleteCITopology(); err != nil {
		t.Fatalf("DeleteCITopology: %v", err)
	}
	if err := stRW.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}

	st3, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen after delete: %v", err)
	}
	defer st3.Close()
	got3, ok, err := st3.GetCITopology()
	if err != nil {
		t.Fatalf("GetCITopology after delete: %v", err)
	}
	if ok || got3 != nil {
		t.Fatalf("expected ci_topology absent after delete, got ok=%v summary=%+v", ok, got3)
	}
}
