package autoreview

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestGuardMemoryWriter_AndTouchedInvariantsFromMatches(t *testing.T) {
	tmp := t.TempDir()
	cfg, err := config.DefaultConfig("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.RepoDir = ""
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	memSvc := memory.NewService(st)
	writer := NewGuardMemoryWriter(memSvc)
	if writer == nil {
		t.Fatal("expected non-nil GuardMemoryWriter")
	}

	cand := GuardMemoryCandidate{
		Kind:            GuardMemoryKindInvariant,
		Repo:            "tree-db/treedb-repo-mcp",
		Title:           "TryClaim nil guard",
		Body:            "Callers validate claim != nil before calling TryClaim.",
		LinkedPaths:     []string{"internal/store/claim.go"},
		LinkedSymbols:   []string{"TryClaim"},
		LinkedCommitSHA: strings.Repeat("b", 40),
	}
	if err := writer.WriteGuardMemory(context.Background(), cand); err != nil {
		t.Fatalf("WriteGuardMemory: %v", err)
	}

	matches, err := memSvc.MatchTouchedInvariants(context.Background(), memory.TouchedInvariantOptions{
		ChangedSymbols: []string{"TryClaim"},
	})
	if err != nil {
		t.Fatalf("MatchTouchedInvariants: %v", err)
	}
	if len(matches) != 1 || matches[0].Memory.Title != "TryClaim nil guard" || matches[0].MatchKind != "symbol" {
		t.Fatalf("unexpected persisted guard invariant matches: %+v", matches)
	}
	converted := TouchedInvariantsFromMatches(matches)
	if len(converted) != 1 || converted[0].ID != matches[0].Memory.ID {
		t.Fatalf("TouchedInvariantsFromMatches mismatch: %+v", converted)
	}
	if NewGuardMemoryWriter(nil) != nil {
		t.Fatal("expected nil GuardMemoryWriter for nil memory service")
	}
}
