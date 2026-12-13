package mcpserver_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func TestMultiRepoMCP178CanonicalRepoSessionMailboxAndLeaseIDOnly(t *testing.T) {
	tmp := t.TempDir()
	makeRepo := func(name, code string) string {
		dir := filepath.Join(tmp, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		DefaultRepo:  "snissn/physics",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "snissn/astra-work",
				Aliases: []string{"kpx-work", "snissn/kpx-work"},
				Path:    makeRepo("astra", "package astra\nfunc AstraEntry() {}\n"),
				DataDir: filepath.Join(tmp, "data", "astra"),
				Pinned:  true,
			},
			{
				Name:    "snissn/physics",
				Path:    makeRepo("physics", "package physics\nfunc PhysicsEntry() {}\n"),
				DataDir: filepath.Join(tmp, "data", "physics"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	type contentItem struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	postMCP := func(headers map[string]string, name string, args map[string]any) ([]contentItem, bool) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		}
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp %s: %v", name, err)
		}
		defer resp.Body.Close()
		var env struct {
			Result struct {
				Content []contentItem `json:"content"`
				IsError bool          `json:"isError"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		return env.Result.Content, env.Result.IsError
	}

	const canonSess = "414b3b4d-e378-4651-8f1d-b31ba2f5380d"
	const peerSess = "99999999-aaaa-bbbb-cccc-dddddddddddd"

	// 1. Canonical repo normalization across register_turn, agent_lease, agent_message.
	turnOut, isErr := postMCP(
		map[string]string{"Mcp-Session-Id": "mcp-transport-1"},
		"register_turn",
		map[string]any{
			"agent_id":   "antigravity-laptop",
			"session_id": canonSess,
			"repo":       "snissn/kpx-work",
			"status":     "working",
			"summary":    "Starting wave 1 via alias",
		},
	)
	if isErr {
		t.Fatalf("register_turn failed: %+v", turnOut)
	}
	var turnRec telemetry.TurnRecord
	if err := json.Unmarshal([]byte(turnOut[0].Text), &turnRec); err != nil {
		t.Fatalf("decode register_turn: %v", err)
	}
	if turnRec.Repo != "snissn/astra-work" {
		t.Fatalf("register_turn repo = %q, want snissn/astra-work", turnRec.Repo)
	}

	// Acquire lease using short alias "kpx-work".
	acqOut, isErr := postMCP(
		map[string]string{"Mcp-Session-Id": "mcp-transport-1"},
		"agent_lease",
		map[string]any{
			"action":      "acquire",
			"resource":    "snissn/astra-work#PR-1",
			"repo":        "kpx-work",
			"agent_id":    "antigravity-laptop",
			"session_id":  canonSess,
			"owned_paths": []string{"internal/coord"},
			"ttl_sec":     600,
		},
	)
	if isErr {
		t.Fatalf("agent_lease acquire failed: %+v", acqOut)
	}
	var acqRes coord.LeaseResult
	if err := json.Unmarshal([]byte(acqOut[0].Text), &acqRes); err != nil {
		t.Fatalf("decode acquire: %v", err)
	}
	if !acqRes.OK || acqRes.Lease == nil || acqRes.Lease.Repo != "snissn/astra-work" {
		t.Fatalf("unexpected acquire result: %+v", acqRes)
	}
	leaseID := acqRes.Lease.LeaseID

	// Send direct message using alias "snissn/kpx-work".
	msgOut, isErr := postMCP(
		nil,
		"agent_message",
		map[string]any{
			"action":        "send",
			"from_agent_id": "codex-laptop",
			"session_id":    peerSess,
			"to_agent_id":   "antigravity-laptop",
			"repo":          "snissn/kpx-work",
			"subject":       "Direct ping",
			"body":          "Check PR-1",
		},
	)
	if isErr {
		t.Fatalf("agent_message send failed: %+v", msgOut)
	}
	var sentMsg coord.MessageRecord
	if err := json.Unmarshal([]byte(msgOut[0].Text), &sentMsg); err != nil {
		t.Fatalf("decode send: %v", err)
	}
	if sentMsg.Repo != "snissn/astra-work" {
		t.Fatalf("agent_message send repo = %q, want snissn/astra-work", sentMsg.Repo)
	}

	// 2. Calling list_repos and agent_activity WITHOUT repo must NOT silently attribute
	//    the agent or telemetry event to default_repo ("snissn/physics")!
	listOut, isErr := postMCP(
		map[string]string{
			"Mcp-Session-Id": "mcp-transport-1",
			"X-Agent-Id":     "antigravity-laptop",
			"X-Session-Id":   canonSess,
		},
		"list_repos",
		map[string]any{},
	)
	if isErr {
		t.Fatalf("list_repos failed: %+v", listOut)
	}
	// Because antigravity-laptop had an unread message, piggyback MUST arrive as Content[1]!
	if len(listOut) != 2 || !strings.Contains(listOut[1].Text, "Check PR-1") {
		t.Fatalf("expected piggyback push on list_repos, got %+v", listOut)
	}

	// Verify agent is still attributed to snissn/astra-work (NOT snissn/physics!) in agent_activity.
	for _, queryRepo := range []string{"snissn/astra-work", "snissn/kpx-work", "kpx-work"} {
		actOut, isErr := postMCP(nil, "agent_activity", map[string]any{"repo": queryRepo})
		if isErr {
			t.Fatalf("agent_activity(%q) failed: %+v", queryRepo, actOut)
		}
		var actResp struct {
			ActiveLeases []coord.LeaseRecord  `json:"active_leases"`
			ActiveAgents []coord.AgentSummary `json:"active_agents"`
		}
		if err := json.Unmarshal([]byte(actOut[0].Text), &actResp); err != nil {
			t.Fatalf("decode agent_activity(%q): %v", queryRepo, err)
		}
		if len(actResp.ActiveLeases) != 1 || actResp.ActiveLeases[0].LeaseID != leaseID {
			t.Fatalf("agent_activity(%q): expected 1 active lease %s, got %+v", queryRepo, leaseID, actResp.ActiveLeases)
		}
		foundAgy := false
		for _, a := range actResp.ActiveAgents {
			if a.SessionID == canonSess {
				foundAgy = true
				if a.Repo != "snissn/astra-work" {
					t.Fatalf("agent_activity(%q): agent repo = %q, want snissn/astra-work (must NOT leak default_repo)", queryRepo, a.Repo)
				}
			}
		}
		if !foundAgy {
			t.Fatalf("agent_activity(%q): expected antigravity-laptop in active_agents, got %+v", queryRepo, actResp.ActiveAgents)
		}
	}

	// Verify the telemetry event for list_repos has Repo == "" (NOT "snissn/physics").
	listEvents, err := md.ControlStore().ListEvents(telemetry.EventFilter{Tool: "list_repos", Limit: 10})
	if err != nil || len(listEvents) == 0 {
		t.Fatalf("ListEvents(list_repos): err=%v len=%d", err, len(listEvents))
	}
	if listEvents[0].Repo != "" {
		t.Fatalf("expected list_repos telemetry event repo == \"\", got %q (default_repo leaked!)", listEvents[0].Repo)
	}

	// 3. Session-bound mailbox across aliases + self-broadcast suppression via MCP tools.
	// Register second alias under the same canonical session_id.
	_, isErr = postMCP(
		map[string]string{"Mcp-Session-Id": "mcp-transport-1"},
		"agent_activity",
		map[string]any{
			"agent_id":   "antigravity-coordinator-laptop",
			"session_id": canonSess,
			"heartbeat":  true,
			"repo":       "snissn/kpx-work",
			"status":     "working",
		},
	)
	if isErr {
		t.Fatal("heartbeat alias2 failed")
	}

	// Alias 2 acks the message originally sent to alias 1.
	ackOut, isErr := postMCP(
		nil,
		"agent_message",
		map[string]any{
			"action":     "ack",
			"agent_id":   "antigravity-coordinator-laptop",
			"session_id": canonSess,
			"message_id": sentMsg.ID,
		},
	)
	if isErr {
		t.Fatalf("ack failed: %+v", ackOut)
	}

	// Alias 2 sends "*" broadcast -> must NOT echo back as piggyback or inbox for alias 1!
	_, isErr = postMCP(
		map[string]string{"Mcp-Session-Id": "mcp-transport-1"},
		"agent_message",
		map[string]any{
			"action":        "send",
			"from_agent_id": "antigravity-coordinator-laptop",
			"session_id":    canonSess,
			"to_agent_id":   "*",
			"repo":          "kpx-work",
			"body":          "Broadcast from coordinator alias",
		},
	)
	if isErr {
		t.Fatal("broadcast send failed")
	}

	// Alias 1 calls list_repos -> MUST NOT receive self-broadcast in piggyback!
	noEchoOut, isErr := postMCP(
		map[string]string{
			"Mcp-Session-Id": "mcp-transport-1",
			"X-Agent-Id":     "antigravity-laptop",
			"X-Session-Id":   canonSess,
		},
		"list_repos",
		map[string]any{},
	)
	if isErr {
		t.Fatalf("list_repos after broadcast failed: %+v", noEchoOut)
	}
	if len(noEchoOut) != 1 {
		t.Fatalf("expected self-broadcast suppressed on alias1 piggyback (len=1), got %+v", noEchoOut)
	}

	// Peer (codex-laptop) MUST see the broadcast in inbox!
	peerInboxOut, isErr := postMCP(
		nil,
		"agent_message",
		map[string]any{
			"action":     "inbox",
			"agent_id":   "codex-laptop",
			"session_id": peerSess,
			"repo":       "snissn/kpx-work",
		},
	)
	if isErr {
		t.Fatalf("peer inbox failed: %+v", peerInboxOut)
	}
	var peerInbox coord.InboxResponse
	if err := json.Unmarshal([]byte(peerInboxOut[0].Text), &peerInbox); err != nil {
		t.Fatalf("decode peer inbox: %v", err)
	}
	if peerInbox.UnreadCount != 1 {
		t.Fatalf("expected peer unread_count == 1, got %+v", peerInbox)
	}

	// 4. lease_id-only inspect / heartbeat / release via MCP agent_lease tool.
	inspOut, isErr := postMCP(nil, "agent_lease", map[string]any{
		"action":   "inspect",
		"lease_id": leaseID,
	})
	if isErr {
		t.Fatalf("agent_lease inspect by lease_id failed: %+v", inspOut)
	}
	var inspResp struct {
		Resource string             `json:"resource"`
		LeaseID  string             `json:"lease_id"`
		Lease    *coord.LeaseRecord `json:"lease"`
	}
	if err := json.Unmarshal([]byte(inspOut[0].Text), &inspResp); err != nil {
		t.Fatalf("decode inspect: %v", err)
	}
	if inspResp.Resource != "snissn/astra-work#PR-1" || inspResp.LeaseID != leaseID || inspResp.Lease == nil {
		t.Fatalf("unexpected lease_id-only inspect response: %+v", inspResp)
	}

	hbOut, isErr := postMCP(nil, "agent_lease", map[string]any{
		"action":     "heartbeat",
		"lease_id":   leaseID,
		"agent_id":   "antigravity-coordinator-laptop",
		"session_id": canonSess,
		"ttl_sec":    600,
	})
	if isErr {
		t.Fatalf("agent_lease heartbeat by lease_id failed: %+v", hbOut)
	}
	var hbRes coord.LeaseResult
	if err := json.Unmarshal([]byte(hbOut[0].Text), &hbRes); err != nil {
		t.Fatalf("decode heartbeat: %v", err)
	}
	if !hbRes.OK || !hbRes.Renewed {
		t.Fatalf("expected lease_id-only heartbeat OK, got %+v", hbRes)
	}

	// Wrong agent + different session release -> NOT_LEASE_HOLDER.
	wrongRelOut, isErr := postMCP(nil, "agent_lease", map[string]any{
		"action":     "release",
		"lease_id":   leaseID,
		"agent_id":   "codex-laptop",
		"session_id": peerSess,
	})
	if isErr {
		t.Fatalf("unexpected RPC error on wrong release: %+v", wrongRelOut)
	}
	var wrongRelRes coord.LeaseResult
	if err := json.Unmarshal([]byte(wrongRelOut[0].Text), &wrongRelRes); err != nil {
		t.Fatalf("decode wrong release: %v", err)
	}
	if wrongRelRes.OK || wrongRelRes.Conflict != "NOT_LEASE_HOLDER" {
		t.Fatalf("expected NOT_LEASE_HOLDER on wrong release, got %+v", wrongRelRes)
	}

	// Unknown lease_id release -> LEASE_NOT_FOUND.
	missRelOut, isErr := postMCP(nil, "agent_lease", map[string]any{
		"action":   "release",
		"lease_id": "lease-missing-xyz",
		"agent_id": "antigravity-laptop",
	})
	if isErr {
		t.Fatalf("unexpected RPC error on missing release: %+v", missRelOut)
	}
	var missRelRes coord.LeaseResult
	if err := json.Unmarshal([]byte(missRelOut[0].Text), &missRelRes); err != nil {
		t.Fatalf("decode missing release: %v", err)
	}
	if missRelRes.OK || missRelRes.Conflict != "LEASE_NOT_FOUND" {
		t.Fatalf("expected LEASE_NOT_FOUND on missing release, got %+v", missRelRes)
	}

	// Release by lease_id-only from same canonical session alias -> OK.
	relOut, isErr := postMCP(nil, "agent_lease", map[string]any{
		"action":     "release",
		"lease_id":   leaseID,
		"agent_id":   "antigravity-coordinator-laptop",
		"session_id": canonSess,
		"reason":     "done",
	})
	if isErr {
		t.Fatalf("agent_lease release by lease_id failed: %+v", relOut)
	}
	var relRes coord.LeaseResult
	if err := json.Unmarshal([]byte(relOut[0].Text), &relRes); err != nil {
		t.Fatalf("decode release: %v", err)
	}
	if !relRes.OK || relRes.Lease == nil || relRes.Lease.State != "released" {
		t.Fatalf("expected released lease, got %+v", relRes)
	}

	if stats := md.ControlStore().Coord().IndexStats(); stats.FullScanQueries != 0 {
		t.Fatalf("expected 0 FullScanQueries in end-to-end MCP test, got %+v", stats)
	}
}

func TestConcurrentSwapStoreAndCanonicalRepoResolutionRace(t *testing.T) {
	tmp := t.TempDir()
	openDB := func(name string) *store.Store {
		t.Helper()
		dir := filepath.Join(tmp, name)
		st, err := store.Open(config.Config{
			RepoDir:       tmp,
			DataDir:       dir,
			GitHubRepo:    "snissn/astra-work",
			DisableGitHub: true,
			DisableWatch:  true,
		}, false)
		if err != nil {
			t.Fatalf("store.Open(%s): %v", name, err)
		}
		return st
	}

	st0 := openDB("db0")
	srv := mcpserver.New(st0, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer func() {
		if st := srv.Store(); st != nil {
			_ = st.Close()
		}
	}()

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	// Concurrent tool calls (exercising dispatchTool, recordToolTelemetry, attachPiggybackMessages,
	// and serveMCPSSE's unlocked canonicalRepoName path) racing against SwapStore!
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "agent_activity",
					"arguments": map[string]any{
						"repo":     "astra-work",
						"agent_id": "race-agent",
					},
				},
			})
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				resp, err := http.Post(ts.URL+"/mcp", "application/json", bytes.NewReader(payload))
				if err == nil {
					resp.Body.Close()
				}
			}
		}(g)
	}

	// Repeatedly swap active store while readers/telemetry/SSE run concurrently.
	for i := 1; i <= 6; i++ {
		next := openDB("db-" + string(rune('0'+i)))
		if err := srv.SwapStore(next); err != nil {
			t.Fatalf("SwapStore #%d: %v", i, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(stopCh)
	wg.Wait()
}

func TestNewMultiWithoutDynCtrlExcludesCollidingRepoAliases(t *testing.T) {
	tmp := t.TempDir()
	openDB := func(name string) *store.Store {
		t.Helper()
		st, err := store.Open(config.Config{
			RepoDir:       tmp,
			DataDir:       filepath.Join(tmp, name),
			DisableGitHub: true,
			DisableWatch:  true,
		}, false)
		if err != nil {
			t.Fatalf("store.Open(%s): %v", name, err)
		}
		return st
	}
	stA := openDB("db-a")
	defer stA.Close()
	stB := openDB("db-b")
	defer stB.Close()

	// Repo A declares an alias colliding with repo B's primary name ("org/repo-b"),
	// an ambiguous alias shared with B ("shared-alias"), and a full-name alias
	// ("org/legacy-a") whose unambiguous short suffix ("legacy-a") should match repo A.
	srv, err := mcpserver.NewMulti([]mcpserver.RepoTarget{
		{Name: "org/repo-a", Aliases: []string{"org/repo-b", "org/legacy-a", "shared-alias", "unique-a"}, Store: stA},
		{Name: "org/repo-b", Aliases: []string{"shared-alias", "unique-b"}, Store: stB},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	callTool := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		resp, err := http.Post(ts.URL+"/mcp", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST /mcp %s: %v", name, err)
		}
		defer resp.Body.Close()
		var env struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		return env.Result.Content[0].Text, env.Result.IsError
	}

	// Acquire path lease in org/repo-b.
	txtB, isErr := callTool("agent_lease", map[string]any{
		"action":      "acquire",
		"resource":    "org/repo-b#PR-1",
		"repo":        "org/repo-b",
		"agent_id":    "agent-b",
		"session_id":  "bbbbbbbb-1111-4222-8333-bbbbbbbbbbbb",
		"owned_paths": []string{"internal/shared"},
		"ttl_sec":     600,
	})
	if isErr {
		t.Fatalf("acquire B failed: %s", txtB)
	}

	// Listing leases for org/repo-a MUST NOT include org/repo-b's lease!
	listA, isErr := callTool("agent_lease", map[string]any{
		"action": "list",
		"repo":   "org/repo-a",
		"status": "active",
	})
	if isErr {
		t.Fatalf("list A failed: %s", listA)
	}
	var listResp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(listA), &listResp); err != nil {
		t.Fatalf("decode list A: %v", err)
	}
	if listResp.Count != 0 {
		t.Fatalf("expected 0 leases in org/repo-a (must not leak org/repo-b via colliding alias), got %s", listA)
	}

	// Acquiring overlapping path in org/repo-a MUST NOT be blocked by org/repo-b's lease!
	txtA, isErr := callTool("agent_lease", map[string]any{
		"action":      "acquire",
		"resource":    "org/repo-a#PR-1",
		"repo":        "org/repo-a",
		"agent_id":    "agent-a",
		"session_id":  "aaaaaaaa-1111-4222-8333-aaaaaaaaaaaa",
		"owned_paths": []string{"internal/shared/file.go"},
		"ttl_sec":     600,
	})
	if isErr {
		t.Fatalf("acquire A failed: %s", txtA)
	}
	var acqA coord.LeaseResult
	if err := json.Unmarshal([]byte(txtA), &acqA); err != nil {
		t.Fatalf("decode acquire A: %v", err)
	}
	if !acqA.OK {
		t.Fatalf("expected org/repo-a acquire to succeed without conflicting with org/repo-b, got %+v", acqA)
	}

	// Verify unambiguous alias suffix "legacy-a" (derived from "org/legacy-a")
	// resolves to org/repo-a and sees org/repo-a's active lease without leaking org/repo-b.
	listLegacy, isErr := callTool("agent_lease", map[string]any{
		"action": "list",
		"repo":   "legacy-a",
		"status": "active",
	})
	if isErr {
		t.Fatalf("list legacy-a failed: %s", listLegacy)
	}
	var listLegacyResp struct {
		Count  int                 `json:"count"`
		Leases []coord.LeaseRecord `json:"leases"`
	}
	if err := json.Unmarshal([]byte(listLegacy), &listLegacyResp); err != nil {
		t.Fatalf("decode list legacy-a: %v", err)
	}
	if listLegacyResp.Count != 1 || len(listLegacyResp.Leases) != 1 || listLegacyResp.Leases[0].Repo != "org/repo-a" {
		t.Fatalf("expected 1 org/repo-a lease via unambiguous alias suffix legacy-a, got %s", listLegacy)
	}
}

func TestResolveOrBindSessionAgentPreservesExplicitSessionUnderConcurrency(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(config.Config{
		RepoDir:       tmp,
		DataDir:       filepath.Join(tmp, "db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	srv := mcpserver.New(st, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	const mcpSess = "mcp-concurrent-sess-1"
	const canonSess1 = "11111111-aaaa-4bbb-8ccc-111111111111"
	const canonSess2 = "22222222-dddd-4eee-8fff-222222222222"

	post := func(args map[string]any) {
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "agent_activity", "arguments": args},
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", mcpSess)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}

	// Bind initial canonical session S1.
	post(map[string]any{"agent_id": "agy-race", "session_id": canonSess1, "heartbeat": true})

	// Race implicit calls (no session_id) against an explicit switch to canonSess2.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				post(map[string]any{"agent_id": "agy-race"})
			}
		}()
	}
	post(map[string]any{"agent_id": "agy-race", "session_id": canonSess2, "heartbeat": true})
	wg.Wait()

	// Final implicit call must observe canonSess2 (NOT reverted back to canonSess1!).
	// Verify by checking active_agents presence updated to canonSess2.
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "agent_activity", "arguments": map[string]any{"agent_id": "agy-race"}},
	})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Session-Id", mcpSess)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("final agent_activity: %v", err)
	}
	defer resp.Body.Close()
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode final agent_activity: %v", err)
	}
	var actResp struct {
		ActiveAgents []coord.AgentSummary `json:"active_agents"`
	}
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &actResp); err != nil {
		t.Fatalf("decode active_agents: %v", err)
	}
	foundS2 := false
	for _, a := range actResp.ActiveAgents {
		if a.AgentID == "agy-race" && a.SessionID == canonSess2 {
			foundS2 = true
		}
	}
	if !foundS2 {
		t.Fatalf("expected agy-race bound to %s after concurrent implicit calls, got %+v", canonSess2, actResp.ActiveAgents)
	}
}

func TestAgentLeaseRenewAndMemoryRetainContentAliases(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:   filepath.Join(tmp, "multi.sock"),
		DefaultRepo:  "snissn/demo",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
		},
		Repos: []config.RepoEntry{
			{
				Name:    "snissn/demo",
				Path:    repoDir,
				DataDir: filepath.Join(tmp, "data", "demo"),
				Pinned:  true,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("call %s: %v", name, err)
		}
		defer resp.Body.Close()
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
			t.Fatalf("decode %s: %v", name, err)
		}
		if len(env.Result.Content) == 0 {
			return "", env.Result.IsError
		}
		return env.Result.Content[0].Text, env.Result.IsError
	}

	// 1. Acquire lease, then renew using action="renew" (alias for "heartbeat") with omitted agent_id.
	acqText, isErr := call("agent_lease", map[string]any{
		"action":   "acquire",
		"repo":     "snissn/demo",
		"resource": "branch:feat/alias-test",
		"agent_id": "agy-alias",
		"ttl_sec":  300,
	})
	if isErr {
		t.Fatalf("acquire failed: %s", acqText)
	}
	var acqRes coord.LeaseResult
	if err := json.Unmarshal([]byte(acqText), &acqRes); err != nil {
		t.Fatalf("decode acquire: %v", err)
	}
	if acqRes.Lease == nil || acqRes.Lease.LeaseID == "" {
		t.Fatalf("expected lease id, got %+v", acqRes)
	}

	renewText, isErr := call("agent_lease", map[string]any{
		"action":   "renew",
		"lease_id": acqRes.Lease.LeaseID,
		"ttl_sec":  600,
	})
	if isErr {
		t.Fatalf("action=renew failed: %s", renewText)
	}
	var renewRes coord.LeaseResult
	if err := json.Unmarshal([]byte(renewText), &renewRes); err != nil {
		t.Fatalf("decode renew: %v", err)
	}
	if renewRes.Lease == nil || renewRes.Lease.TTLSec != 600 {
		t.Fatalf("expected renewed TTLSec=600, got %+v", renewRes.Lease)
	}

	// 2. memory_retain using content= alias for body=.
	memText, isErr := call("memory_retain", map[string]any{
		"repo":    "snissn/demo",
		"kind":    "fact",
		"title":   "Alias test",
		"content": "Retained via content alias",
	})
	if isErr {
		t.Fatalf("memory_retain with content alias failed: %s", memText)
	}
	if !strings.Contains(memText, "Retained via content alias") {
		t.Fatalf("expected body to be populated from content alias, got: %s", memText)
	}
}
