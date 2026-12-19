package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestReviewContext_FlagsMissingCoChangeSibling(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Build 4 historical commits that always change encoder.go and decoder.go together.
	for i := 1; i <= 4; i++ {
		writeFile("encoder.go", fmt.Sprintf("package demo\n\nfunc Encode(v int) int { return v + %d }\n", i))
		writeFile("decoder.go", fmt.Sprintf("package demo\n\nfunc Decode(v int) int { return v - %d }\n", i))
		runGitCommit(t, repoDir, "add", ".")
		runGitCommit(t, repoDir, "commit", "-m", fmt.Sprintf("codec v%d", i))
	}
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Index TreeDB at baseSHA (SyncRepo runs incremental co-change mining).
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// PR branch modifies encoder.go WITHOUT updating decoder.go.
	runGitCommit(t, repoDir, "checkout", "-b", "feat/missing-sibling")
	writeFile("encoder.go", "package demo\n\nfunc Encode(v int) int { return v + 42 }\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "update encoder only")
	onlyEncoderSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Second commit also updates decoder.go -> sibling is no longer missing.
	writeFile("decoder.go", "package demo\n\nfunc Decode(v int) int { return v - 42 }\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "update decoder too")
	bothSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	runGitCommit(t, repoDir, "checkout", "main")

	eng := search.NewEngine(st)
	ctx := context.Background()

	// 1. Missing sibling must be surfaced with exact stats and omitempty wire JSON.
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     onlyEncoderSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(onlyEncoder): %v", err)
	}
	if len(res.MissingCoChanges) != 1 {
		t.Fatalf("expected 1 missing co-change hint, got %+v", res.MissingCoChanges)
	}
	got := res.MissingCoChanges[0]
	if got.File != "decoder.go" || got.TriggeredBy != "encoder.go" || got.CoChangeCount != 4 || got.FileCount != 4 || got.Probability != 1.0 {
		t.Fatalf("unexpected missing co-change hint: %+v", got)
	}
	if len(res.ChangedSymbols) != 1 || !res.ChangedSymbols[0].IsExported || !res.ChangedSymbols[0].IsPublicAPI {
		t.Fatalf("expected #537 IsExported/IsPublicAPI preserved on Encode, got %+v", res.ChangedSymbols)
	}

	wire, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	if !strings.Contains(string(wire), `"missing_cochanges"`) {
		t.Fatalf("expected missing_cochanges on wire, got: %s", string(wire))
	}

	// Verify direct TreeDB lookup latency is well under 5ms.
	qStart := time.Now()
	hints, err := st.QueryMissingCoChanges([]string{"encoder.go"}, store.DefaultCoChangeMinCount, store.DefaultCoChangeMinProb, store.DefaultCoChangeLimit)
	qElapsed := time.Since(qStart)
	if err != nil || len(hints) != 1 {
		t.Fatalf("QueryMissingCoChanges: hints=%+v err=%v", hints, err)
	}
	if qElapsed >= 5*time.Millisecond {
		t.Fatalf("expected < 5ms co-change lookup, got %v", qElapsed)
	}
	t.Logf("co-change lookup latency: %v", qElapsed)

	// 2. When both encoder.go and decoder.go are changed, missing_cochanges must be empty & omitted.
	resBoth, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     bothSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(both): %v", err)
	}
	if len(resBoth.MissingCoChanges) != 0 {
		t.Fatalf("expected no missing co-changes when both touched, got %+v", resBoth.MissingCoChanges)
	}
	wireBoth, err := json.Marshal(resBoth)
	if err != nil {
		t.Fatalf("marshal both response: %v", err)
	}
	if strings.Contains(string(wireBoth), `"missing_cochanges"`) {
		t.Fatalf("expected missing_cochanges omitted when empty, got: %s", string(wireBoth))
	}
}
