package dashboard_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/dashboard"
)

func TestDashboardAutoReviewsAPIAndHTMLSafety(t *testing.T) {
	tmp := t.TempDir()
	headSHA := strings.Repeat("a", 40)
	headSHA8 := strings.Repeat("c", 40)
	baseSHA := strings.Repeat("b", 40)
	nowISO := time.Now().UTC().Format(time.RFC3339)

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/tree-db/demo/pulls/7":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"number":7,"title":"PR 7","html_url":"https://github.com/tree-db/demo/pull/7","draft":false,"created_at":%q,"updated_at":%q,"head":{"sha":%q},"base":{"sha":%q},"user":{"login":"alice","type":"User"}}`, nowISO, nowISO, headSHA, baseSHA)
			return
		case "/repos/tree-db/demo/pulls/8":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"number":8,"title":"PR 8","html_url":"https://github.com/tree-db/demo/pull/8","draft":false,"created_at":%q,"updated_at":%q,"head":{"sha":%q},"base":{"sha":%q},"user":{"login":"alice","type":"User"}}`, nowISO, nowISO, headSHA8, baseSHA)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ghSrv.Close()

	// Helper to build a minimal valid NamedRepoConfig for NewMultiWithRegistry.
	makeRepoCfg := func(name string) []config.NamedRepoConfig {
		rdir := filepath.Join(tmp, name+"-repo")
		cfg, err := config.DefaultConfig(rdir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, name+"-data")
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		return []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}
	}

	// 1. Admin disabled -> POST /api/auto-reviews/run returns 403 Forbidden.
	regNoAdmin := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl-noadmin"),
		DisableTracesDB: true,
		AllowRepoAdmin:  false,
	}
	mdNoAdmin, err := daemon.NewMultiWithRegistry("", regNoAdmin, makeRepoCfg("noadmin"), "", "", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry (no admin): %v", err)
	}
	defer func() { _ = mdNoAdmin.Close() }()
	hNoAdmin := dashboard.New(mdNoAdmin)

	req403 := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":7}`))
	rec403 := httptest.NewRecorder()
	hNoAdmin.ServeHTTP(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when allow_repo_admin=false, got %d: %s", rec403.Code, rec403.Body.String())
	}

	// 2. Admin enabled, manager disabled -> 503 Service Unavailable; bad JSON -> 400 Bad Request.
	regAdmin := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl-admin"),
		DisableTracesDB: true,
		AllowRepoAdmin:  true,
		AutoReview: &config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeShadow,
			Allowlist: []string{"github.com/tree-db/*"},
		},
	}
	mdAdmin, err := daemon.NewMultiWithRegistry("", regAdmin, makeRepoCfg("admin"), "", "127.0.0.1:0", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry (admin): %v", err)
	}
	defer func() { _ = mdAdmin.Close() }()
	hAdmin := dashboard.New(mdAdmin)

	req400 := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"invalid","pr":0}`))
	req400.Header.Set("Content-Type", "application/json")
	rec400 := httptest.NewRecorder()
	hAdmin.ServeHTTP(rec400, req400)
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid payload, got %d: %s", rec400.Code, rec400.Body.String())
	}

	req415 := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":7}`))
	req415.Header.Set("Content-Type", "text/plain")
	rec415 := httptest.NewRecorder()
	hAdmin.ServeHTTP(rec415, req415)
	if rec415.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 on text/plain POST, got %d: %s", rec415.Code, rec415.Body.String())
	}

	req503 := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":7}`))
	req503.Header.Set("Content-Type", "application/json")
	rec503 := httptest.NewRecorder()
	hAdmin.ServeHTTP(rec503, req503)
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when manager not started, got %d: %s", rec503.Code, rec503.Body.String())
	}

	// 3. Start manager via Serve on ephemeral port -> 404 on unknown PR, 202 on valid PR, 200 on GET /api/auto-reviews.
	mdAdmin.SetAutoReviewTestHooks(ghSrv.URL, ghSrv.Client(), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = mdAdmin.Serve(ctx, http.NewServeMux())
	}()
	deadline := time.Now().Add(5 * time.Second)
	for mdAdmin.AutoReviewManager() == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for MultiDaemon.Serve to start AutoReviewManager")
		}
		time.Sleep(20 * time.Millisecond)
	}

	req404 := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":999}`))
	req404.Header.Set("Content-Type", "application/json")
	rec404 := httptest.NewRecorder()
	hAdmin.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on unknown PR, got %d: %s", rec404.Code, rec404.Body.String())
	}

	req202 := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":7,"mode":"shadow"}`))
	req202.Header.Set("Content-Type", "application/json")
	rec202 := httptest.NewRecorder()
	hAdmin.ServeHTTP(rec202, req202)
	if rec202.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on valid manual run, got %d: %s", rec202.Code, rec202.Body.String())
	}
	var accepted map[string]any
	if err := json.Unmarshal(rec202.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("unmarshal 202: %v", err)
	}
	if accepted["status"] != "queued" || accepted["head_sha"] != headSHA {
		t.Fatalf("unexpected 202 payload: %+v", accepted)
	}

	reqList := httptest.NewRequest(http.MethodGet, "/api/auto-reviews?limit=10", nil)
	recList := httptest.NewRecorder()
	hAdmin.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews status=%d: %s", recList.Code, recList.Body.String())
	}
	var listResp struct {
		Enabled           bool                      `json:"enabled"`
		Mode              string                    `json:"mode"`
		Allowlist         []string                  `json:"allowlist"`
		RunnerProvider    string                    `json:"runner_provider"`
		RunnerEffort      string                    `json:"runner_effort"`
		MaxFollowupRounds int                       `json:"max_followup_rounds"`
		Counts            autoreview.ReviewCounts   `json:"counts"`
		Rollups           autoreview.ReviewSummary  `json:"rollups"`
		Items             []autoreview.ReviewRecord `json:"items"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal /api/auto-reviews: %v", err)
	}
	if !listResp.Enabled || listResp.Mode != "shadow" || len(listResp.Allowlist) != 1 || listResp.Rollups.ByRunnerModel == nil {
		t.Fatalf("unexpected /api/auto-reviews payload: %+v", listResp)
	}

	// 4. Verify unified dashboard renders autoReviewsPanel without inline onclick handlers.
	reqHTML := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	recHTML := httptest.NewRecorder()
	hAdmin.ServeHTTP(recHTML, reqHTML)
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET /dashboard status=%d body=%s", recHTML.Code, recHTML.Body.String())
	}
	reqReposJS := httptest.NewRequest(http.MethodGet, "/dashboard/dist/repos.js", nil)
	recReposJS := httptest.NewRecorder()
	hAdmin.ServeHTTP(recReposJS, reqReposJS)
	if recReposJS.Code != http.StatusOK {
		t.Fatalf("GET /dashboard/dist/repos.js status=%d", recReposJS.Code)
	}
	reposJS := recReposJS.Body.String()
	if !strings.Contains(reposJS, "autoReviewsPanel") || !strings.Contains(reposJS, "/api/auto-reviews") {
		t.Fatal("expected /dashboard/dist/repos.js to contain autoReviewsPanel and /api/auto-reviews")
	}
	if strings.Contains(recHTML.Body.String(), "onclick=") || strings.Contains(reposJS, "onclick=") {
		t.Fatal("expected unified dashboard and repos.js to have zero inline onclick= handlers")
	}

	// 5. Verify optional "force" boolean on POST /api/auto-reviews/run using isolated PR #8.
	reqBadForce := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":8,"force":"yes"}`))
	reqBadForce.Header.Set("Content-Type", "application/json")
	recBadForce := httptest.NewRecorder()
	hAdmin.ServeHTTP(recBadForce, reqBadForce)
	if recBadForce.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on non-boolean force, got %d: %s", recBadForce.Code, recBadForce.Body.String())
	}

	arStore := mdAdmin.AutoReviewStore()
	recID8 := autoreview.ReviewRecordID("tree-db/demo", 8, headSHA8)
	if _, err := arStore.TryClaim("tree-db/demo", 8, headSHA8, autoreview.ClaimOptions{
		BaseSHA: baseSHA,
		Mode:    config.AutoReviewModeShadow,
	}); err != nil {
		t.Fatalf("seed TryClaim #8: %v", err)
	}
	if _, err := arStore.MarkResult(recID8, autoreview.ResultUpdate{
		Status:     autoreview.StatusFailed,
		Mode:       config.AutoReviewModeShadow,
		Error:      "exhausted terminal failure",
		RetryCount: 3,
		RetryAfter: 0,
	}); err != nil {
		t.Fatalf("seed MarkResult #8: %v", err)
	}

	reqNoForce := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":8}`))
	reqNoForce.Header.Set("Content-Type", "application/json")
	recNoForce := httptest.NewRecorder()
	hAdmin.ServeHTTP(recNoForce, reqNoForce)
	if recNoForce.Code != http.StatusOK {
		t.Fatalf("expected 200 on exhausted failed record without force, got %d: %s", recNoForce.Code, recNoForce.Body.String())
	}

	reqForce := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/run", bytes.NewBufferString(`{"repo":"tree-db/demo","pr":8,"force":true}`))
	reqForce.Header.Set("Content-Type", "application/json")
	recForce := httptest.NewRecorder()
	hAdmin.ServeHTTP(recForce, reqForce)
	if recForce.Code != http.StatusAccepted {
		t.Fatalf("expected 202 on exhausted failed record with force=true, got %d: %s", recForce.Code, recForce.Body.String())
	}
}

func TestDashboardAutoReviewsPaginationAndFilters(t *testing.T) {
	tmp := t.TempDir()
	rdir := filepath.Join(tmp, "repo")
	cfg, err := config.DefaultConfig(rdir)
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
	h := dashboard.New(md)

	st := md.AutoReviewStore()
	now := time.Now().UTC().Truncate(time.Second)

	type seed struct {
		repo    string
		pr      int
		sha     string
		title   string
		runner  string
		model   string
		status  string
		summary string
		created time.Time
	}
	seeds := []seed{
		{
			repo: "tree-db/alpha", pr: 1, sha: "1111aaaa" + strings.Repeat("0", 32),
			title: "Old PR", runner: "agy", model: "gemini-2.5-pro",
			status: autoreview.StatusCompleted, summary: "Old summary",
			created: now.Add(-10 * 24 * time.Hour),
		},
		{
			repo: "tree-db/alpha", pr: 2, sha: "2222aaaa" + strings.Repeat("0", 32),
			title: "Week PR", runner: "claude", model: "claude-sonnet-4",
			status: autoreview.StatusFailed, summary: "Timeout error",
			created: now.Add(-3 * 24 * time.Hour),
		},
		{
			repo: "tree-db/beta", pr: 3, sha: "3333bbbb" + strings.Repeat("0", 32),
			title: "Recent search target", runner: "agy", model: "gemini-2.5-flash",
			status: autoreview.StatusShadow, summary: "Shadow ok",
			created: now.Add(-2 * time.Hour),
		},
		{
			repo: "tree-db/alpha", pr: 4, sha: "4444bbbb" + strings.Repeat("0", 32),
			title: "Latest PR", runner: "claude", model: "claude-sonnet-4",
			status: autoreview.StatusCompleted, summary: "All clean",
			created: now.Add(-10 * time.Minute),
		},
	}
	for i, sd := range seeds {
		out, err := st.TryClaim(sd.repo, sd.pr, sd.sha, autoreview.ClaimOptions{
			PRTitle: sd.title,
			Mode:    "shadow",
			Runner:  sd.runner,
			Model:   sd.model,
			Now:     sd.created,
		})
		if err != nil || !out.Claimed {
			t.Fatalf("seed %d TryClaim: claimed=%v err=%v", i, out.Claimed, err)
		}
		if _, err := st.MarkResult(out.Record.ID, autoreview.ResultUpdate{
			Status:  sd.status,
			Summary: sd.summary,
			Now:     sd.created.Add(time.Second),
		}); err != nil {
			t.Fatalf("seed %d MarkResult: %v", i, err)
		}
	}

	type apiResp struct {
		Total   int                       `json:"total"`
		Offset  int                       `json:"offset"`
		Limit   int                       `json:"limit"`
		HasMore bool                      `json:"has_more"`
		Counts  autoreview.ReviewCounts   `json:"counts"`
		Rollups autoreview.ReviewSummary  `json:"rollups"`
		Items   []autoreview.ReviewRecord `json:"items"`
	}
	get := func(path string) apiResp {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var resp apiResp
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		if resp.Rollups.ByRunnerModel == nil {
			t.Fatalf("GET %s returned nil rollups.by_runner_model", path)
		}
		return resp
	}

	// Default pagination metadata.
	def := get("/api/auto-reviews")
	if def.Total != 4 || def.Offset != 0 || def.Limit != 50 || def.HasMore || len(def.Items) != 4 {
		t.Fatalf("default GET unexpected: %+v", def)
	}

	// Limit + offset + has_more.
	p1 := get("/api/auto-reviews?limit=2&offset=0")
	if p1.Total != 4 || p1.Offset != 0 || p1.Limit != 2 || !p1.HasMore || len(p1.Items) != 2 || p1.Items[0].PRNumber != 4 || p1.Items[1].PRNumber != 3 {
		t.Fatalf("page 1 unexpected: %+v", p1)
	}
	p2 := get("/api/auto-reviews?limit=2&offset=2")
	if p2.Total != 4 || p2.Offset != 2 || p2.Limit != 2 || p2.HasMore || len(p2.Items) != 2 || p2.Items[0].PRNumber != 2 || p2.Items[1].PRNumber != 1 {
		t.Fatalf("page 2 unexpected: %+v", p2)
	}

	// Status filters items & total, NOT counts (so status chips keep showing all statuses).
	byStatus := get("/api/auto-reviews?repo=tree-db/alpha&status=failed")
	if byStatus.Total != 1 || len(byStatus.Items) != 1 || byStatus.Items[0].PRNumber != 2 {
		t.Fatalf("status=failed unexpected: %+v", byStatus)
	}
	if byStatus.Counts.Total != 3 || byStatus.Counts.Completed != 2 || byStatus.Counts.Failed != 1 {
		t.Fatalf("counts should ignore status filter: %+v", byStatus.Counts)
	}

	// PR, SHA prefix, runner, model, and q filters.
	if r := get("/api/auto-reviews?pr=3"); r.Total != 1 || r.Items[0].PRNumber != 3 {
		t.Fatalf("pr=3 unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?sha=2222aa"); r.Total != 1 || r.Items[0].PRNumber != 2 {
		t.Fatalf("sha prefix unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?runner=claude&model=claude-sonnet-4"); r.Total != 2 || r.Counts.Total != 2 {
		t.Fatalf("runner+model unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?q=search+target"); r.Total != 1 || r.Items[0].PRNumber != 3 || r.Counts.Total != 1 {
		t.Fatalf("q search unexpected: %+v", r)
	}

	// Since filter: duration (24h, 7d) and unix timestamp.
	if r := get("/api/auto-reviews?since=24h"); r.Total != 2 || r.Counts.Total != 2 {
		t.Fatalf("since=24h unexpected: total=%d counts=%d", r.Total, r.Counts.Total)
	}
	if r := get("/api/auto-reviews?since=7d"); r.Total != 3 || r.Counts.Total != 3 {
		t.Fatalf("since=7d unexpected: total=%d counts=%d", r.Total, r.Counts.Total)
	}
	unixCutoff := now.Add(-1 * time.Hour).Unix()
	if r := get(fmt.Sprintf("/api/auto-reviews?since=%d", unixCutoff)); r.Total != 1 || r.Items[0].PRNumber != 4 {
		t.Fatalf("since=%d unexpected: %+v", unixCutoff, r)
	}

	// Limit capped at 200; empty query keeps by_runner_model non-nil.
	empty := get("/api/auto-reviews?limit=999&q=no-such-match")
	if empty.Limit != 200 || empty.Total != 0 || len(empty.Items) != 0 || empty.HasMore {
		t.Fatalf("limit cap / empty query unexpected: %+v", empty)
	}

	// Invalid repo, pr, and since filters must return HTTP 400 (not 200 broadened/empty page).
	for _, badPath := range []string{
		"/api/auto-reviews?repo=https://",
		"/api/auto-reviews?pr=abc",
		"/api/auto-reviews?pr=0",
		"/api/auto-reviews?since=not-a-duration",
	} {
		reqBad := httptest.NewRequest(http.MethodGet, badPath, nil)
		recBad := httptest.NewRecorder()
		h.ServeHTTP(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d body=%s, want 400", badPath, recBad.Code, recBad.Body.String())
		}
	}

	// Store failure (closed store) must return HTTP 500 (not 200 empty page).
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reqClosed := httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil)
	recClosed := httptest.NewRecorder()
	h.ServeHTTP(recClosed, reqClosed)
	if recClosed.Code != http.StatusInternalServerError {
		t.Fatalf("closed store status=%d body=%s, want 500", recClosed.Code, recClosed.Body.String())
	}
}

func TestDashboardAutoReviewsRollupsOnlyAndEmptyModel(t *testing.T) {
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
		{pr: 10, sha: strings.Repeat("a", 40), runner: "pi", model: "", status: autoreview.StatusCompleted},
		{pr: 11, sha: strings.Repeat("b", 40), runner: "pi", model: "gpt-5", status: autoreview.StatusCompleted},
		{pr: 12, sha: strings.Repeat("c", 40), runner: "", model: "", status: autoreview.StatusFailed},
		{pr: 13, sha: strings.Repeat("d", 40), runner: "codex", model: "o3", status: autoreview.StatusShadow},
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

	h := dashboard.New(md)
	type apiResp struct {
		Total            int                       `json:"total"`
		Offset           int                       `json:"offset"`
		Limit            int                       `json:"limit"`
		HasMore          bool                      `json:"has_more"`
		RollupsAvailable bool                      `json:"rollups_available"`
		Counts           autoreview.ReviewCounts   `json:"counts"`
		Rollups          autoreview.ReviewSummary  `json:"rollups"`
		Items            []autoreview.ReviewRecord `json:"items"`
	}
	get := func(path string) apiResp {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var resp apiResp
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		return resp
	}

	// rollups_only=true / 1 returns summary & total with empty items, limit=0, offset=0, has_more=false.
	for _, p := range []string{"/api/auto-reviews?rollups_only=true&limit=2&offset=1", "/api/auto-reviews?rollups_only=1"} {
		r := get(p)
		if !r.RollupsAvailable || r.Total != 4 || r.Offset != 0 || r.Limit != 0 || r.HasMore || len(r.Items) != 0 || len(r.Rollups.ByRunnerModel) != 4 {
			t.Fatalf("GET %s unexpected: %+v", p, r)
		}
	}
	// rollups_only=false / 0 behaves as normal list request.
	if r := get("/api/auto-reviews?rollups_only=false&limit=2"); r.Total != 4 || r.Limit != 2 || !r.HasMore || len(r.Items) != 2 {
		t.Fatalf("rollups_only=false unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?rollups_only=0&limit=2"); r.Total != 4 || r.Limit != 2 || !r.HasMore || len(r.Items) != 2 {
		t.Fatalf("rollups_only=0 unexpected: %+v", r)
	}

	// Blank-model filtering via empty_model=1, empty_model=true, and explicit blank model=.
	for _, p := range []string{
		"/api/auto-reviews?empty_model=1",
		"/api/auto-reviews?empty_model=true",
		"/api/auto-reviews?model=",
	} {
		r := get(p)
		if r.Total != 2 || len(r.Items) != 2 || r.Items[0].PRNumber != 12 || r.Items[1].PRNumber != 10 || r.Counts.Total != 2 {
			t.Fatalf("GET %s unexpected: %+v", p, r)
		}
	}
	// Runner + empty_model=1 matches ONLY (pi, ""), whereas runner=pi alone matches all models for pi.
	if r := get("/api/auto-reviews?runner=pi&empty_model=1"); r.Total != 1 || len(r.Items) != 1 || r.Items[0].PRNumber != 10 || r.Counts.Total != 1 {
		t.Fatalf("runner=pi&empty_model=1 unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?runner=pi&model="); r.Total != 1 || len(r.Items) != 1 || r.Items[0].PRNumber != 10 {
		t.Fatalf("runner=pi&model= unexpected: %+v", r)
	}
	if r := get("/api/auto-reviews?runner=pi"); r.Total != 2 || len(r.Items) != 2 || r.Items[0].PRNumber != 11 || r.Items[1].PRNumber != 10 || r.Counts.Total != 2 {
		t.Fatalf("runner=pi unexpected: %+v", r)
	}
	// Explicit non-empty model with empty_model=0 is valid.
	if r := get("/api/auto-reviews?runner=pi&model=gpt-5&empty_model=0"); r.Total != 1 || len(r.Items) != 1 || r.Items[0].PRNumber != 11 {
		t.Fatalf("runner=pi&model=gpt-5&empty_model=0 unexpected: %+v", r)
	}

	// Invalid rollups_only, invalid empty_model, and contradictory model+empty_model return 400.
	for _, badPath := range []string{
		"/api/auto-reviews?rollups_only=yes",
		"/api/auto-reviews?rollups_only=2",
		"/api/auto-reviews?empty_model=yes",
		"/api/auto-reviews?empty_model=2",
		"/api/auto-reviews?model=gpt-5&empty_model=1",
		"/api/auto-reviews?model=gpt-5&empty_model=true",
		"/api/auto-reviews?rollups_only=true&model=gpt-5&empty_model=1",
		"/api/auto-reviews?rollups_only=true&pr=0",
		"/api/auto-reviews?rollups_only=true&since=bogus",
	} {
		req := httptest.NewRequest(http.MethodGet, badPath, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s status=%d body=%s, want 400", badPath, rec.Code, rec.Body.String())
		}
	}
}

func TestDashboardAutoReviewsPriorityConfigAndLiveQueueTelemetry(t *testing.T) {
	tmp := t.TempDir()
	rdir := filepath.Join(tmp, "repo")
	cfg, err := config.DefaultConfig(rdir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true

	// 1. Nil priority slices serialize as empty arrays [] and effective default cap.
	regDefaults := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl-defaults"),
		DisableTracesDB: true,
		AutoReview: &config.AutoReviewConfig{
			Enabled:        true,
			Mode:           config.AutoReviewModeShadow,
			Allowlist:      []string{"tree-db/*"},
			MaxConcurrency: 4,
		},
	}
	mdDef, err := daemon.NewMultiWithRegistry("", regDefaults, []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}, "", "", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry (defaults): %v", err)
	}
	defer func() { _ = mdDef.Close() }()

	hDef := dashboard.New(mdDef)
	recDef := httptest.NewRecorder()
	hDef.ServeHTTP(recDef, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	if recDef.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews (defaults) status=%d body=%s", recDef.Code, recDef.Body.String())
	}
	var defResp struct {
		HighPriorityRepos         []string `json:"high_priority_repos"`
		LowPriorityRepos          []string `json:"low_priority_repos"`
		LowPriorityMaxConcurrency int      `json:"low_priority_max_concurrency"`
		QueuedHigh                int      `json:"queued_high"`
		QueuedNormal              int      `json:"queued_normal"`
		QueuedLow                 int      `json:"queued_low"`
		RunningLow                int      `json:"running_low"`
	}
	if err := json.Unmarshal(recDef.Body.Bytes(), &defResp); err != nil {
		t.Fatalf("unmarshal defaults response: %v", err)
	}
	if defResp.HighPriorityRepos == nil || len(defResp.HighPriorityRepos) != 0 {
		t.Fatalf("expected non-nil empty high_priority_repos, got %#v", defResp.HighPriorityRepos)
	}
	if defResp.LowPriorityRepos == nil || len(defResp.LowPriorityRepos) != 0 {
		t.Fatalf("expected non-nil empty low_priority_repos, got %#v", defResp.LowPriorityRepos)
	}
	if defResp.LowPriorityMaxConcurrency != 3 {
		t.Fatalf("expected default low_priority_max_concurrency=3 for max_concurrency=4, got %d", defResp.LowPriorityMaxConcurrency)
	}

	// 2. Explicit priority config + live running/queued counters from running Manager.
	prioCfg := cfg
	prioCfg.DataDir = filepath.Join(tmp, "data-prio")
	regPrio := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl-prio"),
		DisableTracesDB: true,
		AllowRepoAdmin:  true,
		AutoReview: &config.AutoReviewConfig{
			Enabled:                   true,
			Mode:                      config.AutoReviewModeShadow,
			Allowlist:                 []string{"github.com/tree-db/*"},
			HighPriorityRepos:         []string{"github.com/tree-db/treedb"},
			LowPriorityRepos:          []string{"github.com/tree-db/rusty-gopher"},
			MaxConcurrency:            2,
			LowPriorityMaxConcurrency: 1,
		},
	}
	mdPrio, err := daemon.NewMultiWithRegistry("", regPrio, []config.NamedRepoConfig{{Name: "tree-db/demo", Config: prioCfg}}, "", "127.0.0.1:0", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry (prio): %v", err)
	}
	defer func() { _ = mdPrio.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = mdPrio.Serve(ctx, http.NewServeMux())
	}()
	deadline := time.Now().Add(5 * time.Second)
	for mdPrio.AutoReviewManager() == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for AutoReviewManager")
		}
		time.Sleep(15 * time.Millisecond)
	}

	hPrio := dashboard.New(mdPrio)
	recPrio := httptest.NewRecorder()
	hPrio.ServeHTTP(recPrio, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	if recPrio.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews (prio) status=%d body=%s", recPrio.Code, recPrio.Body.String())
	}
	var prioResp struct {
		Paused                    bool     `json:"paused"`
		HighPriorityRepos         []string `json:"high_priority_repos"`
		LowPriorityRepos          []string `json:"low_priority_repos"`
		LowPriorityMaxConcurrency int      `json:"low_priority_max_concurrency"`
		QueuedHigh                int      `json:"queued_high"`
		QueuedNormal              int      `json:"queued_normal"`
		QueuedLow                 int      `json:"queued_low"`
		RunningLow                int      `json:"running_low"`
	}
	if err := json.Unmarshal(recPrio.Body.Bytes(), &prioResp); err != nil {
		t.Fatalf("unmarshal prio response: %v", err)
	}
	if prioResp.Paused {
		t.Fatalf("expected paused=false on fresh manager, got true")
	}
	if err := mdPrio.AutoReviewManager().SetQueuePaused(true); err != nil {
		t.Fatalf("SetQueuePaused(true): %v", err)
	}
	recPaused := httptest.NewRecorder()
	hPrio.ServeHTTP(recPaused, httptest.NewRequest(http.MethodGet, "/api/auto-reviews?rollups_only=1", nil))
	if recPaused.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews (paused) status=%d", recPaused.Code)
	}
	var pausedResp struct {
		Paused      bool `json:"paused"`
		QuotaPaused bool `json:"quota_paused"`
	}
	if err := json.Unmarshal(recPaused.Body.Bytes(), &pausedResp); err != nil {
		t.Fatalf("unmarshal paused response: %v", err)
	}
	if !pausedResp.Paused || pausedResp.QuotaPaused {
		t.Fatalf("expected paused=true quota_paused=false, got %+v", pausedResp)
	}
	if err := mdPrio.AutoReviewManager().SetQueuePaused(false); err != nil {
		t.Fatalf("SetQueuePaused(false): %v", err)
	}
	if len(prioResp.HighPriorityRepos) != 1 || prioResp.HighPriorityRepos[0] != "github.com/tree-db/treedb" {
		t.Fatalf("high_priority_repos = %#v, want [github.com/tree-db/treedb]", prioResp.HighPriorityRepos)
	}
	if len(prioResp.LowPriorityRepos) != 1 || prioResp.LowPriorityRepos[0] != "github.com/tree-db/rusty-gopher" {
		t.Fatalf("low_priority_repos = %#v, want [github.com/tree-db/rusty-gopher]", prioResp.LowPriorityRepos)
	}
	if prioResp.LowPriorityMaxConcurrency != 1 {
		t.Fatalf("low_priority_max_concurrency = %d, want 1", prioResp.LowPriorityMaxConcurrency)
	}
	if prioResp.QueuedHigh != 0 || prioResp.QueuedNormal != 0 || prioResp.QueuedLow != 0 || prioResp.RunningLow != 0 {
		t.Fatalf("expected idle queue counters=0, got %+v", prioResp)
	}

	// 3. Verify live non-zero running_low and queued_low counters under low_priority_max_concurrency=1.
	gitRun := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, gErr := cmd.CombinedOutput()
		if gErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, gErr, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	mirrorDir := filepath.Join(tmp, "rusty-mirror")
	gitRun(tmp, "init", "--bare", originDir)
	gitRun(tmp, "clone", originDir, workDir)
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(workDir, "add", "main.go")
	gitRun(workDir, "commit", "-m", "base")
	baseSHA := gitRun(workDir, "rev-parse", "HEAD")
	gitRun(workDir, "push", "origin", "HEAD:refs/heads/main")
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(workDir, "commit", "-am", "pr1")
	head1 := gitRun(workDir, "rev-parse", "HEAD")
	gitRun(workDir, "push", "origin", "HEAD:refs/pull/1/head")
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\nfunc main() { println(2) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(workDir, "commit", "-am", "pr2")
	head2 := gitRun(workDir, "rev-parse", "HEAD")
	gitRun(workDir, "push", "origin", "HEAD:refs/pull/2/head")
	gitRun(tmp, "clone", originDir, mirrorDir)

	lowCfg, err := config.DefaultConfig(mirrorDir)
	if err != nil {
		t.Fatal(err)
	}
	lowCfg.DataDir = filepath.Join(tmp, "data-live")
	lowCfg.DisableGitHub = true
	lowCfg.DisableWatch = true

	regLive := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl-live"),
		DisableTracesDB: true,
		AutoReview: &config.AutoReviewConfig{
			Enabled:                   true,
			Mode:                      config.AutoReviewModeShadow,
			Allowlist:                 []string{"github.com/tree-db/*"},
			HighPriorityRepos:         []string{"github.com/tree-db/treedb"},
			LowPriorityRepos:          []string{"github.com/tree-db/rusty-gopher"},
			MaxConcurrency:            2,
			LowPriorityMaxConcurrency: 1,
		},
	}
	mdLive, err := daemon.NewMultiWithRegistry("", regLive, []config.NamedRepoConfig{{Name: "tree-db/rusty-gopher", Config: lowCfg}}, "", "127.0.0.1:0", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry (live): %v", err)
	}
	defer func() { _ = mdLive.Close() }()

	enteredPR1 := make(chan struct{})
	releasePR1 := make(chan struct{})
	mdLive.SetAutoReviewTestHooks("", nil, dashboardBlockingRunner{
		onReview: func(rCtx context.Context, req autoreview.ReviewRequest) (autoreview.ReviewOutput, error) {
			if req.PRNumber == 1 {
				close(enteredPR1)
				select {
				case <-releasePR1:
				case <-rCtx.Done():
					return autoreview.ReviewOutput{}, rCtx.Err()
				}
			}
			return autoreview.ReviewOutput{Summary: "ok"}, nil
		},
	}, nil)

	liveCtx, liveCancel := context.WithCancel(context.Background())
	defer liveCancel()
	go func() {
		_ = mdLive.Serve(liveCtx, http.NewServeMux())
	}()
	deadline = time.Now().Add(5 * time.Second)
	for mdLive.AutoReviewManager() == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for live AutoReviewManager")
		}
		time.Sleep(15 * time.Millisecond)
	}

	mgr := mdLive.AutoReviewManager()
	if !mgr.Submit(autoreview.PRCandidate{Repo: "tree-db/rusty-gopher", PRNumber: 1, BaseSHA: baseSHA, HeadSHA: head1}) {
		t.Fatal("submit live PR 1 failed")
	}
	select {
	case <-enteredPR1:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for live PR 1 to enter runner")
	}
	if !mgr.Submit(autoreview.PRCandidate{Repo: "tree-db/rusty-gopher", PRNumber: 2, BaseSHA: baseSHA, HeadSHA: head2}) {
		t.Fatal("submit live PR 2 failed")
	}

	hLive := dashboard.New(mdLive)
	recLive := httptest.NewRecorder()
	hLive.ServeHTTP(recLive, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	if recLive.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews (live) status=%d body=%s", recLive.Code, recLive.Body.String())
	}
	var liveResp struct {
		LowPriorityMaxConcurrency int `json:"low_priority_max_concurrency"`
		QueuedHigh                int `json:"queued_high"`
		QueuedNormal              int `json:"queued_normal"`
		QueuedLow                 int `json:"queued_low"`
		RunningLow                int `json:"running_low"`
	}
	if err := json.Unmarshal(recLive.Body.Bytes(), &liveResp); err != nil {
		t.Fatalf("unmarshal live response: %v", err)
	}
	if liveResp.LowPriorityMaxConcurrency != 1 || liveResp.RunningLow != 1 || liveResp.QueuedLow != 1 || liveResp.QueuedHigh != 0 || liveResp.QueuedNormal != 0 {
		t.Fatalf("unexpected live priority telemetry: %+v", liveResp)
	}
	close(releasePR1)
}

type dashboardBlockingRunner struct {
	onReview func(context.Context, autoreview.ReviewRequest) (autoreview.ReviewOutput, error)
}

func (r dashboardBlockingRunner) Review(ctx context.Context, req autoreview.ReviewRequest) (autoreview.ReviewOutput, error) {
	return r.onReview(ctx, req)
}
