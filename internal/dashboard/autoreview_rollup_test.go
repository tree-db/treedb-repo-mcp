package dashboard

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
)

func TestDashboardAutoReviewsRollupFailureReturnsValidPage(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := config.DefaultConfig(filepath.Join(tmp, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true

	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl"),
		DisableTracesDB: true,
		AutoReview: &config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeShadow,
			Allowlist: []string{"tree-db/*"},
		},
	}
	md, err := daemon.NewMultiWithRegistry("", reg, []config.NamedRepoConfig{{Name: "tree-db/alpha", Config: cfg}}, "", "", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	st := md.AutoReviewStore()
	out, err := st.TryClaim("tree-db/alpha", 11, strings.Repeat("1", 40), autoreview.ClaimOptions{
		PRTitle: "Valid completed review",
		Mode:    "shadow",
		Runner:  "codex",
		Model:   "gpt-5",
		Now:     time.Now().UTC(),
	})
	if err != nil || !out.Claimed {
		t.Fatalf("TryClaim: claimed=%v err=%v", out.Claimed, err)
	}
	if _, err := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{
		Status:  autoreview.StatusCompleted,
		Summary: "Clean",
		Now:     time.Now().UTC(),
	}); err != nil {
		t.Fatalf("MarkResult: %v", err)
	}

	orig := summarizeAutoReviews
	summarizeAutoReviews = func(*autoreview.Store, autoreview.ListFilter) (autoreview.ReviewSummary, error) {
		return autoreview.ReviewSummary{}, errors.New("boom: corrupt record outside filter")
	}
	t.Cleanup(func() { summarizeAutoReviews = orig })

	h := New(md)
	req := httptest.NewRequest(http.MethodGet, "/api/auto-reviews?status=completed&limit=10", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}

	var got struct {
		Items            []autoreview.ReviewRecord `json:"items"`
		Total            int                       `json:"total"`
		Offset           int                       `json:"offset"`
		Limit            int                       `json:"limit"`
		HasMore          bool                      `json:"has_more"`
		RollupsAvailable *bool                     `json:"rollups_available"`
		RollupsError     string                    `json:"rollups_error"`
		Rollups          autoreview.ReviewSummary  `json:"rollups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].PRNumber != 11 {
		t.Fatalf("items unexpected: %+v", got.Items)
	}
	if got.Total != 1 || got.Offset != 0 || got.Limit != 10 || got.HasMore {
		t.Fatalf("pagination unexpected: total=%d offset=%d limit=%d has_more=%v", got.Total, got.Offset, got.Limit, got.HasMore)
	}
	if got.RollupsAvailable == nil || *got.RollupsAvailable {
		t.Fatalf("rollups_available=%v, want false", got.RollupsAvailable)
	}
	if !strings.Contains(got.RollupsError, "corrupt record outside filter") {
		t.Fatalf("rollups_error=%q, want substring", got.RollupsError)
	}
	if got.Rollups.ByRunnerModel == nil {
		t.Fatalf("rollups.by_runner_model should be non-nil empty slice")
	}

	// Nil-daemon response must explicitly report rollups_available=false.
	hNil := New(nil)
	reqNil := httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil)
	recNil := httptest.NewRecorder()
	hNil.ServeHTTP(recNil, reqNil)
	if recNil.Code != http.StatusOK {
		t.Fatalf("nil-daemon status=%d body=%s, want 200", recNil.Code, recNil.Body.String())
	}
	var gotNil struct {
		RollupsAvailable *bool `json:"rollups_available"`
	}
	if err := json.Unmarshal(recNil.Body.Bytes(), &gotNil); err != nil {
		t.Fatalf("decode nil-daemon: %v", err)
	}
	if gotNil.RollupsAvailable == nil || *gotNil.RollupsAvailable {
		t.Fatalf("nil-daemon rollups_available=%v, want false", gotNil.RollupsAvailable)
	}

	// Large offsets past total must succeed with HTTP 200 and an empty page (no hard offset cap).
	reqDeep := httptest.NewRequest(http.MethodGet, "/api/auto-reviews?offset=10001", nil)
	recDeep := httptest.NewRecorder()
	h.ServeHTTP(recDeep, reqDeep)
	if recDeep.Code != http.StatusOK {
		t.Fatalf("deep offset status=%d body=%s, want 200", recDeep.Code, recDeep.Body.String())
	}
	var gotDeep struct {
		Items   []autoreview.ReviewRecord `json:"items"`
		Total   int                       `json:"total"`
		Offset  int                       `json:"offset"`
		HasMore bool                      `json:"has_more"`
	}
	if err := json.Unmarshal(recDeep.Body.Bytes(), &gotDeep); err != nil {
		t.Fatalf("decode deep offset: %v", err)
	}
	if len(gotDeep.Items) != 0 || gotDeep.Total != 1 || gotDeep.Offset != 10001 || gotDeep.HasMore {
		t.Fatalf("deep offset unexpected: %+v", gotDeep)
	}
}
