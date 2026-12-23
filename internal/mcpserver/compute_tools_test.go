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
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
)

func TestComputeHostAndLeaseMCPTools(t *testing.T) {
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

	// Register laptop + host185 + ephemeral EC2 bench box via compute_host.
	for _, host := range []map[string]any{
		{"action": "register", "host_id": "laptop", "kind": "local", "os": "darwin", "ssh_target": "local", "cores": 12, "mem_total_gb": 36, "max_slots": 2, "tags": []string{"macos"}},
		{"action": "register", "host_id": "host185", "kind": "lan", "os": "linux", "ssh_target": "mikers@192.168.0.185", "cores": 32, "mem_total_gb": 128, "max_slots": 6, "tags": []string{"linux", "bench"}},
		{"action": "register", "host_id": "ec2-1", "kind": "cloud", "provider": "aws", "instance_type": "c7i.4xlarge", "ssh_target": "ubuntu@54.1.2.3", "cores": 16, "mem_total_gb": 32, "max_slots": 4, "ttl_sec": 3600, "tags": []string{"ec2", "bench", "linux"}},
	} {
		txt, isErr := call("compute_host", host)
		if isErr {
			t.Fatalf("compute_host register %v failed: %s", host["host_id"], txt)
		}
	}

	// Acquire via auto_pick for go-test-race -> should pick host185.
	acqTxt, isErr := call("compute_lease", map[string]any{
		"action":    "acquire",
		"auto_pick": true,
		"agent_id":  "agy-test",
		"workload":  "go-test-race",
		"repo":      "snissn/demo",
		"task_ref":  "PR#1",
	})
	if isErr {
		t.Fatalf("compute_lease acquire failed: %s", acqTxt)
	}
	var acqRes coord.ComputeLeaseResult
	if err := json.Unmarshal([]byte(acqTxt), &acqRes); err != nil {
		t.Fatalf("decode acquire: %v", err)
	}
	if !acqRes.Acquired || acqRes.Host == nil || acqRes.Host.HostID != "host185" || acqRes.RecommendedGoP < 1 {
		t.Fatalf("unexpected acquire result: %+v", acqRes)
	}

	// Push critical swap pressure on host185 -> next recommend picks laptop.
	pTxt, isErr := call("compute_host", map[string]any{
		"action":        "report_pressure",
		"host_id":       "host185",
		"swap_pressure": "critical",
		"mem_avail_gb":  2.0,
		"load1":         40.0,
	})
	if isErr {
		t.Fatalf("report_pressure failed: %s", pTxt)
	}
	recTxt, isErr := call("compute_lease", map[string]any{
		"action":   "recommend",
		"workload": "go-build",
	})
	if isErr || !strings.Contains(recTxt, `"host_id":"laptop"`) {
		t.Fatalf("expected recommend to pick laptop while host185 critical, got isErr=%v body=%s", isErr, recTxt)
	}

	// Renew and release the lease.
	renTxt, isErr := call("compute_lease", map[string]any{
		"action":   "renew",
		"lease_id": acqRes.Lease.LeaseID,
		"agent_id": "agy-test",
		"ttl_sec":  1200,
	})
	if isErr || !strings.Contains(renTxt, `"renewed":true`) {
		t.Fatalf("renew failed: isErr=%v body=%s", isErr, renTxt)
	}
	relTxt, isErr := call("compute_lease", map[string]any{
		"action":   "release",
		"lease_id": acqRes.Lease.LeaseID,
		"agent_id": "agy-test",
	})
	if isErr || !strings.Contains(relTxt, `"released":true`) {
		t.Fatalf("release failed: isErr=%v body=%s", isErr, relTxt)
	}

	// Test FIFO waitlist + 60s ack-to-accept offer flow via MCP tool.
	// Clear host185 critical pressure so host185 is eligible, then occupy it exclusively.
	_, isErr = call("compute_host", map[string]any{
		"action":        "report_pressure",
		"host_id":       "host185",
		"swap_pressure": "normal",
		"mem_avail_gb":  64.0,
		"load1":         1.0,
	})
	if isErr {
		t.Fatalf("reset host185 pressure failed")
	}
	exclTxt, isErr := call("compute_lease", map[string]any{
		"action":    "acquire",
		"host_id":   "host185",
		"agent_id":  "agy-bench",
		"workload":  "bench",
		"exclusive": true,
	})
	if isErr || !strings.Contains(exclTxt, `"acquired":true`) {
		t.Fatalf("exclusive acquire failed: isErr=%v body=%s", isErr, exclTxt)
	}
	var exclRes coord.ComputeLeaseResult
	if err := json.Unmarshal([]byte(exclTxt), &exclRes); err != nil {
		t.Fatalf("decode exclusive acquire: %v", err)
	}

	// Second agent queues for host185 with wait_if_busy=true.
	qTxt, isErr := call("compute_lease", map[string]any{
		"action":       "acquire",
		"host_id":      "host185",
		"agent_id":     "agy-waiter",
		"workload":     "go-test-race",
		"wait_if_busy": true,
		"wait_ttl_sec": 300,
	})
	if isErr || !strings.Contains(qTxt, `"queued":true`) {
		t.Fatalf("wait_if_busy acquire failed: isErr=%v body=%s", isErr, qTxt)
	}

	// status action exposes waitlist_count=1.
	stTxt, isErr := call("compute_lease", map[string]any{"action": "status"})
	if isErr || !strings.Contains(stTxt, `"waitlist_count":1`) {
		t.Fatalf("status expected waitlist_count=1, got isErr=%v body=%s", isErr, stTxt)
	}

	// Release exclusive lease -> auto-offers pending_ack to agy-waiter.
	_, isErr = call("compute_lease", map[string]any{
		"action":   "release",
		"lease_id": exclRes.Lease.LeaseID,
		"agent_id": "agy-bench",
	})
	if isErr {
		t.Fatalf("release exclusive lease failed")
	}
	listTxt, isErr := call("compute_lease", map[string]any{
		"action":   "list",
		"host_id":  "host185",
		"agent_id": "agy-waiter",
		"status":   "pending_ack",
	})
	if isErr {
		t.Fatalf("list pending_ack failed: %s", listTxt)
	}
	var listEnv struct {
		Leases []coord.ComputeLeaseRecord `json:"leases"`
	}
	if err := json.Unmarshal([]byte(listTxt), &listEnv); err != nil || len(listEnv.Leases) != 1 {
		t.Fatalf("expected 1 pending_ack lease, got err=%v body=%s", err, listTxt)
	}

	// Accept offer via MCP tool.
	accTxt, isErr := call("compute_lease", map[string]any{
		"action":   "accept",
		"lease_id": listEnv.Leases[0].LeaseID,
		"agent_id": "agy-waiter",
	})
	if isErr || !strings.Contains(accTxt, `"accepted":true`) || !strings.Contains(accTxt, `"acquired":true`) {
		t.Fatalf("accept failed: isErr=%v body=%s", isErr, accTxt)
	}

	// Affirm via MCP tool: empty reason rejected, valid reason succeeds.
	affErrTxt, isErr := call("compute_lease", map[string]any{
		"action":   "affirm",
		"lease_id": listEnv.Leases[0].LeaseID,
		"agent_id": "agy-waiter",
		"reason":   "",
	})
	if !isErr || !strings.Contains(affErrTxt, "reason is required") {
		t.Fatalf("expected empty-reason affirm to fail, got isErr=%v body=%s", isErr, affErrTxt)
	}
	affTxt, isErr := call("compute_lease", map[string]any{
		"action":   "affirm",
		"lease_id": listEnv.Leases[0].LeaseID,
		"agent_id": "agy-waiter",
		"reason":   "go test -race 60% complete, ETA 8m",
	})
	if isErr {
		t.Fatalf("affirm failed: %s", affTxt)
	}
	var affRes coord.ComputeLeaseResult
	if err := json.Unmarshal([]byte(affTxt), &affRes); err != nil {
		t.Fatalf("decode affirm result: %v (%s)", err, affTxt)
	}
	if !affRes.Affirmed || !affRes.Renewed || affRes.Lease == nil ||
		affRes.Lease.AffirmCount != 1 || affRes.Lease.LastAffirmReason != "go test -race 60% complete, ETA 8m" {
		t.Fatalf("unexpected affirm result: %+v", affRes)
	}
}

func TestMCPAgentAndComputeLeaseListIncludeStale(t *testing.T) {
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

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	md.ControlStore().Coord().SetNowFunc(func() time.Time { return now })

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

	// Register a compute host.
	if txt, isErr := call("compute_host", map[string]any{
		"action":    "register",
		"host_id":   "host185",
		"kind":      "lan",
		"cores":     16,
		"max_slots": 6,
	}); isErr {
		t.Fatalf("register host185 failed: %s", txt)
	}

	// Acquire 1 short-TTL (will become stale) + 1 long-TTL (remains active) for both agent_lease and compute_lease.
	if txt, isErr := call("agent_lease", map[string]any{
		"action":   "acquire",
		"resource": "issue:stale-1",
		"repo":     "snissn/demo",
		"agent_id": "agy-stale",
		"ttl_sec":  60,
	}); isErr {
		t.Fatalf("acquire stale agent lease: %s", txt)
	}
	if txt, isErr := call("agent_lease", map[string]any{
		"action":   "acquire",
		"resource": "issue:active-1",
		"repo":     "snissn/demo",
		"agent_id": "agy-active",
		"ttl_sec":  1800,
	}); isErr {
		t.Fatalf("acquire active agent lease: %s", txt)
	}
	if txt, isErr := call("compute_lease", map[string]any{
		"action":   "acquire",
		"host_id":  "host185",
		"agent_id": "agy-stale",
		"workload": "go-build",
		"ttl_sec":  60,
	}); isErr {
		t.Fatalf("acquire stale compute lease: %s", txt)
	}
	if txt, isErr := call("compute_lease", map[string]any{
		"action":   "acquire",
		"host_id":  "host185",
		"agent_id": "agy-active",
		"workload": "go-build",
		"ttl_sec":  1800,
	}); isErr {
		t.Fatalf("acquire active compute lease: %s", txt)
	}

	// Advance clock by 5 minutes so the 60s leases expire (become stale) while 1800s leases stay active.
	now = now.Add(5 * time.Minute)

	// 1. agent_lease(action="list") default hides stale leases and returns stale_count=1.
	txt, isErr := call("agent_lease", map[string]any{"action": "list"})
	if isErr {
		t.Fatalf("agent_lease list default failed: %s", txt)
	}
	var agentList struct {
		Leases     []coord.LeaseRecord `json:"leases"`
		Count      int                 `json:"count"`
		StaleCount int                 `json:"stale_count"`
	}
	if err := json.Unmarshal([]byte(txt), &agentList); err != nil {
		t.Fatalf("unmarshal agent_lease list default: %v (%s)", err, txt)
	}
	if agentList.Count != 1 || len(agentList.Leases) != 1 || agentList.StaleCount != 1 || agentList.Leases[0].Resource != "issue:active-1" {
		t.Fatalf("agent_lease list default expected 1 active + stale_count=1, got %+v", agentList)
	}

	// 2. agent_lease(action="list", include_stale=true) returns both active and stale.
	txt, isErr = call("agent_lease", map[string]any{"action": "list", "include_stale": true})
	if isErr {
		t.Fatalf("agent_lease list include_stale=true failed: %s", txt)
	}
	agentList = struct {
		Leases     []coord.LeaseRecord `json:"leases"`
		Count      int                 `json:"count"`
		StaleCount int                 `json:"stale_count"`
	}{}
	if err := json.Unmarshal([]byte(txt), &agentList); err != nil {
		t.Fatalf("unmarshal agent_lease list include_stale=true: %v (%s)", err, txt)
	}
	if agentList.Count != 2 || len(agentList.Leases) != 2 || agentList.StaleCount != 1 {
		t.Fatalf("agent_lease list include_stale=true expected 2 leases + stale_count=1, got %+v", agentList)
	}

	// 3. agent_lease(action="list", status="stale") returns stale lease explicitly.
	txt, isErr = call("agent_lease", map[string]any{"action": "list", "status": "stale"})
	if isErr {
		t.Fatalf("agent_lease list status=stale failed: %s", txt)
	}
	agentList = struct {
		Leases     []coord.LeaseRecord `json:"leases"`
		Count      int                 `json:"count"`
		StaleCount int                 `json:"stale_count"`
	}{}
	if err := json.Unmarshal([]byte(txt), &agentList); err != nil {
		t.Fatalf("unmarshal agent_lease list status=stale: %v (%s)", err, txt)
	}
	if agentList.Count != 1 || len(agentList.Leases) != 1 || agentList.StaleCount != 1 || agentList.Leases[0].Resource != "issue:stale-1" {
		t.Fatalf("agent_lease list status=stale expected 1 stale lease, got %+v", agentList)
	}

	// 4. agent_lease(action="inspect") still sees stale lease.
	if txt, isErr = call("agent_lease", map[string]any{"action": "inspect", "resource": "issue:stale-1"}); isErr || !strings.Contains(txt, `"state":"stale"`) {
		t.Fatalf("agent_lease inspect stale failed: isErr=%v body=%s", isErr, txt)
	}

	// 5. compute_lease(action="list") default hides stale leases and returns stale_count=1.
	txt, isErr = call("compute_lease", map[string]any{"action": "list"})
	if isErr {
		t.Fatalf("compute_lease list default failed: %s", txt)
	}
	var compList struct {
		Leases     []coord.ComputeLeaseRecord `json:"leases"`
		Count      int                        `json:"count"`
		StaleCount int                        `json:"stale_count"`
	}
	if err := json.Unmarshal([]byte(txt), &compList); err != nil {
		t.Fatalf("unmarshal compute_lease list default: %v (%s)", err, txt)
	}
	if compList.Count != 1 || len(compList.Leases) != 1 || compList.StaleCount != 1 || compList.Leases[0].HolderAgentID != "agy-active" {
		t.Fatalf("compute_lease list default expected 1 active + stale_count=1, got %+v", compList)
	}

	// 6. compute_lease(action="list", include_stale=true) returns both active and stale.
	txt, isErr = call("compute_lease", map[string]any{"action": "list", "include_stale": true})
	if isErr {
		t.Fatalf("compute_lease list include_stale=true failed: %s", txt)
	}
	compList = struct {
		Leases     []coord.ComputeLeaseRecord `json:"leases"`
		Count      int                        `json:"count"`
		StaleCount int                        `json:"stale_count"`
	}{}
	if err := json.Unmarshal([]byte(txt), &compList); err != nil {
		t.Fatalf("unmarshal compute_lease list include_stale=true: %v (%s)", err, txt)
	}
	if compList.Count != 2 || len(compList.Leases) != 2 || compList.StaleCount != 1 {
		t.Fatalf("compute_lease list include_stale=true expected 2 leases + stale_count=1, got %+v", compList)
	}

	// 7. compute_lease(action="list", status="stale") returns stale lease explicitly.
	txt, isErr = call("compute_lease", map[string]any{"action": "list", "status": "stale"})
	if isErr {
		t.Fatalf("compute_lease list status=stale failed: %s", txt)
	}
	compList = struct {
		Leases     []coord.ComputeLeaseRecord `json:"leases"`
		Count      int                        `json:"count"`
		StaleCount int                        `json:"stale_count"`
	}{}
	if err := json.Unmarshal([]byte(txt), &compList); err != nil {
		t.Fatalf("unmarshal compute_lease list status=stale: %v (%s)", err, txt)
	}
	if compList.Count != 1 || len(compList.Leases) != 1 || compList.StaleCount != 1 || compList.Leases[0].HolderAgentID != "agy-stale" {
		t.Fatalf("compute_lease list status=stale expected 1 stale lease, got %+v", compList)
	}

	// 8. compute_lease(action="status") / ComputePoolSnapshot still exposes stale_leases=1 for dashboard visibility.
	if txt, isErr = call("compute_lease", map[string]any{"action": "status"}); isErr || !strings.Contains(txt, `"stale_leases":1`) {
		t.Fatalf("compute_lease status expected stale_leases=1, got isErr=%v body=%s", isErr, txt)
	}

	// 9. Regression: stale_count is computed BEFORE applying limit truncation
	//    (2 active + 1 stale with limit=1 must still report stale_count=1 for both
	//    include_stale=false and include_stale=true).
	if txt, isErr = call("agent_lease", map[string]any{
		"action":   "acquire",
		"resource": "issue:active-2",
		"repo":     "snissn/demo",
		"agent_id": "agy-active-2",
		"ttl_sec":  1800,
	}); isErr {
		t.Fatalf("acquire second active agent lease: %s", txt)
	}
	for _, includeStale := range []bool{false, true} {
		txt, isErr = call("agent_lease", map[string]any{
			"action":        "list",
			"limit":         1,
			"include_stale": includeStale,
		})
		if isErr {
			t.Fatalf("agent_lease list limit=1 include_stale=%v failed: %s", includeStale, txt)
		}
		agentList = struct {
			Leases     []coord.LeaseRecord `json:"leases"`
			Count      int                 `json:"count"`
			StaleCount int                 `json:"stale_count"`
		}{}
		if err := json.Unmarshal([]byte(txt), &agentList); err != nil {
			t.Fatalf("unmarshal agent_lease list limit=1 include_stale=%v: %v (%s)", includeStale, err, txt)
		}
		if agentList.Count != 1 || len(agentList.Leases) != 1 || agentList.StaleCount != 1 {
			t.Fatalf("agent_lease list limit=1 include_stale=%v expected count=1 stale_count=1, got %+v", includeStale, agentList)
		}
	}

	// 10. agent_lease(action="override") for another lease than the one there is now changes nothing.
	for name, value := range map[string]any{"expected_lease_id": "lease-before", "expected_fence_token": 7} {
		txt, isErr = call("agent_lease", map[string]any{
			"action": "override", "resource": "issue:active-2", "agent_id": "agy-other", "reason": "test", "force": true, name: value,
		})
		if isErr || !strings.Contains(txt, `"conflict":"LEASE_CHANGED"`) || !strings.Contains(txt, `"holder_agent_id":"agy-active-2"`) {
			t.Fatalf("agent_lease override with %s: want LEASE_CHANGED, got isErr=%v body=%s", name, isErr, txt)
		}
	}
	for _, empty := range []map[string]any{{"expected_lease_id": ""}, {"expected_lease_id": nil}, {"expected_fence_token": 0}, {"expected_fence_token": nil}} {
		args := map[string]any{"action": "override", "resource": "issue:active-2", "agent_id": "agy-other", "reason": "test", "force": true}
		for name, value := range empty {
			args[name] = value
		}
		if txt, isErr = call("agent_lease", args); !isErr {
			t.Fatalf("agent_lease override with %v: want an error, got %s", empty, txt)
		}
	}
	// Other actions do not care: some clients send every field.
	if txt, isErr = call("agent_lease", map[string]any{"action": "list", "expected_lease_id": "", "expected_fence_token": 0}); isErr {
		t.Fatalf("agent_lease list with empty expectations: %s", txt)
	}
}

func TestMCPComputeLeaseMultiHostAndTagSelectors(t *testing.T) {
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

	for _, h := range []map[string]any{
		{"action": "register", "host_id": "laptop", "kind": "local", "os": "darwin", "cores": 8, "mem_total_gb": 16, "max_slots": 1, "tags": []string{"macos"}},
		{"action": "register", "host_id": "host111", "kind": "lan", "os": "linux", "cores": 16, "mem_total_gb": 29, "max_slots": 4, "tags": []string{"bench", "gpu", "linux"}},
		{"action": "register", "host_id": "host171", "kind": "lan", "os": "linux", "cores": 10, "mem_total_gb": 30, "max_slots": 3, "tags": []string{"bench", "gpu", "linux"}},
	} {
		if txt, isErr := call("compute_host", h); isErr {
			t.Fatalf("register host %v failed: %s", h["host_id"], txt)
		}
	}

	// host_ids=["host171","laptop"] selects host171 over laptop.
	txt, isErr := call("compute_lease", map[string]any{
		"action":        "acquire",
		"host_ids":      []string{"host171", "laptop"},
		"exclude_hosts": []string{"laptop"},
		"agent_id":      "agy-sel-1",
		"workload":      "go-build",
	})
	if isErr {
		t.Fatalf("acquire with host_ids/exclude_hosts failed: %s", txt)
	}
	var acq coord.ComputeLeaseResult
	if err := json.Unmarshal([]byte(txt), &acq); err != nil || !acq.Acquired || acq.Host == nil || acq.Host.HostID != "host171" {
		t.Fatalf("expected acquired on host171, got err=%v res=%+v", err, acq)
	}

	// require_any_tags=["macos","nonexistent"] recommends laptop via MCP tool.
	recTxt, isErr := call("compute_lease", map[string]any{
		"action":           "recommend",
		"require_any_tags": []string{"macos", "nonexistent"},
		"workload":         "go-build",
	})
	if isErr {
		t.Fatalf("recommend with require_any_tags failed: %s", recTxt)
	}
	var rec coord.ComputeRecommendation
	if err := json.Unmarshal([]byte(recTxt), &rec); err != nil || rec.Recommended == nil || rec.Recommended.Host.HostID != "laptop" {
		t.Fatalf("expected laptop recommendation, got err=%v rec=%+v", err, rec)
	}
}
