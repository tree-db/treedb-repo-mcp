package daemon

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestMultiDaemon_OTLPNoShadowDashboard(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo-a")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo: "org/a",
		Defaults:    config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/a",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "a"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, _, _, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	// Pick an ephemeral free localhost port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpAddr := ln.Addr().String()
	_ = ln.Close()

	md, err := NewMultiWithRegistryOTLP(regPath, reg, resolved, "", httpAddr, Options{
		Logf: func(string, ...any) {},
	}, OTLPConfig{
		Enabled:       true,
		QueueSize:     128,
		TracesRawTTL:  7 * 24 * time.Hour,
		TracesMetaTTL: 30 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistryOTLP: %v", err)
	}
	defer md.Close()

	if md.TraceStore() == nil {
		t.Fatalf("expected TraceStore to be opened")
	}
	if opts := md.TraceStore().Options(); opts.RawPayloadTTL != 7*24*time.Hour || opts.MetadataTTL != 30*24*time.Hour {
		t.Fatalf("unexpected TraceStore TTL options: %+v", opts)
	}

	md.SetDashboardHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("dashboard-ok"))
	}))

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- md.ServeWithReady(ctx, http.NotFoundHandler(), func() { close(ready) })
	}()

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for MultiDaemon HTTP listener")
	}

	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Root "/" still redirects to /dashboard (not shadowed by OTLP)
	resp, err := client.Get("http://" + httpAddr + "/")
	if err != nil {
		cancel()
		t.Fatalf("GET /: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/dashboard" {
		cancel()
		t.Fatalf("GET / = (%d, %q), want (302, /dashboard)", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 2. POST /v1/metrics returns 200 OK
	mResp, err := client.Post("http://"+httpAddr+"/v1/metrics", "application/json", strings.NewReader(`{}`))
	if err != nil {
		cancel()
		t.Fatalf("POST /v1/metrics: %v", err)
	}
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("POST /v1/metrics status = %d, want 200", mResp.StatusCode)
	}

	// 3. POST /v1/traces ingests a span and persists on graceful shutdown
	traceBody := `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"claude-code"}}]},"scopeSpans":[{"spans":[{"traceId":"deadbeef00000000deadbeef00000000","spanId":"1234567812345678","name":"chat","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000000100000000"}]}]}]}`
	tResp, err := client.Post("http://"+httpAddr+"/v1/traces", "application/json", strings.NewReader(traceBody))
	if err != nil {
		cancel()
		t.Fatalf("POST /v1/traces: %v", err)
	}
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("POST /v1/traces status = %d, want 200", tResp.StatusCode)
	}

	// Shut down HTTP server + drain OTLP queue
	cancel()
	if err := <-serveErrCh; err != nil {
		t.Fatalf("ServeWithReady: %v", err)
	}

	sp, ok, err := md.TraceStore().GetSpan(context.Background(), "deadbeef00000000deadbeef00000000", "1234567812345678")
	if err != nil || !ok {
		t.Fatalf("expected ingested span persisted after shutdown, got ok=%v err=%v", ok, err)
	}
	if sp.Client != "claude-code" {
		t.Fatalf("span client = %q, want claude-code", sp.Client)
	}
}

func TestMultiDaemon_RegistryOTLPHTTPAndExplicitOverride(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo-a")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo: "org/a",
		OTLPHTTP:    true,
		Defaults:    config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/a",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "a"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, _, _, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. reg.OTLPHTTP=true enables OTLP handler when OTLPConfig is non-explicit.
	mdEnabled, err := NewMultiWithRegistryOTLP(regPath, reg, resolved, "", "", Options{
		Logf: func(string, ...any) {},
	}, OTLPConfig{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistryOTLP (from reg.OTLPHTTP): %v", err)
	}
	if mdEnabled.otlpHandler == nil {
		_ = mdEnabled.Close()
		t.Fatalf("expected otlpHandler to be enabled when reg.OTLPHTTP=true")
	}
	_ = mdEnabled.Close()

	// 2. Explicit CLI override (Enabled=false, Explicit=true) overrides reg.OTLPHTTP=true.
	mdDisabled, err := NewMultiWithRegistryOTLP(regPath, reg, resolved, "", "", Options{
		Logf: func(string, ...any) {},
	}, OTLPConfig{
		Enabled:  false,
		Explicit: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistryOTLP (explicit false): %v", err)
	}
	if mdDisabled.otlpHandler != nil {
		_ = mdDisabled.Close()
		t.Fatalf("expected otlpHandler to be nil when Explicit=true and Enabled=false")
	}
	_ = mdDisabled.Close()
}

func TestMultiDaemon_TraceStoreDerivesSessionRepo(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoADir := filepath.Join(tmp, "repo-a")
	repoBDir := filepath.Join(tmp, "repo-b")
	if err := os.MkdirAll(repoADir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoBDir, 0o755); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo: "org/a",
		Defaults:    config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{
			{Name: "org/a", Path: repoADir, DataDir: filepath.Join(tmp, "data", "a"), Pinned: true},
			{Name: "org/b", Path: repoBDir, DataDir: filepath.Join(tmp, "data", "b"), Pinned: true},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, _, _, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	md, err := NewMultiWithRegistryOTLP(regPath, reg, resolved, "", "", Options{
		Logf: func(string, ...any) {},
	}, OTLPConfig{Enabled: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistryOTLP: %v", err)
	}
	defer md.Close()

	const sess = "aaaaaaaa-1111-2222-3333-444444444444"
	coordSvc := md.ControlStore().Coord()
	if _, err := coordSvc.RecordTurn(ctx, coord.TurnInput{
		AgentID:   "worker-daemon-test",
		SessionID: sess,
		Repo:      "org/a",
		Status:    "working",
		Summary:   "working on org/a",
	}); err != nil {
		t.Fatalf("RecordTurn(org/a): %v", err)
	}

	now := time.Now().UnixNano()
	// Cross-repo passive MCP tool call targeting org/b must NOT overwrite
	// the session's registered org/a repo.
	coordSvc.TouchPresencePassive(coord.TouchPresenceInput{
		AgentID:   "worker-daemon-test",
		SessionID: sess,
		Repo:      "org/b",
		LastTool:  "search_code",
		IncCalls:  true,
	})
	// Passive-only session without explicit registration must NOT derive a repo.
	const passiveSess = "bbbbbbbb-1111-2222-3333-444444444444"
	coordSvc.TouchPresencePassive(coord.TouchPresenceInput{
		AgentID:   "passive-only-worker",
		SessionID: passiveSess,
		Repo:      "org/b",
		LastTool:  "search_code",
		IncCalls:  true,
	})
	if _, err := md.TraceStore().WriteSpans(ctx, []traces.SpanRecord{
		{TraceID: "tr-before-move", SpanID: "s1", SessionID: sess, OpName: "chat", Status: "ok", StartNs: now},
		{TraceID: "tr-passive-only", SpanID: "s3", SessionID: passiveSess, OpName: "chat", Status: "ok", StartNs: now + 500},
	}); err != nil {
		t.Fatalf("WriteSpans before move: %v", err)
	}

	// Move session to org/b via explicit RecordTurn and emit another span with empty Repo.
	if _, err := coordSvc.RecordTurn(ctx, coord.TurnInput{
		AgentID:   "worker-daemon-test",
		SessionID: sess,
		Repo:      "org/b",
		Status:    "working",
		Summary:   "moved to org/b",
	}); err != nil {
		t.Fatalf("RecordTurn(org/b): %v", err)
	}
	if _, err := md.TraceStore().WriteSpans(ctx, []traces.SpanRecord{
		{TraceID: "tr-after-move", SpanID: "s2", SessionID: sess, OpName: "chat", Status: "ok", StartNs: now + 1000},
	}); err != nil {
		t.Fatalf("WriteSpans after move: %v", err)
	}

	sp1, ok, err := md.TraceStore().GetSpan(ctx, "tr-before-move", "s1")
	if err != nil || !ok {
		t.Fatalf("GetSpan(tr-before-move): ok=%v err=%v", ok, err)
	}
	if sp1.Repo != "org/a" || !sp1.RepoDerived {
		t.Fatalf("tr-before-move: got Repo=%q RepoDerived=%v, want org/a / true", sp1.Repo, sp1.RepoDerived)
	}

	spPassive, ok, err := md.TraceStore().GetSpan(ctx, "tr-passive-only", "s3")
	if err != nil || !ok {
		t.Fatalf("GetSpan(tr-passive-only): ok=%v err=%v", ok, err)
	}
	if spPassive.Repo != "" || spPassive.RepoDerived {
		t.Fatalf("tr-passive-only: got Repo=%q RepoDerived=%v, want empty / false", spPassive.Repo, spPassive.RepoDerived)
	}

	sp2, ok, err := md.TraceStore().GetSpan(ctx, "tr-after-move", "s2")
	if err != nil || !ok {
		t.Fatalf("GetSpan(tr-after-move): ok=%v err=%v", ok, err)
	}
	if sp2.Repo != "org/b" || !sp2.RepoDerived {
		t.Fatalf("tr-after-move: got Repo=%q RepoDerived=%v, want org/b / true", sp2.Repo, sp2.RepoDerived)
	}
}
