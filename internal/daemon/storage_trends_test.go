package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestMultiDaemon_SampleStorageTrend_HourlyThrottlingAndRestartResume(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Trend Test\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/alpha",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoA,
			DataDir: filepath.Join(tmp, "data", "alpha-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	ctx := context.Background()
	t0 := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)

	// 1. First call records immediately.
	recorded, err := md.sampleStorageTrendIfDue(ctx, t0)
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue(t0): %v", err)
	}
	if !recorded {
		t.Fatalf("expected first sampleStorageTrendIfDue to record")
	}

	// 2. Second call within 1h is throttled (skipped).
	recorded, err = md.sampleStorageTrendIfDue(ctx, t0.Add(30*time.Minute))
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue(t0+30m): %v", err)
	}
	if recorded {
		t.Fatalf("expected call within 1h to be throttled")
	}

	// 3. Call at >= 1h records again.
	t1 := t0.Add(time.Hour)
	recorded, err = md.sampleStorageTrendIfDue(ctx, t1)
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue(t0+1h): %v", err)
	}
	if !recorded {
		t.Fatalf("expected call after 1h to record")
	}

	// 4. Simulate daemon restart by clearing in-memory lastStorageTrend:
	//    it must initialize from ControlStore and throttle within 1h of t1.
	md.storageTrendMu.Lock()
	md.lastStorageTrend = time.Time{}
	md.storageTrendMu.Unlock()

	recorded, err = md.sampleStorageTrendIfDue(ctx, t1.Add(20*time.Minute))
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue after restart (<1h): %v", err)
	}
	if recorded {
		t.Fatalf("expected restart within 1h of persisted sample to be throttled")
	}

	// 5. After >= 1h since t1, it records a third sample.
	t2 := t1.Add(time.Hour)
	recorded, err = md.sampleStorageTrendIfDue(ctx, t2)
	if err != nil {
		t.Fatalf("sampleStorageTrendIfDue after restart (>=1h): %v", err)
	}
	if !recorded {
		t.Fatalf("expected sample after 1h post-restart to record")
	}

	// Verify StorageHistory returns all 3 samples in ascending order with repo count populated.
	hist := md.StorageHistory(30)
	if len(hist) != 3 {
		t.Fatalf("expected 3 storage history samples, got %d", len(hist))
	}
	if hist[0].TimestampUnixMs != t0.UnixMilli() || hist[1].TimestampUnixMs != t1.UnixMilli() || hist[2].TimestampUnixMs != t2.UnixMilli() {
		t.Fatalf("unexpected sample timestamps: %+v", hist)
	}
	if hist[2].RepoCount != 1 {
		t.Fatalf("expected RepoCount=1, got %d", hist[2].RepoCount)
	}
	if hist[2].TotalDiskBytes <= 0 {
		t.Fatalf("expected TotalDiskBytes > 0, got %d", hist[2].TotalDiskBytes)
	}
}
