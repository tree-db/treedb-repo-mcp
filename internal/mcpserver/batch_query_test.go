package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func initGitTestRepo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("add", ".")
	runGit("commit", "-m", "initial")
	sha := runGit("rev-parse", "HEAD")
	return dir, sha
}

func openSyncedStore(t *testing.T, repoDir string) *store.Store {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	return st
}

func TestBatchQueryHeterogeneousParallelInheritanceAndValidation(t *testing.T) {
	repoA, shaA := initGitTestRepo(t, map[string]string{
		"engine.go": strings.Join([]string{
			"package engine",
			"",
			"// exact_batch_marker_alpha for phrase search",
			"func ComputeAlpha(x int) int {",
			"\treturn x + 41",
			"}",
			"",
			"func ComputeBeta(x int) int {",
			"\treturn ComputeAlpha(x) + 1",
			"}",
			"",
		}, "\n"),
	})
	repoB, _ := initGitTestRepo(t, map[string]string{
		"other.go": strings.Join([]string{
			"package other",
			"",
			"// exact_batch_marker_other lives only in repoB",
			"func OtherOnly() int { return 99 }",
			"",
		}, "\n"),
	})

	stA := openSyncedStore(t, repoA)
	stB := openSyncedStore(t, repoB)

	srv, err := mcpserver.NewMulti([]mcpserver.RepoTarget{
		{Name: "org/repoA", Store: stA},
		{Name: "org/repoB", Store: stB},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	type batchSubResp struct {
		ID        string          `json:"id"`
		Tool      string          `json:"tool"`
		ElapsedMs float64         `json:"elapsed_ms"`
		OK        bool            `json:"ok"`
		Result    json.RawMessage `json:"result"`
		Error     string          `json:"error"`
	}
	type batchResp struct {
		ElapsedMs float64        `json:"elapsed_ms"`
		Count     int            `json:"count"`
		OKCount   int            `json:"ok_count"`
		Results   []batchSubResp `json:"results"`
	}

	// 1. Heterogeneous parallel batch_query with top-level repo & ref inheritance.
	txt, isErr := callMCPToolRaw(t, srv, "batch_query", map[string]any{
		"repo": "org/repoA",
		"ref":  shaA,
		"queries": []map[string]any{
			{
				"id":   "p1",
				"tool": "phrase_search",
				"arguments": map[string]any{
					"phrase": "exact_batch_marker_alpha",
				},
			},
			{
				// Omit id -> defaults to "q1"
				"tool": "find_symbol",
				"arguments": map[string]any{
					"names":     []string{"ComputeAlpha", "ComputeBeta"},
					"defs_only": true,
				},
			},
			{
				"id":   "c1",
				"tool": "search_code",
				"arguments": map[string]any{
					"queries": []string{"ComputeAlpha", "exact_batch_marker_alpha"},
				},
			},
			{
				// Explicit repo override to repoB (and omit ref -> inherits shaA? No, override ref:""? Use repoB without ref)
				"id":   "b_override",
				"tool": "phrase_search",
				"arguments": map[string]any{
					"repo":   "org/repoB",
					"ref":    "",
					"phrase": "exact_batch_marker_other",
				},
			},
		},
	})
	if isErr {
		t.Fatalf("batch_query unexpected error: %s", txt)
	}
	var got batchResp
	if err := json.Unmarshal([]byte(txt), &got); err != nil {
		t.Fatalf("unmarshal batch_query response: %v\nraw=%s", err, txt)
	}
	if got.Count != 4 || got.OKCount != 4 || len(got.Results) != 4 {
		t.Fatalf("expected count=4 ok_count=4, got count=%d ok_count=%d results=%+v", got.Count, got.OKCount, got.Results)
	}
	if got.ElapsedMs < 0 {
		t.Fatalf("expected top-level elapsed_ms >= 0, got %v", got.ElapsedMs)
	}
	wantIDs := []string{"p1", "q1", "c1", "b_override"}
	for i, r := range got.Results {
		if r.ID != wantIDs[i] {
			t.Fatalf("results[%d].id = %q, want %q", i, r.ID, wantIDs[i])
		}
		if !r.OK {
			t.Fatalf("results[%d] (%s) failed: %s", i, r.Tool, r.Error)
		}
		if r.ElapsedMs < 0 {
			t.Fatalf("results[%d].elapsed_ms = %v, want >= 0", i, r.ElapsedMs)
		}
		// Verify zero double-escaped JSON: result must unmarshal directly into a JSON object, not a string!
		trimmed := strings.TrimSpace(string(r.Result))
		if !strings.HasPrefix(trimmed, "{") {
			t.Fatalf("results[%d] (%s) expected raw JSON object (no double-escaping), got: %s", i, r.Tool, trimmed)
		}
		var obj map[string]any
		if err := json.Unmarshal(r.Result, &obj); err != nil {
			t.Fatalf("results[%d] (%s) result not valid JSON object: %v", i, r.Tool, err)
		}
		hits, ok := obj["hits"].([]any)
		if !ok || len(hits) == 0 {
			t.Fatalf("results[%d] (%s) expected non-empty hits, got: %s", i, r.Tool, trimmed)
		}
		// Verify ref inheritance stamped commit snapshot on repoA sub-queries.
		if i < 3 {
			snap, _ := obj["snapshot"].(map[string]any)
			if snap == nil || snap["verified_commit"] != shaA {
				t.Fatalf("results[%d] (%s) expected inherited ref snapshot verified_commit=%s, got snapshot=%v", i, r.Tool, shaA, snap)
			}
		}
	}

	// 2. Partial error isolation: one bad sub-query returns ok=false while siblings succeed.
	txtPartial, isErr := callMCPToolRaw(t, srv, "batch_query", map[string]any{
		"repo": "org/repoA",
		"queries": []map[string]any{
			{
				"id":   "good_phrase",
				"tool": "phrase_search",
				"arguments": map[string]any{
					"phrase": "exact_batch_marker_alpha",
				},
			},
			{
				"id":        "bad_symbol",
				"tool":      "find_symbol",
				"arguments": map[string]any{},
			},
			{
				"id":   "good_code",
				"tool": "search_code",
				"arguments": map[string]any{
					"query": "ComputeAlpha",
				},
			},
		},
	})
	if isErr {
		t.Fatalf("partial error batch_query should not fail top-level call: %s", txtPartial)
	}
	var partial batchResp
	if err := json.Unmarshal([]byte(txtPartial), &partial); err != nil {
		t.Fatalf("unmarshal partial batch_query: %v", err)
	}
	if partial.Count != 3 || partial.OKCount != 2 {
		t.Fatalf("expected count=3 ok_count=2, got count=%d ok_count=%d results=%+v", partial.Count, partial.OKCount, partial.Results)
	}
	if !partial.Results[0].OK || partial.Results[1].OK || partial.Results[1].Error == "" || !partial.Results[2].OK {
		t.Fatalf("unexpected partial isolation results: %+v", partial.Results)
	}

	// 2b. Top-level `repos` inheritance across multi-repo sub-queries + lock-free `search_traces` inside batch_query.
	txtRepos, isErr := callMCPToolRaw(t, srv, "batch_query", map[string]any{
		"repos": []string{"org/repoA", "org/repoB"},
		"queries": []map[string]any{
			{
				"id":   "multi_phrase",
				"tool": "phrase_search",
				"arguments": map[string]any{
					"phrases": []string{"exact_batch_marker_alpha", "exact_batch_marker_other"},
				},
			},
			{
				"id":        "traces_check",
				"tool":      "search_traces",
				"arguments": map[string]any{"limit": 5},
			},
		},
	})
	if isErr {
		t.Fatalf("batch_query repos inheritance unexpected error: %s", txtRepos)
	}
	var reposResp batchResp
	if err := json.Unmarshal([]byte(txtRepos), &reposResp); err != nil {
		t.Fatalf("unmarshal repos batch_query: %v", err)
	}
	if reposResp.Count != 2 || reposResp.OKCount != 2 {
		t.Fatalf("expected count=2 ok_count=2, got %+v", reposResp)
	}
	if !strings.Contains(string(reposResp.Results[0].Result), "engine.go") || !strings.Contains(string(reposResp.Results[0].Result), "other.go") {
		t.Fatalf("expected repos inheritance to search both org/repoA and org/repoB, got: %s", string(reposResp.Results[0].Result))
	}

	// 3. Rejection of empty queries, >16 queries, duplicate IDs, recursive batch_query, and mutating tools.
	tooMany := make([]map[string]any, 17)
	for i := range tooMany {
		tooMany[i] = map[string]any{
			"id":        fmt.Sprintf("q%d", i),
			"tool":      "phrase_search",
			"arguments": map[string]any{"phrase": "exact_batch_marker_alpha"},
		}
	}
	rejectCases := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "empty_queries",
			args: map[string]any{"queries": []map[string]any{}},
			want: "1..16",
		},
		{
			name: "too_many_queries",
			args: map[string]any{"queries": tooMany},
			want: "too many queries",
		},
		{
			name: "duplicate_ids",
			args: map[string]any{
				"queries": []map[string]any{
					{"id": "dup", "tool": "phrase_search", "arguments": map[string]any{"phrase": "a"}},
					{"id": "dup", "tool": "search_code", "arguments": map[string]any{"query": "a"}},
				},
			},
			want: "duplicate query id",
		},
		{
			name: "resolved_id_collision_default_vs_explicit",
			args: map[string]any{
				"queries": []map[string]any{
					{"tool": "phrase_search", "arguments": map[string]any{"phrase": "a"}},
					{"id": "q0", "tool": "search_code", "arguments": map[string]any{"query": "a"}},
				},
			},
			want: `duplicate query id "q0"`,
		},
		{
			name: "recursive_batch_query",
			args: map[string]any{
				"queries": []map[string]any{
					{"tool": "batch_query", "arguments": map[string]any{"queries": []map[string]any{}}},
				},
			},
			want: "not permitted",
		},
		{
			name: "mutating_register_turn",
			args: map[string]any{
				"queries": []map[string]any{
					{"tool": "register_turn", "arguments": map[string]any{"agent_id": "a", "session_id": "s"}},
				},
			},
			want: "not permitted",
		},
		{
			name: "mutating_memory_retain",
			args: map[string]any{
				"queries": []map[string]any{
					{"tool": "memory_retain", "arguments": map[string]any{"body": "nope"}},
				},
			},
			want: "not permitted",
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			respTxt, errFlag := callMCPToolRaw(t, srv, "batch_query", tc.args)
			if !errFlag {
				t.Fatalf("expected error for %s, got ok response: %s", tc.name, respTxt)
			}
			if !strings.Contains(respTxt, tc.want) {
				t.Fatalf("expected error containing %q for %s, got: %s", tc.want, tc.name, respTxt)
			}
		})
	}
}
