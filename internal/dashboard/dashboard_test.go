package dashboard

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/coord"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/store"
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

	// Verify Memory & Drift Explorer + Leases + Messages HTML & zero-motion CSS
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	html := rec.Body.String()
	for _, marker := range []string{
		"Knowledge Base",
		"Unified Activity Log",
		"Cooperative Leases &amp; Heartbeats",
		"Agent Messages &amp; Broadcasts",
		"Global Scope",
		"TreeDB Schema &amp; Index Health",
	} {
		if !strings.Contains(html, marker) {
			t.Fatalf("expected %q in /dashboard HTML", marker)
		}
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

	// Leases & Messages coordination endpoints
	coordSvc := md.ControlStore().Coord()
	if _, err := coordSvc.AcquireLease(context.Background(), coord.AcquireLeaseInput{
		Resource:   "pr:3848",
		Repo:       "org/alpha",
		AgentID:    "agent-a",
		Summary:    "Implementing feature",
		OwnedPaths: []string{"internal/a/"},
		TTLSec:     120,
	}); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/leases?status=open", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pr:3848"`) {
		t.Fatalf("GET /api/leases code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Override active lease without force -> 409 Conflict
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/leases/override", strings.NewReader(`{"resource":"pr:3848","agent_id":"owner","reason":"urgent hotfix","force":false}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when overriding active lease without force, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Override active lease with force -> 200 OK & notifies displaced holder
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/leases/override", strings.NewReader(`{"resource":"pr:3848","agent_id":"owner","reason":"urgent hotfix","force":true}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"fence_token":2`) {
		t.Fatalf("POST /api/leases/override force=true code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify agent-a received override notification via /api/messages
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/messages?agent_id=agent-a&inbox=true", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Lease overridden: pr:3848") {
		t.Fatalf("expected override notification in agent-a inbox: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Send broadcast message via POST /api/messages and ack via POST /api/messages/ack
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(`{"to_agent_id":"*","priority":"high","repo":"org/alpha","subject":"Freeze","body":"Rebase before pushing"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/messages code=%d body=%s", rec.Code, rec.Body.String())
	}
	var sent coord.MessageRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &sent); err != nil || !sent.Broadcast || sent.FromAgentID != "owner" {
		t.Fatalf("unexpected sent message: %+v err=%v", sent, err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/messages/ack", strings.NewReader(`{"agent_id":"agent-b","message_id":"`+sent.ID+`"}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), sent.ID) {
		t.Fatalf("POST /api/messages/ack code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Unified GET /api/activity
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity?repo=org/alpha", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pr:3848"`) || !strings.Contains(rec.Body.String(), "Dashboard test turn") {
		t.Fatalf("GET /api/activity code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Global repo & window scoped GET /api/dashboard
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard?repo=org/alpha&window=1h", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"active_repo":"org/alpha"`) || !strings.Contains(rec.Body.String(), `"active_window":"1h"`) {
		t.Fatalf("GET /api/dashboard?repo=org/alpha&window=1h code=%d body=%s", rec.Code, rec.Body.String())
	}

	// CSV exports for turns and events
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/events?repo=org/alpha&zero_hits=true&format=csv", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/csv") || !strings.Contains(rec.Body.String(), "nonexistent symbol") {
		t.Fatalf("GET /api/events format=csv code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/turns?repo=org/alpha&format=csv", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/csv") || !strings.Contains(rec.Body.String(), "Dashboard test turn") {
		t.Fatalf("GET /api/turns format=csv code=%d body=%s", rec.Code, rec.Body.String())
	}

	// POST /api/leases/acquire (new lease + conflict check)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/leases/acquire", strings.NewReader(`{"resource":"issue:77","repo":"org/alpha","agent_id":"owner","summary":"Triaging issue 77","ttl_sec":120}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"issue:77"`) {
		t.Fatalf("POST /api/leases/acquire code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/leases/acquire", strings.NewReader(`{"resource":"issue:77","repo":"org/alpha","agent_id":"other-agent","ttl_sec":120}`)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on conflicting lease acquire, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	// POST /api/memories/retain
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/memories/retain", strings.NewReader(`{"repo":"global","kind":"decision","title":"Dashboard retain","body":"Retained directly from dashboard UI."}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"owner_confirmed"`) {
		t.Fatalf("POST /api/memories/retain code=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET /api/schema-health reports live TreeDB collections & indexed query hits
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/schema-health", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mcp_events"`) || !strings.Contains(rec.Body.String(), `"zero_hits"`) {
		t.Fatalf("GET /api/schema-health code=%d body=%s", rec.Code, rec.Body.String())
	}
	var sh map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &sh); err != nil || int(sh["indexed_queries"].(float64)) == 0 {
		t.Fatalf("expected indexed_queries > 0 in /api/schema-health, got %s", rec.Body.String())
	}
}

func TestStandaloneDashboardHandler(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{DataDir: filepath.Join(tmp, "mem")}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	memSvc := memory.NewService(st)
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}

	if _, err := coordSvc.RecordTurn(context.Background(), coord.TurnInput{
		AgentID:   "solo-agent",
		SessionID: "s1",
		Status:    "working",
		Summary:   "Standalone turn",
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if _, err := coordSvc.AcquireLease(context.Background(), coord.AcquireLeaseInput{
		Resource: "issue:99",
		AgentID:  "solo-agent",
		TTLSec:   120,
	}); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}

	h := NewStandalone(memSvc, coordSvc)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mode":"memory-serve"`) || !strings.Contains(rec.Body.String(), `"issue:99"`) {
		t.Fatalf("standalone GET /api/dashboard code=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Standalone turn") {
		t.Fatalf("standalone GET /api/activity code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify pooled gzip encoding when Accept-Encoding: gzip is requested.
	gzReq := httptest.NewRequest(http.MethodGet, "/api/dashboard", nil)
	gzReq.Header.Set("Accept-Encoding", "gzip, deflate")
	gzRec := httptest.NewRecorder()
	h.ServeHTTP(gzRec, gzReq)
	if gzRec.Code != http.StatusOK || gzRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzipped 200 response, got code=%d enc=%q", gzRec.Code, gzRec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(gzRec.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	raw, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || !strings.Contains(string(raw), `"mode":"memory-serve"`) {
		t.Fatalf("unexpected gunzipped body: err=%v body=%s", err, string(raw))
	}

	// Verify concurrent reads + writes across all endpoints pass cleanly under -race.
	paths := []string{
		"/api/dashboard",
		"/api/activity-log",
		"/api/memories",
		"/api/agents",
		"/api/leases",
		"/api/messages",
		"/api/schema-health",
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		for _, p := range paths {
			p := p
			wg.Add(1)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodGet, p, nil)
				req.Header.Set("Accept-Encoding", "gzip")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Errorf("concurrent GET %s returned %d", p, w.Code)
				}
			}()
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = coordSvc.SendMessage(context.Background(), coord.SendMessageInput{
			FromAgentID: "owner",
			ToAgentID:   "solo-agent",
			Body:        "concurrent ping",
		})
	}()
	wg.Wait()
}
