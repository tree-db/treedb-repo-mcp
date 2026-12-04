package store

import (
	"os"
	"path/filepath"
	"testing"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"
	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
)

func TestDocEdgesLegacyROAndRWPersistence(t *testing.T) {
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "legacy-no-doc-edges")
	cfg.DisableGitHub = true

	// 1. Build a legacy store containing only pre-doc_edges collections.
	if err := os.MkdirAll(cfg.DBDir(), 0o755); err != nil {
		t.Fatalf("mkdir dbDir: %v", err)
	}
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, cfg.DBDir())
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open legacy backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	legacyMetas := []*collections.CollectionMeta{
		{
			Name:    ColRepoChunks,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1},
			TextIndexes: []collections.TextIndexDefinition{{
				Name:            TextIndexName,
				Version:         collections.TextIndexVersionV2,
				Analyzer:        TextAnalyzer,
				AnalyzerOptions: TextAnalyzerOptions(),
				StorePositions:  true,
				Fields:          []collections.TextIndexField{{Field: "body", Weight: 1.0}},
			}},
		},
		{Name: ColRepoFilesMeta, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1}},
		{
			Name:    ColGHItems,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1, AllowArrayValuesInIndex: true},
			TextIndexes: []collections.TextIndexDefinition{{
				Name:            TextIndexName,
				Version:         collections.TextIndexVersionV2,
				Analyzer:        TextAnalyzer,
				AnalyzerOptions: TextAnalyzerOptions(),
				StorePositions:  true,
				Fields:          []collections.TextIndexField{{Field: "body", Weight: 1.0}},
			}},
		},
		{
			Name:    ColGHComments,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1},
			TextIndexes: []collections.TextIndexDefinition{{
				Name:            TextIndexName,
				Version:         collections.TextIndexVersionV2,
				Analyzer:        TextAnalyzer,
				AnalyzerOptions: TextAnalyzerOptions(),
				StorePositions:  true,
				Fields:          []collections.TextIndexField{{Field: "body", Weight: 1.0}},
			}},
		},
		{Name: ColSyncState, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1}},
	}
	for _, meta := range legacyMetas {
		if _, err := mgr.CreateCollection(meta); err != nil {
			t.Fatalf("create legacy %s: %v", meta.Name, err)
		}
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatalf("flush legacy: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("close legacy mgr: %v", err)
	}
	if err := closeDB(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// 2. Read-only open on legacy store without doc_edges succeeds with DocEdges == nil.
	ro, err := Open(cfg, true)
	if err != nil {
		t.Fatalf("Open RO without doc_edges: %v", err)
	}
	if ro.DocEdges != nil {
		t.Fatalf("expected ro.DocEdges == nil on legacy store")
	}
	if got := ro.CollectionName(ro.DocEdges); got != "" {
		t.Fatalf("expected empty CollectionName for nil DocEdges, got %q", got)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("close RO: %v", err)
	}

	// 3. RW open creates doc_edges as TemplateV1 with scalar indexes and persists records across reopen.
	rw, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open RW: %v", err)
	}
	if rw.DocEdges == nil {
		t.Fatalf("expected rw.DocEdges created on RW open")
	}
	if rw.DocEdges.Meta().Options.DocumentFormat != collections.DocumentFormatTemplateV1 {
		t.Fatalf("doc_edges format = %v, want TemplateV1", rw.DocEdges.Meta().Options.DocumentFormat)
	}
	if got := rw.CollectionName(rw.DocEdges); got != ColDocEdges {
		t.Fatalf("CollectionName(DocEdges) = %q, want %q", got, ColDocEdges)
	}
	idxSeen := make(map[string]bool)
	for _, idx := range rw.DocEdges.Meta().Indexes {
		idxSeen[idx.Name] = true
	}
	for _, wantIdx := range []string{"chunk_parent", "source_path", "target_key", "kind"} {
		if !idxSeen[wantIdx] {
			t.Fatalf("doc_edges missing required scalar index %q (got %+v)", wantIdx, rw.DocEdges.Meta().Indexes)
		}
	}

	parentID := EncodeParentID("papers/demo#1.pdf")
	id0 := []byte(chunking.ChildDocumentID(parentID, 0))
	id1 := []byte(chunking.ChildDocumentID(parentID, 1))
	doc0 := []byte(`{"chunk_parent":"` + parentID + `","source_path":"papers/demo#1.pdf","target_key":"arxiv:1706.03762","kind":"cites_arxiv","page":2,"excerpt":"see arXiv:1706.03762"}`)
	doc1 := []byte(`{"chunk_parent":"` + parentID + `","source_path":"papers/demo#1.pdf","target_key":"rfc:9110","kind":"cites_rfc","page":4,"excerpt":"HTTP Semantics RFC 9110"}`)
	if _, err := doccodec.InsertBatchJSON(rw.DocEdges, [][]byte{id0, id1}, [][]byte{doc0, doc1}); err != nil {
		t.Fatalf("InsertBatchJSON doc_edges: %v", err)
	}
	if err := rw.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("close RW: %v", err)
	}

	// 4. Reopen RO and verify indexed lookups on source_path, target_key, kind, chunk_parent.
	ro2, err := Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO: %v", err)
	}
	if ro2.DocEdges == nil {
		t.Fatalf("expected ro2.DocEdges != nil after RW creation")
	}
	bySrc, err := ro2.DocEdges.FindByIndexValue("source_path", "papers/demo#1.pdf")
	if err != nil || len(bySrc) != 2 {
		t.Fatalf("FindByIndexValue(source_path) = %d, %v; want 2", len(bySrc), err)
	}
	byTgt, err := ro2.DocEdges.FindByIndexValue("target_key", "arxiv:1706.03762")
	if err != nil || len(byTgt) != 1 {
		t.Fatalf("FindByIndexValue(target_key) = %d, %v; want 1", len(byTgt), err)
	}
	byKind, err := ro2.DocEdges.FindByIndexValue("kind", "cites_rfc")
	if err != nil || len(byKind) != 1 {
		t.Fatalf("FindByIndexValue(kind) = %d, %v; want 1", len(byKind), err)
	}
	if err := ro2.Close(); err != nil {
		t.Fatalf("close RO2: %v", err)
	}

	// 5. Reopen RW and verify DeleteChunkedDocuments removes all child edges via chunk_parent index.
	rw2, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen RW2: %v", err)
	}
	defer rw2.Close()
	delCount, err := doccodec.DeleteChunkedDocuments(rw2.DocEdges, [][]byte{[]byte(parentID)})
	if err != nil {
		t.Fatalf("DeleteChunkedDocuments(doc_edges): %v", err)
	}
	if delCount != 2 {
		t.Fatalf("DeleteChunkedDocuments deleted %d, want 2", delCount)
	}
	remaining, err := rw2.DocEdges.FindByIndexValue("source_path", "papers/demo#1.pdf")
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 remaining doc_edges after delete, got %d, %v", len(remaining), err)
	}
}
