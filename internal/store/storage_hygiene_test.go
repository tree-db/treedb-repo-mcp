package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestCompactStoragePlanOptionsForHygiene(t *testing.T) {
	cases := []struct {
		name      string
		bytes     int64
		wantLarge bool
	}{
		{name: "zero", bytes: 0, wantLarge: false},
		{name: "below_threshold", bytes: HygieneMetadataOnlyThresholdBytes - 1, wantLarge: false},
		{name: "at_threshold", bytes: HygieneMetadataOnlyThresholdBytes, wantLarge: true},
		{name: "multi_gib", bytes: 8 << 30, wantLarge: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := CompactStoragePlanOptionsForHygiene(tc.bytes)
			if opts.Mode != backenddb.CompactStorageExhaustive {
				t.Fatalf("Mode = %v, want CompactStorageExhaustive", opts.Mode)
			}
			if opts.AllowStaleAuditSnapshot != tc.wantLarge {
				t.Fatalf("AllowStaleAuditSnapshot = %v, want %v", opts.AllowStaleAuditSnapshot, tc.wantLarge)
			}
			if opts.MetadataOnly != tc.wantLarge {
				t.Fatalf("MetadataOnly = %v, want %v", opts.MetadataOnly, tc.wantLarge)
			}
		})
	}
}

func TestStore_InspectStorageHygiene_MetadataOnlyOnLargeDB(t *testing.T) {
	ctx := context.Background()
	st, err := Open(config.Config{
		DataDir:       filepath.Join(t.TempDir(), "repo-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Small DB (< 64 MiB) uses exact full plan.
	smallSnap := st.InspectStorageHygiene(ctx)
	if smallSnap.CompactPlanError != "" || !smallSnap.HasCompactPlan {
		t.Fatalf("small InspectStorageHygiene failed: %+v", smallSnap)
	}
	if smallSnap.CompactPlanMetadataFastPath {
		t.Fatalf("expected small DB (< 64 MiB) to use exact plan, got MetadataFastPath=true: %+v", smallSnap)
	}

	// Sparse-pad dbDir to >= 64 MiB (0 disk blocks) so InspectStorageHygiene
	// crosses HygieneMetadataOnlyThresholdBytes and exercises TreeDB's O(1)
	// MetadataOnly fast path.
	padPath := filepath.Join(smallSnap.DBDir, ".test_hygiene_size_pad")
	f, err := os.Create(padPath)
	if err != nil {
		t.Fatalf("create sparse pad file: %v", err)
	}
	if err := f.Truncate(HygieneMetadataOnlyThresholdBytes); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse pad file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close sparse pad file: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(padPath) })

	largeSnap := st.InspectStorageHygiene(ctx)
	if largeSnap.TotalBytes < HygieneMetadataOnlyThresholdBytes {
		t.Fatalf("expected TotalBytes >= %d, got %d", HygieneMetadataOnlyThresholdBytes, largeSnap.TotalBytes)
	}
	if largeSnap.CompactPlanError != "" || !largeSnap.HasCompactPlan {
		t.Fatalf("large InspectStorageHygiene failed: %+v", largeSnap)
	}
	if !largeSnap.CompactPlanMetadataFastPath {
		t.Fatalf("expected large DB (>= 64 MiB) to use MetadataFastPath, got %+v", largeSnap)
	}
}
