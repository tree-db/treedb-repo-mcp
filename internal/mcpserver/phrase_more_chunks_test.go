package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func phrase930Padding(prefix string, funcs int) string {
	var sb strings.Builder
	for i := 0; i < funcs; i++ {
		fmt.Fprintf(&sb, "func %sPad%03d(v int) int {\n\t// filler to span multiple chunks cleanly %s_%03d\n\treturn v + %d\n}\n\n", prefix, i, prefix, i, i)
	}
	return sb.String()
}

func TestMCPPhraseSearchMoreChunksInFileAndSchema_930(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()

	longBody := "package sample\n\n" +
		"const firstClose = \"WIDGET_CLOSED\"\n\n" +
		phrase930Padding("mcpLong", 35) +
		"const secondCloseA = \"WIDGET_CLOSED\"\n" +
		"const secondCloseB = \"WIDGET_CLOSED\"\n"
	singleBody := "package sample\n\n" +
		"const singleA = \"WIDGET_CLOSED\"\n" +
		"const singleB = \"WIDGET_CLOSED\"\n"

	if err := os.WriteFile(filepath.Join(repoDir, "long.go"), []byte(longBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "single.go"), []byte(singleBody), 0o644); err != nil {
		t.Fatal(err)
	}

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
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	srv := mcpserver.New(st, nil)

	// 1. Verify tools/list schema documents phrase_search.max_per_parent.
	rawList, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var listEnv struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawList, &listEnv); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	foundPhraseTool := false
	for _, td := range listEnv.Result.Tools {
		if td.Name != "phrase_search" {
			continue
		}
		foundPhraseTool = true
		props, _ := td.InputSchema["properties"].(map[string]any)
		mp, ok := props["max_per_parent"].(map[string]any)
		if !ok {
			t.Fatalf("phrase_search schema missing max_per_parent property")
		}
		desc, _ := mp["description"].(string)
		if desc == "" || !strings.Contains(desc, "more_chunks_in_file") || !strings.Contains(desc, "1") || !strings.Contains(desc, "2") {
			t.Fatalf("phrase_search max_per_parent description should document defaults and more_chunks_in_file, got %q", desc)
		}
	}
	if !foundPhraseTool {
		t.Fatalf("phrase_search tool not found in tools/list")
	}

	// 2. Default phrase_search (locations mode, default max_per_parent=1) for both
	// exact_literal=true and exact_literal=false reports more_chunks_in_file: 1 on long.go
	// and omits more_chunks_in_file on single.go (which has match_count: 2 in 1 chunk).
	for _, exact := range []bool{true, false} {
		txt, isErr := callMCPToolRaw(t, srv, "phrase_search", map[string]any{
			"phrase":        "WIDGET_CLOSED",
			"exact_literal": exact,
		})
		if isErr {
			t.Fatalf("phrase_search(exact=%v) error: %s", exact, txt)
		}
		var rawResp struct {
			Hits []map[string]any `json:"hits"`
		}
		if err := json.Unmarshal([]byte(txt), &rawResp); err != nil {
			t.Fatalf("unmarshal raw phrase_search(exact=%v): %v\n%s", exact, err, txt)
		}
		byPath := make(map[string]map[string]any, len(rawResp.Hits))
		for _, h := range rawResp.Hits {
			p, _ := h["path"].(string)
			byPath[p] = h
		}
		longHit, ok := byPath["long.go"]
		if !ok {
			t.Fatalf("exact=%v: missing long.go hit in %s", exact, txt)
		}
		if got, ok := longHit["more_chunks_in_file"].(float64); !ok || int(got) != 1 {
			t.Fatalf("exact=%v: expected long.go more_chunks_in_file=1, got %v (hit=%v)", exact, longHit["more_chunks_in_file"], longHit)
		}
		singleHit, ok := byPath["single.go"]
		if !ok {
			t.Fatalf("exact=%v: missing single.go hit in %s", exact, txt)
		}
		if _, present := singleHit["more_chunks_in_file"]; present {
			t.Fatalf("exact=%v: expected single.go to omit more_chunks_in_file, got %v", exact, singleHit)
		}
		if mc, _ := singleHit["match_count"].(float64); int(mc) != 2 {
			t.Fatalf("exact=%v: expected single.go match_count=2, got %v", exact, singleHit)
		}

		// 3. Raising max_per_parent=5 returns both chunks of long.go with more_chunks_in_file omitted.
		txt5, isErr := callMCPToolRaw(t, srv, "phrase_search", map[string]any{
			"phrase":         "WIDGET_CLOSED",
			"exact_literal":  exact,
			"max_per_parent": 5,
		})
		if isErr {
			t.Fatalf("phrase_search(exact=%v, max_per_parent=5) error: %s", exact, txt5)
		}
		var resp5 search.Response
		if err := json.Unmarshal([]byte(txt5), &resp5); err != nil {
			t.Fatalf("unmarshal resp5: %v", err)
		}
		if strings.Contains(txt5, `"more_chunks_in_file"`) {
			t.Fatalf("exact=%v max_per_parent=5: expected more_chunks_in_file omitted everywhere, got %s", exact, txt5)
		}
		longHits := 0
		for _, h := range resp5.Hits {
			if h.Path == "long.go" {
				longHits++
			}
		}
		if longHits != 2 {
			t.Fatalf("exact=%v max_per_parent=5: expected 2 long.go hits, got %d", exact, longHits)
		}
	}
}
