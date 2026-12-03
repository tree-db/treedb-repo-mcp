package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
)

func TestDocOutlinesLegacyROAndRWPersistence(t *testing.T) {
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "legacy-no-doc-outlines")
	cfg.DisableGitHub = true

	// 1. Build a legacy store containing only pre-doc_outlines collections.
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

	// 2. Read-only open on legacy store without doc_outlines succeeds with DocOutlines == nil.
	ro, err := Open(cfg, true)
	if err != nil {
		t.Fatalf("Open RO without doc_outlines: %v", err)
	}
	if ro.DocOutlines != nil {
		t.Fatalf("expected ro.DocOutlines == nil on legacy store")
	}
	if got := ro.CollectionName(ro.DocOutlines); got != "" {
		t.Fatalf("expected empty CollectionName for nil DocOutlines, got %q", got)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("close RO: %v", err)
	}

	// 3. RW open creates doc_outlines as TemplateV1 and persists records across reopen.
	rw, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open RW: %v", err)
	}
	if rw.DocOutlines == nil {
		t.Fatalf("expected rw.DocOutlines created on RW open")
	}
	if rw.DocOutlines.Meta().Options.DocumentFormat != collections.DocumentFormatTemplateV1 {
		t.Fatalf("doc_outlines format = %v, want TemplateV1", rw.DocOutlines.Meta().Options.DocumentFormat)
	}
	if got := rw.CollectionName(rw.DocOutlines); got != ColDocOutlines {
		t.Fatalf("CollectionName(DocOutlines) = %q, want %q", got, ColDocOutlines)
	}
	docID := []byte(EncodeParentID("papers/demo#1.pdf"))
	payload := []byte(`{"path":"papers/demo#1.pdf","doc_title":"Demo Paper","page_count":3}`)
	if _, err := doccodec.UpsertJSON(rw.DocOutlines, docID, payload); err != nil {
		t.Fatalf("upsert doc_outline: %v", err)
	}
	if err := rw.Checkpoint(); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("close RW: %v", err)
	}

	// 4. Reopen RO and verify persisted doc_outlines record is readable.
	ro2, err := Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO: %v", err)
	}
	defer ro2.Close()
	if ro2.DocOutlines == nil {
		t.Fatalf("expected ro2.DocOutlines != nil after RW creation")
	}
	got, err := doccodec.GetJSON(ro2.DocOutlines, docID)
	if err != nil {
		t.Fatalf("GetJSON doc_outlines: %v", err)
	}
	if !strings.Contains(string(got), "Demo Paper") {
		t.Fatalf("persisted doc_outlines mismatch: got %s", string(got))
	}
}
