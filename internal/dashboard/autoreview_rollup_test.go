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

func TestDashboardAutoReviewsRollupsOnlySkipsListPage(t *testing.T) {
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
	out, err := st.TryClaim("tree-db/alpha", 21, strings.Repeat("2", 40), autoreview.ClaimOptions{
		PRTitle: "Rollup only test",
		Mode:    "shadow",
		Runner:  "pi",
		Model:   "",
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

	origList := listAutoReviewsPage
	origSum := summarizeAutoReviews
	listCalls := 0
	listAutoReviewsPage = func(store *autoreview.Store, filter autoreview.ListFilter) ([]autoreview.ReviewRecord, int, error) {
		listCalls++
		return origList(store, filter)
	}
	t.Cleanup(func() {
		listAutoReviewsPage = origList
		summarizeAutoReviews = origSum
	})

	var lastSummaryFilter autoreview.ListFilter
	summarizeAutoReviews = func(store *autoreview.Store, filter autoreview.ListFilter) (autoreview.ReviewSummary, error) {
		lastSummaryFilter = filter
		return origSum(store, filter)
	}

	h := New(md)

	// 1. rollups_only=true skips listAutoReviewsPage completely and forwards EmptyModel to Summarize.
	req := httptest.NewRequest(http.MethodGet, "/api/auto-reviews?rollups_only=true&runner=pi&empty_model=1&limit=25&offset=10", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollups_only status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if listCalls != 0 {
		t.Fatalf("listAutoReviewsPage called %d times on rollups_only=true, want 0", listCalls)
	}
	if lastSummaryFilter.Runner != "pi" || !lastSummaryFilter.EmptyModel || lastSummaryFilter.Model != "" {
		t.Fatalf("summaryFilter unexpected: %+v", lastSummaryFilter)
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
		t.Fatalf("decode rollups_only: %v", err)
	}
	if len(got.Items) != 0 || got.Total != 1 || got.Offset != 0 || got.Limit != 0 || got.HasMore {
		t.Fatalf("rollups_only pagination/items unexpected: %+v", got)
	}
	if got.RollupsAvailable == nil || !*got.RollupsAvailable || len(got.Rollups.ByRunnerModel) != 1 {
		t.Fatalf("rollups_only summary unexpected: %+v", got)
	}

	// 2. Non-validation summarize error with rollups_only=true returns 200 with rollups_available=false and total=0.
	summarizeAutoReviews = func(*autoreview.Store, autoreview.ListFilter) (autoreview.ReviewSummary, error) {
		return autoreview.ReviewSummary{}, errors.New("corrupt summary record")
	}
	reqErr := httptest.NewRequest(http.MethodGet, "/api/auto-reviews?rollups_only=true", nil)
	recErr := httptest.NewRecorder()
	h.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusOK {
		t.Fatalf("rollups_only summarize error status=%d body=%s, want 200", recErr.Code, recErr.Body.String())
	}
	if listCalls != 0 {
		t.Fatalf("listAutoReviewsPage called %d times on rollups_only error path, want 0", listCalls)
	}
	got = struct {
		Items            []autoreview.ReviewRecord `json:"items"`
		Total            int                       `json:"total"`
		Offset           int                       `json:"offset"`
		Limit            int                       `json:"limit"`
		HasMore          bool                      `json:"has_more"`
		RollupsAvailable *bool                     `json:"rollups_available"`
		RollupsError     string                    `json:"rollups_error"`
		Rollups          autoreview.ReviewSummary  `json:"rollups"`
	}{}
	if err := json.Unmarshal(recErr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode rollups_only error: %v", err)
	}
	if got.RollupsAvailable == nil || *got.RollupsAvailable || !strings.Contains(got.RollupsError, "corrupt summary record") ||
		got.Total != 0 || got.Offset != 0 || got.Limit != 0 || got.HasMore || len(got.Items) != 0 {
		t.Fatalf("rollups_only error payload unexpected: %+v", got)
	}

	// 3. Validation error (ErrInvalidFilter) from summarizeAutoReviews maps to 400.
	summarizeAutoReviews = func(*autoreview.Store, autoreview.ListFilter) (autoreview.ReviewSummary, error) {
		return autoreview.ReviewSummary{}, autoreview.ErrInvalidFilter
	}
	reqInvalid := httptest.NewRequest(http.MethodGet, "/api/auto-reviews?rollups_only=true", nil)
	recInvalid := httptest.NewRecorder()
	h.ServeHTTP(recInvalid, reqInvalid)
	if recInvalid.Code != http.StatusBadRequest {
		t.Fatalf("ErrInvalidFilter from summarize status=%d body=%s, want 400", recInvalid.Code, recInvalid.Body.String())
	}

	// 4. Nil-daemon handles rollups_only=true (limit=0) and rejects malformed params with 400.
	hNil := New(nil)
	reqNilRollup := httptest.NewRequest(http.MethodGet, "/api/auto-reviews?rollups_only=true", nil)
	recNilRollup := httptest.NewRecorder()
	hNil.ServeHTTP(recNilRollup, reqNilRollup)
	if recNilRollup.Code != http.StatusOK {
		t.Fatalf("nil-daemon rollups_only status=%d body=%s, want 200", recNilRollup.Code, recNilRollup.Body.String())
	}
	var gotNil struct {
		Items   []autoreview.ReviewRecord `json:"items"`
		Total   int                       `json:"total"`
		Offset  int                       `json:"offset"`
		Limit   int                       `json:"limit"`
		HasMore bool                      `json:"has_more"`
	}
	if err := json.Unmarshal(recNilRollup.Body.Bytes(), &gotNil); err != nil {
		t.Fatalf("decode nil-daemon rollups_only: %v", err)
	}
	if len(gotNil.Items) != 0 || gotNil.Total != 0 || gotNil.Offset != 0 || gotNil.Limit != 0 || gotNil.HasMore {
		t.Fatalf("nil-daemon rollups_only unexpected: %+v", gotNil)
	}

	for _, bad := range []string{
		"/api/auto-reviews?rollups_only=bogus",
		"/api/auto-reviews?empty_model=bogus",
		"/api/auto-reviews?model=gpt-5&empty_model=1",
		"/api/auto-reviews?pr=0",
		"/api/auto-reviews?since=not-valid",
		"/api/auto-reviews?repo=https://",
	} {
		reqBad := httptest.NewRequest(http.MethodGet, bad, nil)
		recBad := httptest.NewRecorder()
		hNil.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("nil-daemon GET %s status=%d body=%s, want 400", bad, recBad.Code, recBad.Body.String())
		}
	}
}

func TestDashboardAutoReviewsRollupsOnlyHonorsPRSHAStatusFilters(t *testing.T) {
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
	now := time.Now().UTC().Truncate(time.Second)
	seeds := []struct {
		pr     int
		sha    string
		runner string
		model  string
		status string
	}{
		{pr: 31, sha: "aaaa3131" + strings.Repeat("0", 32), runner: "pi", model: "gpt-5", status: autoreview.StatusCompleted},
		{pr: 32, sha: "bbbb3232" + strings.Repeat("0", 32), runner: "codex", model: "o3", status: autoreview.StatusFailed},
	}
	for i, sd := range seeds {
		out, err := st.TryClaim("tree-db/alpha", sd.pr, sd.sha, autoreview.ClaimOptions{
			Mode:   "shadow",
			Runner: sd.runner,
			Model:  sd.model,
			Now:    now.Add(time.Duration(i+1) * time.Minute),
		})
		if err != nil || !out.Claimed {
			t.Fatalf("seed %d TryClaim: claimed=%v err=%v", i, out.Claimed, err)
		}
		if _, err := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{
			Status: sd.status,
			Now:    now.Add(time.Duration(i+1)*time.Minute + time.Second),
		}); err != nil {
			t.Fatalf("seed %d MarkResult: %v", i, err)
		}
	}

	origList := listAutoReviewsPage
	listCalls := 0
	listAutoReviewsPage = func(store *autoreview.Store, filter autoreview.ListFilter) ([]autoreview.ReviewRecord, int, error) {
		listCalls++
		return origList(store, filter)
	}
	t.Cleanup(func() { listAutoReviewsPage = origList })

	h := New(md)
	type apiResp struct {
		Items   []autoreview.ReviewRecord `json:"items"`
		Total   int                       `json:"total"`
		Offset  int                       `json:"offset"`
		Limit   int                       `json:"limit"`
		HasMore bool                      `json:"has_more"`
		Counts  autoreview.ReviewCounts   `json:"counts"`
		Rollups autoreview.ReviewSummary  `json:"rollups"`
	}
	get := func(path string) apiResp {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s, want 200", path, rec.Code, rec.Body.String())
		}
		var resp apiResp
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return resp
	}

	// Matching pr, sha, and status filters in rollups_only mode narrow total/counts/rollups without calling ListPage.
	if r := get("/api/auto-reviews?rollups_only=true&status=failed"); r.Total != 1 || r.Counts.Total != 1 || r.Counts.Failed != 1 || r.Counts.Completed != 0 || len(r.Rollups.ByRunnerModel) != 1 || r.Rollups.ByRunnerModel[0].Runner != "codex" || len(r.Items) != 0 || r.HasMore {
		t.Fatalf("rollups_only status=failed unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?rollups_only=true&pr=31"); r.Total != 1 || r.Counts.Total != 1 || r.Counts.Completed != 1 || len(r.Rollups.ByRunnerModel) != 1 || r.Rollups.ByRunnerModel[0].Runner != "pi" {
		t.Fatalf("rollups_only pr=31 unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?rollups_only=true&sha=aaaa31"); r.Total != 1 || r.Counts.Total != 1 || r.Counts.Completed != 1 || len(r.Rollups.ByRunnerModel) != 1 || r.Rollups.ByRunnerModel[0].Runner != "pi" {
		t.Fatalf("rollups_only sha=aaaa31 unexpected: %+v", r)
	}

	// Nonmatching pr, sha, and status filters in rollups_only mode yield total=0 and empty rollups.
	for _, p := range []string{
		"/api/auto-reviews?rollups_only=true&status=shadow",
		"/api/auto-reviews?rollups_only=true&pr=999",
		"/api/auto-reviews?rollups_only=true&sha=deadbeef",
		"/api/auto-reviews?rollups_only=true&pr=31&status=failed",
	} {
		r := get(p)
		if r.Total != 0 || r.Counts.Total != 0 || len(r.Rollups.ByRunnerModel) != 0 || len(r.Items) != 0 || r.HasMore {
			t.Fatalf("GET %s unexpected: %+v", p, r)
		}
	}
	if listCalls != 0 {
		t.Fatalf("listAutoReviewsPage called %d times across rollups_only requests, want 0", listCalls)
	}

	// Ordinary (non-rollups_only) list request still keeps counts independent of status while total honors status.
	normal := get("/api/auto-reviews?status=failed")
	if listCalls != 1 {
		t.Fatalf("expected ordinary list request to call listAutoReviewsPage once, got %d", listCalls)
	}
	if normal.Total != 1 || len(normal.Items) != 1 || normal.Items[0].PRNumber != 32 {
		t.Fatalf("ordinary status=failed list unexpected: %+v", normal)
	}
	if normal.Counts.Total != 2 || normal.Counts.Completed != 1 || normal.Counts.Failed != 1 {
		t.Fatalf("ordinary list counts must stay independent of status filter: %+v", normal.Counts)
	}

	// Malformed, explicitly empty, whitespace-only, duplicate, or contradictory boolean/model query
	// params must fail closed with HTTP 400 rather than silently defaulting or overriding.
	for _, rawQuery := range []string{
		"repo=tree-db/alpha&empty_model=%ZZ",
		"repo=tree-db/alpha&rollups_only=%ZZ",
		"repo=tree-db/alpha;empty_model=1",
		"empty_model=",
		"empty_model=%20",
		"rollups_only=",
		"rollups_only=%20",
		"empty_model=1&empty_model=0",
		"rollups_only=true&rollups_only=false",
		"model=&empty_model=0",
		"model=&empty_model=false",
		"model=gpt-6.2-sol&empty_model=1",
		"model=gpt-5&model=&empty_model=0",
		"model=&model=gpt-5&empty_model=0",
		"model=gpt-5&model=o3",
		"model=&model=",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil)
		req.URL.RawQuery = rawQuery
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET /api/auto-reviews?%s status=%d body=%s, want 400", rawQuery, rec.Code, rec.Body.String())
		}
		if listCalls != 1 {
			t.Fatalf("malformed/invalid boolean query %q must not invoke listAutoReviewsPage (calls=%d)", rawQuery, listCalls)
		}

		reqNil := httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil)
		reqNil.URL.RawQuery = rawQuery
		recNil := httptest.NewRecorder()
		New(nil).ServeHTTP(recNil, reqNil)
		if recNil.Code != http.StatusBadRequest {
			t.Fatalf("nil-daemon GET /api/auto-reviews?%s status=%d body=%s, want 400", rawQuery, recNil.Code, recNil.Body.String())
		}
	}

	// Bare model= and model=&empty_model=1 still filter empty models (0 matches here since seeded records have non-empty models).
	for _, p := range []string{"/api/auto-reviews?model=", "/api/auto-reviews?model=&empty_model=1"} {
		if r := get(p); r.Total != 0 || len(r.Items) != 0 {
			t.Fatalf("GET %s unexpected: %+v", p, r)
		}
	}
	if r := get("/api/auto-reviews?model=gpt-5&empty_model=0"); r.Total != 1 || len(r.Items) != 1 || r.Items[0].PRNumber != 31 {
		t.Fatalf("GET model=gpt-5&empty_model=0 unexpected: %+v", r)
	}
}
