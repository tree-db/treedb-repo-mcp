package dashboard

import (
	"bufio"
	"context"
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
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

func TestDashboardRepoAliasFiltersAcrossAgentsMemoriesAndSSE(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	makeRepo := func(name string) string {
		dir := filepath.Join(tmp, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc Run() {}\n"), 0o644); err != nil {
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
				Path:    makeRepo("astra"),
				DataDir: filepath.Join(tmp, "data", "astra"),
				Pinned:  true,
			},
			{
				Name:    "snissn/physics",
				Path:    makeRepo("physics"),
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

	// Seed a memory in snissn/astra-work and a presence record via alias snissn/kpx-work.
	astraRepo, err := md.GetRepo("snissn/astra-work")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if _, err := astraRepo.ActiveMemory().Retain(ctx, memory.RetainInput{
		Tier:  "semantic",
		Kind:  "decision",
		Title: "Canonical Alias Rule",
		Body:  "All coordination records normalize kpx-work to snissn/astra-work.",
	}); err != nil {
		t.Fatalf("Retain: %v", err)
	}

	coordSvc := md.ControlStore().Coord()
	if _, err := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
		AgentID:   "antigravity-laptop",
		SessionID: "414b3b4d-e378-4651-8f1d-b31ba2f5380d",
		Repo:      "snissn/kpx-work",
		Status:    "working",
		Summary:   "Working on #178",
	}); err != nil {
		t.Fatalf("TouchPresence: %v", err)
	}

	h := New(md)
	ts := httptest.NewServer(h)
	defer ts.Close()

	// 1. /api/agents?repo=snissn/kpx-work returns the canonical snissn/astra-work agent.
	resp, err := http.Get(ts.URL + "/api/agents?repo=snissn/kpx-work")
	if err != nil {
		t.Fatalf("GET /api/agents: %v", err)
	}
	var agentsResp struct {
		Agents []coord.AgentSummary `json:"agents"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&agentsResp); err != nil {
		t.Fatalf("decode /api/agents: %v", err)
	}
	resp.Body.Close()
	if len(agentsResp.Agents) != 1 || agentsResp.Agents[0].Repo != "snissn/astra-work" {
		t.Fatalf("expected 1 canonical agent via alias filter, got %+v", agentsResp.Agents)
	}

	// 2. /api/memories?repo=kpx-work returns the memory stored in snissn/astra-work.
	memResp, err := http.Get(ts.URL + "/api/memories?repo=kpx-work")
	if err != nil {
		t.Fatalf("GET /api/memories: %v", err)
	}
	var memBody struct {
		Memories []memory.MemoryView `json:"memories"`
	}
	if err := json.NewDecoder(memResp.Body).Decode(&memBody); err != nil {
		t.Fatalf("decode /api/memories: %v", err)
	}
	memResp.Body.Close()
	if len(memBody.Memories) != 1 || memBody.Memories[0].Title != "Canonical Alias Rule" {
		t.Fatalf("expected 1 memory via alias filter kpx-work, got %+v", memBody.Memories)
	}

	// 3. /api/messages/stream?agent_id=watcher&repo=snissn/kpx-work receives live push sent to snissn/astra-work.
	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet,
		ts.URL+"/api/messages/stream?agent_id=watcher&repo=snissn/kpx-work&session_id=99999999-aaaa-bbbb-cccc-dddddddddddd", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET /api/messages/stream: %v", err)
	}
	defer sseResp.Body.Close()

	connectedCh := make(chan struct{}, 1)
	msgCh := make(chan coord.MessageRecord, 2)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		var eventType string
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				eventType = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				data := strings.TrimPrefix(line, "data: ")
				if eventType == "connected" {
					select {
					case connectedCh <- struct{}{}:
					default:
					}
				} else if eventType == "message" {
					var m coord.MessageRecord
					if json.Unmarshal([]byte(data), &m) == nil {
						msgCh <- m
					}
				}
			}
		}
	}()

	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE connected event")
	}

	sent, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "antigravity-laptop",
		ToAgentID:   "watcher",
		Repo:        "snissn/astra-work",
		Body:        "alias-filtered SSE delivery",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	select {
	case got := <-msgCh:
		if got.ID != sent.ID || got.Repo != "snissn/astra-work" {
			t.Fatalf("unexpected SSE message: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live SSE message on alias-filtered stream")
	}
}
