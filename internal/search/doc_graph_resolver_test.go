package search

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestDocTargetResolverBoundedLegacyFallback(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		DataDir:       filepath.Join(t.TempDir(), "resolver-test"),
		RepoDir:       t.TempDir(),
		DisableGitHub: true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	for i := 0; i < 50; i++ {
		p := fmt.Sprintf("papers/doc_%03d.pdf", i)
		rec := fmt.Sprintf(`{"path":%q,"doc_title":"Doc %d","page_count":1,"doc_ids":["arxiv:2401.%05d"]}`, p, i, i)
		if _, err := doccodec.UpsertJSON(st.DocOutlines, []byte(store.EncodeParentID(p)), []byte(rec)); err != nil {
			t.Fatalf("upsert outline %d: %v", i, err)
		}
	}

	// Native doc_ids index path.
	nativeResolver := newDocTargetResolver(st)
	defer nativeResolver.Close()
	if !nativeResolver.hasDocIDsIndex {
		t.Fatalf("expected native doc_ids index on current store")
	}
	if got := nativeResolver.resolveTarget(ctx, "cites_arxiv", "arxiv:2401.00007"); got != "papers/doc_007.pdf" {
		t.Fatalf("native resolve = %q, want papers/doc_007.pdf", got)
	}
	if len(nativeResolver.resolvedCache) != 1 {
		t.Fatalf("expected 1 cached entry, got %d", len(nativeResolver.resolvedCache))
	}

	// Legacy fallback (doc_ids index absent): must only retain requested keys,
	// never materializing a full-corpus ID map in heap.
	legacyResolver := newDocTargetResolver(st)
	defer legacyResolver.Close()
	legacyResolver.hasDocIDsIndex = false

	gotBatch := legacyResolver.resolveExternalIDs(ctx, []string{"arxiv:2401.00003", "arxiv:2401.00042", "arxiv:9999.99999"})
	if gotBatch["arxiv:2401.00003"] != "papers/doc_003.pdf" {
		t.Fatalf("legacy batch 00003 = %q, want papers/doc_003.pdf", gotBatch["arxiv:2401.00003"])
	}
	if gotBatch["arxiv:2401.00042"] != "papers/doc_042.pdf" {
		t.Fatalf("legacy batch 00042 = %q, want papers/doc_042.pdf", gotBatch["arxiv:2401.00042"])
	}
	if gotBatch["arxiv:9999.99999"] != "" {
		t.Fatalf("legacy batch unknown = %q, want empty", gotBatch["arxiv:9999.99999"])
	}
	if len(legacyResolver.resolvedCache) != 3 {
		t.Fatalf("legacy fallback populated %d cache entries, want strictly 3 (requested keys only)", len(legacyResolver.resolvedCache))
	}
}
