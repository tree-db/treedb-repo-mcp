package mcpserver_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestZeroTokenMCPToolCallAnalyticsCapture(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "alpha")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "engine.go"), []byte("package alpha\n\nfunc FastIndexLookup() int { return 42 }\n"), 0o644); err != nil {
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

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Initialize without Mcp-Session-Id -> server assigns one automatically and
	//    captures clientInfo + _meta.model + User-Agent with zero extra agent tokens.
	initBody := `{
		"jsonrpc":"2.0",
		"id":1,
		"method":"initialize",
		"params":{
			"protocolVersion":"2025-03-26",
			"clientInfo":{"name":"codex-cli","version":"0.42.1"},
			"_meta":{"model":"gpt-6.2"}
		}
	}`
	initReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(initBody))
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("User-Agent", "codex-cli/0.42.1")
	initResp, err := http.DefaultClient.Do(initReq)
	if err != nil {
		t.Fatalf("initialize POST: %v", err)
	}
	initResp.Body.Close()
	if initResp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status=%d", initResp.StatusCode)
	}
	assignedSID := initResp.Header.Get("Mcp-Session-Id")
	if assignedSID == "" || !strings.HasPrefix(assignedSID, "mcp_") {
		t.Fatalf("expected auto-assigned Mcp-Session-Id header, got %q", assignedSID)
	}

	postCall := func(name string, args map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", assignedSID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("tools/call %s: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("tools/call %s status=%d", name, resp.StatusCode)
		}
	}

	// 2. Call find_symbol using ONLY the auto-assigned Mcp-Session-Id (zero extra args).
	postCall("find_symbol", map[string]any{
		"repo": "org/alpha",
		"name": "FastIndexLookup",
	})

	// 3. Call search_code against an unknown repo to trigger a classified failure group.
	postCall("search_code", map[string]any{
		"repo":  "org/does-not-exist",
		"query": "FastIndexLookup",
	})

	// 4. Verify ControlStore captured passive client/model/session/payload/token/error analytics.
	events, err := md.ControlStore().ListEvents(telemetry.EventFilter{
		SessionID: assignedSID,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events for session %s, got %d: %+v", assignedSID, len(events), events)
	}

	var okEv, errEv *telemetry.EventRecord
	for i := range events {
		ev := &events[i]
		if ev.ClientName != "codex-cli" || ev.ClientVersion != "0.42.1" || ev.Harness != "codex" || ev.Model != "gpt-6.2" {
			t.Fatalf("expected session-propagated client/harness/model metadata, got %+v", ev)
		}
		if ev.EstReqTokens <= 0 || ev.EstRespTokens <= 0 || ev.RequestBytes <= 0 || ev.ResponseBytes <= 0 {
			t.Fatalf("expected positive bytes and token estimates, got %+v", ev)
		}
		if ev.ArgsSanitized == "" || ev.ResponsePreview == "" {
			t.Fatalf("expected sanitized args and response preview, got %+v", ev)
		}
		if ev.IsError {
			errEv = ev
		} else {
			okEv = ev
		}
	}
	if okEv == nil || errEv == nil {
		t.Fatalf("expected 1 ok and 1 error event, got ok=%v err=%v", okEv, errEv)
	}
	if errEv.ErrorType == "" {
		t.Fatalf("expected classified error_type on failed call, got %+v", errEv)
	}

	// 5. Verify ToolDescriptions returns non-empty descriptions without per-event bloat.
	descs := mcpserver.ToolDescriptions()
	if descs["search_code"] == "" || descs["find_symbol"] == "" || descs["register_turn"] == "" {
		t.Fatalf("expected ToolDescriptions for core tools, got %d entries", len(descs))
	}
}
