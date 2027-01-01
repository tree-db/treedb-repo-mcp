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

func TestDashboardAutoReviewsQueueEndpointsAndMatches(t *testing.T) {
	tmp := t.TempDir()
	nowISO := time.Now().UTC().Format(time.RFC3339)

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
	mirrorDir := filepath.Join(tmp, "demo-mirror")
	gitRun(tmp, "init", "--bare", originDir)
	gitRun(tmp, "clone", originDir, workDir)
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(workDir, "add", "main.go")
	gitRun(workDir, "commit", "-m", "base")
	baseSHA := gitRun(workDir, "rev-parse", "HEAD")
	gitRun(workDir, "push", "origin", "HEAD:refs/heads/main")

	headSHAs := map[int]string{}
	for _, prNum := range []int{1, 2, 3, 4} {
		content := fmt.Sprintf("package main\nfunc main() { println(%d) }\n", prNum)
		if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(workDir, "commit", "-am", fmt.Sprintf("pr%d", prNum))
		sha := gitRun(workDir, "rev-parse", "HEAD")
		headSHAs[prNum] = sha
		gitRun(workDir, "push", "origin", fmt.Sprintf("HEAD:refs/pull/%d/head", prNum))
	}
	gitRun(tmp, "clone", originDir, mirrorDir)

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for prNum, sha := range headSHAs {
			if r.URL.Path == fmt.Sprintf("/repos/tree-db/demo/pulls/%d", prNum) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"number":%d,"title":"PR %d","html_url":"https://github.com/tree-db/demo/pull/%d","draft":false,"created_at":%q,"updated_at":%q,"head":{"sha":%q},"base":{"sha":%q},"user":{"login":"alice","type":"User"}}`, prNum, prNum, prNum, nowISO, nowISO, sha, baseSHA)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ghSrv.Close()

	makeRepoCfg := func(name string) []config.NamedRepoConfig {
		cfg, err := config.DefaultConfig(mirrorDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, name+"-data")
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		return []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}
	}

	postRoutes := []string{
		"/api/auto-reviews/queue/move-top",
		"/api/auto-reviews/queue/priority",
		"/api/auto-reviews/queue/cancel",
		"/api/auto-reviews/queue/pause",
		"/api/auto-reviews/queue/resume",
	}

	// 1. allow_repo_admin = false -> 403 on every POST queue control route; 405 on GET.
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

	for _, route := range postRoutes {
		rec405 := httptest.NewRecorder()
		hNoAdmin.ServeHTTP(rec405, httptest.NewRequest(http.MethodGet, route, nil))
		if rec405.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s status=%d, want 405", route, rec405.Code)
		}
		req403 := httptest.NewRequest(http.MethodPost, route, bytes.NewBufferString(`{}`))
		req403.Header.Set("Content-Type", "application/json")
		rec403 := httptest.NewRecorder()
		hNoAdmin.ServeHTTP(rec403, req403)
		if rec403.Code != http.StatusForbidden {
			t.Fatalf("POST %s (no admin) status=%d body=%s, want 403", route, rec403.Code, rec403.Body.String())
		}
	}

	// GET /api/auto-reviews/queue non-GET -> 405; when mgr == nil -> clean empty payload.
	recQ405 := httptest.NewRecorder()
	hNoAdmin.ServeHTTP(recQ405, httptest.NewRequest(http.MethodPost, "/api/auto-reviews/queue", nil))
	if recQ405.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/auto-reviews/queue status=%d, want 405", recQ405.Code)
	}
	recEmpty := httptest.NewRecorder()
	hNoAdmin.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/api/auto-reviews/queue", nil))
	if recEmpty.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews/queue (nil mgr) status=%d body=%s", recEmpty.Code, recEmpty.Body.String())
	}
	var emptySnap autoreview.QueueSnapshotResult
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &emptySnap); err != nil {
		t.Fatalf("unmarshal empty queue snapshot: %v", err)
	}
	if emptySnap.Paused || emptySnap.Running == nil || len(emptySnap.Running) != 0 || emptySnap.Queued == nil || len(emptySnap.Queued) != 0 || emptySnap.Counts.QueuedTotal != 0 {
		t.Fatalf("unexpected empty queue snapshot: %+v", emptySnap)
	}

	// 2. allow_repo_admin = true, mgr == nil -> 415 / 413 / 400 / 503.
	regAdmin := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl-admin"),
		DisableTracesDB: true,
		AllowRepoAdmin:  true,
		AutoReview: &config.AutoReviewConfig{
			Enabled:        true,
			Mode:           config.AutoReviewModeShadow,
			Allowlist:      []string{"github.com/tree-db/*"},
			MaxConcurrency: 1,
		},
	}
	mdAdmin, err := daemon.NewMultiWithRegistry("", regAdmin, makeRepoCfg("admin"), "", "127.0.0.1:0", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry (admin): %v", err)
	}
	defer func() { _ = mdAdmin.Close() }()
	hAdmin := dashboard.New(mdAdmin)

	oversized := bytes.NewBufferString(`{"id":"` + strings.Repeat("a", 70*1024) + `"}`)
	for _, route := range postRoutes {
		req415 := httptest.NewRequest(http.MethodPost, route, bytes.NewBufferString(`{}`))
		req415.Header.Set("Content-Type", "text/plain")
		rec415 := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec415, req415)
		if rec415.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("POST %s (text/plain) status=%d, want 415", route, rec415.Code)
		}

		req413 := httptest.NewRequest(http.MethodPost, route, bytes.NewReader(oversized.Bytes()))
		req413.Header.Set("Content-Type", "application/json")
		rec413 := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec413, req413)
		if rec413.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST %s (oversized) status=%d, want 413", route, rec413.Code)
		}

		badBody := `{"id":"x","unknown":1}`
		if route == "/api/auto-reviews/queue/pause" || route == "/api/auto-reviews/queue/resume" {
			badBody = `{"extra":true}`
		}
		req400 := httptest.NewRequest(http.MethodPost, route, bytes.NewBufferString(badBody))
		req400.Header.Set("Content-Type", "application/json")
		rec400 := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec400, req400)
		if rec400.Code != http.StatusBadRequest {
			t.Fatalf("POST %s (unknown field) status=%d body=%s, want 400", route, rec400.Code, rec400.Body.String())
		}

		validBody := `{"id":"tree-db/demo#1@` + headSHAs[1] + `"}`
		if route == "/api/auto-reviews/queue/priority" {
			validBody = `{"id":"tree-db/demo#1@` + headSHAs[1] + `","priority":"high"}`
		} else if route == "/api/auto-reviews/queue/pause" || route == "/api/auto-reviews/queue/resume" {
			validBody = ``
		}
		req503 := httptest.NewRequest(http.MethodPost, route, bytes.NewBufferString(validBody))
		req503.Header.Set("Content-Type", "application/json")
		rec503 := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec503, req503)
		if rec503.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST %s (nil mgr) status=%d body=%s, want 503", route, rec503.Code, rec503.Body.String())
		}
	}

	// Empty id & invalid priority -> 400.
	for _, tc := range []struct {
		route string
		body  string
	}{
		{"/api/auto-reviews/queue/move-top", `{"id":"  "}`},
		{"/api/auto-reviews/queue/cancel", `{}`},
		{"/api/auto-reviews/queue/priority", `{"id":"","priority":"high"}`},
		{"/api/auto-reviews/queue/priority", `{"id":"abc","priority":"urgent"}`},
		{"/api/auto-reviews/queue/pause", `{bad`},
		{"/api/auto-reviews/queue/pause", `null`},
		{"/api/auto-reviews/queue/resume", ` null `},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.route, bytes.NewBufferString(tc.body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST %s body=%s status=%d resp=%s, want 400", tc.route, tc.body, rec.Code, rec.Body.String())
		}
	}

	// 3. Start manager with a blocking runner for PR #1 (max_concurrency=1).
	enteredPR1 := make(chan struct{})
	releasePR1 := make(chan struct{})
	mdAdmin.SetAutoReviewTestHooks(ghSrv.URL, ghSrv.Client(), dashboardBlockingRunner{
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = mdAdmin.Serve(ctx, http.NewServeMux())
	}()
	deadline := time.Now().Add(5 * time.Second)
	for mdAdmin.AutoReviewManager() == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for AutoReviewManager")
		}
		time.Sleep(15 * time.Millisecond)
	}
	defer close(releasePR1)

	postJSON := func(route, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, route, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec, req)
		return rec
	}

	// Start PR #1 so it is actively running (for 409 and running[] assertions).
	mgr := mdAdmin.AutoReviewManager()
	if !mgr.Submit(autoreview.PRCandidate{Repo: "tree-db/demo", PRNumber: 1, BaseSHA: baseSHA, HeadSHA: headSHAs[1]}) {
		t.Fatal("submit PR 1 failed")
	}
	select {
	case <-enteredPR1:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PR 1 to enter runner")
	}

	// 404 on unknown id, 409 on running id.
	id1 := autoreview.ReviewRecordID("tree-db/demo", 1, headSHAs[1])
	for _, tc := range []struct {
		route string
		id    string
		extra string
		want  int
	}{
		{"/api/auto-reviews/queue/move-top", "missing-id", "", http.StatusNotFound},
		{"/api/auto-reviews/queue/priority", "missing-id", `,"priority":"high"`, http.StatusNotFound},
		{"/api/auto-reviews/queue/cancel", "missing-id", "", http.StatusNotFound},
		{"/api/auto-reviews/queue/move-top", id1, "", http.StatusConflict},
		{"/api/auto-reviews/queue/priority", id1, `,"priority":"low"`, http.StatusConflict},
		{"/api/auto-reviews/queue/cancel", id1, "", http.StatusConflict},
	} {
		rec := postJSON(tc.route, fmt.Sprintf(`{"id":%q%s}`, tc.id, tc.extra))
		if rec.Code != tc.want {
			t.Fatalf("POST %s id=%s status=%d body=%s, want %d", tc.route, tc.id, rec.Code, rec.Body.String(), tc.want)
		}
	}

	// /pause with empty body & /resume with {} & /pause with empty body again.
	recPause := postJSON("/api/auto-reviews/queue/pause", "")
	if recPause.Code != http.StatusOK || !strings.Contains(recPause.Body.String(), `"paused":true`) {
		t.Fatalf("POST /pause status=%d body=%s", recPause.Code, recPause.Body.String())
	}
	recResume := postJSON("/api/auto-reviews/queue/resume", "{}")
	if recResume.Code != http.StatusOK || !strings.Contains(recResume.Body.String(), `"paused":false`) {
		t.Fatalf("POST /resume status=%d body=%s", recResume.Code, recResume.Body.String())
	}
	recPause2 := postJSON("/api/auto-reviews/queue/pause", "")
	if recPause2.Code != http.StatusOK {
		t.Fatalf("POST /pause (2) status=%d body=%s", recPause2.Code, recPause2.Body.String())
	}

	// Submit PR #2 and PR #3 via POST /api/auto-reviews/run and verify queue metadata.
	id2 := autoreview.ReviewRecordID("tree-db/demo", 2, headSHAs[2])
	id3 := autoreview.ReviewRecordID("tree-db/demo", 3, headSHAs[3])
	recRun2 := postJSON("/api/auto-reviews/run", `{"repo":"tree-db/demo","pr":2}`)
	if recRun2.Code != http.StatusAccepted {
		t.Fatalf("POST /run PR 2 status=%d body=%s", recRun2.Code, recRun2.Body.String())
	}
	var run2Resp struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Position   int    `json:"position"`
		Priority   string `json:"priority"`
		PinnedTop  bool   `json:"pinned_top"`
		WaitReason string `json:"wait_reason"`
	}
	if err := json.Unmarshal(recRun2.Body.Bytes(), &run2Resp); err != nil {
		t.Fatalf("unmarshal run2: %v", err)
	}
	if run2Resp.ID != id2 || run2Resp.Status != "queued" || run2Resp.Position != 1 || run2Resp.Priority != "normal" || run2Resp.PinnedTop || run2Resp.WaitReason == "" {
		t.Fatalf("unexpected run2 response: %+v", run2Resp)
	}

	// Re-submitting PR #2 returns already_queued with queue metadata too.
	recRun2Dup := postJSON("/api/auto-reviews/run", `{"repo":"tree-db/demo","pr":2}`)
	if recRun2Dup.Code != http.StatusAccepted {
		t.Fatalf("POST /run PR 2 dup status=%d body=%s", recRun2Dup.Code, recRun2Dup.Body.String())
	}
	var run2DupResp struct {
		Status     string `json:"status"`
		Position   int    `json:"position"`
		Priority   string `json:"priority"`
		WaitReason string `json:"wait_reason"`
	}
	if err := json.Unmarshal(recRun2Dup.Body.Bytes(), &run2DupResp); err != nil {
		t.Fatalf("unmarshal run2 dup: %v", err)
	}
	if run2DupResp.Status != "already_queued" || run2DupResp.Position != 1 || run2DupResp.Priority != "normal" || run2DupResp.WaitReason == "" {
		t.Fatalf("unexpected run2 dup response: %+v", run2DupResp)
	}

	recRun3 := postJSON("/api/auto-reviews/run", `{"repo":"tree-db/demo","pr":3}`)
	if recRun3.Code != http.StatusAccepted {
		t.Fatalf("POST /run PR 3 status=%d body=%s", recRun3.Code, recRun3.Body.String())
	}

	// Verify GET /api/auto-reviews/queue full schema & ordering.
	recSnap := httptest.NewRecorder()
	hAdmin.ServeHTTP(recSnap, httptest.NewRequest(http.MethodGet, "/api/auto-reviews/queue", nil))
	if recSnap.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews/queue status=%d body=%s", recSnap.Code, recSnap.Body.String())
	}
	var rawSnap map[string]any
	if err := json.Unmarshal(recSnap.Body.Bytes(), &rawSnap); err != nil {
		t.Fatalf("unmarshal raw queue snapshot: %v", err)
	}
	for _, key := range []string{"paused", "quota_paused", "quota_cooldown_until", "max_concurrency", "low_max_concurrency", "queue_cap", "low_pending_cap", "running_count", "running_low", "wait_p50_ms", "wait_p95_ms", "wait_sample_count", "running", "queued", "counts"} {
		if _, ok := rawSnap[key]; !ok {
			t.Fatalf("GET /api/auto-reviews/queue missing key %q: %s", key, recSnap.Body.String())
		}
	}
	var snap autoreview.QueueSnapshotResult
	if err := json.Unmarshal(recSnap.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal queue snapshot: %v", err)
	}
	if !snap.Paused || snap.RunningCount != 1 || len(snap.Running) != 1 || snap.Running[0].ID != id1 || len(snap.Queued) != 2 || snap.Counts.QueuedTotal != 2 {
		t.Fatalf("unexpected live queue snapshot: %+v", snap)
	}
	if snap.Queued[0].ID != id2 || snap.Queued[0].Position != 1 || snap.Queued[0].Source != "manual" || snap.Queued[0].WaitReason == "" || snap.Queued[0].EtaMs < 0 {
		t.Fatalf("unexpected queued[0]: %+v", snap.Queued[0])
	}
	if snap.Queued[1].ID != id3 || snap.Queued[1].Position != 2 {
		t.Fatalf("unexpected queued[1]: %+v", snap.Queued[1])
	}

	// Move PR #3 to top -> position=1, pinned_top=true, queue_counts present.
	recMove := postJSON("/api/auto-reviews/queue/move-top", fmt.Sprintf(`{"id":%q}`, id3))
	if recMove.Code != http.StatusOK {
		t.Fatalf("POST /move-top status=%d body=%s", recMove.Code, recMove.Body.String())
	}
	var moveResp struct {
		ID          string                         `json:"id"`
		Position    int                            `json:"position"`
		PinnedTop   bool                           `json:"pinned_top"`
		QueueCounts autoreview.QueueCountsSnapshot `json:"queue_counts"`
	}
	if err := json.Unmarshal(recMove.Body.Bytes(), &moveResp); err != nil {
		t.Fatalf("unmarshal move-top: %v", err)
	}
	if moveResp.ID != id3 || moveResp.Position != 1 || !moveResp.PinnedTop || moveResp.QueueCounts.QueuedPinned != 1 || moveResp.QueueCounts.QueuedTotal != 2 {
		t.Fatalf("unexpected move-top response: %+v", moveResp)
	}

	// Change PR #2 priority to high -> priority=high, priority_override=true, queue_counts updated.
	recPrio := postJSON("/api/auto-reviews/queue/priority", fmt.Sprintf(`{"id":%q,"priority":"HIGH"}`, id2))
	if recPrio.Code != http.StatusOK {
		t.Fatalf("POST /priority status=%d body=%s", recPrio.Code, recPrio.Body.String())
	}
	var prioResp struct {
		ID               string                         `json:"id"`
		Priority         autoreview.ReviewPriority      `json:"priority"`
		PriorityOverride bool                           `json:"priority_override"`
		QueueCounts      autoreview.QueueCountsSnapshot `json:"queue_counts"`
	}
	if err := json.Unmarshal(recPrio.Body.Bytes(), &prioResp); err != nil {
		t.Fatalf("unmarshal priority: %v", err)
	}
	if prioResp.ID != id2 || prioResp.Priority != autoreview.ReviewPriorityHigh || !prioResp.PriorityOverride || prioResp.QueueCounts.QueuedHigh != 1 {
		t.Fatalf("unexpected priority response: %+v", prioResp)
	}

	// GET /api/auto-reviews additive fields and queue_matches semantics.
	getRaw := func(path string) map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		return m
	}

	listBase := getRaw("/api/auto-reviews")
	if _, hasQM := listBase["queue_matches"]; hasQM {
		t.Fatalf("plain GET /api/auto-reviews should omit queue_matches: %+v", listBase["queue_matches"])
	}
	if listBase["queue_paused"] != true || listBase["queued_pinned"] != float64(1) || listBase["queued_total"] != float64(2) || listBase["queued_high"] != float64(1) {
		t.Fatalf("unexpected additive queue summary fields: paused=%v pinned=%v total=%v high=%v", listBase["queue_paused"], listBase["queued_pinned"], listBase["queued_total"], listBase["queued_high"])
	}
	for _, k := range []string{"deferred_count", "queue_cap", "low_pending_cap"} {
		if _, ok := listBase[k]; !ok {
			t.Fatalf("GET /api/auto-reviews missing %q", k)
		}
	}

	for _, tc := range []struct {
		path   string
		wantID string
		wantN  int
	}{
		{"/api/auto-reviews?pr=3", id3, 1},
		{"/api/auto-reviews?q=3", id3, 1},
		{"/api/auto-reviews?q=tree-db/demo%233", id3, 1},
		{"/api/auto-reviews?repo=tree-db/demo&q=tree-db/demo%233", id3, 1},
		{"/api/auto-reviews?repo=tree-db/other&q=tree-db/demo%233", "", 0},
		{"/api/auto-reviews?pr=3&q=tree-db/other%233", "", 0},
		{"/api/auto-reviews?pr=999", "", 0},
	} {
		rec := httptest.NewRecorder()
		hAdmin.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", tc.path, rec.Code, rec.Body.String())
		}
		var resp struct {
			QueueMatches []autoreview.QueueEntrySnapshot `json:"queue_matches"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.path, err)
		}
		if resp.QueueMatches == nil {
			t.Fatalf("GET %s returned nil queue_matches, want non-nil slice", tc.path)
		}
		if len(resp.QueueMatches) != tc.wantN {
			t.Fatalf("GET %s queue_matches len=%d (%+v), want %d", tc.path, len(resp.QueueMatches), resp.QueueMatches, tc.wantN)
		}
		if tc.wantN == 1 && resp.QueueMatches[0].ID != tc.wantID {
			t.Fatalf("GET %s queue_matches[0].ID=%q, want %q", tc.path, resp.QueueMatches[0].ID, tc.wantID)
		}
	}

	// Cancel PR #3 -> ok=true, id=id3, then disappears from queue.
	recCancel := postJSON("/api/auto-reviews/queue/cancel", fmt.Sprintf(`{"id":%q}`, id3))
	if recCancel.Code != http.StatusOK {
		t.Fatalf("POST /cancel status=%d body=%s", recCancel.Code, recCancel.Body.String())
	}
	var cancelResp struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
	}
	if err := json.Unmarshal(recCancel.Body.Bytes(), &cancelResp); err != nil {
		t.Fatalf("unmarshal cancel: %v", err)
	}
	if !cancelResp.OK || cancelResp.ID != id3 {
		t.Fatalf("unexpected cancel response: %+v", cancelResp)
	}
	recAfter := httptest.NewRecorder()
	hAdmin.ServeHTTP(recAfter, httptest.NewRequest(http.MethodGet, "/api/auto-reviews/queue", nil))
	var afterSnap autoreview.QueueSnapshotResult
	if err := json.Unmarshal(recAfter.Body.Bytes(), &afterSnap); err != nil {
		t.Fatalf("unmarshal after cancel snapshot: %v", err)
	}
	if len(afterSnap.Queued) != 1 || afterSnap.Queued[0].ID != id2 || afterSnap.Counts.QueuedTotal != 1 || afterSnap.Counts.QueuedPinned != 0 {
		t.Fatalf("unexpected queue after cancel: %+v", afterSnap)
	}

	// Verify strict MIME media type check rejects application/json-seq (415) while accepting application/json; charset=utf-8 (200).
	badCTReq := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/queue/pause", strings.NewReader(`{}`))
	badCTReq.Header.Set("Content-Type", "application/json-seq")
	badCTRec := httptest.NewRecorder()
	hAdmin.ServeHTTP(badCTRec, badCTReq)
	if badCTRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("POST with application/json-seq status=%d, want 415 body=%s", badCTRec.Code, badCTRec.Body.String())
	}
	okCTReq := httptest.NewRequest(http.MethodPost, "/api/auto-reviews/queue/pause", strings.NewReader(`{}`))
	okCTReq.Header.Set("Content-Type", "application/json; charset=utf-8")
	okCTRec := httptest.NewRecorder()
	hAdmin.ServeHTTP(okCTRec, okCTReq)
	if okCTRec.Code != http.StatusOK {
		t.Fatalf("POST with application/json; charset=utf-8 status=%d, want 200 body=%s", okCTRec.Code, okCTRec.Body.String())
	}
}

func TestDashboardAutoReviewsCheckHeadAndHealth(t *testing.T) {
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	mirrorDir := filepath.Join(tmp, "mirror")
	now := time.Now().UTC()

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
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	gitRun(tmp, "init", "--bare", originDir)
	gitRun(tmp, "clone", originDir, workDir)
	if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(workDir, "add", "main.go")
	gitRun(workDir, "commit", "-m", "base")
	baseSHA := gitRun(workDir, "rev-parse", "HEAD")
	gitRun(workDir, "push", "origin", "HEAD:refs/heads/main")

	makeCommit := func(prNum int) string {
		content := fmt.Sprintf("package main\nfunc main() { println(%d) }\n", prNum)
		if err := os.WriteFile(filepath.Join(workDir, "main.go"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(workDir, "commit", "-am", fmt.Sprintf("pr%d", prNum))
		sha := gitRun(workDir, "rev-parse", "HEAD")
		gitRun(workDir, "push", "origin", fmt.Sprintf("HEAD:refs/pull/%d/head", prNum))
		return sha
	}
	shaRun := makeCommit(17)
	shaQueued := makeCommit(18)
	gitRun(tmp, "clone", originDir, mirrorDir)

	sha10 := strings.Repeat("1", 40)
	sha11 := strings.Repeat("2", 40)
	sha12 := strings.Repeat("3", 40)
	sha13 := strings.Repeat("4", 40)
	sha14Old := strings.Repeat("5", 40)
	sha14New := strings.Repeat("6", 40)
	sha15 := strings.Repeat("7", 40)
	sha16 := strings.Repeat("8", 40)
	shaOther := strings.Repeat("9", 40)

	type mockPR struct {
		state  string
		merged bool
		sha    string
		title  string
	}
	mockPRs := map[string]mockPR{
		"/repos/tree-db/demo/pulls/10": {state: "open", merged: false, sha: sha10, title: "Open completed"},
		"/repos/tree-db/demo/pulls/11": {state: "closed", merged: true, sha: sha11, title: "Merged shadow"},
		"/repos/tree-db/demo/pulls/12": {state: "closed", merged: false, sha: sha12, title: "Closed dry run"},
		"/repos/tree-db/demo/pulls/13": {state: "open", merged: false, sha: sha13, title: "Already posted"},
		"/repos/tree-db/demo/pulls/14": {state: "open", merged: false, sha: sha14New, title: "Stale reviewed"},
		"/repos/tree-db/demo/pulls/15": {state: "open", merged: false, sha: sha15, title: "Failed head"},
		"/repos/tree-db/demo/pulls/16": {state: "open", merged: false, sha: sha16, title: "Skipped head"},
		"/repos/tree-db/demo/pulls/17": {state: "open", merged: false, sha: shaRun, title: "Running head"},
		"/repos/tree-db/demo/pulls/18": {state: "open", merged: false, sha: shaQueued, title: "Queued head"},
		"/repos/other/repo/pulls/1":    {state: "open", merged: false, sha: shaOther, title: "Unlisted repo"},
	}

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/tree-db/demo/pulls/500" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"boom"}`))
			return
		}
		if p, ok := mockPRs[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"state":%q,"merged":%t,"title":%q,"html_url":"https://github.com%s","head":{"sha":%q},"base":{"sha":%q}}`,
				p.state, p.merged, p.title, r.URL.Path, p.sha, baseSHA)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}))
	defer ghSrv.Close()

	makeRepoCfg := func(name string) []config.NamedRepoConfig {
		cfg, err := config.DefaultConfig(mirrorDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, name+"-data")
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		return []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}
	}

	// Non-admin viewer with running manager must still be allowed to call check-head (read-only).
	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl"),
		DisableTracesDB: true,
		AllowRepoAdmin:  false,
		AutoReview: &config.AutoReviewConfig{
			Enabled:        true,
			Mode:           config.AutoReviewModeShadow,
			Allowlist:      []string{"github.com/tree-db/*"},
			MaxConcurrency: 1,
		},
	}
	md, err := daemon.NewMultiWithRegistry("", reg, makeRepoCfg("viewer"), "", "127.0.0.1:0", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	h := dashboard.New(md)

	// Method / validation / unavailable checks BEFORE manager starts.
	rec405 := httptest.NewRecorder()
	h.ServeHTTP(rec405, httptest.NewRequest(http.MethodPost, "/api/auto-reviews/check-head?repo=tree-db/demo&pr=10", nil))
	if rec405.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST check-head status=%d, want 405", rec405.Code)
	}
	for _, badQuery := range []string{
		"",
		"repo=&pr=10",
		"repo=tree-db&pr=10",
		"repo=tree-db/a/b&pr=10",
		"repo=tree-db/&pr=10",
		"repo=/demo&pr=10",
		"repo=tree-db/demo&pr=0",
		"repo=tree-db/demo&pr=-5",
		"repo=tree-db/demo&pr=abc",
		"repo=tree-db/demo",
	} {
		rec400 := httptest.NewRecorder()
		h.ServeHTTP(rec400, httptest.NewRequest(http.MethodGet, "/api/auto-reviews/check-head?"+badQuery, nil))
		if rec400.Code != http.StatusBadRequest {
			t.Fatalf("GET check-head?%s status=%d body=%s, want 400", badQuery, rec400.Code, rec400.Body.String())
		}
	}
	rec503 := httptest.NewRecorder()
	h.ServeHTTP(rec503, httptest.NewRequest(http.MethodGet, "/api/auto-reviews/check-head?repo=tree-db/demo&pr=10", nil))
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET check-head (nil mgr) status=%d body=%s, want 503", rec503.Code, rec503.Body.String())
	}

	// Seed review records for status / completed_per_hour checks.
	st := md.AutoReviewStore()
	seedRec := func(repo string, pr int, sha, status string, at time.Time) {
		t.Helper()
		claim, err := st.TryClaim(repo, pr, sha, autoreview.ClaimOptions{
			Mode: config.AutoReviewModeShadow,
			Now:  at,
		})
		if err != nil || !claim.Claimed {
			t.Fatalf("TryClaim %s#%d@%s failed: claimed=%v err=%v", repo, pr, sha[:8], claim.Claimed, err)
		}
		if _, err := st.MarkResult(claim.Record.ID, autoreview.ResultUpdate{
			ExpectedClaimToken: claim.Record.ClaimToken,
			Status:             status,
			Mode:               config.AutoReviewModeShadow,
			Now:                at,
		}); err != nil {
			t.Fatalf("MarkResult %s#%d@%s failed: %v", repo, pr, sha[:8], err)
		}
	}
	seedRec("tree-db/demo", 10, sha10, autoreview.StatusCompleted, now.Add(-10*time.Minute))
	seedRec("tree-db/demo", 11, sha11, autoreview.StatusShadow, now.Add(-20*time.Minute))
	seedRec("tree-db/demo", 12, sha12, autoreview.StatusDryRun, now.Add(-30*time.Minute))
	seedRec("tree-db/demo", 13, sha13, autoreview.StatusSkippedAlreadyPosted, now.Add(-40*time.Minute))
	seedRec("tree-db/demo", 14, sha14Old, autoreview.StatusCompleted, now.Add(-3*time.Hour))
	seedRec("tree-db/demo", 15, sha15, autoreview.StatusFailed, now.Add(-15*time.Minute))
	seedRec("tree-db/demo", 16, sha16, autoreview.StatusSkipped, now.Add(-12*time.Minute))

	enteredPR17 := make(chan struct{})
	releasePR17 := make(chan struct{})
	md.SetAutoReviewTestHooks(ghSrv.URL, ghSrv.Client(), dashboardBlockingRunner{
		onReview: func(rCtx context.Context, req autoreview.ReviewRequest) (autoreview.ReviewOutput, error) {
			if req.PRNumber == 17 {
				close(enteredPR17)
				select {
				case <-releasePR17:
				case <-rCtx.Done():
					return autoreview.ReviewOutput{}, rCtx.Err()
				}
			}
			return autoreview.ReviewOutput{Summary: "ok"}, nil
		},
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = md.Serve(ctx, http.NewServeMux())
	}()
	deadline := time.Now().Add(5 * time.Second)
	for md.AutoReviewManager() == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for AutoReviewManager")
		}
		time.Sleep(15 * time.Millisecond)
	}
	defer close(releasePR17)

	mgr := md.AutoReviewManager()
	mgr.TrySubmitWithSource(autoreview.PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 17,
		HeadSHA:  shaRun,
		BaseSHA:  baseSHA,
	}, config.AutoReviewModeShadow, "manual")
	select {
	case <-enteredPR17:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PR #17 to enter runner")
	}
	mgr.TrySubmitWithSource(autoreview.PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 18,
		HeadSHA:  shaQueued,
		BaseSHA:  baseSHA,
	}, config.AutoReviewModeShadow, "manual")

	type checkHeadResp struct {
		Repo               string `json:"repo"`
		PR                 int    `json:"pr"`
		PRState            string `json:"pr_state"`
		HeadSHA            string `json:"head_sha"`
		LatestReviewedSHA  string `json:"latest_reviewed_sha"`
		LatestReviewStatus string `json:"latest_review_status"`
		HeadStatus         string `json:"head_status"`
		QueuedPosition     int    `json:"queued_position"`
		Running            bool   `json:"running"`
		UpToDate           bool   `json:"up_to_date"`
		DeferredRetry      bool   `json:"deferred_retry"`
		WaitReason         string `json:"wait_reason"`
	}
	getCheckHead := func(repo string, pr int) (int, checkHeadResp) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/auto-reviews/check-head?repo=%s&pr=%d", repo, pr), nil))
		var resp checkHeadResp
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal check-head %s#%d: %v", repo, pr, err)
			}
		}
		return rec.Code, resp
	}

	// Up-to-date statuses + open/merged/closed pr_state mapping.
	code, r10 := getCheckHead("tree-db/demo", 10)
	if code != http.StatusOK || !r10.UpToDate || r10.PRState != "open" || r10.HeadSHA != sha10 || r10.LatestReviewedSHA != sha10 || r10.LatestReviewStatus != autoreview.StatusCompleted {
		t.Fatalf("PR #10 got code=%d resp=%+v", code, r10)
	}
	code, r11 := getCheckHead("tree-db/demo", 11)
	if code != http.StatusOK || !r11.UpToDate || r11.PRState != "merged" {
		t.Fatalf("PR #11 got code=%d resp=%+v, want merged up_to_date", code, r11)
	}
	code, r12 := getCheckHead("tree-db/demo", 12)
	if code != http.StatusOK || !r12.UpToDate || r12.PRState != "closed" {
		t.Fatalf("PR #12 got code=%d resp=%+v, want closed up_to_date", code, r12)
	}
	code, r13 := getCheckHead("tree-db/demo", 13)
	if code != http.StatusOK || !r13.UpToDate {
		t.Fatalf("PR #13 (skipped_already_posted) got code=%d resp=%+v, want up_to_date=true", code, r13)
	}
	// Stale newer commit.
	code, r14 := getCheckHead("tree-db/demo", 14)
	if code != http.StatusOK || r14.UpToDate || r14.HeadSHA != sha14New || r14.LatestReviewedSHA != sha14Old || r14.LatestReviewStatus != autoreview.StatusCompleted {
		t.Fatalf("PR #14 (stale) got code=%d resp=%+v", code, r14)
	}
	// failed and generic skipped must NOT be marked up_to_date or mislabeled as latest_reviewed_sha.
	code, r15 := getCheckHead("tree-db/demo", 15)
	if code != http.StatusOK || r15.UpToDate || r15.HeadStatus != autoreview.StatusFailed || r15.LatestReviewedSHA != "" || r15.LatestReviewStatus != "" {
		t.Fatalf("PR #15 (failed) got code=%d resp=%+v, want up_to_date=false head_status=failed latest_reviewed_sha=\"\"", code, r15)
	}
	code, r16 := getCheckHead("tree-db/demo", 16)
	if code != http.StatusOK || r16.UpToDate || r16.HeadStatus != autoreview.StatusSkipped || r16.LatestReviewedSHA != "" || r16.LatestReviewStatus != "" {
		t.Fatalf("PR #16 (skipped) got code=%d resp=%+v, want up_to_date=false head_status=skipped latest_reviewed_sha=\"\"", code, r16)
	}
	// Running & queued flags.
	code, r17 := getCheckHead("tree-db/demo", 17)
	if code != http.StatusOK || !r17.Running || r17.UpToDate || r17.QueuedPosition != 0 {
		t.Fatalf("PR #17 (running) got code=%d resp=%+v", code, r17)
	}
	code, r18 := getCheckHead("tree-db/demo", 18)
	if code != http.StatusOK || r18.QueuedPosition != 1 || r18.Running || r18.UpToDate {
		t.Fatalf("PR #18 (queued) got code=%d resp=%+v", code, r18)
	}
	// Non-allowlisted repo is rejected with 403 Forbidden (prevents arbitrary private repo probing).
	if code, _ = getCheckHead("other/repo", 1); code != http.StatusForbidden {
		t.Fatalf("non-allowlisted other/repo#1 code=%d, want 403", code)
	}
	// Path-traversal / invalid slugs and duplicate params -> 400 Bad Request.
	for _, badSlug := range []string{"../..", "tree-db/..", "./demo", "tree-db/*"} {
		if code, _ = getCheckHead(badSlug, 1); code != http.StatusBadRequest {
			t.Fatalf("invalid slug %q code=%d, want 400", badSlug, code)
		}
	}
	dupRec := httptest.NewRecorder()
	h.ServeHTTP(dupRec, httptest.NewRequest(http.MethodGet, "/api/auto-reviews/check-head?repo=tree-db/demo&repo=tree-db/demo&pr=10", nil))
	if dupRec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate repo query code=%d, want 400", dupRec.Code)
	}
	// Missing PR -> 404; GitHub 500 -> 503.
	if code, _ = getCheckHead("tree-db/demo", 404); code != http.StatusNotFound {
		t.Fatalf("PR #404 code=%d, want 404", code)
	}
	if code, _ = getCheckHead("tree-db/demo", 500); code != http.StatusServiceUnavailable {
		t.Fatalf("PR #500 code=%d, want 503", code)
	}

	// Verify GET /api/auto-reviews/queue exposes health metrics (completed_per_hour=3: #10 completed, #11 shadow, #12 dry_run).
	recQ := httptest.NewRecorder()
	h.ServeHTTP(recQ, httptest.NewRequest(http.MethodGet, "/api/auto-reviews/queue", nil))
	if recQ.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews/queue status=%d body=%s", recQ.Code, recQ.Body.String())
	}
	var rawQ map[string]any
	if err := json.Unmarshal(recQ.Body.Bytes(), &rawQ); err != nil {
		t.Fatalf("unmarshal queue health: %v", err)
	}
	for _, key := range []string{"wait_p50_ms", "wait_p95_ms", "wait_sample_count", "completed_per_hour", "low_pending_cap", "worker_utilization"} {
		if _, ok := rawQ[key]; !ok {
			t.Fatalf("GET /api/auto-reviews/queue missing health key %q: %s", key, recQ.Body.String())
		}
	}
	if got := rawQ["completed_per_hour"]; got != float64(3) {
		t.Fatalf("completed_per_hour=%v, want 3 (completed + shadow + dry_run within 60m)", got)
	}
	if got := rawQ["worker_utilization"]; got != float64(1) {
		t.Fatalf("worker_utilization=%v, want 1 (1 running / max_concurrency 1)", got)
	}
}

func TestDashboardAutoReviewsPreflightAndConfigSummary(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	fakeBin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(filepath.Join(fakeHome, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	codexSecret := "codex-oauth-secret-sentinel-xyz987"
	if err := os.WriteFile(filepath.Join(fakeHome, ".codex", "auth.json"), []byte(`{"access_token":"`+codexSecret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeCodex := filepath.Join(fakeBin, "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	openAISecret := "sk-openai-sentinel-secret-54321"
	githubTokenSecret := "ghp_github_token_sentinel_secret_99999"
	pemSecret := "-----BEGIN RSA PRIVATE KEY-----\nSENTINEL_PEM_BODY_SECRET\n-----END RSA PRIVATE KEY-----"
	pemPathSecret := "/var/secrets/corp-private-key-sentinel.pem"
	webhookSecret := "whsec_webhook_sentinel_secret_77777"

	t.Setenv("HOME", fakeHome)
	t.Setenv("PATH", fakeBin)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("OPENAI_API_KEY", openAISecret)
	t.Setenv("CODEX_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("MISTRAL_API_KEY", "")
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("GITHUB_TOKEN", githubTokenSecret)
	t.Setenv("TEST_GH_APP_PEM", pemSecret)
	t.Setenv("TEST_WEBHOOK_SECRET", webhookSecret)

	// 1. Nil MultiDaemon (h.md == nil): non-nil preflight/config_summary when rollups_only=false, omitted when true.
	hNil := dashboard.New(nil)
	recNil := httptest.NewRecorder()
	hNil.ServeHTTP(recNil, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	if recNil.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews (nil md) status=%d body=%s", recNil.Code, recNil.Body.String())
	}
	var nilRaw map[string]any
	if err := json.Unmarshal(recNil.Body.Bytes(), &nilRaw); err != nil {
		t.Fatalf("unmarshal nil md response: %v", err)
	}
	for _, key := range []string{"runner_readiness", "preflight_warnings", "config_summary"} {
		v, ok := nilRaw[key]
		if !ok || v == nil {
			t.Fatalf("nil md GET /api/auto-reviews missing or null %q: %s", key, recNil.Body.String())
		}
	}

	recNilRollups := httptest.NewRecorder()
	hNil.ServeHTTP(recNilRollups, httptest.NewRequest(http.MethodGet, "/api/auto-reviews?rollups_only=true", nil))
	if recNilRollups.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews?rollups_only=true (nil md) status=%d", recNilRollups.Code)
	}
	var nilRollupsRaw map[string]any
	if err := json.Unmarshal(recNilRollups.Body.Bytes(), &nilRollupsRaw); err != nil {
		t.Fatalf("unmarshal nil md rollups_only: %v", err)
	}
	for _, key := range []string{"runner_readiness", "preflight_warnings", "config_summary"} {
		if _, exists := nilRollupsRaw[key]; exists {
			t.Fatalf("nil md rollups_only=true must omit %q, got: %s", key, recNilRollups.Body.String())
		}
	}

	// 2. Populated MultiDaemon with secrets, GitHub App config, webhook, static analysis, and preflight warnings.
	rdir := filepath.Join(tmp, "repo")
	cfg, err := config.DefaultConfig(rdir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true

	orgDisc := true
	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl"),
		DisableTracesDB: true,
		AllowRepoAdmin:  false,
		HTTPAddr:        "127.0.0.1:7337",
		GitHubAuth: &config.GitHubAuthConfig{
			Mode:           config.GitHubAuthModeGitHubApp,
			AppID:          12345,
			InstallationID: 67890,
			PrivateKeyFile: pemPathSecret,
			PrivateKeyEnv:  "TEST_GH_APP_PEM",
		},
		AutoReview: &config.AutoReviewConfig{
			Enabled:               true,
			Mode:                  config.AutoReviewModeShadow,
			Allowlist:             []string{"tree-db/*"},
			Timeout:               "10m",
			PollInterval:          "45s",
			MinSeverity:           config.AutoReviewSeverityHigh,
			MaxConcurrency:        4,
			StaticAnalysisEnabled: true,
			StaticAnalysisSandbox: "bwrap",
			OrgDiscovery:          &orgDisc,
			Runner:                config.AutoReviewRunnerCodex,
			RunnerProvider:        "anthropic", // triggers non-pi runner_provider warning
			MCPProfile:            "review",
			WebhookSecretEnv:      "TEST_WEBHOOK_SECRET",
		},
	}
	md, err := daemon.NewMultiWithRegistry("", reg, []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}, "", "127.0.0.1:7337", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	h := dashboard.New(md)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews status=%d body=%s", rec.Code, rec.Body.String())
	}
	bodyStr := rec.Body.String()
	for _, secret := range []string{codexSecret, openAISecret, githubTokenSecret, pemSecret, "SENTINEL_PEM_BODY_SECRET", pemPathSecret, "corp-private-key-sentinel.pem", webhookSecret} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("GET /api/auto-reviews leaked secret %q in response body", secret)
		}
	}

	var apiResp struct {
		RunnerReadiness   []autoreview.RunnerReadiness `json:"runner_readiness"`
		PreflightWarnings []string                     `json:"preflight_warnings"`
		ConfigSummary     struct {
			Timeout               string `json:"timeout"`
			PollInterval          string `json:"poll_interval"`
			MinSeverity           string `json:"min_severity"`
			MaxConcurrency        int    `json:"max_concurrency"`
			StaticAnalysisEnabled bool   `json:"static_analysis_enabled"`
			StaticAnalysisSandbox string `json:"static_analysis_sandbox"`
			OrgDiscovery          bool   `json:"org_discovery"`
			GitHubAuthMode        string `json:"github_auth_mode"`
			WebhookConfigured     bool   `json:"webhook_configured"`
			MCPProfile            string `json:"mcp_profile"`
		} `json:"config_summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &apiResp); err != nil {
		t.Fatalf("unmarshal /api/auto-reviews: %v", err)
	}
	if len(apiResp.RunnerReadiness) < 7 {
		t.Fatalf("expected >=7 built-in runners in runner_readiness, got %d: %+v", len(apiResp.RunnerReadiness), apiResp.RunnerReadiness)
	}
	var codexStatus *autoreview.RunnerReadiness
	for i := range apiResp.RunnerReadiness {
		if apiResp.RunnerReadiness[i].Runner == config.AutoReviewRunnerCodex {
			codexStatus = &apiResp.RunnerReadiness[i]
			break
		}
	}
	if codexStatus == nil || !codexStatus.Ready || !codexStatus.BinaryFound || !codexStatus.AuthReady || codexStatus.AuthSource != "codex_oauth_file" {
		t.Fatalf("unexpected codex readiness: %+v", codexStatus)
	}
	if len(apiResp.PreflightWarnings) < 2 {
		t.Fatalf("expected preflight_warnings for runner_provider and org_discovery without allow_repo_admin, got %+v", apiResp.PreflightWarnings)
	}
	cs := apiResp.ConfigSummary
	if cs.Timeout != "10m" || cs.PollInterval != "45s" || cs.MinSeverity != "high" || cs.MaxConcurrency != 4 ||
		!cs.StaticAnalysisEnabled || cs.StaticAnalysisSandbox != "bwrap" || !cs.OrgDiscovery ||
		cs.GitHubAuthMode != "github_app" || !cs.WebhookConfigured || cs.MCPProfile != "review" {
		t.Fatalf("unexpected config_summary: %+v", cs)
	}

	// 3. rollups_only=true / 1 MUST omit runner_readiness, preflight_warnings, and config_summary.
	for _, p := range []string{"/api/auto-reviews?rollups_only=true", "/api/auto-reviews?rollups_only=1"} {
		recRO := httptest.NewRecorder()
		h.ServeHTTP(recRO, httptest.NewRequest(http.MethodGet, p, nil))
		if recRO.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d", p, recRO.Code)
		}
		var rawRO map[string]any
		if err := json.Unmarshal(recRO.Body.Bytes(), &rawRO); err != nil {
			t.Fatalf("unmarshal %s: %v", p, err)
		}
		for _, key := range []string{"runner_readiness", "preflight_warnings", "config_summary"} {
			if _, exists := rawRO[key]; exists {
				t.Fatalf("GET %s must omit %q, got: %s", p, key, recRO.Body.String())
			}
		}
	}

	// 4. /api/overview (autoReviewSummary) remains untouched and does not include preflight/config_summary keys.
	recOv := httptest.NewRecorder()
	h.ServeHTTP(recOv, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if recOv.Code != http.StatusOK {
		t.Fatalf("GET /api/overview status=%d", recOv.Code)
	}
	var ovRaw struct {
		AutoReview map[string]any `json:"auto_review"`
	}
	if err := json.Unmarshal(recOv.Body.Bytes(), &ovRaw); err != nil {
		t.Fatalf("unmarshal /api/overview: %v", err)
	}
	for _, key := range []string{"runner_readiness", "preflight_warnings", "config_summary"} {
		if _, exists := ovRaw.AutoReview[key]; exists {
			t.Fatalf("GET /api/overview auto_review must remain untouched (unexpected %q)", key)
		}
	}

	// 5. Verify TOML snippet shape emitted by the dashboard Config Builder round-trips through LoadRegistry + Validate.
	for _, tc := range []struct {
		name string
		toml string
	}{
		{
			name: "codex-shadow",
			toml: "[auto_review]\nenabled = true\nmode = \"shadow\"\nallowlist = [\"tree-db/*\", \"org/repo\"]\nrunner = \"codex\"\nrunner_model = \"gpt-5.4\"\nrunner_effort = \"high\"\nmax_followup_rounds = 1\nmin_severity = \"medium\"\nmax_concurrency = 2\n",
		},
		{
			name: "pi-comment-static-analysis",
			toml: "[auto_review]\nenabled = true\nmode = \"comment\"\nallowlist = [\"tree-db/*\"]\nrunner = \"pi\"\nrunner_provider = \"anthropic\"\nrunner_model = \"claude-opus-4-6\"\nrunner_effort = \"xhigh\"\nmax_followup_rounds = 2\nmin_severity = \"high\"\nmax_concurrency = 3\nstatic_analysis_enabled = true\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, tc.name+".toml")
			if err := os.WriteFile(p, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			loaded, err := config.LoadRegistry(p)
			if err != nil {
				t.Fatalf("LoadRegistry(%s): %v", tc.name, err)
			}
			if loaded.AutoReview == nil {
				t.Fatalf("LoadRegistry(%s): nil AutoReview", tc.name)
			}
			if err := loaded.AutoReview.Validate(); err != nil {
				t.Fatalf("AutoReview.Validate(%s): %v", tc.name, err)
			}
		})
	}
}

func TestAutoReviewsAPI_PreflightMTLSBlockerAndWebhookReadiness(t *testing.T) {
	tmp := t.TempDir()
	const secretVal = "super-secret-webhook-hmac-value"
	t.Setenv("TEST_WEBHOOK_READY_ENV", secretVal)
	t.Setenv("TEST_WEBHOOK_EMPTY_ENV", "")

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
		HTTPAddr:        "127.0.0.1:7337",
		TLS: &config.TLSConfig{
			CertFile:          filepath.Join(tmp, "cert.pem"),
			KeyFile:           filepath.Join(tmp, "key.pem"),
			ClientCAFile:      filepath.Join(tmp, "ca.pem"),
			RequireClientCert: true,
		},
		AutoReview: &config.AutoReviewConfig{
			Enabled:          true,
			Mode:             config.AutoReviewModeShadow,
			Allowlist:        []string{"tree-db/demo"},
			Runner:           config.AutoReviewRunnerCodex,
			WebhookSecretEnv: "TEST_WEBHOOK_READY_ENV",
		},
	}
	md, err := daemon.NewMultiWithRegistry("", reg, []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}, "", "127.0.0.1:7337", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	h := dashboard.New(md)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, secretVal) {
		t.Fatalf("webhook secret value leaked into /api/auto-reviews response")
	}
	var resp struct {
		PreflightWarnings []string `json:"preflight_warnings"`
		ConfigSummary     struct {
			WebhookConfigured bool   `json:"webhook_configured"`
			WebhookReady      bool   `json:"webhook_ready"`
			WebhookSecretEnv  string `json:"webhook_secret_env"`
		} `json:"config_summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	foundMTLS := false
	for _, w := range resp.PreflightWarnings {
		if strings.Contains(w, "require_client_cert") {
			foundMTLS = true
			break
		}
	}
	if !foundMTLS {
		t.Fatalf("expected mTLS require_client_cert blocker in preflight_warnings, got %+v", resp.PreflightWarnings)
	}
	if !resp.ConfigSummary.WebhookConfigured || !resp.ConfigSummary.WebhookReady || resp.ConfigSummary.WebhookSecretEnv != "TEST_WEBHOOK_READY_ENV" {
		t.Fatalf("unexpected webhook readiness summary: %+v", resp.ConfigSummary)
	}

	// Empty secret env -> configured=true, ready=false.
	cfgEmpty := cfg
	cfgEmpty.DataDir = filepath.Join(tmp, "data-empty")
	regEmpty := reg
	regEmpty.ControlDBDir = filepath.Join(tmp, "ctrl-empty")
	arCopy := *reg.AutoReview
	arCopy.WebhookSecretEnv = "TEST_WEBHOOK_EMPTY_ENV"
	regEmpty.AutoReview = &arCopy
	mdEmpty, err := daemon.NewMultiWithRegistry("", regEmpty, []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfgEmpty}}, "", "127.0.0.1:7337", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry empty: %v", err)
	}
	defer func() { _ = mdEmpty.Close() }()
	hEmpty := dashboard.New(mdEmpty)
	recEmpty := httptest.NewRecorder()
	hEmpty.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	var respEmpty struct {
		ConfigSummary struct {
			WebhookConfigured bool `json:"webhook_configured"`
			WebhookReady      bool `json:"webhook_ready"`
		} `json:"config_summary"`
	}
	if err := json.Unmarshal(recEmpty.Body.Bytes(), &respEmpty); err != nil {
		t.Fatalf("unmarshal empty: %v", err)
	}
	if !respEmpty.ConfigSummary.WebhookConfigured || respEmpty.ConfigSummary.WebhookReady {
		t.Fatalf("expected webhook_configured=true webhook_ready=false for empty secret env, got %+v", respEmpty.ConfigSummary)
	}
}

func TestAutoReviewsAPI_RedactsRunnerArgsAndNonNilSlices(t *testing.T) {
	tmp := t.TempDir()
	rdir := filepath.Join(tmp, "repo")
	cfg, err := config.DefaultConfig(rdir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true

	const (
		secKey    = "sk-live-secret-key-999"
		secTok    = "tok-secret-value-888"
		secBearer = "bearer-secret-777"
		secCfg    = "cfg-secret-666"
	)
	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "ctrl"),
		DisableTracesDB: true,
		HTTPAddr:        "127.0.0.1:7337",
		AutoReview: &config.AutoReviewConfig{
			Enabled:    false,
			Mode:       config.AutoReviewModeShadow,
			Allowlist:  []string{"tree-db/demo"},
			Runner:     config.AutoReviewRunnerCodex,
			RunnerArgs: []string{"--color", "never", "--api-key", secKey, "--token=" + secTok, "-H", "Authorization: Bearer " + secBearer, "-c", `sandbox_mode="read-only"`, "-c", `mcp_servers.treedb.http_headers.Authorization="Bearer ` + secCfg + `"`},
		},
	}
	md, err := daemon.NewMultiWithRegistry("", reg, []config.NamedRepoConfig{{Name: "tree-db/demo", Config: cfg}}, "", "127.0.0.1:7337", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	h := dashboard.New(md)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auto-reviews", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/auto-reviews status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, secret := range []string{secKey, secTok, secBearer, secCfg} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret %q leaked in /api/auto-reviews response: %s", secret, body)
		}
	}
	if strings.Contains(body, `"runner_prefix_args":null`) {
		t.Fatalf("expected non-null empty runner_prefix_args array, got: %s", body)
	}
	var resp struct {
		RunnerPrefixArgs []string `json:"runner_prefix_args"`
		RunnerArgs       []string `json:"runner_args"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.RunnerPrefixArgs == nil || len(resp.RunnerPrefixArgs) != 0 {
		t.Fatalf("expected empty non-nil runner_prefix_args, got %#v", resp.RunnerPrefixArgs)
	}
	if !strings.Contains(strings.Join(resp.RunnerArgs, " "), `sandbox_mode="read-only"`) {
		t.Fatalf("expected non-secret -c sandbox_mode preserved, got %#v", resp.RunnerArgs)
	}
	if !strings.Contains(strings.Join(resp.RunnerArgs, " "), "[redacted]") {
		t.Fatalf("expected [redacted] placeholders in runner_args, got %#v", resp.RunnerArgs)
	}
}
