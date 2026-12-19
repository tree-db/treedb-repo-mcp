package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestMultiRepoPhraseSearchExactFirstAndUniqueParents_527(t *testing.T) {
	ctx := context.Background()

	mkRepo := func(files map[string]string) (*store.Store, *search.Engine) {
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
		cfg, err := config.DefaultConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatal(err)
		}
		return st, search.NewEngine(st)
	}

	// repo-a sorts first alphabetically and has loose identifier matches with higher BM25.
	stA, engA := mkRepo(map[string]string{
		"src/a.ts": "export const WidgetMapPoint = widget_map_points; // .widgets-map-popup widgets map\n",
	})
	// repo-b sorts second alphabetically but contains the exact literal widgets/map.
	stB, engB := mkRepo(map[string]string{
		"src/b.ts": "export const endpoint = \"widgets/map\";\n",
	})

	srv, err := NewMulti([]RepoTarget{
		{Name: "org/repo-a", Store: stA, Engine: engA},
		{Name: "org/repo-b", Store: stB, Engine: engB},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	argBytes, err := json.Marshal(map[string]any{
		"phrase": "widgets/map",
		"repos":  []string{"org/repo-a", "org/repo-b"},
		"top_k":  10,
	})
	if err != nil {
		t.Fatal(err)
	}
	res := srv.dispatchTool(ctx, "phrase_search", argBytes)
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("phrase_search failed: isErr=%v content=%+v", res.IsError, res.Content)
	}
	raw := res.Content[0].Text
	var resp search.Response
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal phrase_search response: %v\nraw=%s", err, raw)
	}
	if len(resp.Hits) != 2 {
		t.Fatalf("expected 2 hits across both repos, got %d (%+v)", len(resp.Hits), resp.Hits)
	}
	if resp.Hits[0].Repo != "org/repo-b" {
		t.Fatalf("expected exact-literal hit in org/repo-b at rank 1, got repo=%q path=%q", resp.Hits[0].Repo, resp.Hits[0].Path)
	}
	if resp.Stats == nil || resp.Stats.UniqueParents != 2 {
		t.Fatalf("expected multi-repo stats.unique_parents=2, got %+v", resp.Stats)
	}
	if resp.Stats.CandidatesEvaluated < 2 {
		t.Fatalf("expected multi-repo stats.candidates_evaluated >= 2, got %+v", resp.Stats)
	}
}
