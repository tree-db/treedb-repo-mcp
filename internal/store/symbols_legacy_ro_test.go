package store

import (
	"os"
	"path/filepath"
	"testing"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
)

func TestOpenReadOnly_LegacyStoreWithoutRepoSymbols(t *testing.T) {
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "legacy-store")
	cfg.DisableGitHub = true

	// Build a true pre-#57 store containing only the 5 legacy collections (no repo_symbols).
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
			Name: ColRepoChunks,
			Options: collections.CollectionOptions{
				DocumentFormat: collections.DocumentFormatJSON,
			},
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
			Name:    ColRepoFilesMeta,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		},
		{
			Name: ColGHItems,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatJSON,
				AllowArrayValuesInIndex: true,
			},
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
			Name: ColGHComments,
			Options: collections.CollectionOptions{
				DocumentFormat: collections.DocumentFormatJSON,
			},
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
			Name:    ColSyncState,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatJSON},
		},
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

	// 1. Read-only open on legacy store must succeed with s.RepoSymbols == nil.
	ro, err := Open(cfg, true)
	if err != nil {
		t.Fatalf("Open read-only on legacy store without repo_symbols failed: %v", err)
	}
	if ro.RepoSymbols != nil {
		t.Fatalf("expected ro.RepoSymbols == nil on legacy store")
	}
	summaries, err := ro.StorageSummaries()
	if err != nil {
		t.Fatalf("StorageSummaries on legacy RO store failed: %v", err)
	}
	if len(summaries) != 3 {
		t.Fatalf("expected 3 summaries without repo_symbols, got %d", len(summaries))
	}
	if got := ro.CollectionName(ro.RepoSymbols); got != "" {
		t.Fatalf("expected empty collection name for nil RepoSymbols, got %q", got)
	}
	_ = ro.TextAnalyzerFor(ro.RepoSymbols)
	if err := ro.Close(); err != nil {
		t.Fatalf("close RO store: %v", err)
	}

	// 2. RW open on the same store creates repo_symbols automatically with ZERO vector indexes or column store.
	rw, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open RW on legacy store failed: %v", err)
	}
	defer rw.Close()
	if rw.RepoSymbols == nil {
		t.Fatalf("expected rw.RepoSymbols created on RW open")
	}
	if len(rw.RepoSymbols.Meta().VectorIndexes) != 0 {
		t.Fatalf("repo_symbols must have 0 VectorIndexes, got %d", len(rw.RepoSymbols.Meta().VectorIndexes))
	}
	if cs := rw.RepoSymbols.Meta().Options.ColumnStore; cs != nil && cs.Enabled {
		t.Fatalf("repo_symbols must not enable ColumnStore")
	}
	summariesRW, err := rw.StorageSummaries()
	if err != nil {
		t.Fatalf("StorageSummaries on RW store failed: %v", err)
	}
	if len(summariesRW) != 6 {
		t.Fatalf("expected 6 summaries including repo_symbols, agent_memories, and facts, got %d", len(summariesRW))
	}
}
