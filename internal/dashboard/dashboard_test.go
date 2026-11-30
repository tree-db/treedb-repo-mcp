package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/telemetry"
)

func TestDashboardHTMLAndAPIs(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Demo\n"), 0o644)

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:    "org/alpha",
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		AllowRepoAdmin: true,
		RepoIdleTTL:    "14d",
		Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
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

	if _, err := md.ControlStore().RecordTurn(context.Background(), telemetry.TurnInput{
		AgentID:   "agy-test",
		SessionID: "sess-1",
		Repo:      "org/alpha",
		Status:    "working",
		Summary:   "Dashboard test turn",
	}); err != nil {
		t.Fatal(err)
	}

	h := New(md)

	// GET /dashboard returns HTML
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "TreeDB Multi-Repo MCP") {
		t.Fatalf("GET /dashboard code=%d", rec.Code)
	}

	// GET /api/dashboard returns JSON with repos and turns
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard code=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/dashboard: %v", err)
	}
	if payload["default_repo"] != "org/alpha" {
		t.Fatalf("unexpected default_repo: %v", payload["default_repo"])
	}

	// GET /api/turns
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?repo=org/alpha", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Dashboard test turn") {
		t.Fatalf("GET /api/turns code=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET /api/events with zero_hits filter and secret redaction
	_ = md.ControlStore().RecordEvent(telemetry.EventInput{
		Tool:         "search_code",
		Repo:         "org/alpha",
		QueryPreview: "nonexistent symbol",
		ZeroHits:     true,
		LatencyMs:    12,
	})
	_ = md.ControlStore().RecordEvent(telemetry.EventInput{
		Tool:         "search_code",
		Repo:         "org/alpha",
		QueryPreview: "ghp_1234567890abcdefghij1234567890",
		Hits:         1,
		LatencyMs:    8,
	})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events?zero_hits=true", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "nonexistent symbol") {
		t.Fatalf("GET /api/events?zero_hits=true code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events", nil))
	if strings.Contains(rec.Body.String(), "ghp_1234567890") || !strings.Contains(rec.Body.String(), "[redacted]") {
		t.Fatalf("expected secret query_preview to be redacted in /api/events: %s", rec.Body.String())
	}

	// Verify Memory & Drift Explorer HTML & zero-motion CSS
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	html := rec.Body.String()
	if !strings.Contains(html, "Memory &amp; Drift Explorer") {
		t.Fatalf("expected Memory & Drift Explorer in /dashboard HTML")
	}
	if strings.Contains(html, "@keyframes") || strings.Contains(html, "transition:") {
		t.Fatalf("expected zero CSS animations/transitions in /dashboard HTML")
	}

	// Retain a global memory and test /api/memories, /api/memories/verify, /api/memories/consolidate, /api/memories/invalidate
	mv, err := md.GlobalMemory().Retain(context.Background(), memory.RetainInput{
		Namespace:          "global",
		Kind:               "decision",
		Title:              "Dashboard explorer test",
		Body:               "Verify one-click promotion and invalidation from /dashboard.",
		VerificationStatus: "unverified",
	})
	if err != nil {
		t.Fatalf("GlobalMemory.Retain: %v", err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/memories?repo=global", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), mv.ID) {
		t.Fatalf("GET /api/memories code=%d body=%s", rec.Code, rec.Body.String())
	}

	// One-click verify -> owner_confirmed
	verReq := httptest.NewRequest(http.MethodPost, "/api/memories/verify", strings.NewReader(`{"repo":"global","id":"`+mv.ID+`","verification_status":"owner_confirmed"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, verReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"owner_confirmed"`) {
		t.Fatalf("POST /api/memories/verify code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Consolidate dry_run
	consReq := httptest.NewRequest(http.MethodPost, "/api/memories/consolidate", strings.NewReader(`{"repo":"global","dry_run":true}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, consReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"dry_run":true`) {
		t.Fatalf("POST /api/memories/consolidate code=%d body=%s", rec.Code, rec.Body.String())
	}

	// One-click invalidate
	invReq := httptest.NewRequest(http.MethodPost, "/api/memories/invalidate", strings.NewReader(`{"repo":"global","id":"`+mv.ID+`","reason":"dashboard test"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, invReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"active":false`) {
		t.Fatalf("POST /api/memories/invalidate code=%d body=%s", rec.Code, rec.Body.String())
	}
}
