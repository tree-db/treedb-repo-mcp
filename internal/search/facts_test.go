package search_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/facts"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestQueryFacts_ScalarRangeLexicalTopKAndLegacyROFallback(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed 120 rows so we can test top_k clamping (<= 100) and range/lexical queries.
	var sb strings.Builder
	sb.WriteString("id,team,score,summary\n")
	for i := 1; i <= 120; i++ {
		team := "core"
		if i%2 == 0 {
			team = "infra"
		}
		summary := fmt.Sprintf("service_%03d standard metric", i)
		if i == 77 {
			summary = "quantum_flux_capacitor anomaly detected"
		}
		sb.WriteString(fmt.Sprintf("item_%03d,%s,%d,%s\n", i, team, i*10, summary))
	}
	csvPath := filepath.Join(t.TempDir(), "items.csv")
	if err := os.WriteFile(csvPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
		Path:      csvPath,
		Namespace: "metrics",
		KeyColumn: "id",
	}); err != nil {
		t.Fatalf("SyncFacts: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. TopK > 100 is clamped to 100.
	resp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Namespace: "metrics",
		Attr:      "score",
		TopK:      500,
	})
	if err != nil {
		t.Fatalf("QueryFacts topK clamp: %v", err)
	}
	if len(resp.Hits) != 100 || !resp.Truncated {
		t.Fatalf("expected 100 clamped hits with truncated=true, got len=%d truncated=%v", len(resp.Hits), resp.Truncated)
	}

	// 2. Numeric range via value_num index.
	minV, maxV := 750.0, 780.0
	rangeResp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Namespace: "metrics",
		Attr:      "score",
		MinNum:    &minV,
		MaxNum:    &maxV,
	})
	if err != nil {
		t.Fatalf("QueryFacts range: %v", err)
	}
	if rangeResp.Mode != "range" || len(rangeResp.Hits) != 4 {
		t.Fatalf("expected 4 range hits (750,760,770,780), got mode=%q len=%d hits=%+v", rangeResp.Mode, len(rangeResp.Hits), rangeResp.Hits)
	}

	// 3. BM25F free-text query.
	lexResp, err := eng.QueryFacts(ctx, search.FactQueryOptions{
		Query:     "quantum_flux_capacitor",
		Namespace: "metrics",
	})
	if err != nil {
		t.Fatalf("QueryFacts lexical: %v", err)
	}
	if lexResp.Mode != "lexical" || len(lexResp.Hits) != 1 || lexResp.Hits[0].SubjectID != "item_077" {
		t.Fatalf("expected item_077 from lexical query, got %+v", lexResp)
	}

	// 4. Graceful nil-collection fallback (simulates legacy RO store without ColFacts).
	nilEng := search.NewEngine(nil)
	nilResp, err := nilEng.QueryFacts(ctx, search.FactQueryOptions{Query: "anything"})
	if err != nil {
		t.Fatalf("expected nil error on legacy/nil facts store, got %v", err)
	}
	if nilResp.Mode != "unavailable" || len(nilResp.Hits) != 0 {
		t.Fatalf("unexpected fallback response: %+v", nilResp)
	}
}
