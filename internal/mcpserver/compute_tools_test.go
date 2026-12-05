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

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/coord"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/mcpserver"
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
}
