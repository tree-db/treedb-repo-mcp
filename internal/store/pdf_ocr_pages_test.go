package store_test

import (
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestPDFOCRPagesBudget(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const sha = "abc123"
	const fp = "liteparse-v1+ocr:auto:v1@150dpi"

	// Pages 1 (4B) and 2 (5B) fit inside 10B; page 3 (4B) exceeds and is omitted whole;
	// page 4 (1B) fits inside the remaining 1B budget.
	pages := map[int]string{
		1: "aaaa",
		2: "bbbbb",
		3: "cccc",
		4: "d",
	}
	if err := st.PutPDFOCRPagesWithBudget("a.pdf", sha, fp, pages, 10); err != nil {
		t.Fatalf("PutPDFOCRPagesWithBudget: %v", err)
	}
	got, ok, err := st.GetPDFOCRPages("a.pdf", sha, fp)
	if err != nil || !ok {
		t.Fatalf("GetPDFOCRPages: ok=%v err=%v", ok, err)
	}
	if len(got) != 3 || got[1] != "aaaa" || got[2] != "bbbbb" || got[4] != "d" {
		t.Fatalf("unexpected bounded pages: %+v", got)
	}
	if _, exists := got[3]; exists {
		t.Fatalf("page 3 should have been omitted whole, got %+v", got)
	}

	// Single oversized page writes nothing.
	if err := st.PutPDFOCRPagesWithBudget("big.pdf", sha, fp, map[int]string{1: "123456"}, 5); err != nil {
		t.Fatalf("PutPDFOCRPagesWithBudget oversized: %v", err)
	}
	if _, ok, err := st.GetPDFOCRPages("big.pdf", sha, fp); err != nil || ok {
		t.Fatalf("oversized single page should not be cached: ok=%v err=%v", ok, err)
	}
}
