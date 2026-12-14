package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestDashboardStorageHistoryAPIAndHTMLMarkup(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Trends\n"), 0o644); err != nil {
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
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer md.Close()

	now := time.Now().UTC().Truncate(time.Second)
	s1 := telemetry.StorageTrendSample{
		TimestampUnixMs:       now.Add(-2 * time.Hour).UnixMilli(),
		TotalDiskBytes:        128 << 20,
		TotalTCABytes:         16 << 20,
		TotalTCACount:         5,
		UnknownColumnSegments: 0,
		UnlinkedFDs:           0,
		RepoCount:             1,
	}
	s2 := telemetry.StorageTrendSample{
		TimestampUnixMs:       now.Add(-1 * time.Hour).UnixMilli(),
		TotalDiskBytes:        140 << 20,
		TotalTCABytes:         20 << 20,
		TotalTCACount:         6,
		UnknownColumnSegments: 2,
		UnlinkedFDs:           1,
		RepoCount:             1,
	}
	if err := md.ControlStore().RecordStorageTrend(s1); err != nil {
		t.Fatalf("RecordStorageTrend(s1): %v", err)
	}
	if err := md.ControlStore().RecordStorageTrend(s2); err != nil {
		t.Fatalf("RecordStorageTrend(s2): %v", err)
	}

	h := New(md)

	// 1. Verify /api/dashboard includes storage_history in ascending order.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard code=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		StorageHistory []telemetry.StorageTrendSample `json:"storage_history"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal /api/dashboard: %v", err)
	}
	if len(payload.StorageHistory) != 2 {
		t.Fatalf("expected 2 storage_history samples, got %d", len(payload.StorageHistory))
	}
	if payload.StorageHistory[0].TotalDiskBytes != s1.TotalDiskBytes || payload.StorageHistory[1].TotalDiskBytes != s2.TotalDiskBytes {
		t.Fatalf("unexpected storage_history values: %+v", payload.StorageHistory)
	}
	if payload.StorageHistory[1].TotalTCABytes != s2.TotalTCABytes || payload.StorageHistory[1].UnknownColumnSegments != 2 {
		t.Fatalf("unexpected latest storage_history sample: %+v", payload.StorageHistory[1])
	}

	// 2. Verify /dashboard HTML contains critical alert banner and 7d/30d SVG sparklines.
	htmlRec := httptest.NewRecorder()
	h.ServeHTTP(htmlRec, httptest.NewRequest(http.MethodGet, "/dashboard/operations", nil))
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard code=%d", htmlRec.Code)
	}
	html := htmlRec.Body.String()
	requiredTokens := []string{
		`id="storageCriticalBanner"`,
		`id="storageSectionCriticalBanner"`,
		`id="storageHygieneSection"`,
		`id="storageTrendBtn7d"`,
		`id="storageTrendBtn30d"`,
		`id="storageTrendGrid"`,
		`renderStorageCriticalAlert`,
		`unknown_column_segments`,
		`incomplete_column_reachability`,
		`renderStorageTrends`,
		`buildSparklineCard`,
		`setStorageTrendDays`,
		`total_disk_bytes`,
		`total_tca_bytes`,
		`http://www.w3.org/2000/svg`,
		`id="storageHygieneTable"`,
		`id="storageHygieneBody"`,
		`<th>Auto-Compact</th>`,
		`renderStorageHygieneTable`,
		`renderAutoCompactBadge`,
		`background_compaction`,
		`last_err`,
	}
	for _, tok := range requiredTokens {
		if !strings.Contains(html, tok) {
			t.Errorf("expected dashboard.html to contain %q", tok)
		}
	}

	// 3. Verify /api/schema-health serializes background_compaction for live DBs.
	shRec := httptest.NewRecorder()
	h.ServeHTTP(shRec, httptest.NewRequest(http.MethodGet, "/api/schema-health?refresh=1", nil))
	if shRec.Code != http.StatusOK {
		t.Fatalf("GET /api/schema-health code=%d body=%s", shRec.Code, shRec.Body.String())
	}
	var sh telemetry.SchemaHealthReport
	if err := json.Unmarshal(shRec.Body.Bytes(), &sh); err != nil {
		t.Fatalf("unmarshal /api/schema-health: %v", err)
	}
	if sh.StorageHygiene == nil || len(sh.StorageHygiene.Databases) == 0 {
		t.Fatalf("expected non-empty storage_hygiene.databases in /api/schema-health")
	}
	foundEnabled := 0
	for _, db := range sh.StorageHygiene.Databases {
		if db.BackgroundCompaction != nil && db.BackgroundCompaction.Enabled {
			foundEnabled++
		}
	}
	if foundEnabled == 0 {
		t.Fatalf("expected at least one DB with background_compaction.enabled=true in /api/schema-health, got %+v", sh.StorageHygiene.Databases)
	}
}
