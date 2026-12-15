package dashboard

import (
	"bytes"
	stdgzip "compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	snissngzip "github.com/tree-db/compress/gzip"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func initBenchGitRepo(b *testing.B, dir string) {
	b.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Bench Repo\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=bench",
			"GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=bench",
			"GIT_COMMITTER_EMAIL=bench@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v: %s", args, err, string(out))
		}
	}
	run("init", "-q")
	run("add", "README.md")
	run("commit", "-q", "-m", "init")
}

func setupPerfBenchHandler(b *testing.B) (*Handler, func()) {
	b.Helper()
	tmp := b.TempDir()
	noGH := true
	noWatch := true

	const numRepos = 8
	entries := make([]config.RepoEntry, 0, numRepos)
	repoNames := make([]string, 0, numRepos)
	for i := 0; i < numRepos; i++ {
		name := fmt.Sprintf("snissn/repo-%d", i)
		repoNames = append(repoNames, name)
		dir := filepath.Join(tmp, fmt.Sprintf("repo-%d", i))
		initBenchGitRepo(b, dir)
		entries = append(entries, config.RepoEntry{
			Name:    name,
			Path:    dir,
			DataDir: filepath.Join(tmp, "data", fmt.Sprintf("repo-%d-db", i)),
			Pinned:  i < 3,
		})
	}

	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:    repoNames[0],
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		AllowRepoAdmin: true,
		RepoIdleTTL:    "14d",
		Defaults:       config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos:          entries,
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		b.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		b.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{})
	if err != nil {
		b.Fatal(err)
	}

	ctx := context.Background()
	cs := md.ControlStore()
	coordSvc := cs.Coord()

	// Seed 800 MCP events (matching live production scale ~821 events/24h).
	tools := []string{"search_code", "find_symbol", "get_file_context", "memory_pack", "register_turn", "phrase_search"}
	clients := []string{"antigravity", "codex", "claude-code"}
	models := []string{"gemini-4-neon-medium", "gpt-5-codex", "claude-sonnet-4"}
	argsBlob := `{"query":"find_symbol ControlStore DashboardSnapshotFiltered","repo":"snissn/repo-0","top_k":12,"response_mode":"passage","include_context":true}`
	respBlob := `{"hits":[{"path":"internal/telemetry/control_store.go","score":12.4,"snippet":"func (c *ControlStore) DashboardSnapshotFiltered(now time.Time, window time.Duration, repo string, turnLimit, eventLimit int)"}]}`
	for i := 0; i < 800; i++ {
		_ = cs.RecordEvent(telemetry.EventInput{
			Tool:            tools[i%len(tools)],
			Repo:            repoNames[i%numRepos],
			AgentID:         fmt.Sprintf("agy-worker-%02d", i%20),
			SessionID:       fmt.Sprintf("sess-%02d", i%25),
			Host:            "Michaels-Laptop-2",
			ClientName:      clients[i%len(clients)],
			Harness:         clients[i%len(clients)],
			Model:           models[i%len(models)],
			Mode:            "hybrid",
			QueryPreview:    fmt.Sprintf("query sample %d", i),
			ArgsSanitized:   argsBlob,
			ResponsePreview: respBlob,
			RequestBytes:    len(argsBlob),
			ResponseBytes:   len(respBlob),
			LatencyMs:       int64(2 + (i % 40)),
			Hits:            5,
			ZeroHits:        i%19 == 0,
			IsError:         i%37 == 0,
			ErrorMsg: func() string {
				if i%37 == 0 {
					return "unknown repo"
				}
				return ""
			}(),
		})
	}

	// Seed 140 turns (matching live production scale ~145 turns).
	for i := 0; i < 140; i++ {
		_, err := cs.RecordTurn(ctx, telemetry.TurnInput{
			AgentID:   fmt.Sprintf("agy-worker-%02d", i%20),
			SessionID: fmt.Sprintf("sess-%02d", i%25),
			Host:      "Michaels-Laptop-2",
			Repo:      repoNames[i%numRepos],
			Branch:    "main",
			TaskRef:   fmt.Sprintf("PR#%d", 100+i%50),
			Status:    "working",
			Summary:   fmt.Sprintf("Checkpoint turn %d verifying TreeDB dashboard throughput", i),
		})
		if err != nil {
			b.Fatal(err)
		}
	}

	// Seed 24 presence rows with token/cache metrics.
	for i := 0; i < 24; i++ {
		_, err := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
			AgentID:   fmt.Sprintf("agy-worker-%02d", i),
			SessionID: fmt.Sprintf("sess-%02d", i),
			Host:      "Michaels-Laptop-2",
			Client:    clients[i%len(clients)],
			Model:     models[i%len(models)],
			Repo:      repoNames[i%numRepos],
			Branch:    "main",
			Status: func() string {
				if i < 6 {
					return "working"
				}
				return "idle"
			}(),
			Summary:          fmt.Sprintf("Active agent summary %d", i),
			LastTool:         "run_command",
			TokenInputTotal:  500_000_000,
			TokenCacheRead:   480_000_000,
			TokenOutputTotal: 2_000_000,
			LLMCalls:         500,
			LLMCacheHits:     470,
		})
		if err != nil {
			b.Fatal(err)
		}
	}

	// Seed 2 global memories (matching live server state).
	if gm := md.GlobalMemory(); gm != nil {
		for i := 0; i < 2; i++ {
			_, _ = gm.Retain(ctx, memory.RetainInput{
				Namespace:          "global",
				Kind:               "decision",
				Title:              fmt.Sprintf("Global invariant %d", i),
				Body:               "Keep individual dashboard endpoints fast and observable.",
				VerificationStatus: "owner_confirmed",
				SourceAgentID:      "owner",
			})
		}
	}

	// Seed 1 message.
	_, _ = coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "owner",
		ToAgentID:   "agy-worker-00",
		Repo:        repoNames[0],
		Subject:     "Status check",
		Body:        "Report benchmark results",
	})

	h := New(md)
	return h, func() { _ = md.Close() }
}

func BenchmarkDashboardEndpoints(b *testing.B) {
	h, cleanup := setupPerfBenchHandler(b)
	defer cleanup()

	endpoints := []struct {
		name string
		path string
	}{
		{"dashboard", "/api/dashboard?window=24h"},
		{"overview_uncached", "/api/overview?window=24h&fresh=1"},
		{"overview_warm", "/api/overview?window=24h"},
		{"activity-log", "/api/activity-log?window=24h&limit=120"},
		{"memories", "/api/memories?limit=100"},
		{"events", "/api/events?window=24h&limit=100"},
		{"agents", "/api/agents?window=24h&limit=100"},
		{"agents_now", "/api/agents?view=now&limit=100"},
		{"sessions", "/api/sessions?window=24h&limit=60"},
		{"schema-health", "/api/schema-health"},
		{"messages", "/api/messages?limit=100"},
		{"leases", "/api/leases?limit=100"},
	}

	for _, ep := range endpoints {
		b.Run(ep.name, func(b *testing.B) {
			b.ReportAllocs()
			var lastBytes int
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, ep.path, nil)
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("%s returned %d", ep.path, rec.Code)
				}
				lastBytes = rec.Body.Len()
			}
			b.ReportMetric(float64(lastBytes), "payload_B")
		})
	}

	b.Run("concurrent_burst_9", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			var wg sync.WaitGroup
			wg.Add(len(endpoints))
			for _, ep := range endpoints {
				ep := ep
				go func() {
					defer wg.Done()
					rec := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodGet, ep.path, nil)
					h.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						b.Errorf("%s returned %d", ep.path, rec.Code)
					}
				}()
			}
			wg.Wait()
		}
	})

	// Compare stdlib compress/gzip vs github.com/snissn/compress/gzip on real /api/dashboard JSON.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/dashboard?window=24h", nil))
	payload := rec.Body.Bytes()

	b.Run("gzip_stdlib_dashboard_payload", func(b *testing.B) {
		b.ReportAllocs()
		gw, _ := stdgzip.NewWriterLevel(io.Discard, stdgzip.BestSpeed)
		var buf bytes.Buffer
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			buf.Reset()
			gw.Reset(&buf)
			_, _ = gw.Write(payload)
			_ = gw.Close()
		}
		b.ReportMetric(float64(buf.Len()), "compressed_B")
	})
	b.Run("gzip_snissn_dashboard_payload", func(b *testing.B) {
		b.ReportAllocs()
		gw, _ := snissngzip.NewWriterLevel(io.Discard, snissngzip.BestSpeed)
		var buf bytes.Buffer
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			buf.Reset()
			gw.Reset(&buf)
			_, _ = gw.Write(payload)
			_ = gw.Close()
		}
		b.ReportMetric(float64(buf.Len()), "compressed_B")
	})
}
