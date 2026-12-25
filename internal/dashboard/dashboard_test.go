package dashboard

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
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

	// GET /dashboard returns unified Control Plane HTML
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "TreeDB.ai · Control Plane") {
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

	// Verify Memory & Drift Explorer + Leases + Messages + Storage assets & zero-motion CSS
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard code=%d", rec.Code)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{
		"Knowledge Base",
		"Activity Log",
		"Cooperative Leases",
		"messagesPanel",
		"storageHygieneSection",
		"schemaPanel",
	} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") {
		t.Fatalf("expected zero CSS animations/transitions in unified dashboard assets")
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

	// Override of another lease than the one there is now -> 409 Conflict that names it, also with force
	for _, expected := range []string{`"expected_lease_id":"lease-before"`, `"expected_fence_token":7`} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/leases/override", strings.NewReader(`{"resource":"pr:3848","agent_id":"owner","reason":"urgent hotfix","force":true,`+expected+`}`)))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"LEASE_CHANGED"`) || !strings.Contains(rec.Body.String(), `"agent-a"`) {
			t.Fatalf("expected 409 LEASE_CHANGED for %s, got code=%d body=%s", expected, rec.Code, rec.Body.String())
		}
	}

	// An empty expectation -> 400: it must not turn the check off
	for _, expected := range []string{`"expected_lease_id":""`, `"expected_lease_id":" "`, `"expected_lease_id":null`, `"expected_fence_token":0`, `"expected_fence_token":-1`, `"expected_fence_token":null`} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/leases/override", strings.NewReader(`{"resource":"pr:3848","agent_id":"owner","reason":"urgent hotfix","force":true,`+expected+`}`)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got code=%d body=%s", expected, rec.Code, rec.Body.String())
		}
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

func TestStorageHygiene_DashboardAndSchemaHealthEndpoints(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Hygiene Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	controlDir := filepath.Join(tmp, "control-db")
	repoDataDir := filepath.Join(tmp, "data", "alpha-db")
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:    "org/alpha",
		ControlDBDir:   controlDir,
		AllowRepoAdmin: true,
		RepoIdleTTL:    "14d",
		Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoA,
			DataDir: repoDataDir,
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

	// Inject synthetic orphaned legacy/backup dirs and > 64 dummy .tca files
	// across BOTH control-db and the mounted repo DB.
	ctrlMainDB := filepath.Join(controlDir, "db", "maindb")
	if err := os.MkdirAll(ctrlMainDB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctrlMainDB, "stale.db"), make([]byte, 3072), 0o644); err != nil {
		t.Fatal(err)
	}

	repoBakDir := filepath.Join(repoDataDir, "treedb.bak.20261202")
	if err := os.MkdirAll(repoBakDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoBakDir, "old.vlog"), make([]byte, 6144), 0o644); err != nil {
		t.Fatal(err)
	}

	segDir := filepath.Join(repoDataDir, "treedb", "column_assets", "repo_chunks", "column-assets", "assets", "segments")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantSegs := telemetry.StorageWarnColumnAssetSegmentFiles + 4
	for i := 0; i < wantSegs; i++ {
		name := filepath.Join(segDir, "seg_"+strings.Repeat("0", 3)+string(rune('a'+(i%26)))+string(rune('a'+((i/26)%26)))+".tca")
		if err := os.WriteFile(name, []byte("tca-segment"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	h := New(md)
	// Disable force-refresh burst cooldown here so this endpoint test can
	// exercise un-notified external filesystem deletion + immediate ?refresh=1.
	h.hygieneMinForceRefreshAge = 0

	verifyWarnings := func(endpoint string, warnings []telemetry.StorageWarning, hygiene *telemetry.StorageHygieneReport) {
		t.Helper()
		if hygiene == nil {
			t.Fatalf("%s: expected non-nil storage_hygiene", endpoint)
		}
		if hygiene.WarningCount != len(warnings) {
			t.Fatalf("%s: warning_count=%d != len(storage_warnings)=%d", endpoint, hygiene.WarningCount, len(warnings))
		}
		var gotCtrlOrphan, gotRepoBak, gotSegBloat bool
		for _, w := range warnings {
			switch {
			case w.Target == "control-db" && w.Kind == "orphaned_dir" && w.Path == ctrlMainDB && w.Bytes == 3072:
				gotCtrlOrphan = true
			case w.Target == "org/alpha" && w.Kind == "orphaned_dir" && w.Path == repoBakDir && w.Bytes == 6144:
				gotRepoBak = true
			case w.Target == "org/alpha" && w.Kind == "column_asset_segments" && w.Count == wantSegs:
				gotSegBloat = true
			}
		}
		if !gotCtrlOrphan || !gotRepoBak || !gotSegBloat {
			t.Fatalf("%s: missing expected warnings (ctrlOrphan=%v repoBak=%v segBloat=%v); got=%+v",
				endpoint, gotCtrlOrphan, gotRepoBak, gotSegBloat, warnings)
		}
	}

	// 1. GET /api/schema-health?refresh=1 (synchronous warm-up of hygiene cache)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/schema-health?refresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/schema-health?refresh=1 code=%d body=%s", rec.Code, rec.Body.String())
	}
	var sh telemetry.SchemaHealthReport
	if err := json.Unmarshal(rec.Body.Bytes(), &sh); err != nil {
		t.Fatalf("decode /api/schema-health: %v", err)
	}
	verifyWarnings("/api/schema-health?refresh=1", sh.StorageWarnings, sh.StorageHygiene)

	// 2. GET /api/dashboard
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard code=%d body=%s", rec.Code, rec.Body.String())
	}
	var dash struct {
		DefaultRepo     string                          `json:"default_repo"`
		StorageWarnings []telemetry.StorageWarning      `json:"storage_warnings"`
		StorageHygiene  *telemetry.StorageHygieneReport `json:"storage_hygiene"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dash); err != nil {
		t.Fatalf("decode /api/dashboard: %v", err)
	}
	if dash.DefaultRepo != "org/alpha" {
		t.Fatalf("unexpected default_repo: %q", dash.DefaultRepo)
	}
	verifyWarnings("/api/dashboard", dash.StorageWarnings, dash.StorageHygiene)
	var sawTracesDB bool
	for _, db := range dash.StorageHygiene.Databases {
		if db.Target == "traces-db" && db.DBDir != "" {
			sawTracesDB = true
			break
		}
	}
	if !sawTracesDB {
		t.Fatalf("/api/dashboard storage_hygiene missing traces-db target: %+v", dash.StorageHygiene.Databases)
	}

	// 3. TTL cache hit + ?refresh=1 invalidation check: remove ctrlMainDB,
	// verify cached /api/schema-health still reports it, then ?refresh=1 clears it.
	if err := os.RemoveAll(ctrlMainDB); err != nil {
		t.Fatal(err)
	}
	recCached := httptest.NewRecorder()
	h.ServeHTTP(recCached, httptest.NewRequest(http.MethodGet, "/api/schema-health", nil))
	var shCached telemetry.SchemaHealthReport
	if err := json.Unmarshal(recCached.Body.Bytes(), &shCached); err != nil {
		t.Fatalf("decode cached /api/schema-health: %v", err)
	}
	if len(shCached.StorageWarnings) != len(sh.StorageWarnings) {
		t.Fatalf("expected TTL cache hit to retain previous warning count %d, got %d", len(sh.StorageWarnings), len(shCached.StorageWarnings))
	}

	recFresh := httptest.NewRecorder()
	h.ServeHTTP(recFresh, httptest.NewRequest(http.MethodGet, "/api/schema-health?refresh=1", nil))
	var shFresh telemetry.SchemaHealthReport
	if err := json.Unmarshal(recFresh.Body.Bytes(), &shFresh); err != nil {
		t.Fatalf("decode refreshed /api/schema-health: %v", err)
	}
	if shFresh.StorageHygiene == nil {
		t.Fatalf("expected non-nil storage_hygiene after ?refresh=1")
	}
	var stillHasRepoBak, stillHasSegBloat bool
	for _, w := range shFresh.StorageWarnings {
		if w.Target == "control-db" && w.Path == ctrlMainDB {
			t.Fatalf("expected ?refresh=1 to clear removed orphan dir warning, still got %+v", w)
		}
		if w.Target == "org/alpha" && w.Kind == "orphaned_dir" && w.Path == repoBakDir && w.Bytes == 6144 {
			stillHasRepoBak = true
		}
		if w.Target == "org/alpha" && w.Kind == "column_asset_segments" && w.Count == wantSegs {
			stillHasSegBloat = true
		}
	}
	if !stillHasRepoBak || !stillHasSegBloat {
		t.Fatalf("expected repo warnings to remain after removing only control-db orphan (repoBak=%v segBloat=%v), got %+v",
			stillHasRepoBak, stillHasSegBloat, shFresh.StorageWarnings)
	}
}

func TestStorageHygiene_RefreshDeadlineAndRetryBackoff(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Backoff Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	controlDir := filepath.Join(tmp, "control-db")
	repoDataDir := filepath.Join(tmp, "data", "alpha-db")
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:    "org/alpha",
		ControlDBDir:   controlDir,
		AllowRepoAdmin: true,
		RepoIdleTTL:    "14d",
		Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoA,
			DataDir: repoDataDir,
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

	// Create a synthetic orphan dir so the initial good snapshot is distinguishable.
	bakDir := filepath.Join(repoDataDir, "treedb.bak.stale")
	if err := os.MkdirAll(bakDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bakDir, "old.bin"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	h := New(md)
	h.hygieneTTL = 20 * time.Millisecond
	h.hygieneRetryBackoff = 200 * time.Millisecond

	// 1. Seed a good initial cached snapshot synchronously.
	rep1 := h.cachedStorageHygiene(context.Background(), false)
	if rep1 == nil || len(rep1.Warnings) == 0 {
		t.Fatalf("initial cachedStorageHygiene expected warnings, got %+v", rep1)
	}
	if got := h.hygieneRefreshCount.Load(); got != 1 {
		t.Fatalf("expected 1 refresh after initial call, got %d", got)
	}

	// 2. Expire TTL and set an immediate scan deadline (1ns) so refresh times out.
	time.Sleep(30 * time.Millisecond)
	h.hygieneScanTimeout = time.Nanosecond

	rep2 := h.cachedStorageHygiene(context.Background(), false)
	// Must preserve the previous good snapshot rather than returning empty warnings.
	if rep2 == nil || len(rep2.Warnings) == 0 {
		t.Fatalf("expected timed-out refresh to preserve previous cached warnings, got %+v", rep2)
	}
	if got := h.hygieneRefreshCount.Load(); got != 2 {
		t.Fatalf("expected refresh count=2 after timed-out refresh, got %d", got)
	}

	// 3. Repeat requests within hygieneRetryBackoff MUST NOT re-trigger scans.
	for i := 0; i < 5; i++ {
		recBackoff := httptest.NewRecorder()
		h.ServeHTTP(recBackoff, httptest.NewRequest(http.MethodGet, "/api/schema-health", nil))
		if recBackoff.Code != http.StatusOK {
			t.Fatalf("backoff call %d returned %d", i, recBackoff.Code)
		}
	}
	if got := h.hygieneRefreshCount.Load(); got != 2 {
		t.Fatalf("expected retry backoff to prevent immediate re-scans (want count=2, got %d)", got)
	}

	// 4. After retry backoff elapses with a healthy timeout, refresh succeeds again.
	time.Sleep(220 * time.Millisecond)
	h.hygieneScanTimeout = 15 * time.Second
	if err := os.RemoveAll(bakDir); err != nil {
		t.Fatal(err)
	}
	rep3 := h.cachedStorageHygiene(context.Background(), false)
	if rep3 == nil || len(rep3.Warnings) != 0 {
		t.Fatalf("expected post-backoff refresh to clear removed orphan warning, got %+v", rep3)
	}
	if got := h.hygieneRefreshCount.Load(); got != 3 {
		t.Fatalf("expected refresh count=3 after backoff elapsed, got %d", got)
	}
}

func TestStorageHygieneTimeoutReturnsCompletedDBsWithoutBlocking(t *testing.T) {
	releaseBlocked := make(chan struct{})
	defer close(releaseBlocked)

	h := New(nil)
	h.hygieneScanTimeout = 100 * time.Millisecond
	h.hygieneRetryBackoff = 100 * time.Millisecond
	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{
			{
				target: "fast-repo",
				run: func(context.Context) telemetry.DBStorageHygiene {
					return telemetry.DBStorageHygiene{
						Target:     "fast-repo",
						TotalBytes: 123456,
					}
				},
			},
			{
				target: "blocked-syncing-repo",
				run: func(context.Context) telemetry.DBStorageHygiene {
					// Simulate an internal lock that ignores ctx cancellation.
					<-releaseBlocked
					return telemetry.DBStorageHygiene{Target: "blocked-syncing-repo"}
				},
			},
		}
	}

	start := time.Now()
	rep := h.cachedStorageHygiene(context.Background(), true)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("cachedStorageHygiene blocked for %v on non-cancelable DB, want <= 1s", elapsed)
	}
	if rep == nil || len(rep.Databases) != 2 {
		t.Fatalf("expected 2 DB entries in partial timeout report, got %+v", rep)
	}
	var sawFast, sawBlockedErr bool
	for _, db := range rep.Databases {
		switch db.Target {
		case "fast-repo":
			if db.TotalBytes == 123456 && len(db.Errors) == 0 {
				sawFast = true
			}
		case "blocked-syncing-repo":
			if len(db.Errors) > 0 {
				sawBlockedErr = true
			}
		}
	}
	if !sawFast || !sawBlockedErr {
		t.Fatalf("expected fast-repo preserved and blocked-syncing-repo marked errored, got %+v", rep.Databases)
	}
}

func TestDashboardStaleWhileRevalidateDoesNotBlockOnSlowStorageHygieneScan(t *testing.T) {
	releaseBlocked := make(chan struct{})
	defer close(releaseBlocked)

	h := New(nil)
	h.hygieneTTL = 10 * time.Millisecond
	h.hygieneScanTimeout = 5 * time.Second
	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "slow-syncing-repo",
			run: func(context.Context) telemetry.DBStorageHygiene {
				<-releaseBlocked
				return telemetry.DBStorageHygiene{Target: "slow-syncing-repo", TotalBytes: 999}
			},
		}}
	}

	// Seed an expired cache entry so stale-while-revalidate must return it
	// immediately and refresh asynchronously without blocking the caller.
	prevReport := telemetry.AggregateStorageHygiene(telemetry.DBStorageHygiene{
		Target:     "cached-repo",
		TotalBytes: 4242,
	})
	h.hygieneCache.Store(&storageHygieneCacheEntry{
		report:    prevReport,
		expiresAt: time.Now().Add(-time.Second),
	})

	start := time.Now()
	got := h.cachedStorageHygieneStaleWhileRevalidate()
	elapsed := time.Since(start)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("cachedStorageHygieneStaleWhileRevalidate blocked for %v, want < 200ms", elapsed)
	}
	if got == nil || got.TotalBytes != 4242 {
		t.Fatalf("expected stale cached report (TotalBytes=4242), got %+v", got)
	}
}

func TestDashboardCorpusStatsOCRRuntimeAndLoopbackMountGuard(t *testing.T) {
	tmp := t.TempDir()
	corpusDir := filepath.Join(tmp, "papers")
	if err := os.MkdirAll(corpusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "note.md"), []byte("# Paper Notes\nSee RFC 9110 and arXiv:1706.03762.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	localDir1 := filepath.Join(tmp, "local-docs-v4")
	if err := os.MkdirAll(localDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir1, "guide.md"), []byte("# Guide\nHello.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	localDir2 := filepath.Join(tmp, "local-docs-v6")
	if err := os.MkdirAll(localDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir2, "spec.md"), []byte("# Spec\nWorld.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	yes := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:    "local/papers",
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		AllowRepoAdmin: true,
		RepoIdleTTL:    "14d",
		Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "local/papers",
			Path:    corpusDir,
			DataDir: filepath.Join(tmp, "data", "papers-db"),
			Pinned:  true,
			RepoSettings: config.RepoSettings{
				SourceKind:    config.SourceKindCorpus,
				IndexPDFs:     &yes,
				IndexRichDocs: &yes,
				PDFOCR:        "auto",
			},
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

	// Seed a doc_outline with 2 captions and 2 doc_edges into the corpus store,
	// then sync so the daemon storage generation updates cleanly.
	mr, err := md.GetRepo("local/papers")
	if err != nil {
		t.Fatal(err)
	}
	st := mr.Daemon.Store()
	if st.DocOutlines == nil || st.DocEdges == nil {
		t.Fatalf("expected DocOutlines and DocEdges collections initialized")
	}
	outlineDoc := []byte(`{"path":"paper.pdf","title":"Demo Paper","captions":[{"kind":"figure","label":"Figure 1","page":1,"text":"Figure 1: Arch"},{"kind":"table","label":"Table 1","page":2,"text":"Table 1: Perf"}]}`)
	if _, err := doccodec.UpsertJSON(st.DocOutlines, []byte(store.EncodeParentID("paper.pdf")), outlineDoc); err != nil {
		t.Fatalf("seed DocOutlines: %v", err)
	}
	edge1 := []byte(`{"chunk_parent":"paper.pdf","source_path":"paper.pdf","target_key":"rfc:9110","kind":"cites_rfc"}`)
	edge2 := []byte(`{"chunk_parent":"paper.pdf","source_path":"paper.pdf","target_key":"arxiv:1706.03762","kind":"cites_arxiv"}`)
	if _, err := doccodec.InsertBatchJSON(st.DocEdges, [][]byte{[]byte("e1"), []byte("e2")}, [][]byte{edge1, edge2}); err != nil {
		t.Fatalf("seed DocEdges: %v", err)
	}
	if _, err := mr.Daemon.TriggerSync(context.Background(), true, false, false); err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}

	h := New(md)

	// 1. GET /dashboard serves unified app with Mount Local Folder & OCR runtime telemetry markers.
	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET /dashboard code=%d", recHTML.Code)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, needle := range []string{"Mount Local Folder", "ocr_runtime", "doc_outlines_count"} {
		if !strings.Contains(assets, needle) {
			t.Fatalf("unified dashboard assets missing %q", needle)
		}
	}

	// 2. GET /api/dashboard exposes ocr_runtime and corpus telemetry fields.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard code=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		OCRRuntime struct {
			State           string `json:"state"`
			ServerMode      string `json:"server_mode"`
			OCREnabledRepos int    `json:"ocr_enabled_repos"`
		} `json:"ocr_runtime"`
		Repos []daemon.RepoSummary `json:"repos"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /api/dashboard: %v", err)
	}
	if payload.OCRRuntime.State != "sleeping" || payload.OCRRuntime.ServerMode != "chat" || payload.OCRRuntime.OCREnabledRepos != 1 {
		t.Fatalf("unexpected ocr_runtime: %+v", payload.OCRRuntime)
	}
	if len(payload.Repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(payload.Repos))
	}
	gotRepo := payload.Repos[0]
	if gotRepo.SourceKind != config.SourceKindCorpus || !gotRepo.IndexPDFs || !gotRepo.IndexRichDocs || gotRepo.PDFOCRMode != "auto" {
		t.Fatalf("unexpected corpus flags in RepoSummary: %+v", gotRepo)
	}
	if gotRepo.DocOutlinesCount < 1 || gotRepo.CaptionAnchorsCount != 2 || gotRepo.DocEdgesCount < 2 {
		t.Fatalf("unexpected corpus counts in RepoSummary: outlines=%d captions=%d edges=%d",
			gotRepo.DocOutlinesCount, gotRepo.CaptionAnchorsCount, gotRepo.DocEdgesCount)
	}

	// 3. POST /api/repos with path from non-loopback RemoteAddr MUST return 403 even with spoofed headers.
	bodyBytes, _ := json.Marshal(map[string]any{
		"path":            localDir1,
		"name":            "local/v4",
		"source_kind":     "corpus",
		"index_pdfs":      true,
		"index_rich_docs": true,
		"pdf_ocr":         "auto",
	})
	reqRemote := httptest.NewRequest(http.MethodPost, "/api/repos", strings.NewReader(string(bodyBytes)))
	reqRemote.RemoteAddr = "192.168.1.50:54321"
	reqRemote.Host = "127.0.0.1:7337"
	reqRemote.Header.Set("X-Forwarded-For", "127.0.0.1")
	recRemote := httptest.NewRecorder()
	h.ServeHTTP(recRemote, reqRemote)
	if recRemote.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback path mount, got %d body=%s", recRemote.Code, recRemote.Body.String())
	}

	// 4. POST /api/repos with path from loopback IPv4 (127.0.0.1) succeeds.
	reqLoopV4 := httptest.NewRequest(http.MethodPost, "/api/repos", strings.NewReader(string(bodyBytes)))
	reqLoopV4.RemoteAddr = "127.0.0.1:54321"
	recLoopV4 := httptest.NewRecorder()
	h.ServeHTTP(recLoopV4, reqLoopV4)
	if recLoopV4.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback IPv4 path mount, got %d body=%s", recLoopV4.Code, recLoopV4.Body.String())
	}

	// 5. POST /api/repos with path from loopback IPv6 ([::1]) succeeds.
	bodyBytesV6, _ := json.Marshal(map[string]any{
		"path":            localDir2,
		"name":            "local/v6",
		"source_kind":     "corpus",
		"index_pdfs":      true,
		"index_rich_docs": true,
		"pdf_ocr":         "auto",
	})
	reqLoopV6 := httptest.NewRequest(http.MethodPost, "/api/repos", strings.NewReader(string(bodyBytesV6)))
	reqLoopV6.RemoteAddr = "[::1]:54321"
	recLoopV6 := httptest.NewRecorder()
	h.ServeHTTP(recLoopV6, reqLoopV6)
	if recLoopV6.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback IPv6 path mount, got %d body=%s", recLoopV6.Code, recLoopV6.Body.String())
	}

	// 6. POST /api/repos with pdf_ocr_cmd is blocked even from loopback.
	cmdBody, _ := json.Marshal(map[string]any{
		"path":        localDir1,
		"name":        "local/bad-ocr",
		"pdf_ocr":     "cmd",
		"pdf_ocr_cmd": "/bin/echo pwn",
	})
	reqOCRCmd := httptest.NewRequest(http.MethodPost, "/api/repos", strings.NewReader(string(cmdBody)))
	reqOCRCmd.RemoteAddr = "127.0.0.1:54321"
	recOCRCmd := httptest.NewRecorder()
	h.ServeHTTP(recOCRCmd, reqOCRCmd)
	if recOCRCmd.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for pdf_ocr_cmd over HTTP, got %d body=%s", recOCRCmd.Code, recOCRCmd.Body.String())
	}

	// 7. Non-loopback GitHub repo mount (no path) is NOT blocked by the 403 loopback guard.
	ghReq := httptest.NewRequest(http.MethodPost, "/api/repos", strings.NewReader(`{"github_repo":"invalid-slug-no-slash"}`))
	ghReq.RemoteAddr = "192.168.1.50:54321"
	ghRec := httptest.NewRecorder()
	h.ServeHTTP(ghRec, ghReq)
	if ghRec.Code == http.StatusForbidden {
		t.Fatalf("expected GitHub repo registration not to hit 403 loopback guard, got 403 body=%s", ghRec.Body.String())
	}
}

func TestDashboard_TraceAPIsAndDisabledFallback(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		DataDir:       filepath.Join(tmp, "mem-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	defer coordSvc.Close()

	h := NewStandalone(memory.NewService(st), coordSvc)

	// 1. Disabled-store graceful fallback: 200 OK with enabled=false (never 500).
	for _, path := range []string{"/api/traces", "/api/traces/rollups", "/api/traces/nonexistent"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("disabled %s: expected 200, got %d body=%s", path, rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("disabled %s: invalid JSON: %v", path, err)
		}
		if enabled, ok := payload["enabled"].(bool); !ok || enabled {
			t.Fatalf("disabled %s: expected enabled=false, got %+v", path, payload)
		}
	}

	// 2. Method not allowed (405) on non-GET.
	for _, path := range []string{"/api/traces", "/api/traces/rollups", "/api/traces/tr-1"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s: expected 405, got %d", path, rec.Code)
		}
	}

	// 3. Attach live TraceStore and seed spans.
	ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	h.SetTraceStore(ts)

	now := time.Now().UTC()
	if _, err := ts.WriteSpans(context.Background(), []traces.SpanRecord{
		{
			TraceID:         "tr-dash-1",
			SpanID:          "sp-root",
			SessionID:       "sess-dash-1",
			AgentID:         "agy-dash",
			Client:          "agy",
			Repo:            "snissn/treedb-repo-mcp",
			OpName:          "agent.turn",
			Model:           "claude-sonnet-4-6",
			Status:          "ok",
			StartNs:         now.Add(-2 * time.Minute).UnixNano(),
			DurationMs:      150,
			InputTokens:     800,
			OutputTokens:    200,
			CacheReadTokens: 400,
			CostUSD:         0.012,
			InputText:       "hello prompt",
			OutputText:      "hello response",
		},
		{
			TraceID:      "tr-dash-1",
			SpanID:       "sp-child",
			ParentSpanID: "sp-root",
			SessionID:    "sess-dash-1",
			AgentID:      "agy-dash",
			Client:       "agy",
			Repo:         "snissn/treedb-repo-mcp",
			OpName:       "tool.call",
			ToolName:     "search_code",
			Status:       "error",
			ErrorType:    "timeout",
			ErrorMessage: "timed out",
			StartNs:      now.Add(-90 * time.Second).UnixNano(),
			DurationMs:   300,
		},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// 4. Malformed query params return 400 Bad Request.
	for _, bad := range []string{
		"/api/traces?since=not-a-time",
		"/api/traces?until=bad",
		"/api/traces?limit=abc",
		"/api/traces?limit=0",
		"/api/traces?offset=-1",
		"/api/traces/rollups?window=999y",
		"/api/traces/rollups?since=bad",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s: expected 400, got %d body=%s", bad, rec.Code, rec.Body.String())
		}
	}

	// 5. Exact route precedence: /api/traces/rollups returns rollups (not trace_id="rollups" 404).
	rollRec := httptest.NewRecorder()
	h.ServeHTTP(rollRec, httptest.NewRequest(http.MethodGet, "/api/traces/rollups?window=24h", nil))
	if rollRec.Code != http.StatusOK {
		t.Fatalf("GET /api/traces/rollups: expected 200, got %d body=%s", rollRec.Code, rollRec.Body.String())
	}
	var rollResp struct {
		Enabled     bool                `json:"enabled"`
		TotalSpans  int                 `json:"total_spans"`
		TotalTraces int                 `json:"total_traces"`
		TopErrors   []traces.ErrorGroup `json:"top_errors"`
		Samples     *int                `json:"latency_samples"`
	}
	if err := json.Unmarshal(rollRec.Body.Bytes(), &rollResp); err != nil {
		t.Fatalf("decode rollups: %v", err)
	}
	if !rollResp.Enabled || rollResp.TotalSpans != 2 || rollResp.TotalTraces != 1 || len(rollResp.TopErrors) != 1 {
		t.Fatalf("unexpected rollups response: %+v", rollResp)
	}
	if rollResp.Samples == nil || *rollResp.Samples != 2 {
		t.Fatalf("latency_samples missing or wrong: %s", rollRec.Body.String())
	}
	if eg := rollResp.TopErrors[0]; eg.Fingerprint == "" || len(eg.ErrorTypes) != 1 || eg.ErrorTypes[0] != "timeout" {
		t.Fatalf("top_errors lacks fingerprint or error_types: %s", rollRec.Body.String())
	}

	// 6. GET /api/traces returns the seeded trace.
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/api/traces?agent_id=agy-dash&limit=10", nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/traces: expected 200, got %d body=%s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Enabled bool                  `json:"enabled"`
		Traces  []traces.TraceSummary `json:"traces"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if !listResp.Enabled || len(listResp.Traces) != 1 || listResp.Traces[0].TraceID != "tr-dash-1" {
		t.Fatalf("unexpected list response: %+v", listResp)
	}

	// 7. GET /api/traces/{trace_id} returns nested tree; unknown ID returns 404.
	treeRec := httptest.NewRecorder()
	h.ServeHTTP(treeRec, httptest.NewRequest(http.MethodGet, "/api/traces/tr-dash-1", nil))
	if treeRec.Code != http.StatusOK {
		t.Fatalf("GET /api/traces/tr-dash-1: expected 200, got %d body=%s", treeRec.Code, treeRec.Body.String())
	}
	var treeResp struct {
		Enabled bool               `json:"enabled"`
		TraceID string             `json:"trace_id"`
		Roots   []*traces.SpanNode `json:"roots"`
	}
	if err := json.Unmarshal(treeRec.Body.Bytes(), &treeResp); err != nil {
		t.Fatalf("decode tree: %v", err)
	}
	if !treeResp.Enabled || treeResp.TraceID != "tr-dash-1" || len(treeResp.Roots) != 1 || len(treeResp.Roots[0].Children) != 1 {
		t.Fatalf("unexpected tree response: %+v", treeResp)
	}

	nfRec := httptest.NewRecorder()
	h.ServeHTTP(nfRec, httptest.NewRequest(http.MethodGet, "/api/traces/does-not-exist", nil))
	if nfRec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/traces/does-not-exist: expected 404, got %d", nfRec.Code)
	}

	// 8. POST /api/agents/heartbeat with identity fields -> GET /api/agents.
	hbPayload, _ := json.Marshal(map[string]any{
		"agent_id":              "agy-identity-test",
		"session_id":            "sess-ident-99",
		"repo":                  "snissn/gomap",
		"active_repo":           "snissn/treedb-repo-mcp",
		"display_name":          "Stage 0 Trace Explorer",
		"latest_prompt_preview": "Check API token sk-abcdef1234567890abcdef1234567890",
		"resume_command":        "agy --resume sess-ident-99",
		"status":                "working",
	})
	hbRec := httptest.NewRecorder()
	h.ServeHTTP(hbRec, httptest.NewRequest(http.MethodPost, "/api/agents/heartbeat", strings.NewReader(string(hbPayload))))
	if hbRec.Code != http.StatusOK {
		t.Fatalf("POST /api/agents/heartbeat: expected 200, got %d body=%s", hbRec.Code, hbRec.Body.String())
	}
	agRec := httptest.NewRecorder()
	h.ServeHTTP(agRec, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	if agRec.Code != http.StatusOK {
		t.Fatalf("GET /api/agents: expected 200, got %d", agRec.Code)
	}
	var agPayload struct {
		Agents []coord.AgentSummary `json:"agents"`
	}
	if err := json.Unmarshal(agRec.Body.Bytes(), &agPayload); err != nil {
		t.Fatalf("decode /api/agents: %v", err)
	}
	if len(agPayload.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %+v", agPayload.Agents)
	}
	gotAg := agPayload.Agents[0]
	if gotAg.DisplayName != "Stage 0 Trace Explorer" ||
		gotAg.ActiveRepo != "snissn/treedb-repo-mcp" ||
		gotAg.ResumeCommand != "agy --resume sess-ident-99" ||
		strings.Contains(gotAg.LatestPromptPreview, "sk-abcdef1234567890abcdef1234567890") {
		t.Fatalf("unexpected identity fields in /api/agents: %+v", gotAg)
	}

	// 9. Unified dashboard assets contain Trace Explorer & Active Agents identity markers.
	htmlRec := httptest.NewRecorder()
	h.ServeHTTP(htmlRec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if htmlRec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard code=%d", htmlRec.Code)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{
		"Trace Explorer",
		"trace_id",
		"span_id",
		"session_id",
		"display_name",
		"latest_prompt_preview",
		"active_repo",
		"resume_command",
	} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
}

func TestDashboardTraceExplorerAndAgentsNoInlineOnclickXSS(t *testing.T) {
	h := NewStandalone(nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard: expected 200, got %d", rec.Code)
	}
	assets := readAllEmbeddedAppAssets(t)

	// Ensure zero inline onclick= handlers exist anywhere across internal/dashboard/app/**.
	if strings.Contains(assets, "onclick=") {
		t.Fatalf("XSS regression: found inline onclick= handler in unified dashboard assets")
	}

	// Names and texts come from agents. They are added as text, never as HTML.
	for _, forbidden := range []string{"dangerouslySetInnerHTML", ".innerHTML", ".outerHTML", "insertAdjacentHTML", "document.write"} {
		if strings.Contains(assets, forbidden) {
			t.Fatalf("XSS regression: found %q in unified dashboard assets", forbidden)
		}
	}
}

func TestDashboardEmbeddingTelemetryAndActivityLog(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repoA")
	_ = os.MkdirAll(repoDir, 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644)

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/alpha",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoDir,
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

	h := New(md)

	// 1. Idle state: /api/dashboard returns empty non-nil embedding_telemetry arrays.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard (idle) code=%d body=%s", rec.Code, rec.Body.String())
	}
	var dashResp struct {
		EmbeddingTelemetry daemon.EmbedTelemetrySnapshot `json:"embedding_telemetry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dashResp); err != nil {
		t.Fatalf("unmarshal idle dashboard: %v", err)
	}
	if len(dashResp.EmbeddingTelemetry.Active) != 0 || len(dashResp.EmbeddingTelemetry.Samples) != 0 || len(dashResp.EmbeddingTelemetry.Recent) != 0 {
		t.Fatalf("expected empty idle embedding_telemetry, got %+v", dashResp.EmbeddingTelemetry)
	}

	// 2. Active state: start + progress reflected on /api/dashboard.
	md.RecordEmbedBackfillStart("org/alpha", "code")
	md.RecordEmbedBackfillProgressWithVRAM("org/alpha", "code", 64, 128, 1150, 24576)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard (active) code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dashResp); err != nil {
		t.Fatalf("unmarshal active dashboard: %v", err)
	}
	if len(dashResp.EmbeddingTelemetry.Active) != 1 || dashResp.EmbeddingTelemetry.Active[0].Repo != "org/alpha" || dashResp.EmbeddingTelemetry.Active[0].ChunksDone != 64 {
		t.Fatalf("expected active backfill on /api/dashboard, got %+v", dashResp.EmbeddingTelemetry.Active)
	}
	if len(dashResp.EmbeddingTelemetry.Samples) != 1 || dashResp.EmbeddingTelemetry.Samples[0].VRAMUsedMB != 1150 {
		t.Fatalf("expected throughput sample on /api/dashboard, got %+v", dashResp.EmbeddingTelemetry.Samples)
	}

	// 3. Complete state: moves to recent runs + emits Activity Log embed milestones.
	md.RecordEmbedBackfillComplete("org/alpha", "code", 128, nil)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard (complete) code=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dashResp); err != nil {
		t.Fatalf("unmarshal complete dashboard: %v", err)
	}
	if len(dashResp.EmbeddingTelemetry.Active) != 0 || len(dashResp.EmbeddingTelemetry.Recent) != 1 || dashResp.EmbeddingTelemetry.Recent[0].Chunks != 128 {
		t.Fatalf("expected completed run in recent, got %+v", dashResp.EmbeddingTelemetry)
	}

	// 4. Activity Log includes embed_backfill_start + embed_backfill_complete under type=embed.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity-log?repo=org/alpha&type=embed", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/activity-log?type=embed code=%d body=%s", rec.Code, rec.Body.String())
	}
	var actResp struct {
		Entries []ActivityLogEntry `json:"entries"`
		Counts  map[string]int     `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &actResp); err != nil {
		t.Fatalf("unmarshal activity-log: %v", err)
	}
	if actResp.Counts["embed"] != 2 || len(actResp.Entries) != 2 {
		t.Fatalf("expected 2 embed activity log entries, got counts=%+v entries=%+v", actResp.Counts, actResp.Entries)
	}

	// 5. Unified dashboard markers & zero CSS motion & zero inline onclick in embed renderer.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard code=%d", rec.Code)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{"embedTelemetrySection", "embedding_telemetry", "http://www.w3.org/2000/svg"} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") {
		t.Fatalf("expected zero CSS motion in unified dashboard assets")
	}
}

func TestDashboardBrandAssetsAndThemeSwitcher(t *testing.T) {
	h := NewStandalone(nil, nil)

	svgRoutes := []string{
		"/favicon.svg",
		"/dashboard/logo-light.svg",
		"/dashboard/logo-dark.svg",
	}
	for _, route := range svgRoutes {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d, want 200", route, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "image/svg+xml") {
			t.Fatalf("GET %s: Content-Type=%q, want image/svg+xml", route, ct)
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=3600") {
			t.Fatalf("GET %s: Cache-Control=%q, want public, max-age=3600", route, cc)
		}
		if !strings.Contains(rec.Body.String(), "<svg") {
			t.Fatalf("GET %s: expected SVG body", route)
		}
	}

	fontRoutes := []string{
		"/dashboard/fonts/SourceSansPro-Regular.otf",
		"/dashboard/fonts/SourceSansPro-Semibold.otf",
		"/dashboard/fonts/SourceSansPro-Bold.otf",
	}
	for _, route := range fontRoutes {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d, want 200", route, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "font/otf") {
			t.Fatalf("GET %s: Content-Type=%q, want font/otf", route, ct)
		}
		if rec.Body.Len() < 1024 {
			t.Fatalf("GET %s: unexpectedly small font payload (%d bytes)", route, rec.Body.Len())
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard: status=%d, want 200", rec.Code)
	}
	html := rec.Body.String()
	for _, marker := range []string{
		`<link rel="icon" type="image/svg+xml" href="/favicon.svg">`,
		`/dashboard/site/fonts.css`,
		`/dashboard/site/theme.css`,
		`treedb-theme`,
		`TreeDB.ai home`,
	} {
		if !strings.Contains(html, marker) {
			t.Fatalf("expected %q in /dashboard HTML", marker)
		}
	}
	if strings.Contains(html, "onclick=") {
		t.Fatalf("expected zero inline onclick= in /dashboard HTML")
	}
	assets := readAllEmbeddedAppAssets(t)
	if !strings.Contains(assets, "themeToggle") {
		t.Fatalf("expected themeToggle control in unified dashboard assets")
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") || strings.Contains(assets, "-webkit-line-clamp") {
		t.Fatalf("expected zero CSS motion and no -webkit-line-clamp in unified dashboard assets")
	}
}

func TestComputeWaitlistDashboardCancelAndMarkup(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{DataDir: filepath.Join(tmp, "mem")}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatalf("coord.OpenOnManager: %v", err)
	}

	ctx := context.Background()
	allowExcl := true
	if _, err := coordSvc.RegisterComputeHost(ctx, coord.RegisterComputeHostInput{
		HostID:         "host-test",
		Kind:           "lan",
		SSHTarget:      "user@host-test",
		Cores:          8,
		MemTotalGB:     32,
		MaxSlots:       1,
		AllowExclusive: &allowExcl,
		Status:         "active",
	}); err != nil {
		t.Fatalf("RegisterComputeHost: %v", err)
	}

	// Consume the single slot so the next waiter gets queued.
	acq1, err := coordSvc.AcquireComputeLease(ctx, coord.ComputeAcquireInput{
		HostID:   "host-test",
		AgentID:  "agy-holder",
		Workload: "go-test-race",
		Slots:    1,
		TTLSec:   300,
	})
	if err != nil || !acq1.Acquired {
		t.Fatalf("AcquireComputeLease holder: acquired=%v err=%v", acq1.Acquired, err)
	}

	acq2, err := coordSvc.AcquireComputeLease(ctx, coord.ComputeAcquireInput{
		HostID:     "host-test",
		AgentID:    "agy-waiter",
		Workload:   "go-test-race",
		Repo:       "snissn/treedb-repo-mcp",
		TaskRef:    "#382",
		Slots:      1,
		WaitIfBusy: true,
		TTLSec:     300,
	})
	if err != nil || !acq2.Queued || acq2.Waiter == nil || acq2.Waiter.WaiterID == "" {
		t.Fatalf("AcquireComputeLease waiter: queued=%v waiter=%+v err=%v", acq2.Queued, acq2.Waiter, err)
	}
	waiterID := acq2.Waiter.WaiterID

	h := NewStandalone(nil, coordSvc)

	// Confirm GET /api/compute exposes the queued waiter.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/compute", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/compute: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var snap coord.ComputePoolSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode /api/compute: %v", err)
	}
	if snap.WaitlistCount != 1 || len(snap.Waitlist) != 1 || snap.Waitlist[0].WaiterID != waiterID {
		t.Fatalf("expected 1 queued waiter %q, got count=%d list=%+v", waiterID, snap.WaitlistCount, snap.Waitlist)
	}

	// GET on cancel endpoint -> 405 Method Not Allowed.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/compute/waitlist/cancel", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/compute/waitlist/cancel: status=%d, want 405", rec.Code)
	}

	// POST with empty object -> 400 Bad Request.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/compute/waitlist/cancel", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST {} /api/compute/waitlist/cancel: status=%d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// POST with invalid JSON -> 400 Bad Request.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/compute/waitlist/cancel", strings.NewReader(`{invalid`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST invalid JSON /api/compute/waitlist/cancel: status=%d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}

	// POST with unknown waiter_id -> 404 Not Found.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/compute/waitlist/cancel", strings.NewReader(`{"waiter_id":"cwait_does_not_exist"}`)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST unknown waiter_id /api/compute/waitlist/cancel: status=%d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}

	// POST with valid waiter_id -> 200 OK and removes from GET /api/compute.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/compute/waitlist/cancel", strings.NewReader(`{"waiter_id":"`+waiterID+`"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST valid waiter_id /api/compute/waitlist/cancel: status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var cancelRes coord.ComputeLeaseResult
	if err := json.Unmarshal(rec.Body.Bytes(), &cancelRes); err != nil {
		t.Fatalf("decode cancel response: %v", err)
	}
	if !cancelRes.Cancelled || len(cancelRes.CancelledIDs) != 1 || cancelRes.CancelledIDs[0] != waiterID {
		t.Fatalf("unexpected cancel response: %+v", cancelRes)
	}

	// GET /api/compute should now show 0 waiters.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/compute", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/compute after cancel: status=%d body=%s", rec.Code, rec.Body.String())
	}
	snap = coord.ComputePoolSnapshot{}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode /api/compute after cancel: %v", err)
	}
	if snap.WaitlistCount != 0 || len(snap.Waitlist) != 0 {
		t.Fatalf("expected 0 waiters after cancel, got count=%d list=%+v", snap.WaitlistCount, snap.Waitlist)
	}

	// Verify session_id propagation on POST /api/compute/waitlist/cancel:
	// scoped bulk cancellation and cross-session explicit waiter_id conflict.
	qSessA, err := coordSvc.AcquireComputeLease(ctx, coord.ComputeAcquireInput{
		HostID:     "host-test",
		AgentID:    "agy-shared-dash",
		SessionID:  "sess-dash-a-11111111",
		Workload:   "go-test-race",
		Slots:      1,
		WaitIfBusy: true,
		TTLSec:     300,
	})
	if err != nil || !qSessA.Queued || qSessA.Waiter == nil {
		t.Fatalf("AcquireComputeLease sessA: queued=%v err=%v", qSessA.Queued, err)
	}
	qSessB, err := coordSvc.AcquireComputeLease(ctx, coord.ComputeAcquireInput{
		HostID:     "host-test",
		AgentID:    "agy-shared-dash",
		SessionID:  "sess-dash-b-22222222",
		Workload:   "go-test-race",
		Slots:      1,
		WaitIfBusy: true,
		TTLSec:     300,
	})
	if err != nil || !qSessB.Queued || qSessB.Waiter == nil {
		t.Fatalf("AcquireComputeLease sessB: queued=%v err=%v", qSessB.Queued, err)
	}

	// Cross-session explicit waiter_id cancel -> 400 NOT_WAITER_OWNER, both waiters remain.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/compute/waitlist/cancel",
		strings.NewReader(`{"waiter_id":"`+qSessA.Waiter.WaiterID+`","agent_id":"agy-shared-dash","session_id":"sess-dash-b-22222222"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "NOT_WAITER_OWNER") {
		t.Fatalf("cross-session explicit cancel: status=%d body=%s, want 400 NOT_WAITER_OWNER", rec.Code, rec.Body.String())
	}

	// Scoped bulk cancel for session A -> removes ONLY session A, leaves session B.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/compute/waitlist/cancel",
		strings.NewReader(`{"agent_id":"agy-shared-dash","session_id":"sess-dash-a-11111111"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped bulk cancel sessA: status=%d body=%s", rec.Code, rec.Body.String())
	}
	cancelRes = coord.ComputeLeaseResult{}
	if err := json.Unmarshal(rec.Body.Bytes(), &cancelRes); err != nil {
		t.Fatalf("decode scoped cancel response: %v", err)
	}
	if !cancelRes.Cancelled || len(cancelRes.CancelledIDs) != 1 || cancelRes.CancelledIDs[0] != qSessA.Waiter.WaiterID {
		t.Fatalf("expected only sessA waiter %s cancelled, got %+v", qSessA.Waiter.WaiterID, cancelRes)
	}
	snapAfterDash, err := coordSvc.ComputePoolSnapshot(ctx)
	if err != nil || snapAfterDash.WaitlistCount != 1 || snapAfterDash.Waitlist[0].WaiterID != qSessB.Waiter.WaiterID {
		t.Fatalf("expected only sessB waiter %s remaining, got err=%v list=%+v", qSessB.Waiter.WaiterID, err, snapAfterDash.Waitlist)
	}

	// Clean up session B via scoped bulk cancel.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/compute/waitlist/cancel",
		strings.NewReader(`{"agent_id":"agy-shared-dash","session_id":"sess-dash-b-22222222"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped bulk cancel sessB: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verify unified dashboard assets include waitlist UI + pending_ack markers and zero motion.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard: status=%d, want 200", rec.Code)
	}
	assets := readAllEmbeddedAppAssets(t)
	for _, marker := range []string{
		`computePanel`,
		`leasesPanel`,
		`/api/compute/waitlist/cancel`,
		`pending_ack`,
	} {
		if !strings.Contains(assets, marker) {
			t.Fatalf("expected %q in unified dashboard assets", marker)
		}
	}
	if strings.Contains(assets, "@keyframes") || strings.Contains(assets, "transition:") || strings.Contains(assets, "-webkit-line-clamp") {
		t.Fatalf("expected zero CSS motion and no -webkit-line-clamp in unified dashboard assets")
	}
}

func TestSchemaHealth_StaleWhileRevalidateAndForceRefresh(t *testing.T) {
	h := New(nil)
	h.hygieneTTL = 50 * time.Millisecond
	h.hygieneScanTimeout = 2 * time.Second
	h.hygieneMinForceRefreshAge = 0

	bgDone := make(chan struct{})
	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "slow-bg-repo",
			run: func(context.Context) telemetry.DBStorageHygiene {
				time.Sleep(300 * time.Millisecond)
				select {
				case <-bgDone:
				default:
					close(bgDone)
				}
				return telemetry.DBStorageHygiene{Target: "slow-bg-repo", TotalBytes: 4242}
			},
		}}
	}

	// Seed an expired hygiene cache entry.
	staleReport := telemetry.AggregateStorageHygiene(telemetry.DBStorageHygiene{
		Target:     "stale-cached-repo",
		TotalBytes: 1234,
	})
	h.hygieneCache.Store(&storageHygieneCacheEntry{
		report:    staleReport,
		expiresAt: time.Now().Add(-time.Second),
	})

	// 1. GET /api/schema-health without ?refresh=1 must return immediately (< 200ms)
	// with the stale cached snapshot while refreshing in the background.
	start := time.Now()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/schema-health", nil))
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/schema-health code=%d body=%s", rec.Code, rec.Body.String())
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("GET /api/schema-health blocked for %v on expired hygiene cache, want < 200ms", elapsed)
	}
	var sh telemetry.SchemaHealthReport
	if err := json.Unmarshal(rec.Body.Bytes(), &sh); err != nil {
		t.Fatalf("decode /api/schema-health: %v", err)
	}
	if sh.StorageHygiene == nil || len(sh.StorageHygiene.Databases) != 1 || sh.StorageHygiene.Databases[0].Target != "stale-cached-repo" {
		t.Fatalf("expected stale cached hygiene report immediately, got %+v", sh.StorageHygiene)
	}

	// Wait for background SWR refresh to finish cleanly.
	select {
	case <-bgDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background hygiene refresh")
	}
	deadline := time.Now().Add(time.Second)
	for h.hygieneAsyncRefreshing.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// 2. GET /api/schema-health?refresh=1 must still run synchronously.
	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "forced-sync-repo",
			run: func(context.Context) telemetry.DBStorageHygiene {
				time.Sleep(80 * time.Millisecond)
				return telemetry.DBStorageHygiene{Target: "forced-sync-repo", TotalBytes: 7777}
			},
		}}
	}
	startFresh := time.Now()
	recFresh := httptest.NewRecorder()
	h.ServeHTTP(recFresh, httptest.NewRequest(http.MethodGet, "/api/schema-health?refresh=1", nil))
	elapsedFresh := time.Since(startFresh)
	if recFresh.Code != http.StatusOK {
		t.Fatalf("GET /api/schema-health?refresh=1 code=%d body=%s", recFresh.Code, recFresh.Body.String())
	}
	if elapsedFresh < 60*time.Millisecond {
		t.Fatalf("GET /api/schema-health?refresh=1 returned in %v, expected synchronous scan >= 60ms", elapsedFresh)
	}
	var shFresh telemetry.SchemaHealthReport
	if err := json.Unmarshal(recFresh.Body.Bytes(), &shFresh); err != nil {
		t.Fatalf("decode /api/schema-health?refresh=1: %v", err)
	}
	if shFresh.StorageHygiene == nil || len(shFresh.StorageHygiene.Databases) != 1 || shFresh.StorageHygiene.Databases[0].Target != "forced-sync-repo" {
		t.Fatalf("expected forced synchronous hygiene report, got %+v", shFresh.StorageHygiene)
	}
}

func TestSlowHTTPLogging(t *testing.T) {
	var mu sync.Mutex
	var logs []string
	capture := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	resetLogs := func() {
		mu.Lock()
		logs = nil
		mu.Unlock()
	}
	getLogs := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(logs))
		copy(out, logs)
		return out
	}

	h := New(nil)
	h.slowLogf = capture
	h.slowHTTPThreshold = 30 * time.Millisecond
	h.slowHTTPThresholdSet = true
	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "slow-direct",
			run: func(context.Context) telemetry.DBStorageHygiene {
				time.Sleep(50 * time.Millisecond)
				return telemetry.DBStorageHygiene{Target: "slow-direct"}
			},
		}}
	}

	// 1. Slow direct request logs [slow-http] with batch=false.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/schema-health?refresh=1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("slow direct request status=%d", rec.Code)
	}
	got := getLogs()
	if len(got) != 1 {
		t.Fatalf("expected 1 slow-http log for slow direct request, got %d: %v", len(got), got)
	}
	if !strings.Contains(got[0], "[slow-http]") ||
		!strings.Contains(got[0], "method=GET") ||
		!strings.Contains(got[0], "path=/api/schema-health") ||
		!strings.Contains(got[0], "status=200") ||
		!strings.Contains(got[0], "batch=false") {
		t.Fatalf("unexpected slow-http direct log: %q", got[0])
	}

	// 2. Fast direct request below threshold is silent.
	resetLogs()
	recFast := httptest.NewRecorder()
	h.ServeHTTP(recFast, httptest.NewRequest(http.MethodGet, "/api/schema-health", nil))
	if recFast.Code != http.StatusOK {
		t.Fatalf("fast direct request status=%d", recFast.Code)
	}
	if len(getLogs()) != 0 {
		t.Fatalf("expected fast request to be silent, got %v", getLogs())
	}

	// 3. Batch sub-request above threshold logs [slow-http] with batch=true (and no duplicate batch=false for sub-request).
	resetLogs()
	h.slowHTTPThreshold = time.Nanosecond
	h.slowHTTPThresholdSet = true
	batchBody := `{"requests":[{"id":"sh","path":"/api/schema-health"}]}`
	recBatch := httptest.NewRecorder()
	h.ServeHTTP(recBatch, httptest.NewRequest(http.MethodPost, "/api/batch", strings.NewReader(batchBody)))
	if recBatch.Code != http.StatusOK {
		t.Fatalf("POST /api/batch status=%d body=%s", recBatch.Code, recBatch.Body.String())
	}
	gotBatch := getLogs()
	var sawSubBatchTrue, sawSubBatchFalse bool
	for _, line := range gotBatch {
		if strings.Contains(line, "path=/api/schema-health") && strings.Contains(line, "batch=true") {
			sawSubBatchTrue = true
		}
		if strings.Contains(line, "path=/api/schema-health") && strings.Contains(line, "batch=false") {
			sawSubBatchFalse = true
		}
	}
	if !sawSubBatchTrue {
		t.Fatalf("expected [slow-http] batch=true log for /api/schema-health sub-request, got %v", gotBatch)
	}
	if sawSubBatchFalse {
		t.Fatalf("batch sub-request must not be double-logged with batch=false, got %v", gotBatch)
	}

	// 4. SSE / long-poll endpoints must be skipped even with 1ns threshold.
	resetLogs()
	for _, p := range []string{"/api/messages/stream", "/api/messages/wait", "/api/agents/stream"} {
		if !isSlowHTTPSkippedPath(p) {
			t.Fatalf("expected isSlowHTTPSkippedPath(%q) = true", p)
		}
	}
	recWait := httptest.NewRecorder()
	h.ServeHTTP(recWait, httptest.NewRequest(http.MethodGet, "/api/messages/wait?agent_id=test&timeout_ms=10", nil))
	if len(getLogs()) != 0 {
		t.Fatalf("expected /api/messages/wait to skip slow-http logging, got %v", getLogs())
	}

	// 5. Threshold <= 0 disables slow-http logging.
	resetLogs()
	h.slowHTTPThreshold = 0
	h.slowHTTPThresholdSet = true
	recDisabled := httptest.NewRecorder()
	h.ServeHTTP(recDisabled, httptest.NewRequest(http.MethodGet, "/api/schema-health", nil))
	if len(getLogs()) != 0 {
		t.Fatalf("expected threshold=0 to disable slow-http logging, got %v", getLogs())
	}
}

func m4FetchSchemaHealthTotalBytes(t *testing.T, h *Handler, ctx context.Context, path string) (int, int64) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec.Code, 0
	}
	var sh telemetry.SchemaHealthReport
	if err := json.Unmarshal(rec.Body.Bytes(), &sh); err != nil {
		t.Fatalf("decode %s: %v (body=%s)", path, err, rec.Body.String())
	}
	if sh.StorageHygiene == nil {
		t.Fatalf("%s: expected non-nil storage_hygiene", path)
	}
	return rec.Code, sh.StorageHygiene.TotalBytes
}

func TestSchemaHealth_CoalescesConcurrentAndBurstForceRefresh(t *testing.T) {
	if got := New(nil).hygieneMinForceRefreshAge; got != 10*time.Second {
		t.Fatalf("New(nil).hygieneMinForceRefreshAge = %v, want 10s", got)
	}
	if got := NewStandalone(nil, nil).hygieneMinForceRefreshAge; got != 10*time.Second {
		t.Fatalf("NewStandalone.hygieneMinForceRefreshAge = %v, want 10s", got)
	}

	h := New(nil)
	h.hygieneScanTimeout = 3 * time.Second
	h.hygieneMinForceRefreshAge = 180 * time.Millisecond

	var collectorRuns atomic.Int64
	var activeRuns atomic.Int64
	var maxConcurrent atomic.Int64
	scanStarted := make(chan struct{})
	var startedOnce sync.Once

	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "m4-coalesced-repo",
			run: func(scanCtx context.Context) telemetry.DBStorageHygiene {
				cur := activeRuns.Add(1)
				for {
					prev := maxConcurrent.Load()
					if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer activeRuns.Add(-1)

				runNum := collectorRuns.Add(1)
				startedOnce.Do(func() { close(scanStarted) })
				select {
				case <-time.After(80 * time.Millisecond):
				case <-scanCtx.Done():
					return telemetry.DBStorageHygiene{
						Target: "m4-coalesced-repo",
						Errors: []string{scanCtx.Err().Error()},
					}
				}
				return telemetry.DBStorageHygiene{
					Target:     "m4-coalesced-repo",
					TotalBytes: runNum * 1000,
				}
			},
		}}
	}

	// 1. Fire 8 concurrent force-refresh requests plus 1 waiter whose HTTP
	// request context cancels mid-scan. All 8 live waiters must coalesce onto
	// a single detached fleet scan while the canceled waiter unblocks promptly.
	const concurrentCallers = 8
	startGate := make(chan struct{})
	codes := make([]int, concurrentCallers)
	totals := make([]int64, concurrentCallers)
	var wg sync.WaitGroup
	wg.Add(concurrentCallers)
	for i := 0; i < concurrentCallers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			<-startGate
			codes[idx], totals[idx] = m4FetchSchemaHealthTotalBytes(
				t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
			)
		}()
	}

	cancelCtx, cancelWaiter := context.WithCancel(context.Background())
	defer cancelWaiter()
	type m4CanceledResult struct {
		code    int
		elapsed time.Duration
	}
	canceledDone := make(chan m4CanceledResult, 1)
	go func() {
		<-startGate
		t0 := time.Now()
		code, _ := m4FetchSchemaHealthTotalBytes(
			t, h, cancelCtx, "/api/schema-health?storage_hygiene=1&refresh=1",
		)
		canceledDone <- m4CanceledResult{code: code, elapsed: time.Since(t0)}
	}()

	close(startGate)
	select {
	case <-scanStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hygiene scan to start")
	}
	time.Sleep(15 * time.Millisecond)
	cancelWaiter()

	select {
	case cancelRes := <-canceledDone:
		if cancelRes.elapsed >= 75*time.Millisecond {
			t.Fatalf("canceled waiter blocked for %v instead of honoring r.Context().Done()", cancelRes.elapsed)
		}
		if cancelRes.code != http.StatusRequestTimeout {
			t.Fatalf("canceled waiter status=%d, want %d", cancelRes.code, http.StatusRequestTimeout)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled waiter to return")
	}

	wg.Wait()
	for i := 0; i < concurrentCallers; i++ {
		if codes[i] != http.StatusOK || totals[i] != 1000 {
			t.Fatalf("caller %d got code=%d total=%d, want 200 and 1000", i, codes[i], totals[i])
		}
	}
	if got := collectorRuns.Load(); got != 1 {
		t.Fatalf("expected underlying hygiene collector to execute once for 8 concurrent callers, got %d", got)
	}
	if got := maxConcurrent.Load(); got != 1 {
		t.Fatalf("expected max 1 concurrent hygiene collector execution, got %d", got)
	}

	// 2. Immediate burst force-refresh 50ms later must reuse the fresh snapshot.
	time.Sleep(50 * time.Millisecond)
	codeBurst, totalBurst := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeBurst != http.StatusOK || totalBurst != 1000 {
		t.Fatalf("burst refresh got code=%d total=%d, want 200 and 1000", codeBurst, totalBurst)
	}
	if got := collectorRuns.Load(); got != 1 {
		t.Fatalf("expected burst refresh within cooldown to reuse snapshot (want 1 run, got %d)", got)
	}

	// 3. Advancing hygieneGen (repo add/remove/compact mutation) must bypass cooldown immediately.
	h.hygieneGen.Add(1)
	codeGenBump, totalGenBump := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeGenBump != http.StatusOK || totalGenBump != 2000 {
		t.Fatalf("post-hygieneGen-bump refresh got code=%d total=%d, want 200 and 2000", codeGenBump, totalGenBump)
	}
	if got := collectorRuns.Load(); got != 2 {
		t.Fatalf("expected hygieneGen bump to bypass cooldown immediately (want 2 runs, got %d)", got)
	}

	// Another immediate burst at the new generation is still suppressed by cooldown.
	time.Sleep(20 * time.Millisecond)
	codeBurst2, totalBurst2 := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeBurst2 != http.StatusOK || totalBurst2 != 2000 || collectorRuns.Load() != 2 {
		t.Fatalf("second burst got code=%d total=%d runs=%d, want 200, 2000, 2", codeBurst2, totalBurst2, collectorRuns.Load())
	}

	// Full invalidateStorageHygieneCache also bypasses cooldown immediately.
	h.invalidateStorageHygieneCache()
	codeInv, totalInv := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeInv != http.StatusOK || totalInv != 3000 || collectorRuns.Load() != 3 {
		t.Fatalf("post-invalidate refresh got code=%d total=%d runs=%d, want 200, 3000, 3", codeInv, totalInv, collectorRuns.Load())
	}

	// 4. Once minForceRefreshAge elapses, force-refresh executes the collector again.
	time.Sleep(200 * time.Millisecond)
	codeAfterCooldown, totalAfterCooldown := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeAfterCooldown != http.StatusOK || totalAfterCooldown != 4000 {
		t.Fatalf("post-cooldown refresh got code=%d total=%d, want 200 and 4000", codeAfterCooldown, totalAfterCooldown)
	}
	if got := collectorRuns.Load(); got != 4 {
		t.Fatalf("expected force-refresh after cooldown elapsed to execute collector (want 4 runs, got %d)", got)
	}

	// 5. Normal refresh=0 continues to serve the cached snapshot immediately without scanning.
	codeSWR, totalSWR := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health",
	)
	if codeSWR != http.StatusOK || totalSWR != 4000 || collectorRuns.Load() != 4 {
		t.Fatalf("refresh=0 got code=%d total=%d runs=%d, want 200, 4000, 4", codeSWR, totalSWR, collectorRuns.Load())
	}
}

func TestSchemaHealth_CoalescedHygieneRunnerSupersededGeneration(t *testing.T) {
	runner := telemetry.NewCoalescedHygieneRunner()
	var liveGen atomic.Uint64

	gen0Started := make(chan struct{})
	releaseGen0 := make(chan struct{})
	gen0Done := make(chan *telemetry.StorageHygieneReport, 1)

	go func() {
		rep, err := runner.Do(context.Background(), telemetry.CoalescedHygieneRequest{
			ForceRefresh:      true,
			Generation:        0,
			CurrentGeneration: liveGen.Load,
			ScanTimeout:       3 * time.Second,
		}, func(context.Context) telemetry.CoalescedHygieneResult {
			close(gen0Started)
			<-releaseGen0
			return telemetry.CoalescedHygieneResult{
				Report: telemetry.AggregateStorageHygiene(telemetry.DBStorageHygiene{
					Target:     "stale-gen0",
					TotalBytes: 111,
				}),
				TTL: 30 * time.Second,
			}
		})
		if err != nil {
			t.Errorf("gen0 Do err: %v", err)
		}
		gen0Done <- rep
	}()

	<-gen0Started

	// Advance live generation while gen 0 is still mid-flight; gen 1 must not
	// coalesce onto stale gen 0 and gen 0 finishing later must not clobber gen 1.
	liveGen.Store(1)
	repGen1, err := runner.Do(context.Background(), telemetry.CoalescedHygieneRequest{
		ForceRefresh:      true,
		Generation:        1,
		CurrentGeneration: liveGen.Load,
		ScanTimeout:       3 * time.Second,
	}, func(context.Context) telemetry.CoalescedHygieneResult {
		return telemetry.CoalescedHygieneResult{
			Report: telemetry.AggregateStorageHygiene(telemetry.DBStorageHygiene{
				Target:     "fresh-gen1",
				TotalBytes: 222,
			}),
			TTL: 30 * time.Second,
		}
	})
	if err != nil || repGen1 == nil || repGen1.TotalBytes != 222 {
		t.Fatalf("gen1 Do got rep=%+v err=%v, want TotalBytes=222", repGen1, err)
	}

	close(releaseGen0)
	if rep0 := <-gen0Done; rep0 == nil || rep0.TotalBytes != 111 {
		t.Fatalf("gen0 waiter got %+v, want TotalBytes=111", rep0)
	}

	// Subsequent burst force-refresh at gen 1 must hit NewCoalescedHygieneRunner's
	// default 10s cooldown and return gen 1's snapshot (not stale gen 0).
	var extraRuns atomic.Int64
	repAfter, err := runner.Do(context.Background(), telemetry.CoalescedHygieneRequest{
		ForceRefresh:      true,
		Generation:        1,
		CurrentGeneration: liveGen.Load,
	}, func(context.Context) telemetry.CoalescedHygieneResult {
		extraRuns.Add(1)
		return telemetry.CoalescedHygieneResult{}
	})
	if err != nil || repAfter == nil || repAfter.TotalBytes != 222 || extraRuns.Load() != 0 {
		t.Fatalf("post-gen0 cooldown read got rep=%+v err=%v extraRuns=%d, want 222 and 0", repAfter, err, extraRuns.Load())
	}
}

func TestSchemaHealth_TimedOutScanDoesNotLockOutForceRefresh(t *testing.T) {
	h := New(nil)
	h.hygieneMinForceRefreshAge = 10 * time.Second
	h.hygieneRetryBackoff = 10 * time.Second
	h.hygieneScanTimeout = 30 * time.Millisecond

	var collectorRuns atomic.Int64
	var shouldTimeout atomic.Bool
	shouldTimeout.Store(true)

	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "m4-timeout-then-healthy",
			run: func(scanCtx context.Context) telemetry.DBStorageHygiene {
				runNum := collectorRuns.Add(1)
				if shouldTimeout.Load() {
					<-scanCtx.Done()
					return telemetry.DBStorageHygiene{
						Target: "m4-timeout-then-healthy",
						Errors: []string{scanCtx.Err().Error()},
					}
				}
				return telemetry.DBStorageHygiene{
					Target:     "m4-timeout-then-healthy",
					TotalBytes: runNum * 1000,
				}
			},
		}}
	}

	// 1. First force-refresh times out and stores retryBackoff fallback.
	code1, total1 := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if code1 != http.StatusOK || total1 != 0 || collectorRuns.Load() != 1 {
		t.Fatalf("timed-out refresh=1 got code=%d total=%d runs=%d, want 200, 0, 1", code1, total1, collectorRuns.Load())
	}

	// 2. Passive refresh=0 still respects retryBackoff and does not trigger a scan.
	codePassive, totalPassive := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health",
	)
	if codePassive != http.StatusOK || totalPassive != 0 || collectorRuns.Load() != 1 {
		t.Fatalf("passive refresh=0 during retryBackoff got code=%d total=%d runs=%d, want 200, 0, 1",
			codePassive, totalPassive, collectorRuns.Load())
	}

	// 3. Explicit refresh=1 immediately after a timed-out scan must NOT be locked
	// out by the 10s MinForceRefreshAge cooldown.
	shouldTimeout.Store(false)
	h.hygieneScanTimeout = 2 * time.Second
	codeRetry, totalRetry := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeRetry != http.StatusOK || totalRetry != 2000 || collectorRuns.Load() != 2 {
		t.Fatalf("immediate refresh=1 after timeout got code=%d total=%d runs=%d, want 200, 2000, 2",
			codeRetry, totalRetry, collectorRuns.Load())
	}

	// 4. Once a healthy scan succeeds, subsequent burst refresh=1 within 10s IS
	// suppressed by MinForceRefreshAge.
	codeCooldown, totalCooldown := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeCooldown != http.StatusOK || totalCooldown != 2000 || collectorRuns.Load() != 2 {
		t.Fatalf("burst refresh=1 after healthy scan got code=%d total=%d runs=%d, want 200, 2000, 2",
			codeCooldown, totalCooldown, collectorRuns.Load())
	}

	// 5. A completed fleet scan where one DB recorded a per-DB deadline error
	// (without scanCtx itself expiring) must also set SkipForceRefreshCooldown so
	// an immediate refresh=1 can retry while passive refresh=0 keeps the TTL.
	hPerDB := New(nil)
	hPerDB.hygieneMinForceRefreshAge = 10 * time.Second
	hPerDB.hygieneTTL = 10 * time.Second
	hPerDB.hygieneScanTimeout = 3 * time.Second
	var perDBRuns atomic.Int64
	var failPerDB atomic.Bool
	failPerDB.Store(true)
	hPerDB.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{
			{
				target: "healthy-peer",
				run: func(context.Context) telemetry.DBStorageHygiene {
					return telemetry.DBStorageHygiene{Target: "healthy-peer", TotalBytes: 500}
				},
			},
			{
				target: "per-db-deadline-repo",
				run: func(context.Context) telemetry.DBStorageHygiene {
					n := perDBRuns.Add(1)
					if failPerDB.Load() {
						return telemetry.DBStorageHygiene{
							Target:     "per-db-deadline-repo",
							TotalBytes: 100,
							Errors:     []string{"compact_storage_plan: " + context.DeadlineExceeded.Error()},
						}
					}
					return telemetry.DBStorageHygiene{
						Target:     "per-db-deadline-repo",
						TotalBytes: n * 1000,
					}
				},
			},
		}
	}

	codePerDB1, totalPerDB1 := m4FetchSchemaHealthTotalBytes(
		t, hPerDB, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codePerDB1 != http.StatusOK || totalPerDB1 != 600 || perDBRuns.Load() != 1 {
		t.Fatalf("per-DB deadline scan got code=%d total=%d runs=%d, want 200, 600, 1",
			codePerDB1, totalPerDB1, perDBRuns.Load())
	}

	// Passive refresh=0 still serves the cached TTL report without rescanning.
	codePerDBPassive, totalPerDBPassive := m4FetchSchemaHealthTotalBytes(
		t, hPerDB, context.Background(), "/api/schema-health",
	)
	if codePerDBPassive != http.StatusOK || totalPerDBPassive != 600 || perDBRuns.Load() != 1 {
		t.Fatalf("passive refresh=0 after per-DB deadline got code=%d total=%d runs=%d, want 200, 600, 1",
			codePerDBPassive, totalPerDBPassive, perDBRuns.Load())
	}

	// Immediate refresh=1 bypasses cooldown because a DB recorded DeadlineExceeded.
	failPerDB.Store(false)
	codePerDBRetry, totalPerDBRetry := m4FetchSchemaHealthTotalBytes(
		t, hPerDB, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codePerDBRetry != http.StatusOK || totalPerDBRetry != 2500 || perDBRuns.Load() != 2 {
		t.Fatalf("immediate refresh=1 after per-DB deadline got code=%d total=%d runs=%d, want 200, 2500, 2",
			codePerDBRetry, totalPerDBRetry, perDBRuns.Load())
	}
}

func TestSchemaHealth_StatusCacheGenerationAndSyncRepoBypassForceRefreshCooldown(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repoA")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# M4 Gen Sync\n"), 0o644); err != nil {
		t.Fatal(err)
	}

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
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "alpha-db"),
			Pinned:  true,
			RepoSettings: config.RepoSettings{
				SourceKind: config.SourceKindCorpus,
			},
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

	h := New(md)
	h.hygieneMinForceRefreshAge = 10 * time.Second
	var collectorRuns atomic.Int64
	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "m4-daemon-gen-repo",
			run: func(context.Context) telemetry.DBStorageHygiene {
				n := collectorRuns.Add(1)
				return telemetry.DBStorageHygiene{
					Target:     "m4-daemon-gen-repo",
					TotalBytes: n * 1000,
				}
			},
		}}
	}

	// 1. Prime initial snapshot via refresh=1, and verify burst refresh=1 is held by 10s cooldown.
	code1, total1 := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if code1 != http.StatusOK || total1 != 1000 || collectorRuns.Load() != 1 {
		t.Fatalf("initial refresh=1 got code=%d total=%d runs=%d, want 200, 1000, 1", code1, total1, collectorRuns.Load())
	}
	codeBurst, totalBurst := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeBurst != http.StatusOK || totalBurst != 1000 || collectorRuns.Load() != 1 {
		t.Fatalf("burst refresh=1 within cooldown got code=%d total=%d runs=%d, want 200, 1000, 1",
			codeBurst, totalBurst, collectorRuns.Load())
	}

	// 2. Advancing MultiDaemon.StatusCacheGeneration (called by maintainFleetColumnHygiene
	// whenever daemon compaction reclaims work) must bypass cooldown immediately
	// even without touching Handler.hygieneGen.
	genBefore := md.StatusCacheGeneration()
	if err := md.SetRepoPinned("org/alpha", true); err != nil {
		t.Fatalf("SetRepoPinned: %v", err)
	}
	if md.StatusCacheGeneration() <= genBefore {
		t.Fatalf("expected StatusCacheGeneration to advance past %d, got %d", genBefore, md.StatusCacheGeneration())
	}
	codeAfterDaemonGen, totalAfterDaemonGen := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeAfterDaemonGen != http.StatusOK || totalAfterDaemonGen != 2000 || collectorRuns.Load() != 2 {
		t.Fatalf("refresh=1 after StatusCacheGeneration advance got code=%d total=%d runs=%d, want 200, 2000, 2",
			codeAfterDaemonGen, totalAfterDaemonGen, collectorRuns.Load())
	}

	// 3. POST /api/repos/sync must also invalidate the hygiene cache and bypass cooldown immediately.
	syncRec := httptest.NewRecorder()
	h.ServeHTTP(syncRec, httptest.NewRequest(http.MethodPost, "/api/repos/sync", strings.NewReader(`{"repo":"org/alpha"}`)))
	if syncRec.Code != http.StatusOK {
		t.Fatalf("POST /api/repos/sync status=%d body=%s", syncRec.Code, syncRec.Body.String())
	}
	codeAfterSync, totalAfterSync := m4FetchSchemaHealthTotalBytes(
		t, h, context.Background(), "/api/schema-health?storage_hygiene=1&refresh=1",
	)
	if codeAfterSync != http.StatusOK || totalAfterSync != 3000 || collectorRuns.Load() != 3 {
		t.Fatalf("refresh=1 after /api/repos/sync got code=%d total=%d runs=%d, want 200, 3000, 3",
			codeAfterSync, totalAfterSync, collectorRuns.Load())
	}
}

func TestSchemaHealth_InvalidateBeforeFencesStaleOnStoreAndRewarmsSWR(t *testing.T) {
	// 1. Direct InvalidateBefore fence check (even when CurrentGeneration is nil):
	// an in-flight gen=0 scan completing after InvalidateBefore(1) must never
	// populate r.entry or invoke OnStore, and InvalidateBefore(1) must never
	// evict an already-stored gen=1 entry.
	runner := telemetry.NewCoalescedHygieneRunner()
	var mirroredGen atomic.Uint64
	var mirroredBytes atomic.Int64

	onStore := func(rep *telemetry.StorageHygieneReport, gen uint64, _, _ time.Time) {
		mirroredGen.Store(gen)
		mirroredBytes.Store(rep.TotalBytes)
	}

	gen0Started := make(chan struct{})
	releaseGen0 := make(chan struct{})
	gen0Done := make(chan struct{})
	go func() {
		defer close(gen0Done)
		_, _ = runner.Do(context.Background(), telemetry.CoalescedHygieneRequest{
			ForceRefresh: true,
			Generation:   0,
			ScanTimeout:  3 * time.Second,
			OnStore:      onStore,
		}, func(context.Context) telemetry.CoalescedHygieneResult {
			close(gen0Started)
			<-releaseGen0
			return telemetry.CoalescedHygieneResult{
				Report: telemetry.AggregateStorageHygiene(telemetry.DBStorageHygiene{
					Target:     "fenced-gen0",
					TotalBytes: 100,
				}),
				TTL: 30 * time.Second,
			}
		})
	}()
	<-gen0Started

	// Fence < 1 before gen 0 completes, then complete a fast gen 1 scan.
	runner.InvalidateBefore(1, func() {
		if mirroredGen.Load() < 1 {
			mirroredBytes.Store(0)
		}
	})
	rep1, err := runner.Do(context.Background(), telemetry.CoalescedHygieneRequest{
		ForceRefresh: true,
		Generation:   1,
		ScanTimeout:  3 * time.Second,
		OnStore:      onStore,
	}, func(context.Context) telemetry.CoalescedHygieneResult {
		return telemetry.CoalescedHygieneResult{
			Report: telemetry.AggregateStorageHygiene(telemetry.DBStorageHygiene{
				Target:     "valid-gen1",
				TotalBytes: 200,
			}),
			TTL: 30 * time.Second,
		}
	})
	if err != nil || rep1 == nil || rep1.TotalBytes != 200 {
		t.Fatalf("gen1 Do got rep=%+v err=%v", rep1, err)
	}

	// Re-running InvalidateBefore(1) after gen=1 stored must preserve gen=1.
	runner.InvalidateBefore(1, func() {
		if mirroredGen.Load() < 1 {
			mirroredBytes.Store(0)
		}
	})
	if mirroredGen.Load() != 1 || mirroredBytes.Load() != 200 {
		t.Fatalf("InvalidateBefore(1) clobbered gen=1 mirror: gen=%d bytes=%d", mirroredGen.Load(), mirroredBytes.Load())
	}

	// Let stale gen=0 complete; its OnStore must NOT run.
	close(releaseGen0)
	<-gen0Done
	if mirroredGen.Load() != 1 || mirroredBytes.Load() != 200 {
		t.Fatalf("stale gen=0 overwrote gen=1 mirror: gen=%d bytes=%d", mirroredGen.Load(), mirroredBytes.Load())
	}

	// 2. Handler SWR async refresh bumped mid-flight must loop once to eagerly
	// warm the post-bump generation without leaving stale gen=0 in hygieneCache.
	h := New(nil)
	h.hygieneScanTimeout = 3 * time.Second
	swrGen0Started := make(chan struct{})
	releaseSWRGen0 := make(chan struct{})
	var swrCalls atomic.Int64

	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{{
			target: "m4-swr-rewarm",
			run: func(context.Context) telemetry.DBStorageHygiene {
				n := swrCalls.Add(1)
				if n == 1 {
					close(swrGen0Started)
					<-releaseSWRGen0
				}
				return telemetry.DBStorageHygiene{
					Target:     "m4-swr-rewarm",
					TotalBytes: n * 500,
				}
			},
		}}
	}

	_ = h.cachedStorageHygieneStaleWhileRevalidate()
	<-swrGen0Started
	h.invalidateStorageHygieneCache() // advances hygieneGen 0 -> 1 mid-SWR
	close(releaseSWRGen0)

	deadline := time.Now().Add(2 * time.Second)
	for h.hygieneAsyncRefreshing.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.hygieneAsyncRefreshing.Load() {
		t.Fatal("timed out waiting for async SWR re-warm goroutine to finish")
	}
	cached := h.hygieneCache.Load()
	if cached == nil || cached.report == nil || cached.gen != 1 || cached.report.TotalBytes != 1000 {
		t.Fatalf("expected SWR post-bump re-warm to cache gen=1 TotalBytes=1000, got %+v", cached)
	}
}
