package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func countValueLogFiles(t *testing.T, dbDir string) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dbDir, "maindb", "value_vlog", "value-*.log"))
	if err != nil {
		t.Fatalf("glob value_vlog segments: %v", err)
	}
	return len(matches)
}

func TestStoreMaintainBoundedFDsAndFootprint(t *testing.T) {
	profiles := []struct {
		name          string
		embedding     config.EmbeddingConfig
		maxVlogFDs    int
		maxTotalDBFDs int // 0 skips total-DB cap when vector column_assets open additional asset files
	}{
		{name: "NoWALFast", maxVlogFDs: 96, maxTotalDBFDs: 120},
		{
			name: "CommandWALDurable",
			embedding: config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 64,
			},
			maxVlogFDs: 96,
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
					if _, err := st.RepoChunks.InsertBatch(ids, docs); err != nil {
						t.Fatalf("cycle %d InsertBatch: %v", cycle, err)
					}
					return
				}
				// Delete a subset and update another subset to force posting rewrites & value-log GC.
				delCount := 30
				if _, err := st.RepoChunks.DeleteBatch(ids[:delCount]); err != nil {
					t.Fatalf("cycle %d DeleteBatch: %v", cycle, err)
				}
				if _, err := st.RepoChunks.InsertBatch(ids[:delCount], docs[:delCount]); err != nil {
					t.Fatalf("cycle %d re-InsertBatch: %v", cycle, err)
				}
				for i := delCount; i < delCount+30; i++ {
					updated := docs[i]
					if _, _, err := st.RepoChunks.Update(ids[i], func([]byte) ([]byte, bool, error) {
						return updated, true, nil
					}); err != nil {
						t.Fatalf("cycle %d Update(%d): %v", cycle, i, err)
					}
				}
			}

			var cycle0DiskBytes int64
			var cycle1VlogFDs int
			var cycle1VlogFiles int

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

				diskBytes := st.DiskUsageBytes()
				vlogFiles := countValueLogFiles(t, cfg.DBDir())
				fdCensus := inspectDBFDs(t, cfg.DBDir())
				t.Logf("cycle=%d disk_bytes=%d vlog_files=%d fd_supported=%v db_open_fds=%d db_vlog_fds=%d db_deleted_fds=%d db_deleted_vlog_fds=%d",
					cycle, diskBytes, vlogFiles, fdCensus.Supported, fdCensus.DBOpenFDs, fdCensus.DBOpenVlogFDs, fdCensus.DBDeletedFDs, fdCensus.DBDeletedVlogFDs)

				if fdCensus.Supported {
					if fdCensus.DBDeletedVlogFDs != 0 {
						t.Fatalf("cycle %d leaked %d deleted value_vlog FDs: %v", cycle, fdCensus.DBDeletedVlogFDs, fdCensus.DeletedPaths)
					}
					if fdCensus.DBOpenVlogFDs > tc.maxVlogFDs {
						t.Fatalf("cycle %d DB value_vlog FDs=%d exceeds bound %d", cycle, fdCensus.DBOpenVlogFDs, tc.maxVlogFDs)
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
				default:
					if vlogFiles > cycle1VlogFiles+8 {
						t.Fatalf("cycle %d value_vlog segment count grew unbounded: %d (cycle1=%d)", cycle, vlogFiles, cycle1VlogFiles)
					}
					if fdCensus.Supported && fdCensus.DBOpenVlogFDs > cycle1VlogFDs+16 {
						t.Fatalf("cycle %d value_vlog FDs grew across steady-state maintenance: %d (cycle1=%d)", cycle, fdCensus.DBOpenVlogFDs, cycle1VlogFDs)
					}
				}
				if cycle > 0 && diskBytes > cycle0DiskBytes*3 {
					t.Fatalf("cycle %d disk usage grew unexpectedly: %d bytes (cycle0=%d bytes)", cycle, diskBytes, cycle0DiskBytes)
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
