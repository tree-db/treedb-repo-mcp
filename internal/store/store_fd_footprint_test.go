package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func countValueLogFiles(t *testing.T, dbDir string) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dbDir, "value_vlog", "value-*.log"))
	if err != nil {
		t.Fatalf("glob value_vlog segments: %v", err)
	}
	return len(matches)
}

func countLeafLogFiles(t *testing.T, dbDir string) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dbDir, "leaf_vlog", "value-*.log"))
	if err != nil {
		t.Fatalf("glob leaf_vlog segments: %v", err)
	}
	return len(matches)
}

func readOuterLeavesInValueLogFormatFlag(t *testing.T, dbDir string) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dbDir, "format.json"))
	if err != nil {
		t.Fatalf("read format.json: %v", err)
	}
	var doc struct {
		IndexOuterLeavesInValueLog bool `json:"index_outer_leaves_in_vlog"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal format.json: %v", err)
	}
	return doc.IndexOuterLeavesInValueLog
}

func TestStoreMaintainBoundedFDsAndFootprint(t *testing.T) {
	profiles := []struct {
		name              string
		durabilityProfile string
		embedding         config.EmbeddingConfig
		maxVlogFDs        int
		maxLeafVlogFDs    int
		maxTotalDBFDs     int // 0 skips total-DB cap when vector column_assets open additional asset files
	}{
		{name: "NoWALFast", durabilityProfile: config.DurabilityProfileNoWALFast, maxVlogFDs: 96, maxLeafVlogFDs: 64, maxTotalDBFDs: 160},
		{
			name: "CommandWALDurable",
			embedding: config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 64,
			},
			maxVlogFDs:     96,
			maxLeafVlogFDs: 64,
		},
	}

	for _, tc := range profiles {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repoDir := t.TempDir()
			cfg, err := config.DefaultConfig(repoDir)
			if err != nil {
				t.Fatal(err)
			}
			cfg.DataDir = filepath.Join(t.TempDir(), "data-"+tc.name)
			cfg.DisableGitHub = true
			cfg.DurabilityProfile = tc.durabilityProfile
			cfg.Embedding = tc.embedding

			st, err := store.Open(cfg, false)
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			defer func() {
				if st != nil {
					_ = st.Close()
				}
			}()

			const docCount = 180
			payloadPad := strings.Repeat("dispersion waveguide lattice photonics spectrum ", 18) // > 512 B to hit value log

			writeCycleDocs := func(cycle int) {
				t.Helper()
				ids := make([][]byte, docCount)
				docs := make([][]byte, docCount)
				texts := make([][]byte, docCount)
				for i := 0; i < docCount; i++ {
					path := fmt.Sprintf("docs/cycle_doc_%03d.md", i)
					ids[i] = []byte(fmt.Sprintf("%s#0", path))
					body := fmt.Sprintf("cycle_%d doc_%03d elastic electron witness %s", cycle, i, payloadPad)
					texts[i] = []byte(body)
				}
				var vecs [][]float32
				if st.HasEmbedder() {
					vecs, err = st.EmbedTexts(ctx, texts)
					if err != nil {
						t.Fatalf("cycle %d EmbedTexts: %v", cycle, err)
					}
				}
				for i := 0; i < docCount; i++ {
					path := fmt.Sprintf("docs/cycle_doc_%03d.md", i)
					doc := map[string]any{
						"path":          path,
						"title":         fmt.Sprintf("Document %03d cycle %d", i, cycle),
						"heading":       "Analysis",
						"body":          string(texts[i]),
						"chunk_parent":  path,
						"chunk_ordinal": 0,
						"meta": map[string]any{
							"top_dir":     "docs",
							"sub_dir":     "docs",
							"ext":         "md",
							"lang":        "markdown",
							"start_line":  1,
							"end_line":    12,
							"chunk_count": 1,
							"updated_at":  int64(1700000000 + cycle*1000 + i),
						},
					}
					if len(vecs) > 0 {
						doc["embedding"] = vecs[i]
					}
					raw, err := json.Marshal(doc)
					if err != nil {
						t.Fatalf("marshal doc %d: %v", i, err)
					}
					docs[i] = raw
				}
				if cycle == 0 {
					if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
						t.Fatalf("cycle %d InsertBatch: %v", cycle, err)
					}
					return
				}
				// Delete a subset and update another subset to force posting rewrites & value-log GC.
				delCount := 30
				if _, err := st.RepoChunks.DeleteBatch(ids[:delCount]); err != nil {
					t.Fatalf("cycle %d DeleteBatch: %v", cycle, err)
				}
				if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids[:delCount], docs[:delCount]); err != nil {
					t.Fatalf("cycle %d re-InsertBatch: %v", cycle, err)
				}
				for i := delCount; i < delCount+30; i++ {
					updated := docs[i]
					if _, _, err := doccodec.UpdateJSON(st.RepoChunks, ids[i], updated); err != nil {
						t.Fatalf("cycle %d Update(%d): %v", cycle, i, err)
					}
				}
			}

			var cycle0DiskBytes int64
			var cycle1VlogFDs int
			var cycle1VlogFiles int
			var cycle1LeafVlogFDs int
			var cycle1LeafFiles int

			for cycle := 0; cycle < 3; cycle++ {
				writeCycleDocs(cycle)
				if _, err := st.Maintain(ctx, true, true); err != nil {
					t.Fatalf("cycle %d Maintain(force=true, compact=true): %v", cycle, err)
				}
				summaries, err := st.StorageSummaries()
				if err != nil {
					t.Fatalf("cycle %d StorageSummaries: %v", cycle, err)
				}
				repoSum := findSummary(t, summaries, store.ColRepoChunks)
				if repoSum.LiveDocuments != docCount || repoSum.DeletedDocuments != 0 || repoSum.StalePostings != 0 || repoSum.MicroPostingBlocks != 0 || repoSum.DeltaPostingBlocks != 0 {
					t.Fatalf("cycle %d unexpected repo_chunks summary: %+v", cycle, repoSum)
				}

				if !readOuterLeavesInValueLogFormatFlag(t, cfg.DBDir()) {
					t.Fatalf("cycle %d expected format.json index_outer_leaves_in_vlog=true", cycle)
				}

				diskBytes := st.DiskUsageBytes()
				vlogFiles := countValueLogFiles(t, cfg.DBDir())
				leafFiles := countLeafLogFiles(t, cfg.DBDir())
				if leafFiles == 0 {
					t.Fatalf("cycle %d expected leaf_vlog segments with IndexOuterLeavesInValueLog=true", cycle)
				}
				fdCensus := inspectDBFDs(t, cfg.DBDir())
				t.Logf("cycle=%d disk_bytes=%d vlog_files=%d leaf_files=%d fd_supported=%v db_open_fds=%d db_vlog_fds=%d db_leaf_fds=%d db_deleted_fds=%d db_deleted_vlog_fds=%d db_deleted_leaf_fds=%d",
					cycle, diskBytes, vlogFiles, leafFiles, fdCensus.Supported, fdCensus.DBOpenFDs, fdCensus.DBOpenVlogFDs, fdCensus.DBOpenLeafVlogFDs, fdCensus.DBDeletedFDs, fdCensus.DBDeletedVlogFDs, fdCensus.DBDeletedLeafVlogFDs)

				if fdCensus.Supported {
					if fdCensus.DBDeletedVlogFDs != 0 {
						t.Fatalf("cycle %d leaked %d deleted value_vlog FDs: %v", cycle, fdCensus.DBDeletedVlogFDs, fdCensus.DeletedPaths)
					}
					if fdCensus.DBDeletedLeafVlogFDs != 0 {
						t.Fatalf("cycle %d leaked %d deleted leaf_vlog FDs: %v", cycle, fdCensus.DBDeletedLeafVlogFDs, fdCensus.DeletedPaths)
					}
					if fdCensus.DBOpenVlogFDs > tc.maxVlogFDs {
						t.Fatalf("cycle %d DB value_vlog FDs=%d exceeds bound %d", cycle, fdCensus.DBOpenVlogFDs, tc.maxVlogFDs)
					}
					if fdCensus.DBOpenLeafVlogFDs > tc.maxLeafVlogFDs {
						t.Fatalf("cycle %d DB leaf_vlog FDs=%d exceeds bound %d", cycle, fdCensus.DBOpenLeafVlogFDs, tc.maxLeafVlogFDs)
					}
					if tc.maxTotalDBFDs > 0 && fdCensus.DBOpenFDs > tc.maxTotalDBFDs {
						t.Fatalf("cycle %d DB open FDs=%d exceeds bound %d", cycle, fdCensus.DBOpenFDs, tc.maxTotalDBFDs)
					}
				}

				switch cycle {
				case 0:
					cycle0DiskBytes = diskBytes
				case 1:
					cycle1VlogFDs = fdCensus.DBOpenVlogFDs
					cycle1VlogFiles = vlogFiles
					cycle1LeafVlogFDs = fdCensus.DBOpenLeafVlogFDs
					cycle1LeafFiles = leafFiles
				default:
					if vlogFiles > cycle1VlogFiles+8 {
						t.Fatalf("cycle %d value_vlog segment count grew unbounded: %d (cycle1=%d)", cycle, vlogFiles, cycle1VlogFiles)
					}
					if leafFiles > cycle1LeafFiles+8 {
						t.Fatalf("cycle %d leaf_vlog segment count grew unbounded: %d (cycle1=%d)", cycle, leafFiles, cycle1LeafFiles)
					}
					if fdCensus.Supported && fdCensus.DBOpenVlogFDs > cycle1VlogFDs+16 {
						t.Fatalf("cycle %d value_vlog FDs grew across steady-state maintenance: %d (cycle1=%d)", cycle, fdCensus.DBOpenVlogFDs, cycle1VlogFDs)
					}
					if fdCensus.Supported && fdCensus.DBOpenLeafVlogFDs > cycle1LeafVlogFDs+16 {
						t.Fatalf("cycle %d leaf_vlog FDs grew across steady-state maintenance: %d (cycle1=%d)", cycle, fdCensus.DBOpenLeafVlogFDs, cycle1LeafVlogFDs)
					}
				}
				// A single unrotated leaf_vlog segment on low-core runners can absorb all 3
				// tiny 180-doc cycles (~2.8 MiB vs ~700 KiB cycle0) before hitting segment
				// rotation/pack thresholds; keep a modest 6 MiB floor while capping growth
				// relative to cycle0 on larger profiles.
				maxDiskBytes := max(cycle0DiskBytes*3, 6<<20)
				if runtime.GOOS != "linux" {
					// Non-Linux platforms (e.g. darwin) skip cross-parent no-replace
					// leaf-generation packing in non-exhaustive CompactStorage, so small
					// partial-mutation cycles retain earlier partially-live leaf_vlog
					// generations until fully dead.
					maxDiskBytes = max(cycle0DiskBytes*5, 6<<20)
				}
				if cycle > 0 && diskBytes > maxDiskBytes {
					t.Fatalf("cycle %d disk usage grew unexpectedly: %d bytes (cycle0=%d bytes, max=%d)", cycle, diskBytes, cycle0DiskBytes, maxDiskBytes)
				}
			}

			// On Linux, TreeDB's indexGhostManager holds retired index.db.bak generations
			// for a ~5s grace window before unmapping; confirm all deleted DB FDs drain to 0.
			if fdCensus := inspectDBFDs(t, cfg.DBDir()); fdCensus.Supported && fdCensus.DBDeletedFDs > 0 {
				deadline := time.Now().Add(10 * time.Second)
				for time.Now().Before(deadline) {
					fdCensus = inspectDBFDs(t, cfg.DBDir())
					if fdCensus.DBDeletedFDs == 0 {
						break
					}
					time.Sleep(250 * time.Millisecond)
				}
				if fdCensus.DBDeletedFDs != 0 {
					t.Fatalf("deleted DB FDs did not drain after ghost grace period: count=%d paths=%v", fdCensus.DBDeletedFDs, fdCensus.DeletedPaths)
				}
			}

			// Close and reopen RW + RO to verify bounded FDs on reopen (no lane-254 inflation) and search parity.
			if err := st.Close(); err != nil {
				t.Fatalf("close RW store: %v", err)
			}
			st = nil

			verifyReopen := func(label string, readOnly bool) {
				t.Helper()
				reopened, err := store.Open(cfg, readOnly)
				if err != nil {
					t.Fatalf("%s Open(readOnly=%v): %v", label, readOnly, err)
				}
				defer func() {
					if err := reopened.Close(); err != nil {
						t.Fatalf("%s Close: %v", label, err)
					}
				}()

				fdCensus := inspectDBFDs(t, cfg.DBDir())
				if fdCensus.Supported {
					if fdCensus.DBDeletedFDs != 0 {
						t.Fatalf("%s leaked %d deleted DB FDs on reopen: %v", label, fdCensus.DBDeletedFDs, fdCensus.DeletedPaths)
					}
					if fdCensus.DBOpenVlogFDs > 64 {
						t.Fatalf("%s reopen value_vlog FDs=%d exceeds bound 64 (possible lane-254 inflation)", label, fdCensus.DBOpenVlogFDs)
					}
					if fdCensus.DBOpenLeafVlogFDs > 32 {
						t.Fatalf("%s reopen leaf_vlog FDs=%d exceeds bound 32", label, fdCensus.DBOpenLeafVlogFDs)
					}
					if tc.maxTotalDBFDs > 0 && fdCensus.DBOpenFDs > tc.maxTotalDBFDs {
						t.Fatalf("%s reopen DB open FDs=%d exceeds bound %d", label, fdCensus.DBOpenFDs, tc.maxTotalDBFDs)
					}
				}

				eng := search.NewEngine(reopened)
				codeRes, err := eng.SearchCode(ctx, search.CodeOptions{
					Query:   "cycle_2 elastic electron",
					TopK:    10,
					Explain: true,
				})
				if err != nil || len(codeRes.Hits) == 0 {
					t.Fatalf("%s SearchCode failed: hits=%d err=%v", label, len(codeRes.Hits), err)
				}
				phRes, err := eng.PhraseSearch(ctx, search.PhraseOptions{
					Phrase:  "elastic electron",
					Slop:    0,
					TopK:    10,
					Explain: true,
				})
				if err != nil || len(phRes.Hits) == 0 || len(phRes.Notes) != 0 {
					t.Fatalf("%s PhraseSearch failed: hits=%d notes=%v err=%v", label, len(phRes.Hits), phRes.Notes, err)
				}
			}

			verifyReopen("reopen_rw", false)
			verifyReopen("reopen_ro", true)
		})
	}
}

func TestOpenExistingInlineOuterLeafDBCompatibility(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-legacy-inline-leaves")
	cfg.DisableGitHub = true

	// Create a pre-M2 Layout-(A) DB with IndexOuterLeavesInValueLog=false and RootStoragePager.
	dbDir := cfg.DBDir()
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyOpts := treedb.OptionsFor(treedb.ProfileNoWALFast, dbDir)
	legacyOpts.IndexOuterLeavesInValueLog = false
	legacyOpts.ValueLog.PointerThreshold = 512
	legacyOpts.BackgroundCheckpointInterval = -1
	legacyOpts.BackgroundCheckpointIdleDuration = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(legacyOpts)
	if err != nil {
		t.Fatalf("open legacy backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	createLegacy := func(meta *collections.CollectionMeta) *collections.Collection {
		t.Helper()
		if _, err := mgr.CreateCollection(meta); err != nil {
			t.Fatalf("create legacy collection %q: %v", meta.Name, err)
		}
		col, err := mgr.OpenCollection(meta.Name)
		if err != nil {
			t.Fatalf("open legacy collection %q: %v", meta.Name, err)
		}
		return col
	}
	repoCol := createLegacy(&collections.CollectionMeta{
		Name: store.ColRepoChunks,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatJSON,
			DataRootStoragePolicy:   collections.RootStoragePager,
			IndexStateStoragePolicy: collections.RootStoragePager,
		},
		Indexes: []collections.IndexDefinition{
			{Name: "top_dir", Field: "meta.top_dir", ValueType: collections.IndexValueString},
			{Name: "sub_dir", Field: "meta.sub_dir", ValueType: collections.IndexValueString},
			{Name: "ext", Field: "meta.ext", ValueType: collections.IndexValueString},
			{Name: "lang", Field: "meta.lang", ValueType: collections.IndexValueString},
			{Name: "path", Field: "path", ValueType: collections.IndexValueString},
			{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
			{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
		},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: store.TextAnalyzerOptions(),
			StorePositions:  true,
			Fields: []collections.TextIndexField{
				{Field: "title", Weight: 3.0},
				{Field: "heading", Weight: 2.5},
				{Field: "path", Weight: 2.0},
				{Field: "body", Weight: 1.0},
			},
		}},
	})
	_ = createLegacy(&collections.CollectionMeta{
		Name: store.ColRepoFilesMeta,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatJSON,
			DataRootStoragePolicy:   collections.RootStoragePager,
			IndexStateStoragePolicy: collections.RootStoragePager,
		},
	})
	_ = createLegacy(&collections.CollectionMeta{
		Name: store.ColGHItems,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatJSON,
			AllowArrayValuesInIndex: true,
			DataRootStoragePolicy:   collections.RootStoragePager,
			IndexStateStoragePolicy: collections.RootStoragePager,
		},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: store.TextAnalyzerOptions(),
			StorePositions:  true,
			Fields: []collections.TextIndexField{
				{Field: "title", Weight: 3.5},
				{Field: "body", Weight: 1.0},
			},
		}},
	})
	_ = createLegacy(&collections.CollectionMeta{
		Name: store.ColGHComments,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatJSON,
			DataRootStoragePolicy:   collections.RootStoragePager,
			IndexStateStoragePolicy: collections.RootStoragePager,
		},
		TextIndexes: []collections.TextIndexDefinition{{
			Name:            store.TextIndexName,
			Version:         collections.TextIndexVersionV2,
			Analyzer:        collections.TextAnalyzerSimple,
			AnalyzerOptions: store.TextAnalyzerOptions(),
			StorePositions:  true,
			Fields: []collections.TextIndexField{
				{Field: "body", Weight: 1.0},
			},
		}},
	})
	_ = createLegacy(&collections.CollectionMeta{
		Name: store.ColSyncState,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatJSON,
			DataRootStoragePolicy:   collections.RootStoragePager,
			IndexStateStoragePolicy: collections.RootStoragePager,
		},
	})

	legacyDoc, err := json.Marshal(map[string]any{
		"path":          "docs/legacy.md",
		"title":         "Legacy Inline Leaf",
		"heading":       "Compatibility",
		"body":          "legacy inline outer leaf compatibility witness " + strings.Repeat("dispersion waveguide ", 40),
		"chunk_parent":  "docs/legacy.md",
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"top_dir":     "docs",
			"sub_dir":     "docs",
			"ext":         "md",
			"lang":        "markdown",
			"start_line":  1,
			"end_line":    10,
			"chunk_count": 1,
			"updated_at":  int64(1700000001),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repoCol.Insert([]byte("docs/legacy.md#0"), legacyDoc); err != nil {
		t.Fatalf("legacy insert: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatalf("legacy FlushAll: %v", err)
	}
	if _, err := mgr.MaintainTextIndexes(ctx, collections.TextIndexMaintenanceOptions{Force: true, RunStorageCompaction: true}); err != nil {
		t.Fatalf("legacy MaintainTextIndexes: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("close legacy mgr: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	if readOuterLeavesInValueLogFormatFlag(t, dbDir) {
		t.Fatalf("expected legacy DB format.json index_outer_leaves_in_vlog=false")
	}

	verifyQuery := func(label string, st *store.Store, wantPath string) {
		t.Helper()
		eng := search.NewEngine(st)
		phRes, err := eng.PhraseSearch(ctx, search.PhraseOptions{
			Phrase:  "inline outer leaf",
			Slop:    0,
			TopK:    5,
			Explain: true,
		})
		if err != nil || len(phRes.Hits) == 0 || phRes.Hits[0].Path != wantPath || len(phRes.Notes) != 0 {
			t.Fatalf("%s PhraseSearch failed: hits=%+v notes=%v err=%v", label, phRes.Hits, phRes.Notes, err)
		}
	}

	// 1. Open existing Layout-(A) DB in read-only mode.
	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("open legacy DB read-only: %v", err)
	}
	verifyQuery("legacy_ro", roSt, "docs/legacy.md")
	if err := roSt.Close(); err != nil {
		t.Fatalf("close legacy RO: %v", err)
	}

	// 2. Open existing Layout-(A) DB in read-write mode, write a new doc, maintain, and query.
	rwSt, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open legacy DB read-write: %v", err)
	}
	verifyQuery("legacy_rw_before_write", rwSt, "docs/legacy.md")
	newDoc, err := json.Marshal(map[string]any{
		"path":          "docs/added.md",
		"title":         "Post-Upgrade Write",
		"heading":       "Append",
		"body":          "post upgrade compressed leaf witness " + strings.Repeat("photonic lattice ", 40),
		"chunk_parent":  "docs/added.md",
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"top_dir":     "docs",
			"sub_dir":     "docs",
			"ext":         "md",
			"lang":        "markdown",
			"start_line":  1,
			"end_line":    10,
			"chunk_count": 1,
			"updated_at":  int64(1700000002),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rwSt.RepoChunks.Insert([]byte("docs/added.md#0"), newDoc); err != nil {
		t.Fatalf("insert into legacy DB: %v", err)
	}
	if _, err := rwSt.Maintain(ctx, true, true); err != nil {
		t.Fatalf("maintain legacy DB: %v", err)
	}
	verifyQuery("legacy_rw_after_maintain", rwSt, "docs/legacy.md")
	if err := rwSt.Close(); err != nil {
		t.Fatalf("close legacy RW: %v", err)
	}

	// 3. Reopen RO after RW write + maintain to confirm both old and new docs remain searchable.
	roAfter, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen legacy DB RO after RW maintain: %v", err)
	}
	defer roAfter.Close()
	verifyQuery("legacy_ro_after_rw", roAfter, "docs/legacy.md")
	eng := search.NewEngine(roAfter)
	phNew, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase:  "compressed leaf witness",
		Slop:    0,
		TopK:    5,
		Explain: true,
	})
	if err != nil || len(phNew.Hits) == 0 || phNew.Hits[0].Path != "docs/added.md" || len(phNew.Notes) != 0 {
		t.Fatalf("legacy_ro_after_rw new doc PhraseSearch failed: hits=%+v notes=%v err=%v", phNew.Hits, phNew.Notes, err)
	}
}
