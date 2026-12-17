package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("README.md", "# Quantum Lattice Atlas\n\nOverview of local measurement-dependent Bell inequality witness.\n")
	mustWrite("docs/theory.md", "# Theory\n\n## Elastic Electron\n\nThe elastic electron carrier satisfies reciprocal dynamics and produces durable records.\n\n"+strings.Repeat("Appendix note on reciprocal field dynamics and phase transport. \n", 120))
	mustWrite("src/solver.go", "package solver\n\n// ComputeBellCHSH computes the CHSH correlation witness.\nfunc ComputeBellCHSH(a, b float64) float64 { return a + b }\n")
	mustWrite("proofs/bell.lean", "theorem chsh_bound : True := by\n  -- elastic electron formal lemma\n  trivial\n")
	mustWrite("src/embedded_blob.py", "# Helper with embedded base64 fixture\nBLOB = \""+strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVowMTIzNDU2Nzg5", 220)+"\"\ndef decode_fixture():\n    return BLOB\n")
	// Files that MUST be excluded by default:
	mustWrite("data/results.json", `{"elastic_electron_json_only": 12345}`)
	mustWrite("data/metrics.csv", "col1,col2\nelastic_electron_csv_only,42\n")
	mustWrite("data/weights.npz", "PK\x03\x04\x00\x00binary_payload_elastic_electron")

	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-q")
	runGit("remote", "add", "origin", "https://github.com/acme/demo-repo.git")
	runGit("add", ".")
	runGit("commit", "-q", "-m", "initial commit")
	return dir
}

func mockGitHubGraphQLServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body.Query, "issues(") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
					"repository": map[string]any{
						"issues": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []any{
								map[string]any{
									"id":        "I_101",
									"number":    101,
									"title":     "Investigate elastic electron CHSH witness",
									"body":      "We observed local measurement-dependent correlations approaching 2 sqrt(2). " + strings.Repeat("Detailed derivation paragraph for bell inequality witness. ", 150),
									"state":     "OPEN",
									"url":       "https://github.com/acme/demo-repo/issues/101",
									"createdAt": "2026-10-01T10:00:00Z",
									"updatedAt": "2026-10-05T12:00:00Z",
									"author":    map[string]any{"login": "alice"},
									"labels":    map[string]any{"nodes": []any{map[string]any{"name": "physics"}, map[string]any{"name": "bell"}}},
									"comments": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
										"nodes": []any{
											map[string]any{
												"id":        "IC_1",
												"body":      "Automated summary: elastic electron CI check passed.",
												"url":       "https://github.com/acme/demo-repo/issues/101#issuecomment-1",
												"createdAt": "2026-10-02T08:00:00Z",
												"updatedAt": "2026-10-02T08:00:00Z",
												"author":    map[string]any{"login": "github-actions[bot]"},
											},
											map[string]any{
												"id":        "IC_2",
												"body":      "Human analysis of elastic electron phase drift and CHSH witness.",
												"url":       "https://github.com/acme/demo-repo/issues/101#issuecomment-2",
												"createdAt": "2026-10-03T09:00:00Z",
												"updatedAt": "2026-10-03T09:00:00Z",
												"author":    map[string]any{"login": "bob"},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		if strings.Contains(body.Query, "pullRequests(") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []any{
								map[string]any{
									"id":        "PR_202",
									"number":    202,
									"title":     "Implement ComputeBellCHSH solver",
									"body":      "Adds CHSH correlation witness helper in Go.",
									"state":     "MERGED",
									"url":       "https://github.com/acme/demo-repo/pull/202",
									"createdAt": "2026-10-04T10:00:00Z",
									"updatedAt": "2026-10-06T12:00:00Z",
									"mergedAt":  "2026-10-06T12:00:00Z",
									"author":    map[string]any{"login": "alice"},
									"labels":    map[string]any{"nodes": []any{map[string]any{"name": "solver"}}},
									"files":     map[string]any{"nodes": []any{map[string]any{"path": "src/solver.go"}}},
									"comments": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
										"nodes":    []any{},
									},
									"reviews": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
										"nodes": []any{
											map[string]any{
												"id":          "PRR_1",
												"body":        "LGTM on the CHSH solver implementation.",
												"state":       "APPROVED",
												"url":         "https://github.com/acme/demo-repo/pull/202#pullrequestreview-1",
												"submittedAt": "2026-10-06T11:00:00Z",
												"author":      map[string]any{"login": "carol"},
											},
										},
									},
									"reviewThreads": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
										"nodes": []any{
											map[string]any{
												"path": "src/solver.go",
												"line": 4,
												"comments": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []any{
														map[string]any{
															"id":        "PRRC_1",
															"body":      "Bot nit: check floating point normalization in CHSH.",
															"url":       "https://github.com/acme/demo-repo/pull/202#discussion_r1",
															"createdAt": "2026-10-05T15:00:00Z",
															"updatedAt": "2026-10-05T15:00:00Z",
															"author":    map[string]any{"login": "chatgpt-codex-connector"},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		http.Error(w, "unexpected graphql query", http.StatusBadRequest)
	}))
}

func mockOpenAIEmbedServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i, text := range req.Input {
			lower := strings.ToLower(text)
			vec := []float32{0.1, 0.1, 0.1, 0.1}
			if strings.Contains(lower, "elastic") || strings.Contains(lower, "electron") {
				vec[0] = 0.95
			}
			if strings.Contains(lower, "chsh") || strings.Contains(lower, "bell") {
				vec[1] = 0.95
			}
			if strings.Contains(lower, "lean") || strings.Contains(lower, "theorem") {
				vec[2] = 0.95
			}
			if strings.Contains(lower, "solver") || strings.Contains(lower, "go") {
				vec[3] = 0.95
			}
			data[i] = map[string]any{"index": i, "embedding": vec}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
}

func TestEndToEndIngestSearchFiltersHybridAndReopen(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)
	ghSrv := mockGitHubGraphQLServer(t)
	defer ghSrv.Close()
	embSrv := mockOpenAIEmbedServer(t)
	defer embSrv.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = "acme/demo-repo"
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 4,
		BaseURL:    embSrv.URL,
		Model:      "test-embed-4d",
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	// 1. Ingest repo files (verify JSON/CSV/NPZ excluded)
	rStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("sync repo: %v", err)
	}
	if rStats.FilesIndexed != 5 {
		t.Fatalf("expected 4 prose/code files indexed, got %+v", rStats)
	}
	if rStats.FilesSkipped < 3 {
		t.Fatalf("expected json/csv/npz skipped, got %+v", rStats)
	}

	// Second sync should be zero-work unchanged.
	rStats2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("second sync repo: %v", err)
	}
	if rStats2.FilesIndexed != 0 || rStats2.FilesUnchanged != 5 {
		t.Fatalf("expected unchanged on second sync, got %+v", rStats2)
	}

	// 2. Ingest GitHub issues/PRs/comments/reviews via mock GraphQL server
	ghClient := &ingest.GitHubClient{
		Endpoint:   ghSrv.URL,
		Token:      "test-token",
		HTTPClient: ghSrv.Client(),
	}
	gStats, err := ingest.SyncGitHub(ctx, st, ghClient, false)
	if err != nil {
		t.Fatalf("sync github: %v", err)
	}
	if gStats.IssuesFetched != 1 || gStats.PRsFetched != 1 || gStats.CommentsFetched != 4 {
		t.Fatalf("unexpected github stats: %+v", gStats)
	}

	// 3. Run TreeDB maintenance to seal text-v2 posting blocks
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("maintain: %v", err)
	}

	eng := search.NewEngine(st)

	// 4. Verify excluded files never appear in search_code
	exRes, err := eng.SearchCode(ctx, search.CodeOptions{Query: "elastic_electron_json_only", Mode: "lexical"})
	if err != nil {
		t.Fatal(err)
	}
	if len(exRes.Hits) != 0 {
		t.Fatalf("expected excluded json content to return 0 hits, got %+v", exRes.Hits)
	}

	// 5. Code search with ext/top_dir filters + explain
	leanRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:   "elastic electron",
		Mode:    "lexical",
		Ext:     "lean",
		TopDir:  "proofs",
		Explain: true,
	})
	if err != nil {
		t.Fatalf("search_code lean: %v", err)
	}
	if len(leanRes.Hits) != 1 || leanRes.Hits[0].Path != "proofs/bell.lean" {
		t.Fatalf("unexpected lean hits: %+v", leanRes.Hits)
	}
	if leanRes.HybridStats != nil && leanRes.HybridStats.FullDocumentScanFallbacks != 0 {
		t.Fatalf("expected zero full document scan fallbacks, got %+v", leanRes.HybridStats)
	}

	// 6. GitHub search with exclude_bots=false vs exclude_bots=true
	allComments, err := eng.SearchGitHub(ctx, search.GitHubOptions{
		Query:       "elastic electron",
		Scope:       "comments",
		Mode:        "lexical",
		ExcludeBots: false,
	})
	if err != nil {
		t.Fatalf("search_github all comments: %v", err)
	}
	if len(allComments.Hits) != 2 {
		t.Fatalf("expected 2 comments (1 bot + 1 human), got %d: %+v", len(allComments.Hits), allComments.Hits)
	}
	humanComments, err := eng.SearchGitHub(ctx, search.GitHubOptions{
		Query:       "elastic electron",
		Scope:       "comments",
		Mode:        "lexical",
		ExcludeBots: true,
		Explain:     true,
	})
	if err != nil {
		t.Fatalf("search_github human comments: %v", err)
	}
	if len(humanComments.Hits) != 1 || humanComments.Hits[0].Author != "bob" || humanComments.Hits[0].IsBot {
		t.Fatalf("expected only bob human comment, got %+v", humanComments.Hits)
	}

	// 7. GitHub label + state + number range filters
	prRes, err := eng.SearchGitHub(ctx, search.GitHubOptions{
		Query:     "CHSH",
		Scope:     "prs",
		Mode:      "lexical",
		State:     "merged",
		Label:     "solver",
		NumberMin: 200,
		NumberMax: 250,
	})
	if err != nil {
		t.Fatalf("search_github prs: %v", err)
	}
	if len(prRes.Hits) != 1 || prRes.Hits[0].Number != 202 {
		t.Fatalf("expected PR #202, got %+v", prRes.Hits)
	}

	// 8. Phrase search with slop=0 and scalar filter
	phRes, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase:       "elastic electron",
		Slop:         0,
		Collection:   "repo",
		Ext:          "md",
		MaxPerParent: 1,
	})
	if err != nil {
		t.Fatalf("phrase_search: %v", err)
	}
	if len(phRes.Hits) != 1 || phRes.Hits[0].Path != "docs/theory.md" {
		t.Fatalf("expected docs/theory.md phrase hit, got %+v", phRes.Hits)
	}

	// 9. Hybrid BM25F + Vector RRF search via openai_compat embedder!
	hybRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "elastic electron carrier",
		Mode:  "hybrid",
		Ext:   "md",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("hybrid search_code: %v", err)
	}
	if len(hybRes.Hits) == 0 || hybRes.Mode != "hybrid" {
		t.Fatalf("expected hybrid results, got %+v", hybRes)
	}

	// 10. Unified search across repo + issues + prs + comments
	uniRes, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:       "CHSH witness",
		ExcludeBots: true,
		TopK:        10,
	})
	if err != nil {
		t.Fatalf("search_unified: %v", err)
	}
	if len(uniRes.Hits) < 3 {
		t.Fatalf("expected unified hits across repo & github, got %+v", uniRes.Hits)
	}

	// 11. GetFileContext & GetGitHubThread (with bot filtering)
	chunks, err := eng.GetFileContext("docs/theory.md", 0, 0, 0)
	if err != nil || len(chunks) == 0 || !strings.Contains(chunks[0].Body, "elastic electron") {
		t.Fatalf("unexpected GetFileContext: chunks=%+v err=%v", chunks, err)
	}
	threadAll, err := eng.GetGitHubThread(101, false, 0, 10)
	if err != nil || threadAll.TotalComments != 2 {
		t.Fatalf("unexpected threadAll: %+v err=%v", threadAll, err)
	}
	threadHuman, err := eng.GetGitHubThread(101, true, 0, 10)
	if err != nil || threadHuman.TotalComments != 1 || threadHuman.Comments[0].Author != "bob" {
		t.Fatalf("unexpected threadHuman: %+v err=%v", threadHuman, err)
	}

	// 12. Incremental file edit + delete removes stale chunks atomically
	if err := os.WriteFile(filepath.Join(repoDir, "docs/theory.md"), []byte("# Theory\n\nReplaced with superconductivity vortex model.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(repoDir, "proofs/bell.lean")); err != nil {
		t.Fatal(err)
	}
	delta, err := ingest.SyncRepoPaths(ctx, st, []string{"docs/theory.md", "proofs/bell.lean"}, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepoPaths: %v", err)
	}
	if delta.FilesIndexed != 1 || delta.FilesDeleted != 1 {
		t.Fatalf("unexpected incremental delta: %+v", delta)
	}
	staleRes, err := eng.SearchCode(ctx, search.CodeOptions{Query: "elastic electron", Mode: "lexical"})
	if err != nil {
		t.Fatal(err)
	}
	if len(staleRes.Hits) != 0 {
		t.Fatalf("expected old elastic electron chunks deleted, got %+v", staleRes.Hits)
	}
	newRes, err := eng.SearchCode(ctx, search.CodeOptions{Query: "superconductivity vortex", Mode: "lexical"})
	if err != nil {
		t.Fatal(err)
	}
	if len(newRes.Hits) != 1 || newRes.Hits[0].Path != "docs/theory.md" {
		t.Fatalf("expected updated docs/theory.md hit, got %+v", newRes.Hits)
	}

	// 13. Close RW store and reopen ReadOnly to prove full persistence parity
	if err := st.Close(); err != nil {
		t.Fatalf("close RW store: %v", err)
	}
	roCfg := cfg
	roCfg.Embedding = config.EmbeddingConfig{}
	roSt, err := store.Open(roCfg, true)
	if err != nil {
		t.Fatalf("reopen RO store: %v", err)
	}
	defer roSt.Close()
	roEng := search.NewEngine(roSt)
	roRes, err := roEng.SearchCode(ctx, search.CodeOptions{Query: "superconductivity vortex"})
	if err != nil || len(roRes.Hits) != 1 {
		t.Fatalf("RO reopen parity failed: res=%+v err=%v", roRes, err)
	}
	_ = fmt.Sprintf("verified %d hits at %s", len(roRes.Hits), time.Now().UTC().Format(time.RFC3339))
}

func TestLexicalStoreMaintainSealsPostingBlocks(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-lex")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open lexical store: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("sync repo: %v", err)
	}
	mStats, err := st.Maintain(ctx, true, true)
	if err != nil {
		t.Fatalf("lexical maintain failed: %v", err)
	}
	if mStats.IndexesRewritten == 0 {
		t.Fatalf("expected lexical MaintainTextIndexes to rewrite/seal text-v2 index, got %+v", mStats)
	}
	summaries, err := st.StorageSummaries()
	if err != nil || len(summaries) == 0 {
		t.Fatalf("StorageSummaries: %+v err=%v", summaries, err)
	}
	eng := search.NewEngine(st)
	res, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:            "elastic electron",
		Ext:              "md",
		MaxChunksPerFile: 1,
		Explain:          true,
	})
	if err != nil {
		t.Fatalf("lexical search after maintain: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Path != "docs/theory.md" {
		t.Fatalf("unexpected lexical hits after maintain: %+v", res.Hits)
	}
}

func TestCodexReviewRegressions(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)

	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("secrets.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "secrets.yaml"), []byte("api_key: super_secret_ignored_token_777\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-reg")
	cfg.GitHubRepo = "acme/demo-repo"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Regression 1 (Codex P1): SyncRepoPaths must respect .gitignore
	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"secrets.yaml"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	eng := search.NewEngine(st)
	secRes, err := eng.SearchCode(ctx, search.CodeOptions{Query: "super_secret_ignored_token_777"})
	if err != nil {
		t.Fatal(err)
	}
	if len(secRes.Hits) != 0 {
		t.Fatalf("expected gitignored secrets.yaml to be excluded by SyncRepoPaths, got %+v", secRes.Hits)
	}

	// Regression 2 (Codex P2): Becoming empty or binary deletes previously indexed chunks
	if err := os.WriteFile(filepath.Join(repoDir, "src/solver.go"), []byte("   \n\t  "), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"src/solver.go"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	emptyRes, err := eng.SearchCode(ctx, search.CodeOptions{Query: "ComputeBellCHSH"})
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyRes.Hits) != 0 {
		t.Fatalf("expected truncated/empty src/solver.go chunks to be deleted, got %+v", emptyRes.Hits)
	}

	if err := os.WriteFile(filepath.Join(repoDir, "proofs/bell.lean"), []byte("header\x00binary_chsh_bound"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	binRes, err := eng.SearchCode(ctx, search.CodeOptions{Query: "chsh_bound"})
	if err != nil {
		t.Fatal(err)
	}
	if len(binRes.Hits) != 0 {
		t.Fatalf("expected binary-replaced proofs/bell.lean chunks to be deleted, got %+v", binRes.Hits)
	}

	// Regression 3 (Codex P2): Reconcile deleted & emptied GitHub thread comments
	now := time.Now().UTC()
	itemV1 := ingest.GitHubItem{
		Kind: "issue", NodeID: "I_555", Number: 555, Title: "Reconcile test", Body: "Initial body",
		State: "open", Author: "Alice", URL: "https://github.com/acme/demo-repo/issues/555",
		CreatedAt: now, UpdatedAt: now,
		Comments: []ingest.GitHubComment{
			{ID: "C_KEEP", CommentKind: "issue_comment", Author: "Bob", Body: "surviving_comment_alpha", URL: "u1", CreatedAt: now, UpdatedAt: now},
			{ID: "C_DEL", CommentKind: "issue_comment", Author: "Bob", Body: "deleted_comment_omega", URL: "u2", CreatedAt: now, UpdatedAt: now},
			{ID: "C_EMPTY", CommentKind: "issue_comment", Author: "Bob", Body: "emptied_comment_sigma", URL: "u3", CreatedAt: now, UpdatedAt: now},
		},
	}
	if _, _, err := ingest.IndexGitHubItems(ctx, st, []ingest.GitHubItem{itemV1}); err != nil {
		t.Fatal(err)
	}
	itemV2 := itemV1
	itemV2.Comments = []ingest.GitHubComment{
		itemV1.Comments[0],
		{ID: "C_EMPTY", CommentKind: "issue_comment", Author: "Bob", Body: "   ", URL: "u3", CreatedAt: now, UpdatedAt: now},
	}
	if _, _, err := ingest.IndexGitHubItems(ctx, st, []ingest.GitHubItem{itemV2}); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"deleted_comment_omega", "emptied_comment_sigma"} {
		r, err := eng.SearchGitHub(ctx, search.GitHubOptions{Query: gone, Scope: "comments"})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Hits) != 0 {
			t.Fatalf("expected reconciled comment %q to be deleted, got %+v", gone, r.Hits)
		}
	}
	thread, err := eng.GetGitHubThread(555, false, 0, 10)
	if err != nil || thread.TotalComments != 1 || thread.Comments[0].ID != "C_KEEP" {
		t.Fatalf("expected only C_KEEP in reconciled thread, got %+v err=%v", thread, err)
	}

	// Regression 4 (Codex P2): Paginate PR reviews, reviewThreads, and thread comments + __typename=Bot
	pagSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body.Query, "issues("):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit":  map[string]any{"cost": 1, "remaining": 4999},
					"repository": map[string]any{"issues": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}}},
				},
			})
		case strings.Contains(body.Query, "pullRequests("):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false},
							"nodes": []any{map[string]any{
								"id": "PR_900", "number": 900, "title": "Paginated PR", "body": "PR body", "state": "OPEN",
								"url": "https://github.com/acme/demo-repo/pull/900", "createdAt": "2026-10-01T00:00:00Z", "updatedAt": "2026-10-02T00:00:00Z",
								"author": map[string]any{"__typename": "User", "login": "Alice"},
								"labels": map[string]any{"nodes": []any{}}, "files": map[string]any{"nodes": []any{}},
								"comments": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"reviews": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "rev_c1"},
									"nodes":    []any{map[string]any{"id": "R1", "body": "first_page_review", "state": "COMMENTED", "url": "r1", "submittedAt": "2026-10-01T01:00:00Z", "createdAt": "2026-10-01T01:00:00Z", "updatedAt": "2026-10-01T01:00:00Z", "author": map[string]any{"__typename": "User", "login": "bob"}}},
								},
								"reviewThreads": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "rt_c1"},
									"nodes": []any{map[string]any{
										"id": "RT1", "path": "a.go", "line": 10,
										"comments": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "rtc_c1"},
											"nodes":    []any{map[string]any{"id": "RTC1", "body": "thread1_page1", "url": "tc1", "createdAt": "2026-10-01T02:00:00Z", "updatedAt": "2026-10-01T02:00:00Z", "author": map[string]any{"__typename": "User", "login": "bob"}}},
										},
									}},
								},
							}},
						},
					},
				},
			})
		case strings.Contains(body.Query, "reviews(first: 50"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4997},
					"node": map[string]any{"reviews": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false},
						"nodes":    []any{map[string]any{"id": "R2", "body": "second_page_review_token", "state": "APPROVED", "url": "r2", "submittedAt": "2026-10-01T03:00:00Z", "createdAt": "2026-10-01T03:00:00Z", "updatedAt": "2026-10-01T03:00:00Z", "author": map[string]any{"__typename": "Bot", "login": "custom-ci"}}},
					}},
				},
			})
		case strings.Contains(body.Query, "reviewThreads(first: 50"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4996},
					"node": map[string]any{"reviewThreads": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false},
						"nodes": []any{map[string]any{
							"id": "RT2", "path": "b.go", "line": 20,
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes":    []any{map[string]any{"id": "RTC3", "body": "second_page_thread_token", "url": "tc3", "createdAt": "2026-10-01T05:00:00Z", "updatedAt": "2026-10-01T05:00:00Z", "author": map[string]any{"__typename": "User", "login": "carol"}}},
							},
						}},
					}},
				},
			})
		case strings.Contains(body.Query, "PullRequestReviewThread"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4995},
					"node": map[string]any{"comments": map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false},
						"nodes":    []any{map[string]any{"id": "RTC2", "body": "thread1_page2_token", "url": "tc2", "createdAt": "2026-10-01T04:00:00Z", "updatedAt": "2026-10-01T04:00:00Z", "author": map[string]any{"__typename": "User", "login": "carol"}}},
					}},
				},
			})
		}
	}))
	defer pagSrv.Close()

	pagClient := &ingest.GitHubClient{Endpoint: pagSrv.URL, Token: "tok", HTTPClient: pagSrv.Client()}
	if _, err := ingest.SyncGitHub(ctx, st, pagClient, false); err != nil {
		t.Fatalf("paginated SyncGitHub: %v", err)
	}
	for _, wantTok := range []string{"second_page_review_token", "thread1_page2_token", "second_page_thread_token"} {
		r, err := eng.SearchGitHub(ctx, search.GitHubOptions{Query: wantTok, Scope: "comments"})
		if err != nil || len(r.Hits) != 1 {
			t.Fatalf("expected paginated token %q indexed, got hits=%+v err=%v", wantTok, r.Hits, err)
		}
	}
	botFiltered, err := eng.SearchGitHub(ctx, search.GitHubOptions{Query: "second_page_review_token", Scope: "comments", ExcludeBots: true})
	if err != nil || len(botFiltered.Hits) != 0 {
		t.Fatalf("expected __typename=Bot review filtered by exclude_bots, got %+v err=%v", botFiltered.Hits, err)
	}

	// Regression 5: SanitizeIndexText handles underscores & multibyte UTF-8; EncodeParentID injective; top_dir="." works
	if store.EncodeParentID("foo#bar.md") == store.EncodeParentID("foo%23bar.md") {
		t.Fatalf("EncodeParentID collision between # and %%23")
	}
	san := config.SanitizeIndexText(strings.Repeat("a_", 120) + "éxyz")
	if strings.Contains(san, "xyz") {
		t.Fatalf("SanitizeIndexText leaked trailing token after elision: %q", san)
	}
	rootRes, err := eng.SearchCode(ctx, search.CodeOptions{Query: "Quantum Lattice", TopDir: "."})
	if err != nil || len(rootRes.Hits) != 1 || rootRes.Hits[0].Path != "README.md" {
		t.Fatalf("expected top_dir=\".\" to match README.md, got %+v err=%v", rootRes.Hits, err)
	}
}

func TestCodexRound2Regressions(t *testing.T) {
	ctx := context.Background()

	// Regression 6 (P1): Prevent ingestion from following symlinks outside or inside repo.
	t.Run("reject_symlinks", func(t *testing.T) {
		outsideDir := t.TempDir()
		secretFile := filepath.Join(outsideDir, "credentials.yaml")
		if err := os.WriteFile(secretFile, []byte("api_key: external_symlink_secret_token_991\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		repoDir := initTestRepo(t)
		if err := os.Symlink(secretFile, filepath.Join(repoDir, "config.yaml")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(repoDir, "linked_outside")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("ignored_secret.md\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "ignored_secret.md"), []byte("intra_repo_ignored_secret_token_772\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(repoDir, "ignored_secret.md"), filepath.Join(repoDir, "alias.md")); err != nil {
			t.Fatal(err)
		}

		victimPath := filepath.Join(repoDir, "victim.md")
		if err := os.WriteFile(victimPath, []byte("original_victim_content_551\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}
		if _, err := ingest.SyncRepoPaths(ctx, st, []string{
			"config.yaml",
			"linked_outside/credentials.yaml",
			"alias.md",
		}, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepoPaths symlinks: %v", err)
		}

		eng := search.NewEngine(st)
		for _, secretTok := range []string{"external_symlink_secret_token_991", "intra_repo_ignored_secret_token_772"} {
			r, err := eng.SearchCode(ctx, search.CodeOptions{Query: secretTok})
			if err != nil {
				t.Fatalf("SearchCode %q: %v", secretTok, err)
			}
			if len(r.Hits) != 0 {
				t.Fatalf("symlink target leaked into index for %q: %+v", secretTok, r.Hits)
			}
		}
		rBefore, err := eng.SearchCode(ctx, search.CodeOptions{Query: "original_victim_content_551"})
		if err != nil || len(rBefore.Hits) != 1 {
			t.Fatalf("expected victim.md indexed before symlink replacement, got %+v err=%v", rBefore.Hits, err)
		}
		if err := os.Remove(victimPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(secretFile, victimPath); err != nil {
			t.Fatal(err)
		}
		if _, err := ingest.SyncRepoPaths(ctx, st, []string{"victim.md"}, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepoPaths replaced victim: %v", err)
		}
		rOld, err := eng.SearchCode(ctx, search.CodeOptions{Query: "original_victim_content_551"})
		if err != nil || len(rOld.Hits) != 0 {
			t.Fatalf("expected stale victim.md chunks purged after replacement by symlink, got %+v err=%v", rOld.Hits, err)
		}
		rLeak, err := eng.SearchCode(ctx, search.CodeOptions{Query: "external_symlink_secret_token_991"})
		if err != nil || len(rLeak.Hits) != 0 {
			t.Fatalf("expected symlink replacement target not indexed, got %+v err=%v", rLeak.Hits, err)
		}
	})

	// Regression 7 (P2): Editing .gitignore reconciles newly ignored and newly unignored files.
	t.Run("gitignore_watcher_reconciliation", func(t *testing.T) {
		repoDir := initTestRepo(t)
		secretPath := filepath.Join(repoDir, "secrets.yaml")
		if err := os.WriteFile(secretPath, []byte("token: watch_gitignore_secret_token_883\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true
		cfg.WatchDebounce = 100 * time.Millisecond
		cfg.MaintainInterval = 0

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("initial SyncRepo: %v", err)
		}
		d, err := daemon.New(st, daemon.Options{Logf: func(string, ...any) {}})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		eng := d.Engine()
		r0, err := eng.SearchCode(ctx, search.CodeOptions{Query: "watch_gitignore_secret_token_883"})
		if err != nil || len(r0.Hits) != 1 {
			t.Fatalf("expected secrets.yaml indexed initially, got %+v err=%v", r0.Hits, err)
		}

		dCtx, cancel := context.WithCancel(ctx)
		waitBG := d.StartBackgroundSync(dCtx)
		defer func() {
			cancel()
			waitBG()
		}()

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if stRep := d.Status(); stRep.Daemon != nil && stRep.Daemon.Watching {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}

		if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("secrets.yaml\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		waitForHits := func(want int, label string) {
			t.Helper()
			dl := time.Now().Add(8 * time.Second)
			for time.Now().Before(dl) {
				r, err := eng.SearchCode(ctx, search.CodeOptions{Query: "watch_gitignore_secret_token_883"})
				if err == nil && len(r.Hits) == want {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			r, err := eng.SearchCode(ctx, search.CodeOptions{Query: "watch_gitignore_secret_token_883"})
			t.Fatalf("%s: expected %d hits, got %d (err=%v)", label, want, len(r.Hits), err)
		}
		waitForHits(0, "after ignoring secrets.yaml in .gitignore")

		if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("# unignored\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		waitForHits(1, "after unignoring secrets.yaml in .gitignore")
	})

	// Regression 8 (P2): Changing embedding model with same dimensions invalidates unchanged files.
	t.Run("embedding_model_change_reembeds_unchanged_files", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "alpha.md"), []byte("# Alpha\n\nAlpha document body content.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "beta.md"), []byte("# Beta\n\nBeta document body content.\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		modelCalls := make(map[string]int)
		embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			modelCalls[req.Model] += len(req.Input)
			mu.Unlock()
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			data := make([]item, len(req.Input))
			for i, txt := range req.Input {
				low := strings.ToLower(txt)
				vec := []float32{0, 0, 1, 0, 0, 0, 0, 0}
				switch req.Model {
				case "model-a":
					if strings.Contains(low, "alpha") || strings.Contains(low, "probe") {
						vec = []float32{1, 0, 0, 0, 0, 0, 0, 0}
					} else if strings.Contains(low, "beta") {
						vec = []float32{0, 1, 0, 0, 0, 0, 0, 0}
					}
				case "model-b":
					if strings.Contains(low, "alpha") {
						vec = []float32{0, 1, 0, 0, 0, 0, 0, 0}
					} else if strings.Contains(low, "beta") || strings.Contains(low, "probe") {
						vec = []float32{1, 0, 0, 0, 0, 0, 0, 0}
					}
				case "model-c":
					if strings.Contains(low, "alpha") || strings.Contains(low, "probe") {
						vec = []float32{0, 0, 0, 1, 0, 0, 0, 0}
					} else if strings.Contains(low, "beta") {
						vec = []float32{0, 0, 0, 0, 1, 0, 0, 0}
					}
				}
				data[i] = item{Index: i, Embedding: vec}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}))
		defer embedSrv.Close()

		dataDir := filepath.Join(t.TempDir(), "vec-db")
		makeCfg := func(model string) config.Config {
			cfg, err := config.DefaultConfig(repoDir)
			if err != nil {
				t.Fatal(err)
			}
			cfg.DataDir = dataDir
			cfg.DisableGitHub = true
			cfg.Embedding = config.EmbeddingConfig{
				Provider:   "openai_compat",
				Dimensions: 8,
				BaseURL:    embedSrv.URL + "/v1",
				Model:      model,
			}
			return cfg
		}

		// Step 1: Index with model-a (probe -> alpha.md).
		stA, err := store.Open(makeCfg("model-a"), false)
		if err != nil {
			t.Fatalf("open model-a: %v", err)
		}
		if _, err := ingest.SyncRepo(ctx, stA, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo model-a: %v", err)
		}
		if _, err := stA.Maintain(ctx, true, false); err != nil {
			t.Fatalf("Maintain model-a: %v", err)
		}
		rA, err := search.NewEngine(stA).SearchCode(ctx, search.CodeOptions{Query: "probe", Mode: "vector", TopK: 2})
		if err != nil || len(rA.Hits) == 0 || rA.Hits[0].Path != "alpha.md" {
			t.Fatalf("expected alpha.md #1 under model-a, got %+v err=%v", rA.Hits, err)
		}
		if err := stA.Close(); err != nil {
			t.Fatal(err)
		}

		// Step 2: Reopen same store with model-b (same 8 dims).
		stB, err := store.Open(makeCfg("model-b"), false)
		if err != nil {
			t.Fatalf("open model-b: %v", err)
		}
		engB := search.NewEngine(stB)
		if _, err := engB.SearchCode(ctx, search.CodeOptions{Query: "probe", Mode: "vector"}); err == nil {
			t.Fatalf("expected vector search to reject mismatched embedding model before re-sync")
		}
		if rLex, err := engB.SearchCode(ctx, search.CodeOptions{Query: "Alpha", Mode: "lexical"}); err != nil || len(rLex.Hits) != 1 {
			t.Fatalf("expected lexical search to still work during model mismatch, got %+v err=%v", rLex.Hits, err)
		}

		statsB, err := ingest.SyncRepo(ctx, stB, ingest.RepoSyncOptions{})
		if err != nil {
			t.Fatalf("SyncRepo model-b: %v", err)
		}
		if statsB.FilesIndexed != 2 || statsB.FilesUnchanged != 0 {
			t.Fatalf("expected all 2 unchanged files re-embedded on model change, got %+v", statsB)
		}
		statsB2, err := ingest.SyncRepo(ctx, stB, ingest.RepoSyncOptions{})
		if err != nil {
			t.Fatalf("second SyncRepo model-b: %v", err)
		}
		if statsB2.FilesUnchanged != 2 || statsB2.FilesIndexed != 0 {
			t.Fatalf("expected unchanged shortcut once model-b fingerprint stored, got %+v", statsB2)
		}
		rB, err := engB.SearchCode(ctx, search.CodeOptions{Query: "probe", Mode: "vector", TopK: 2})
		if err != nil || len(rB.Hits) == 0 || rB.Hits[0].Path != "beta.md" {
			t.Fatalf("expected beta.md #1 after re-embedding with model-b, got %+v err=%v", rB.Hits, err)
		}
		if err := stB.Close(); err != nil {
			t.Fatal(err)
		}

		// Step 3: Reopen with model-c and trigger single-path watcher sync -> triggers full re-embed.
		stC, err := store.Open(makeCfg("model-c"), false)
		if err != nil {
			t.Fatalf("open model-c: %v", err)
		}
		defer stC.Close()
		statsC, err := ingest.SyncRepoPaths(ctx, stC, []string{"alpha.md"}, ingest.RepoSyncOptions{})
		if err != nil {
			t.Fatalf("SyncRepoPaths model-c: %v", err)
		}
		if statsC.FilesIndexed != 2 {
			t.Fatalf("expected SyncRepoPaths on model mismatch to re-embed all 2 files, got %+v", statsC)
		}
		rC, err := search.NewEngine(stC).SearchCode(ctx, search.CodeOptions{Query: "probe", Mode: "vector", TopK: 2})
		if err != nil || len(rC.Hits) == 0 || rC.Hits[0].Path != "alpha.md" {
			t.Fatalf("expected alpha.md #1 after model-c SyncRepoPaths re-embed, got %+v err=%v", rC.Hits, err)
		}
		mu.Lock()
		callsA, callsB, callsC := modelCalls["model-a"], modelCalls["model-b"], modelCalls["model-c"]
		mu.Unlock()
		if callsA < 3 || callsB < 3 || callsC < 3 {
			t.Fatalf("expected embedder calls for all 3 models, got a=%d b=%d c=%d", callsA, callsB, callsC)
		}
	})
}

func TestCodexRound3Regressions(t *testing.T) {
	ctx := context.Background()

	// Regression 9 (P2): Preserve GitHub __typename=="Bot" for issue authors and first-page issue/PR comments.
	t.Run("first_page_bot_metadata", func(t *testing.T) {
		repoDir := t.TempDir()
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.GitHubRepo = "acme/bot-test"

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(body.Query, "issues(first: 50") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
						"repository": map[string]any{
							"issues": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes": []any{map[string]any{
									"id": "I_BOT1", "number": 101, "title": "first_page_issue_bot_author_token",
									"body": "Automated triage issue body", "state": "OPEN", "url": "https://example/issues/101",
									"createdAt": "2026-10-01T00:00:00Z", "updatedAt": "2026-10-01T01:00:00Z",
									"author": map[string]any{"__typename": "Bot", "login": "custom-triage"},
									"labels": map[string]any{"nodes": []any{}},
									"comments": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false},
										"nodes": []any{
											map[string]any{
												"id": "IC_BOT1", "body": "first_page_issue_comment_botresponder_token",
												"url":       "https://example/issues/101#c1",
												"createdAt": "2026-10-01T01:00:00Z", "updatedAt": "2026-10-01T01:00:00Z",
												"author": map[string]any{"__typename": "Bot", "login": "custom-responder"},
											},
											map[string]any{
												"id": "IC_HUM1", "body": "first_page_issue_comment_human_token",
												"url":       "https://example/issues/101#c2",
												"createdAt": "2026-10-01T02:00:00Z", "updatedAt": "2026-10-01T02:00:00Z",
												"author": map[string]any{"__typename": "User", "login": "alice"},
											},
										},
									},
								}},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false},
							"nodes": []any{map[string]any{
								"id": "PR_BOT2", "number": 102, "title": "PR with first-page bot comment",
								"body": "Human PR body", "state": "OPEN", "url": "https://example/pull/102",
								"createdAt": "2026-10-01T00:00:00Z", "updatedAt": "2026-10-01T02:00:00Z",
								"author": map[string]any{"__typename": "User", "login": "bob"},
								"labels": map[string]any{"nodes": []any{}},
								"files":  map[string]any{"nodes": []any{}},
								"comments": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": false},
									"nodes": []any{map[string]any{
										"id": "PRC_BOT1", "body": "first_page_pr_comment_bot_token",
										"url":       "https://example/pull/102#c1",
										"createdAt": "2026-10-01T02:00:00Z", "updatedAt": "2026-10-01T02:00:00Z",
										"author": map[string]any{"__typename": "Bot", "login": "custom-pr-helper"},
									}},
								},
								"reviews":       map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								"reviewThreads": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
							}},
						},
					},
				},
			})
		}))
		defer gqlSrv.Close()

		client := &ingest.GitHubClient{Endpoint: gqlSrv.URL, Token: "tok", HTTPClient: gqlSrv.Client()}
		if _, err := ingest.SyncGitHub(ctx, st, client, false); err != nil {
			t.Fatalf("SyncGitHub: %v", err)
		}
		eng := search.NewEngine(st)

		// Without exclude_bots, all 3 bot tokens are found.
		for _, tc := range []struct{ scope, tok string }{
			{"issues", "first_page_issue_bot_author_token"},
			{"comments", "first_page_issue_comment_botresponder_token"},
			{"comments", "first_page_pr_comment_bot_token"},
		} {
			rAll, err := eng.SearchGitHub(ctx, search.GitHubOptions{Query: tc.tok, Scope: tc.scope, ExcludeBots: false})
			if err != nil || len(rAll.Hits) != 1 {
				t.Fatalf("expected 1 hit with exclude_bots=false for %s/%s, got %+v err=%v", tc.scope, tc.tok, rAll.Hits, err)
			}
			rNoBot, err := eng.SearchGitHub(ctx, search.GitHubOptions{Query: tc.tok, Scope: tc.scope, ExcludeBots: true})
			if err != nil || len(rNoBot.Hits) != 0 {
				t.Fatalf("expected 0 hits with exclude_bots=true for %s/%s, got %+v err=%v", tc.scope, tc.tok, rNoBot.Hits, err)
			}
		}
		// Thread view also hides first-page bot comment while retaining human comment.
		th, err := eng.GetGitHubThread(101, true, 0, 10)
		if err != nil || len(th.Comments) != 1 || th.Comments[0].Author != "alice" {
			t.Fatalf("expected only human comment in thread #101 with exclude_bots=true, got %+v err=%v", th.Comments, err)
		}
	})

	// Regression 10 (P2): Skip unchanged GitHub snapshots on watermark overlap before caching & re-embedding.
	t.Run("skip_unchanged_github_snapshots", func(t *testing.T) {
		var mu sync.Mutex
		embedCalls := 0
		embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			embedCalls += len(req.Input)
			mu.Unlock()
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			data := make([]item, len(req.Input))
			for i := range req.Input {
				data[i] = item{Index: i, Embedding: []float32{1, 0, 0, 0, 0, 0, 0, 0}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}))
		defer embedSrv.Close()

		commentBody := "initial_unchanged_snapshot_body"
		updatedAt := "2026-10-01T10:00:00Z"
		gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			cb := commentBody
			ua := updatedAt
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(body.Query, "issues(first: 50") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
						"repository": map[string]any{
							"issues": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes": []any{map[string]any{
									"id": "I_SNAP1", "number": 201, "title": "Snapshot Test Issue",
									"body": "Issue body", "state": "OPEN", "url": "https://example/issues/201",
									"createdAt": "2026-10-01T00:00:00Z", "updatedAt": ua,
									"author": map[string]any{"__typename": "User", "login": "alice"},
									"labels": map[string]any{"nodes": []any{}},
									"comments": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false},
										"nodes": []any{map[string]any{
											"id": "IC_SNAP1", "body": cb, "url": "https://example/issues/201#c1",
											"createdAt": "2026-10-01T01:00:00Z", "updatedAt": ua,
											"author": map[string]any{"__typename": "User", "login": "bob"},
										}},
									},
								}},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false},
							"nodes":    []any{},
						},
					},
				},
			})
		}))
		defer gqlSrv.Close()

		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.GitHubRepo = "acme/snap-test"
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "openai_compat",
			Dimensions: 8,
			BaseURL:    embedSrv.URL + "/v1",
			Model:      "snap-model",
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		client := &ingest.GitHubClient{Endpoint: gqlSrv.URL, Token: "tok", HTTPClient: gqlSrv.Client()}
		s1, err := ingest.SyncGitHub(ctx, st, client, false)
		if err != nil || s1.IssuesFetched != 1 {
			t.Fatalf("first SyncGitHub: stats=%+v err=%v", s1, err)
		}
		cachePath := filepath.Join(cfg.GitHubCacheDir(), "items.jsonl")
		fi1, err := os.Stat(cachePath)
		if err != nil || fi1.Size() == 0 {
			t.Fatalf("expected non-empty cache after first sync: err=%v", err)
		}
		mu.Lock()
		callsAfterFirst := embedCalls
		mu.Unlock()
		if callsAfterFirst == 0 {
			t.Fatalf("expected embeddings generated on first sync")
		}

		// Second poll with identical snapshot at watermark overlap must NOT grow items.jsonl or call embedder!
		s2, err := ingest.SyncGitHub(ctx, st, client, false)
		if err != nil {
			t.Fatalf("second SyncGitHub: %v", err)
		}
		if s2.IssuesFetched != 0 || s2.PRsFetched != 0 || s2.CommentsFetched != 0 {
			t.Fatalf("expected 0 applied items on unchanged overlap poll, got %+v", s2)
		}
		fi2, err := os.Stat(cachePath)
		if err != nil || fi2.Size() != fi1.Size() {
			t.Fatalf("expected items.jsonl size unchanged (%d -> %d) on idle poll", fi1.Size(), fi2.Size())
		}
		mu.Lock()
		callsAfterSecond := embedCalls
		mu.Unlock()
		if callsAfterSecond != callsAfterFirst {
			t.Fatalf("expected 0 extra embedder calls on unchanged poll (%d -> %d)", callsAfterFirst, callsAfterSecond)
		}

		// Third poll with genuinely edited comment must append cache and re-index/re-embed.
		mu.Lock()
		commentBody = "edited_snapshot_token_442"
		updatedAt = "2026-10-01T10:05:00Z"
		mu.Unlock()
		s3, err := ingest.SyncGitHub(ctx, st, client, false)
		if err != nil || s3.IssuesFetched != 1 {
			t.Fatalf("third SyncGitHub after edit: stats=%+v err=%v", s3, err)
		}
		fi3, err := os.Stat(cachePath)
		if err != nil || fi3.Size() <= fi2.Size() {
			t.Fatalf("expected items.jsonl to grow after real edit (%d -> %d)", fi2.Size(), fi3.Size())
		}
		r, err := search.NewEngine(st).SearchGitHub(ctx, search.GitHubOptions{Query: "edited_snapshot_token_442", Scope: "comments", Mode: "lexical"})
		if err != nil || len(r.Hits) != 1 {
			t.Fatalf("expected updated comment searchable, got %+v err=%v", r.Hits, err)
		}
	})

	// Regression 11 (P2): Reconstruct multi-chunk GitHub issue bodies and comments without overlap duplication.
	t.Run("reconstruct_chunked_github_discussion_without_overlap", func(t *testing.T) {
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
		defer st.Close()

		var bodyBuilder strings.Builder
		for i := 0; i < 80; i++ {
			fmt.Fprintf(&bodyBuilder, "IssueParagraph_%03d: The reciprocal elastic field obeys deterministic conservation across sector %d.\n\n", i, i)
		}
		longBody := bodyBuilder.String()

		var cmBuilder strings.Builder
		for i := 0; i < 80; i++ {
			fmt.Fprintf(&cmBuilder, "CommentParagraph_%03d: Detailed verification log entry number %d without duplicated boundaries.\n\n", i, i)
		}
		longComment := cmBuilder.String()

		now := time.Now().UTC().Truncate(time.Second)
		itemChunks, cmChunks, err := ingest.IndexGitHubItems(ctx, st, []ingest.GitHubItem{{
			Kind:      "issue",
			NodeID:    "I_LONG1",
			Number:    301,
			Title:     "Long multi-chunk discussion",
			Body:      longBody,
			State:     "open",
			Author:    "alice",
			URL:       "https://example/issues/301",
			CreatedAt: now,
			UpdatedAt: now,
			Comments: []ingest.GitHubComment{{
				ID:          "IC_LONG1",
				CommentKind: "issue_comment",
				Author:      "bob",
				Body:        longComment,
				URL:         "https://example/issues/301#c1",
				CreatedAt:   now.Add(time.Minute),
				UpdatedAt:   now.Add(time.Minute),
			}},
		}})
		if err != nil {
			t.Fatalf("IndexGitHubItems: %v", err)
		}
		if itemChunks < 2 || cmChunks < 2 {
			t.Fatalf("expected multi-chunk split for both body and comment, got itemChunks=%d cmChunks=%d", itemChunks, cmChunks)
		}

		th, err := search.NewEngine(st).GetGitHubThread(301, false, 0, 10)
		if err != nil {
			t.Fatalf("GetGitHubThread: %v", err)
		}
		if th.Body != longBody {
			t.Fatalf("reconstructed issue body mismatch (got len=%d want len=%d)", len(th.Body), len(longBody))
		}
		if len(th.Comments) != 1 || th.Comments[0].Body != longComment {
			gotLen := 0
			if len(th.Comments) == 1 {
				gotLen = len(th.Comments[0].Body)
			}
			t.Fatalf("reconstructed comment body mismatch (got len=%d want len=%d)", gotLen, len(longComment))
		}
	})
}

func TestCodexRound4Regressions(t *testing.T) {
	ctx := context.Background()

	// Regression 12 (P2): Do not publish snapshot fingerprint if comment indexing/embedding fails.
	t.Run("snapshot_fingerprint_not_published_on_comment_embed_failure", func(t *testing.T) {
		var mu sync.Mutex
		failCommentEmbed := true
		embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			shouldFail := failCommentEmbed
			mu.Unlock()
			for _, txt := range req.Input {
				if shouldFail && strings.Contains(txt, "failing_comment_token_771") {
					http.Error(w, "simulated transient comment embed failure", http.StatusInternalServerError)
					return
				}
			}
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			data := make([]item, len(req.Input))
			for i := range req.Input {
				data[i] = item{Index: i, Embedding: []float32{1, 0, 0, 0, 0, 0, 0, 0}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}))
		defer embedSrv.Close()

		gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(body.Query, "issues(first: 50") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
						"repository": map[string]any{
							"issues": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes": []any{map[string]any{
									"id": "I_FAIL1", "number": 401, "title": "Transient Embed Failure Issue",
									"body": "Issue body ok", "state": "OPEN", "url": "https://example/issues/401",
									"createdAt": "2026-10-01T00:00:00Z", "updatedAt": "2026-10-01T01:00:00Z",
									"author": map[string]any{"__typename": "User", "login": "alice"},
									"labels": map[string]any{"nodes": []any{}},
									"comments": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false},
										"nodes": []any{map[string]any{
											"id": "IC_FAIL1", "body": "failing_comment_token_771",
											"url":       "https://example/issues/401#c1",
											"createdAt": "2026-10-01T01:00:00Z", "updatedAt": "2026-10-01T01:00:00Z",
											"author": map[string]any{"__typename": "User", "login": "bob"},
										}},
									},
								}},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
					"repository": map[string]any{
						"pullRequests": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false},
							"nodes":    []any{},
						},
					},
				},
			})
		}))
		defer gqlSrv.Close()

		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.GitHubRepo = "acme/retry-test"
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "openai_compat",
			Dimensions: 8,
			BaseURL:    embedSrv.URL + "/v1",
			Model:      "retry-model",
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		client := &ingest.GitHubClient{Endpoint: gqlSrv.URL, Token: "tok", HTTPClient: gqlSrv.Client()}
		if _, err := ingest.SyncGitHub(ctx, st, client, false); err == nil {
			t.Fatalf("expected SyncGitHub to fail when comment embedding fails")
		}

		// Retry after transient embedding failure clears: must NOT skip the discussion!
		mu.Lock()
		failCommentEmbed = false
		mu.Unlock()
		s2, err := ingest.SyncGitHub(ctx, st, client, false)
		if err != nil {
			t.Fatalf("retry SyncGitHub: %v", err)
		}
		if s2.IssuesFetched != 1 || s2.CommentsFetched != 1 {
			t.Fatalf("expected retry to index issue and comment rather than skipping, got %+v", s2)
		}
		r, err := search.NewEngine(st).SearchGitHub(ctx, search.GitHubOptions{Query: "failing_comment_token_771", Scope: "comments", Mode: "lexical"})
		if err != nil || len(r.Hits) != 1 {
			t.Fatalf("expected recovered comment searchable after retry, got %+v err=%v", r.Hits, err)
		}
	})

	// Regression 13 (P2): Paginate PR changed files and labels beyond the first GraphQL page.
	t.Run("pr_files_and_labels_pagination", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.GitHubRepo = "acme/files-pag"

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(body.Query, "issues(first: 50"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
						"repository": map[string]any{
							"issues": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
						},
					},
				})
			case strings.Contains(body.Query, "pullRequests(first: 30"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
						"repository": map[string]any{
							"pullRequests": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes": []any{map[string]any{
									"id": "PR_PAG501", "number": 501, "title": "Large Multi-File PR",
									"body": "Touches many files", "state": "MERGED", "url": "https://example/pull/501",
									"createdAt": "2026-10-01T00:00:00Z", "updatedAt": "2026-10-01T02:00:00Z",
									"author": map[string]any{"__typename": "User", "login": "alice"},
									"labels": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "lbl_c1"},
										"nodes":    []any{map[string]any{"name": "page1-label"}},
									},
									"files": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "files_c1"},
										"nodes":    []any{map[string]any{"path": "pkg/first_page_file.go"}},
									},
									"comments":      map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
									"reviews":       map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
									"reviewThreads": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								}},
							},
						},
					},
				})
			case strings.Contains(body.Query, "files(first: 100"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4997},
						"node": map[string]any{
							"files": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes":    []any{map[string]any{"path": "pkg/second_page_changed_file.go"}},
							},
						},
					},
				})
			case strings.Contains(body.Query, "labels(first: 100"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4996},
						"node": map[string]any{
							"labels": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes":    []any{map[string]any{"name": "second-page-label"}},
							},
						},
					},
				})
			}
		}))
		defer gqlSrv.Close()

		client := &ingest.GitHubClient{Endpoint: gqlSrv.URL, Token: "tok", HTTPClient: gqlSrv.Client()}
		if _, err := ingest.SyncGitHub(ctx, st, client, false); err != nil {
			t.Fatalf("SyncGitHub: %v", err)
		}
		eng := search.NewEngine(st)
		rFile, err := eng.SearchGitHub(ctx, search.GitHubOptions{Query: "second_page_changed_file", Scope: "prs", Label: "second-page-label"})
		if err != nil || len(rFile.Hits) != 1 || rFile.Hits[0].Number != 501 {
			t.Fatalf("expected PR #501 found via paginated file & label, got %+v err=%v", rFile.Hits, err)
		}
		th, err := eng.GetGitHubThread(501, false, 0, 10)
		if err != nil {
			t.Fatalf("GetGitHubThread: %v", err)
		}
		if len(th.FilesChanged) != 2 || th.FilesChanged[1] != "pkg/second_page_changed_file.go" {
			t.Fatalf("expected 2 paginated changed files, got %+v", th.FilesChanged)
		}
		if len(th.Labels) != 2 || th.Labels[1] != "second-page-label" {
			t.Fatalf("expected 2 paginated labels, got %+v", th.Labels)
		}
	})
}

func TestCodexRound5Regressions(t *testing.T) {
	ctx := context.Background()

	// Regression 14 (P2): Watcher resolves symlinked repo root consistently when relativizing events.
	t.Run("symlinked_repo_root_live_watcher", func(t *testing.T) {
		realRepo := initTestRepo(t)
		linkParent := t.TempDir()
		linkRepo := filepath.Join(linkParent, "repo-symlink")
		if err := os.Symlink(realRepo, linkRepo); err != nil {
			t.Fatal(err)
		}

		cfg, err := config.DefaultConfig(linkRepo)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true
		cfg.WatchDebounce = 100 * time.Millisecond
		cfg.MaintainInterval = 0

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("initial SyncRepo via symlinked root: %v", err)
		}
		d, err := daemon.New(st, daemon.Options{Logf: func(string, ...any) {}})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		dCtx, cancel := context.WithCancel(ctx)
		waitBG := d.StartBackgroundSync(dCtx)
		defer func() {
			cancel()
			waitBG()
		}()

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if stRep := d.Status(); stRep.Daemon != nil && stRep.Daemon.Watching {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}

		// Create a new file inside the repo; watcher receives canonical realRepo path
		// and must relativize it against canonical watchRoot (not unresolved linkRepo).
		if err := os.WriteFile(filepath.Join(linkRepo, "live_symlink_root.md"), []byte("# Live\n\nsymlink_root_live_watch_token_609\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		dl := time.Now().Add(8 * time.Second)
		for time.Now().Before(dl) {
			r, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "symlink_root_live_watch_token_609"})
			if err == nil && len(r.Hits) == 1 && r.Hits[0].Path == "live_symlink_root.md" {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		r, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "symlink_root_live_watch_token_609"})
		t.Fatalf("expected live_symlink_root.md indexed via symlinked repo root watcher, got %+v err=%v", r.Hits, err)
	})

	// Regression 15 (P2): Cache persistence failure prevents snapshot markers from skipping cache repair on retry.
	t.Run("github_cache_failure_repairs_on_retry", func(t *testing.T) {
		gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(body.Query, "issues(first: 50") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
						"repository": map[string]any{
							"issues": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes": []any{map[string]any{
									"id": "I_CACHE1", "number": 601, "title": "Cache Retry Issue",
									"body": "cache_retry_recovery_token_612", "state": "OPEN", "url": "https://example/issues/601",
									"createdAt": "2026-10-01T00:00:00Z", "updatedAt": "2026-10-01T01:00:00Z",
									"author":   map[string]any{"__typename": "User", "login": "alice"},
									"labels":   map[string]any{"nodes": []any{}},
									"comments": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
								}},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
					"repository": map[string]any{
						"pullRequests": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				},
			})
		}))
		defer gqlSrv.Close()

		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.GitHubRepo = "acme/cache-retry"
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		// Block items.jsonl by creating a directory at that exact path so AppendGitHubCache fails.
		blockingPath := filepath.Join(cfg.GitHubCacheDir(), "items.jsonl")
		if err := os.MkdirAll(blockingPath, 0o755); err != nil {
			t.Fatal(err)
		}

		client := &ingest.GitHubClient{Endpoint: gqlSrv.URL, Token: "tok", HTTPClient: gqlSrv.Client()}
		if _, err := ingest.SyncGitHub(ctx, st, client, false); err == nil {
			t.Fatalf("expected SyncGitHub to fail when items.jsonl cannot be written")
		}

		// Remove the blocking directory and retry: both cache persistence and indexing must succeed!
		if err := os.Remove(blockingPath); err != nil {
			t.Fatal(err)
		}
		s2, err := ingest.SyncGitHub(ctx, st, client, false)
		if err != nil {
			t.Fatalf("retry SyncGitHub: %v", err)
		}
		if s2.IssuesFetched != 1 {
			t.Fatalf("expected retry to persist cache and index issue #601, got %+v", s2)
		}
		cached, err := ingest.LoadGitHubCache(cfg.GitHubCacheDir())
		if err != nil || len(cached) != 1 || cached[0].Number != 601 {
			t.Fatalf("expected issue #601 persisted in items.jsonl after retry, got %+v err=%v", cached, err)
		}
		r, err := search.NewEngine(st).SearchGitHub(ctx, search.GitHubOptions{Query: "cache_retry_recovery_token_612", Scope: "issues"})
		if err != nil || len(r.Hits) != 1 {
			t.Fatalf("expected issue #601 searchable after retry, got %+v err=%v", r.Hits, err)
		}
	})
}

func TestCodexRound6Regressions(t *testing.T) {
	ctx := context.Background()

	makeGQLServer := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Query string `json:"query"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(body.Query, "issues(first: 50") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"rateLimit": map[string]any{"cost": 1, "remaining": 4999},
						"repository": map[string]any{
							"issues": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false},
								"nodes": []any{map[string]any{
									"id": "I_CFG1", "number": 701, "title": "custom_bot_login_issue_token_701",
									"body": "Opened by custom automation user", "state": "OPEN", "url": "https://example/issues/701",
									"createdAt": "2026-10-01T00:00:00Z", "updatedAt": "2026-10-01T01:00:00Z",
									"author": map[string]any{"__typename": "User", "login": "custom-automaton"},
									"labels": map[string]any{"nodes": []any{}},
									"comments": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": false},
										"nodes": []any{
											map[string]any{
												"id": "IC_CFG1", "body": "custom_bot_login_comment_automaton_701",
												"url":       "https://example/issues/701#c1",
												"createdAt": "2026-10-01T01:00:00Z", "updatedAt": "2026-10-01T01:00:00Z",
												"author": map[string]any{"__typename": "User", "login": "custom-automaton"},
											},
											map[string]any{
												"id": "IC_CFG2", "body": "human_comment_token_701",
												"url":       "https://example/issues/701#c2",
												"createdAt": "2026-10-01T02:00:00Z", "updatedAt": "2026-10-01T02:00:00Z",
												"author": map[string]any{"__typename": "User", "login": "alice"},
											},
										},
									},
								}},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"cost": 1, "remaining": 4998},
					"repository": map[string]any{
						"pullRequests": map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": []any{}},
					},
				},
			})
		}))
	}

	// Regression 16 (P2): Reject mismatched --github-repo against an existing store.
	t.Run("reject_mismatched_github_repo", func(t *testing.T) {
		gqlSrv := makeGQLServer()
		defer gqlSrv.Close()

		dataDir := filepath.Join(t.TempDir(), "db")
		repoDir := t.TempDir()
		cfg1, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg1.DataDir = dataDir
		cfg1.GitHubRepo = "acme/repo-one"

		st1, err := store.Open(cfg1, false)
		if err != nil {
			t.Fatal(err)
		}
		client := &ingest.GitHubClient{Endpoint: gqlSrv.URL, Token: "tok", HTTPClient: gqlSrv.Client()}
		if _, err := ingest.SyncGitHub(ctx, st1, client, false); err != nil {
			t.Fatalf("initial SyncGitHub repo-one: %v", err)
		}
		if err := st1.Close(); err != nil {
			t.Fatal(err)
		}

		cfg2 := cfg1
		cfg2.GitHubRepo = "acme/repo-two"
		st2, err := store.Open(cfg2, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st2.Close()
		if _, err := ingest.SyncGitHub(ctx, st2, client, false); err == nil || !strings.Contains(err.Error(), "mismatch") {
			t.Fatalf("expected repo mismatch error on live SyncGitHub, got err=%v", err)
		}
		if _, err := ingest.SyncGitHub(ctx, st2, client, true); err == nil || !strings.Contains(err.Error(), "mismatch") {
			t.Fatalf("expected repo mismatch error on cache-only SyncGitHub, got err=%v", err)
		}
	})

	// Regression 17 (P2): Reclassify persisted is_bot metadata when BotLogins changes.
	t.Run("bot_logins_change_reclassifies_existing_discussions", func(t *testing.T) {
		gqlSrv := makeGQLServer()
		defer gqlSrv.Close()

		dataDir := filepath.Join(t.TempDir(), "db")
		repoDir := t.TempDir()
		cfg1, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg1.DataDir = dataDir
		cfg1.GitHubRepo = "acme/bot-reclass"

		st1, err := store.Open(cfg1, false)
		if err != nil {
			t.Fatal(err)
		}
		client := &ingest.GitHubClient{Endpoint: gqlSrv.URL, Token: "tok", HTTPClient: gqlSrv.Client()}
		if _, err := ingest.SyncGitHub(ctx, st1, client, false); err != nil {
			t.Fatalf("initial SyncGitHub: %v", err)
		}
		eng1 := search.NewEngine(st1)
		r1, err := eng1.SearchGitHub(ctx, search.GitHubOptions{Query: "custom_bot_login_comment_automaton_701", Scope: "comments", ExcludeBots: true})
		if err != nil || len(r1.Hits) != 1 {
			t.Fatalf("expected custom-automaton comment visible before adding to BotLogins, got %+v err=%v", r1.Hits, err)
		}
		cachePath := filepath.Join(cfg1.GitHubCacheDir(), "items.jsonl")
		fi1, err := os.Stat(cachePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := st1.Close(); err != nil {
			t.Fatal(err)
		}

		cfg2 := cfg1
		cfg2.BotLogins = []string{"custom-automaton"}
		st2, err := store.Open(cfg2, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st2.Close()
		if _, err := ingest.SyncGitHub(ctx, st2, client, false); err != nil {
			t.Fatalf("SyncGitHub after BotLogins change: %v", err)
		}
		fi2, err := os.Stat(cachePath)
		if err != nil || fi2.Size() != fi1.Size() {
			t.Fatalf("expected unchanged snapshot not duplicated in items.jsonl (%d -> %d)", fi1.Size(), fi2.Size())
		}
		eng2 := search.NewEngine(st2)
		rIssue, err := eng2.SearchGitHub(ctx, search.GitHubOptions{Query: "custom_bot_login_issue_token_701", Scope: "issues", ExcludeBots: true})
		if err != nil || len(rIssue.Hits) != 0 {
			t.Fatalf("expected issue excluded after adding author to BotLogins, got %+v err=%v", rIssue.Hits, err)
		}
		rComment, err := eng2.SearchGitHub(ctx, search.GitHubOptions{Query: "custom_bot_login_comment_automaton_701", Scope: "comments", ExcludeBots: true})
		if err != nil || len(rComment.Hits) != 0 {
			t.Fatalf("expected comment excluded after adding author to BotLogins, got %+v err=%v", rComment.Hits, err)
		}
		th, err := eng2.GetGitHubThread(701, true, 0, 10)
		if err != nil || len(th.Comments) != 1 || th.Comments[0].Author != "alice" {
			t.Fatalf("expected thread #701 with exclude_bots=true to show only alice, got %+v err=%v", th.Comments, err)
		}

		sIdle, err := ingest.SyncGitHub(ctx, st2, client, false)
		if err != nil || sIdle.IssuesFetched != 0 || sIdle.CommentsFetched != 0 {
			t.Fatalf("expected idle poll after reclassification to skip unchanged discussion, got %+v err=%v", sIdle, err)
		}
	})
}

func TestCodexRound7Regressions(t *testing.T) {
	ctx := context.Background()

	// Regression 18 (P2): Semantic (hybrid/vector) lang postfilter honors --include-ext language metadata.
	t.Run("hybrid_postfilter_preserves_include_ext_lang", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "settings.json"), []byte(`{"feature":"custom_json_semantic_token_808"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "notes.md"), []byte("# Notes\n\ncustom_json_semantic_token_808 mentioned in markdown.\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true
		cfg.IncludeExtensions = []string{"json"}
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 64,
		}

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}
		if _, err := st.Maintain(ctx, true, false); err != nil {
			t.Fatalf("Maintain: %v", err)
		}

		eng := search.NewEngine(st)
		for _, mode := range []string{"lexical", "hybrid", "vector"} {
			r, err := eng.SearchCode(ctx, search.CodeOptions{
				Query: "custom_json_semantic_token_808",
				Mode:  mode,
				Lang:  "json",
			})
			if err != nil {
				t.Fatalf("SearchCode mode=%s lang=json: %v", mode, err)
			}
			if len(r.Hits) != 1 || r.Hits[0].Path != "settings.json" || r.Hits[0].Lang != "json" {
				t.Fatalf("mode=%s lang=json expected settings.json hit, got %+v", mode, r.Hits)
			}
		}
	})
}

func TestCodexRound8Regressions(t *testing.T) {
	ctx := context.Background()

	// Regression 19 (P2): Watcher requeues and retries failed repo syncs without requiring another file edit.
	t.Run("watcher_requeues_failed_sync_with_retry", func(t *testing.T) {
		var mu sync.Mutex
		failRemaining := 1
		embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, txt := range req.Input {
				if strings.Contains(txt, "transient_watch_retry_token_909") {
					mu.Lock()
					shouldFail := failRemaining > 0
					if shouldFail {
						failRemaining--
					}
					mu.Unlock()
					if shouldFail {
						http.Error(w, "simulated transient embed outage", http.StatusServiceUnavailable)
						return
					}
				}
			}
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			data := make([]item, len(req.Input))
			for i := range req.Input {
				data[i] = item{Index: i, Embedding: []float32{1, 0, 0, 0, 0, 0, 0, 0}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}))
		defer embedSrv.Close()

		repoDir := initTestRepo(t)
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true
		cfg.WatchDebounce = 100 * time.Millisecond
		cfg.MaintainInterval = 0
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "openai_compat",
			Dimensions: 8,
			BaseURL:    embedSrv.URL + "/v1",
			Model:      "retry-watch-model",
		}

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("initial SyncRepo: %v", err)
		}
		d, err := daemon.New(st, daemon.Options{Logf: func(string, ...any) {}})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		dCtx, cancel := context.WithCancel(ctx)
		waitBG := d.StartBackgroundSync(dCtx)
		defer func() {
			cancel()
			waitBG()
		}()

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if stRep := d.Status(); stRep.Daemon != nil && stRep.Daemon.Watching {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}

		// Write file once; first flush fails in embedSrv, watcher must requeue and succeed on retry.
		if err := os.WriteFile(filepath.Join(repoDir, "retry_live.md"), []byte("# Retry\n\ntransient_watch_retry_token_909\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		dl := time.Now().Add(8 * time.Second)
		for time.Now().Before(dl) {
			r, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "transient_watch_retry_token_909", Mode: "lexical"})
			if err == nil && len(r.Hits) == 1 && r.Hits[0].Path == "retry_live.md" {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		r, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "transient_watch_retry_token_909", Mode: "lexical"})
		t.Fatalf("expected retry_live.md indexed automatically after transient watcher sync failure, got %+v err=%v", r.Hits, err)
	})
}

func TestCodexRound9Regressions(t *testing.T) {
	ctx := context.Background()

	// Regression 20 (P2): StartInitialSync retries failed startup repo sync with backoff.
	t.Run("startup_initial_sync_retries_after_transient_failure", func(t *testing.T) {
		var mu sync.Mutex
		failRemaining := 1
		embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			shouldFail := failRemaining > 0
			if shouldFail {
				failRemaining--
			}
			mu.Unlock()
			if shouldFail {
				http.Error(w, "simulated startup embed outage", http.StatusServiceUnavailable)
				return
			}
			type item struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			data := make([]item, len(req.Input))
			for i := range req.Input {
				data[i] = item{Index: i, Embedding: []float32{1, 0, 0, 0, 0, 0, 0, 0}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		}))
		defer embedSrv.Close()

		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "startup.md"), []byte("# Startup\n\nstartup_retry_recovery_token_955\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true
		cfg.WatchDebounce = 100 * time.Millisecond
		cfg.MaintainInterval = 0
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "openai_compat",
			Dimensions: 8,
			BaseURL:    embedSrv.URL + "/v1",
			Model:      "startup-retry-model",
		}

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		d, err := daemon.New(st, daemon.Options{Logf: func(string, ...any) {}})
		if err != nil {
			t.Fatalf("daemon.New: %v", err)
		}
		dCtx, cancel := context.WithCancel(ctx)
		waitInit := d.StartInitialSync(dCtx)
		defer func() {
			cancel()
			waitInit()
		}()

		dl := time.Now().Add(8 * time.Second)
		for time.Now().Before(dl) {
			r, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "startup_retry_recovery_token_955", Mode: "lexical"})
			if err == nil && len(r.Hits) == 1 && r.Hits[0].Path == "startup.md" {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		r, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "startup_retry_recovery_token_955", Mode: "lexical"})
		t.Fatalf("expected startup.md indexed after StartInitialSync automatic retry, got %+v err=%v", r.Hits, err)
	})
}

func TestOversizedTokenIndexesAndPreservesPhraseGap(t *testing.T) {
	ctx := context.Background()
	oversizedBody := "alpha " + strings.Repeat("a", 65536) + " beta"

	t.Run("raw_collection_document", func(t *testing.T) {
		cfg, err := config.DefaultConfig(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db-raw-oversized")
		cfg.DisableGitHub = true

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()

		raw, err := json.Marshal(map[string]any{
			"path":          "docs/oversized.md",
			"title":         "Oversized Token Fixture",
			"heading":       "Fixture",
			"body":          oversizedBody,
			"chunk_parent":  "docs/oversized.md",
			"chunk_ordinal": 0,
			"meta": map[string]any{
				"top_dir":     "docs",
				"sub_dir":     "docs",
				"ext":         "md",
				"lang":        "markdown",
				"start_line":  1,
				"end_line":    3,
				"chunk_count": 1,
				"updated_at":  int64(1700000001),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doccodec.InsertJSON(st.RepoChunks, []byte("docs/oversized.md#0"), raw); err != nil {
			t.Fatalf("insert oversized token document: %v", err)
		}

		eng := search.NewEngine(st)
		verify := func(stage string) {
			t.Helper()
			for _, term := range []string{"alpha", "beta"} {
				r, err := eng.SearchCode(ctx, search.CodeOptions{Query: term, Mode: "lexical"})
				if err != nil {
					t.Fatalf("%s: SearchCode(%q): %v", stage, term, err)
				}
				if len(r.Hits) != 1 || r.Hits[0].Path != "docs/oversized.md" {
					t.Fatalf("%s: expected 1 hit for %q, got %+v", stage, term, r.Hits)
				}
			}
			for _, explain := range []bool{false, true} {
				exact, err := eng.PhraseSearch(ctx, search.PhraseOptions{
					Phrase:  "alpha beta",
					Slop:    0,
					Explain: explain,
				})
				if err != nil {
					t.Fatalf("%s: PhraseSearch(slop=0, explain=%v): %v", stage, explain, err)
				}
				if len(exact.Hits) != 0 {
					t.Fatalf("%s: expected 0 hits for exact phrase \"alpha beta\" (slop=0, explain=%v) across 64KiB gap, got %+v", stage, explain, exact.Hits)
				}
				if len(exact.Notes) != 0 {
					t.Fatalf("%s: expected zero fallback notes, got %+v", stage, exact.Notes)
				}

				prox, err := eng.PhraseSearch(ctx, search.PhraseOptions{
					Phrase:  "alpha beta",
					Slop:    1,
					Explain: explain,
				})
				if err != nil {
					t.Fatalf("%s: PhraseSearch(slop=1, explain=%v): %v", stage, explain, err)
				}
				if len(prox.Hits) != 1 || prox.Hits[0].Path != "docs/oversized.md" {
					t.Fatalf("%s: expected 1 hit for proximity phrase \"alpha beta\" (slop=1, explain=%v), got %+v", stage, explain, prox.Hits)
				}
				if len(prox.Notes) != 0 {
					t.Fatalf("%s: expected zero fallback notes, got %+v", stage, prox.Notes)
				}
			}
		}

		verify("before_maintain")
		if _, err := st.Maintain(ctx, true, false); err != nil {
			t.Fatalf("Maintain: %v", err)
		}
		verify("after_maintain")
	})

	t.Run("repo_sync_oversized_file", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "blob.md"), []byte("# Blob\n\n"+oversizedBody+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "single_chunk.md"), []byte("# Single\n\ngamma "+strings.Repeat("b", 512)+" delta\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db-sync-oversized")
		cfg.DisableGitHub = true

		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer st.Close()

		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}
		eng := search.NewEngine(st)
		for _, term := range []string{"alpha", "beta"} {
			r, err := eng.SearchCode(ctx, search.CodeOptions{Query: term, Mode: "lexical"})
			if err != nil || len(r.Hits) != 1 || r.Hits[0].Path != "blob.md" {
				t.Fatalf("SearchCode(%q): hits=%+v err=%v", term, r.Hits, err)
			}
		}
		exact, err := eng.PhraseSearch(ctx, search.PhraseOptions{Phrase: "alpha beta", Slop: 0})
		if err != nil || len(exact.Hits) != 0 {
			t.Fatalf("expected 0 exact phrase hits on synced oversized file, got hits=%+v err=%v", exact.Hits, err)
		}
		for _, term := range []string{"gamma", "delta"} {
			r, err := eng.SearchCode(ctx, search.CodeOptions{Query: term, Mode: "lexical"})
			if err != nil || len(r.Hits) != 1 || r.Hits[0].Path != "single_chunk.md" {
				t.Fatalf("SearchCode(%q): hits=%+v err=%v", term, r.Hits, err)
			}
		}
		exactSC, err := eng.PhraseSearch(ctx, search.PhraseOptions{Phrase: "gamma delta", Slop: 0})
		if err != nil || len(exactSC.Hits) != 0 {
			t.Fatalf("expected 0 exact phrase hits on single_chunk.md, got hits=%+v err=%v", exactSC.Hits, err)
		}
		proxSC, err := eng.PhraseSearch(ctx, search.PhraseOptions{Phrase: "gamma delta", Slop: 1})
		if err != nil || len(proxSC.Hits) != 1 || proxSC.Hits[0].Path != "single_chunk.md" {
			t.Fatalf("expected 1 slop=1 phrase hit on single_chunk.md, got hits=%+v err=%v", proxSC.Hits, err)
		}
	})
}

func TestHighDFNativePhraseSearchNoFallback(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-highdf")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	const distractorCount = 4300
	const batchSize = 256
	ids := make([][]byte, 0, batchSize)
	docs := make([][]byte, 0, batchSize)
	flush := func() {
		t.Helper()
		if len(ids) == 0 {
			return
		}
		if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
			t.Fatalf("InsertBatch: %v", err)
		}
		ids = ids[:0]
		docs = docs[:0]
	}

	appendDoc := func(path, topDir, ext, lang, body string, updated int64) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"path":          path,
			"title":         path,
			"heading":       "Section",
			"body":          body,
			"chunk_parent":  path,
			"chunk_ordinal": 0,
			"meta": map[string]any{
				"top_dir":     topDir,
				"sub_dir":     topDir,
				"ext":         ext,
				"lang":        lang,
				"start_line":  1,
				"end_line":    10,
				"chunk_count": 1,
				"updated_at":  updated,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, []byte(path+"#0"))
		docs = append(docs, raw)
		if len(ids) >= batchSize {
			flush()
		}
	}

	// Insert >4,096 docs containing BOTH "elastic" and "electron" separated (non-phrase distractors), exceeding CandidateLimit=4096.
	for i := 0; i < distractorCount; i++ {
		appendDoc(
			fmt.Sprintf("docs/distractor_%04d.md", i),
			"docs",
			"md",
			"markdown",
			fmt.Sprintf("The elastic medium supports lattice modes while an electron wavepacket propagates separately in sector_%04d.", i),
			int64(1700000000+i),
		)
	}

	wantAll := map[string]bool{
		"docs/target_1.md": true,
		"docs/target_2.md": true,
		"docs/target_3.md": true,
		"src/target_4.go":  true,
		"src/target_5.go":  true,
	}
	wantMD := map[string]bool{
		"docs/target_1.md": true,
		"docs/target_2.md": true,
		"docs/target_3.md": true,
	}
	wantGo := map[string]bool{
		"src/target_4.go": true,
		"src/target_5.go": true,
	}

	for i := 1; i <= 3; i++ {
		appendDoc(
			fmt.Sprintf("docs/target_%d.md", i),
			"docs",
			"md",
			"markdown",
			fmt.Sprintf("Exact phrase witness %d: elastic electron carrier satisfies reciprocal dynamics.", i),
			int64(1700010000+i),
		)
	}
	for i := 4; i <= 5; i++ {
		appendDoc(
			fmt.Sprintf("src/target_%d.go", i),
			"src",
			"go",
			"go",
			fmt.Sprintf("// Witness %d: elastic electron solver implementation\npackage target\n", i),
			int64(1700010000+i),
		)
	}
	flush()

	// Seal posting blocks so Block-Max WAND executes over sealed posting blocks.
	mStats, err := st.Maintain(ctx, true, false)
	if err != nil {
		t.Fatalf("Maintain: %v", err)
	}
	if mStats.IndexesRewritten == 0 {
		t.Fatalf("expected Maintain to seal posting blocks, got %+v", mStats)
	}

	eng := search.NewEngine(st)

	checkHits := func(label string, resp search.Response, want map[string]bool) {
		t.Helper()
		if len(resp.Notes) != 0 {
			t.Fatalf("%s: expected zero fallback notes (native streaming phrase search), got Notes=%+v", label, resp.Notes)
		}
		if len(resp.Hits) != len(want) {
			t.Fatalf("%s: expected %d exact phrase hits, got %d: %+v", label, len(want), len(resp.Hits), resp.Hits)
		}
		seen := make(map[string]bool, len(resp.Hits))
		for _, h := range resp.Hits {
			if !want[h.Path] {
				t.Fatalf("%s: unexpected non-target hit %q in %+v", label, h.Path, resp.Hits)
			}
			if seen[h.Path] {
				t.Fatalf("%s: duplicate hit %q", label, h.Path)
			}
			seen[h.Path] = true
		}
	}

	// 1. Unfiltered SearchHybrid phrase path (Explain: false)
	rHybrid, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase:       "elastic electron",
		Slop:         0,
		Collection:   "repo",
		TopK:         10,
		MaxPerParent: 2,
		Explain:      false,
	})
	if err != nil {
		t.Fatalf("PhraseSearch unfiltered (Explain=false): %v", err)
	}
	checkHits("unfiltered_hybrid", rHybrid, wantAll)
	if rHybrid.HybridStats == nil {
		t.Fatalf("expected non-nil HybridStats on unfiltered hybrid phrase search")
	}
	if rHybrid.HybridStats.TextBlockMaxFallbacks != 0 || rHybrid.HybridStats.FullDocumentScanFallbacks != 0 {
		t.Fatalf("expected zero Block-Max/full-scan fallbacks on unfiltered hybrid phrase search, got %+v", rHybrid.HybridStats)
	}
	if rHybrid.HybridStats.TextPostingBlocksVisited == 0 || rHybrid.HybridStats.TextPhraseCandidatesChecked <= 4096 || rHybrid.HybridStats.TextPhraseCandidatesMatched != uint64(len(wantAll)) {
		t.Fatalf("expected streaming Block-Max phrase search to check >4096 candidates and match %d, got %+v", len(wantAll), rHybrid.HybridStats)
	}

	// 2. Unfiltered SearchText phrase path (Explain: true)
	rExplain, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase:       "elastic electron",
		Slop:         0,
		Collection:   "repo",
		TopK:         10,
		MaxPerParent: 2,
		Explain:      true,
	})
	if err != nil {
		t.Fatalf("PhraseSearch unfiltered (Explain=true): %v", err)
	}
	if rExplain.Explain == nil || rExplain.TextStats == nil {
		t.Fatalf("expected non-nil Explain and TextStats payload when Explain=true")
	}
	checkHits("unfiltered_explain", rExplain, wantAll)
	if !rExplain.Explain.Serving.BlockMaxEnabled || rExplain.Explain.Serving.BlockMaxFallbacks != 0 || rExplain.Explain.Serving.PostingBlocksVisited == 0 {
		t.Fatalf("expected Block-Max enabled with zero fallbacks and visited blocks in Explain.Serving, got %+v", rExplain.Explain.Serving)
	}
	if rExplain.TextStats.TextBlockMaxFallbacks != 0 || rExplain.TextStats.FullDocumentScanFallbacks != 0 || rExplain.TextStats.TextPostingBlocksVisited == 0 {
		t.Fatalf("expected zero fallbacks and visited posting blocks in TextStats, got %+v", rExplain.TextStats)
	}
	if rExplain.TextStats.TextPhraseCandidatesChecked <= 4096 || rExplain.TextStats.TextPhraseCandidatesMatched != uint64(len(wantAll)) {
		t.Fatalf("expected streaming Block-Max SearchText phrase search to check >4096 candidates and match %d, got %+v", len(wantAll), rExplain.TextStats)
	}

	// 3. Scalar-filtered SearchHybrid phrase path (Ext: "md", TopDir: "docs")
	rMD, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase:       "elastic electron",
		Slop:         0,
		Collection:   "repo",
		TopDir:       "docs",
		Ext:          "md",
		TopK:         10,
		MaxPerParent: 2,
	})
	if err != nil {
		t.Fatalf("PhraseSearch filtered md: %v", err)
	}
	checkHits("filtered_md", rMD, wantMD)
	if rMD.HybridStats == nil || rMD.HybridStats.TextBlockMaxFallbacks != 0 || rMD.HybridStats.FullDocumentScanFallbacks != 0 || rMD.HybridStats.TextPostingBlocksVisited == 0 {
		t.Fatalf("expected Block-Max execution with zero fallbacks on filtered md phrase search, got %+v", rMD.HybridStats)
	}

	// 4. Scalar-filtered SearchHybrid phrase path (Ext: "go")
	rGo, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase:       "elastic electron",
		Slop:         0,
		Collection:   "repo",
		Ext:          "go",
		TopK:         10,
		MaxPerParent: 2,
	})
	if err != nil {
		t.Fatalf("PhraseSearch filtered go: %v", err)
	}
	checkHits("filtered_go", rGo, wantGo)
	if rGo.HybridStats == nil || rGo.HybridStats.TextBlockMaxFallbacks != 0 || rGo.HybridStats.FullDocumentScanFallbacks != 0 || rGo.HybridStats.TextPostingBlocksVisited == 0 {
		t.Fatalf("expected Block-Max execution with zero fallbacks on filtered go phrase search, got %+v", rGo.HybridStats)
	}
}

func TestSearchVectorModeQuantizedRerankAndExact(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)
	ghSrv := mockGitHubGraphQLServer(t)
	defer ghSrv.Close()
	embSrv := mockOpenAIEmbedServer(t)
	defer embSrv.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-vector-modes")
	cfg.GitHubRepo = "acme/demo-repo"
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 4,
		BaseURL:    embSrv.URL,
		Model:      "test-embed-4d",
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	ghClient := &ingest.GitHubClient{Endpoint: ghSrv.URL, Token: "t", HTTPClient: ghSrv.Client()}
	if _, err := ingest.SyncGitHub(ctx, st, ghClient, false); err != nil {
		t.Fatalf("SyncGitHub: %v", err)
	}

	verifyModes := func(label string, s *store.Store) {
		t.Helper()
		eng := search.NewEngine(s)
		codeHitsByMode := make(map[string][]string)

		for _, vMode := range []string{"", config.VectorModeQuantizedRerank, config.VectorModeExact} {
			for _, mode := range []string{"vector", "hybrid"} {
				codeRes, err := eng.SearchCode(ctx, search.CodeOptions{
					Query:      "elastic electron carrier",
					Mode:       mode,
					VectorMode: vMode,
					TopK:       5,
				})
				if err != nil {
					t.Fatalf("%s SearchCode(mode=%s vector_mode=%q): %v", label, mode, vMode, err)
				}
				if len(codeRes.Hits) == 0 {
					t.Fatalf("%s SearchCode(mode=%s vector_mode=%q) returned 0 hits", label, mode, vMode)
				}
				ids := make([]string, len(codeRes.Hits))
				for i, h := range codeRes.Hits {
					ids[i] = h.ID
				}
				effVMode := vMode
				if effVMode == "" {
					effVMode = config.VectorModeQuantizedRerank
				}
				codeHitsByMode[mode+":"+effVMode] = ids
				if codeRes.HybridStats == nil {
					t.Fatalf("%s SearchCode(mode=%s vector_mode=%q) missing HybridStats", label, mode, vMode)
				}
				if codeRes.HybridStats.EmbeddingOutputBytes != 0 {
					t.Fatalf("%s SearchCode expected EmbeddingOutputBytes==0, got %d", label, codeRes.HybridStats.EmbeddingOutputBytes)
				}
				if vMode == config.VectorModeExact {
					if codeRes.HybridStats.VectorQuantizedScoreCalls != 0 {
						t.Fatalf("%s SearchCode exact mode must not invoke quantized scorer, got %+v", label, codeRes.HybridStats)
					}
				} else {
					if codeRes.HybridStats.VectorQuantizedScoreCalls == 0 || codeRes.HybridStats.VectorQuantizedRerankExactScoreCalls == 0 {
						t.Fatalf("%s SearchCode quantized_rerank mode expected quantized+rerank score calls > 0, got %+v", label, codeRes.HybridStats)
					}
				}

				ghRes, err := eng.SearchGitHub(ctx, search.GitHubOptions{
					Query:      "elastic electron chsh",
					Scope:      "all",
					Mode:       mode,
					VectorMode: vMode,
					TopK:       5,
				})
				if err != nil {
					t.Fatalf("%s SearchGitHub(mode=%s vector_mode=%q): %v", label, mode, vMode, err)
				}
				if len(ghRes.Hits) == 0 {
					t.Fatalf("%s SearchGitHub(mode=%s vector_mode=%q) returned 0 hits", label, mode, vMode)
				}

				uRes, err := eng.SearchUnified(ctx, search.UnifiedOptions{
					Query:      "elastic electron",
					Mode:       mode,
					VectorMode: vMode,
					TopK:       5,
				})
				if err != nil {
					t.Fatalf("%s SearchUnified(mode=%s vector_mode=%q): %v", label, mode, vMode, err)
				}
				if len(uRes.Hits) == 0 {
					t.Fatalf("%s SearchUnified(mode=%s vector_mode=%q) returned 0 hits", label, mode, vMode)
				}
			}
		}

		for _, mode := range []string{"vector", "hybrid"} {
			qHits := codeHitsByMode[mode+":"+config.VectorModeQuantizedRerank]
			eHits := codeHitsByMode[mode+":"+config.VectorModeExact]
			if !slices.Equal(qHits, eHits) {
				t.Fatalf("%s %s quantized_rerank recall parity mismatch: quantized=%v exact=%v", label, mode, qHits, eHits)
			}
		}

		// Invalid vector_mode must fail closed on all three entry points.
		if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "electron", Mode: "hybrid", VectorMode: "quantized_only"}); err == nil {
			t.Fatalf("%s expected SearchCode error for invalid vector_mode", label)
		}
		if _, err := eng.SearchGitHub(ctx, search.GitHubOptions{Query: "electron", Mode: "hybrid", VectorMode: "bogus"}); err == nil {
			t.Fatalf("%s expected SearchGitHub error for invalid vector_mode", label)
		}
		if _, err := eng.SearchUnified(ctx, search.UnifiedOptions{Query: "electron", Mode: "hybrid", VectorMode: "bogus"}); err == nil {
			t.Fatalf("%s expected SearchUnified error for invalid vector_mode", label)
		}
	}

	verifyModes("rw", st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = nil

	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO: %v", err)
	}
	defer roSt.Close()
	verifyModes("ro_reopen", roSt)
}

func TestSearchUnifiedEmbedsQueryOnce(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)
	ghSrv := mockGitHubGraphQLServer(t)
	defer ghSrv.Close()

	var embedRequests atomic.Int32
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedRequests.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.9, 0.2, 0.1, 0.1}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embSrv.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-embed-once")
	cfg.GitHubRepo = "acme/demo-repo"
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 4,
		BaseURL:    embSrv.URL,
		Model:      fmt.Sprintf("test-embed-4d-unified-once-%d", time.Now().UnixNano()),
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	ghClient := &ingest.GitHubClient{Endpoint: ghSrv.URL, Token: "t", HTTPClient: ghSrv.Client()}
	if _, err := ingest.SyncGitHub(ctx, st, ghClient, false); err != nil {
		t.Fatal(err)
	}

	eng := search.NewEngine(st)

	// 1. Unified across all 4 sources in hybrid mode must embed query exactly once.
	embedRequests.Store(0)
	resAll, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query: "elastic electron chsh",
		Mode:  "hybrid",
		TopK:  10,
	})
	if err != nil || len(resAll.Hits) == 0 {
		t.Fatalf("SearchUnified(all): hits=%d err=%v", len(resAll.Hits), err)
	}
	if got := embedRequests.Load(); got != 1 {
		t.Fatalf("SearchUnified(all) invoked embedder %d times, want 1", got)
	}

	// 2. Unified across ["issues", "prs"] (2 concurrent GitHub sub-scopes) in vector mode must embed exactly once.
	embedRequests.Store(0)
	resSubset, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "elastic electron chsh bell",
		Sources: []string{"issues", "prs"},
		Mode:    "vector",
		TopK:    10,
	})
	if err != nil || len(resSubset.Hits) == 0 {
		t.Fatalf("SearchUnified(issues,prs): hits=%d err=%v", len(resSubset.Hits), err)
	}
	if got := embedRequests.Load(); got != 1 {
		t.Fatalf("SearchUnified(issues,prs) invoked embedder %d times, want 1", got)
	}
	// Repeating the identical query must hit the LRU query-embedding cache (0 embedder requests).
	embedRequests.Store(0)
	if _, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "elastic electron chsh bell",
		Sources: []string{"issues", "prs"},
		Mode:    "vector",
		TopK:    10,
	}); err != nil {
		t.Fatalf("SearchUnified(cached repeat): %v", err)
	}
	if got := embedRequests.Load(); got != 0 {
		t.Fatalf("SearchUnified(cached repeat) invoked embedder %d times, want 0 (LRU cache hit)", got)
	}

	// 3. Scope mismatch in github sync_state must fail closed BEFORE calling embedder (0 HTTP requests).
	ghRec, ok, err := st.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState(github): ok=%v err=%v", ok, err)
	}
	ghRec.EmbedFingerprint = "v1|openai_compat|different-model|4|0000000000000000"
	if err := st.PutSyncState("github", ghRec); err != nil {
		t.Fatal(err)
	}
	embedRequests.Store(0)
	if _, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "elastic electron",
		Sources: []string{"repo", "issues"},
		Mode:    "hybrid",
		TopK:    5,
	}); err == nil {
		t.Fatalf("expected SearchUnified error on github embedding fingerprint mismatch")
	}
	if got := embedRequests.Load(); got != 0 {
		t.Fatalf("SearchUnified called embedder %d times despite scope mismatch; want 0", got)
	}
}

func TestSearchExcludesEmbeddingVectorReads(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)
	ghSrv := mockGitHubGraphQLServer(t)
	defer ghSrv.Close()
	embSrv := mockOpenAIEmbedServer(t)
	defer embSrv.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-exclude-embedding")
	cfg.GitHubRepo = "acme/demo-repo"
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 4,
		BaseURL:    embSrv.URL,
		Model:      "test-embed-4d",
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	ghClient := &ingest.GitHubClient{Endpoint: ghSrv.URL, Token: "t", HTTPClient: ghSrv.Client()}
	if _, err := ingest.SyncGitHub(ctx, st, ghClient, false); err != nil {
		t.Fatal(err)
	}

	eng := search.NewEngine(st)

	checkZeroEmbedBytes := func(label string, res search.Response, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s failed: %v", label, err)
		}
		if len(res.Hits) == 0 {
			t.Fatalf("%s returned 0 hits", label)
		}
		if res.HybridStats != nil && res.HybridStats.EmbeddingOutputBytes != 0 {
			t.Fatalf("%s expected EmbeddingOutputBytes==0, got %d", label, res.HybridStats.EmbeddingOutputBytes)
		}
	}

	res, err := eng.SearchCode(ctx, search.CodeOptions{Query: "elastic electron", Mode: "lexical", Explain: true})
	checkZeroEmbedBytes("SearchCode lexical+explain", res, err)

	res, err = eng.SearchCode(ctx, search.CodeOptions{Query: "elastic electron", Mode: "lexical", Ext: "md"})
	checkZeroEmbedBytes("SearchCode lexical+filter", res, err)

	res, err = eng.SearchCode(ctx, search.CodeOptions{Query: "elastic electron", Mode: "hybrid"})
	checkZeroEmbedBytes("SearchCode hybrid", res, err)

	res, err = eng.SearchCode(ctx, search.CodeOptions{Query: "elastic electron", Mode: "vector"})
	checkZeroEmbedBytes("SearchCode vector", res, err)

	res, err = eng.SearchGitHub(ctx, search.GitHubOptions{Query: "elastic electron", Mode: "lexical"})
	checkZeroEmbedBytes("SearchGitHub lexical", res, err)

	res, err = eng.SearchGitHub(ctx, search.GitHubOptions{Query: "elastic electron", Mode: "hybrid"})
	checkZeroEmbedBytes("SearchGitHub hybrid", res, err)

	res, err = eng.PhraseSearch(ctx, search.PhraseOptions{Phrase: "elastic electron", Explain: true})
	checkZeroEmbedBytes("PhraseSearch explain", res, err)

	res, err = eng.PhraseSearch(ctx, search.PhraseOptions{Phrase: "elastic electron", Ext: "md"})
	checkZeroEmbedBytes("PhraseSearch filtered", res, err)

	fileCtx, err := eng.GetFileContextDetailed("docs/theory.md", 0, 0, 0)
	if err != nil || fileCtx.Status != "indexed" || len(fileCtx.Chunks) == 0 {
		t.Fatalf("GetFileContextDetailed failed: resp=%+v err=%v", fileCtx, err)
	}

	thread, err := eng.GetGitHubThread(101, false, 0, 10)
	if err != nil || thread.Number != 101 || len(thread.Comments) != 2 {
		t.Fatalf("GetGitHubThread failed: thread=%+v err=%v", thread, err)
	}
}

func TestSearchConcurrentQuantizedAndExactDuringRebuildAndGC(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	docA := filepath.Join(repoDir, "waveguide.md")
	docB := filepath.Join(repoDir, "bell.md")
	if err := os.WriteFile(docA, []byte("# Waveguide\n\nElastic electron photonic waveguide mode v0.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docB, []byte("# Bell\n\nCHSH Bell correlation witness stable baseline.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-concurrent-rebuild-gc")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	stopReaders := make(chan struct{})
	var readerErrs atomic.Int32
	var readerQueries atomic.Int64
	var wg sync.WaitGroup

	for worker := 0; worker < 4; worker++ {
		vMode := config.VectorModeQuantizedRerank
		mode := "hybrid"
		if worker%2 == 1 {
			vMode = config.VectorModeExact
			mode = "vector"
		}
		wg.Add(1)
		go func(m, vm string) {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				res, err := eng.SearchCode(ctx, search.CodeOptions{
					Query:      "elastic electron waveguide bell",
					Mode:       m,
					VectorMode: vm,
					TopK:       5,
				})
				if err != nil {
					// Transient rebuild-needed window between InsertBatch and RebuildVectorIndexes
					// is expected during active sync; any other error or panic is a failure.
					if !strings.Contains(err.Error(), "rebuild") && !strings.Contains(err.Error(), "unavailable") {
						readerErrs.Add(1)
						t.Errorf("unexpected concurrent search error (mode=%s vector_mode=%s): %v", m, vm, err)
						return
					}
					continue
				}
				if res.HybridStats != nil && res.HybridStats.EmbeddingOutputBytes != 0 {
					readerErrs.Add(1)
					t.Errorf("concurrent search returned non-zero EmbeddingOutputBytes=%d", res.HybridStats.EmbeddingOutputBytes)
					return
				}
				readerQueries.Add(1)
			}
		}(mode, vMode)
	}

	for cycle := 1; cycle <= 3; cycle++ {
		if err := os.WriteFile(docA, []byte(fmt.Sprintf("# Waveguide\n\nElastic electron photonic waveguide mode v%d.\n", cycle)), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			close(stopReaders)
			wg.Wait()
			t.Fatalf("cycle %d SyncRepo: %v", cycle, err)
		}
		if _, err := st.Maintain(ctx, false, false); err != nil {
			close(stopReaders)
			wg.Wait()
			t.Fatalf("cycle %d Maintain: %v", cycle, err)
		}
	}

	close(stopReaders)
	wg.Wait()

	if readerErrs.Load() != 0 {
		t.Fatalf("observed %d unexpected concurrent search errors", readerErrs.Load())
	}
	if readerQueries.Load() == 0 {
		t.Fatalf("expected concurrent readers to complete queries")
	}

	// Post-rebuild steady state must succeed cleanly in both modes.
	for _, vm := range []string{config.VectorModeQuantizedRerank, config.VectorModeExact} {
		res, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:      "elastic electron waveguide",
			Mode:       "hybrid",
			VectorMode: vm,
			TopK:       5,
		})
		if err != nil || len(res.Hits) == 0 {
			t.Fatalf("post-rebuild SearchCode(vector_mode=%s): hits=%d err=%v", vm, len(res.Hits), err)
		}
	}
}

func TestSearchUnifiedHybridWithEmptyGitHub(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-empty-gh-unified")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	// Note: GitHub collections (gh_items, gh_comments) intentionally have 0 rows
	// and have never had SyncGitHub called (the --no-github case).
	verifyEmptyGH := func(label string, s *store.Store) {
		t.Helper()
		eng := search.NewEngine(s)
		for _, mode := range []string{"hybrid", "vector"} {
			for _, vMode := range []string{config.VectorModeQuantizedRerank, config.VectorModeExact} {
				res, err := eng.SearchUnified(ctx, search.UnifiedOptions{
					Query:      "elastic electron carrier",
					Mode:       mode,
					VectorMode: vMode,
					TopK:       5,
				})
				if err != nil {
					t.Fatalf("%s SearchUnified(mode=%s vector_mode=%s) with empty GitHub failed: %v", label, mode, vMode, err)
				}
				if len(res.Hits) == 0 {
					t.Fatalf("%s SearchUnified(mode=%s vector_mode=%s) with empty GitHub returned 0 hits", label, mode, vMode)
				}
				for _, h := range res.Hits {
					if h.Source != "repo" {
						t.Fatalf("%s expected only repo hits when GitHub is empty, got %+v", label, h)
					}
				}
			}
		}
	}
	verifyEmptyGH("rw", st)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = nil
	roSt, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("reopen RO: %v", err)
	}
	defer roSt.Close()
	verifyEmptyGH("ro", roSt)
}

func TestSearchSymbols_IncludeBody(t *testing.T) {
	ctx := context.Background()
	repoDir := initTestRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, "sample_body.go"), []byte("package sample\n\n// ComputeBodySample returns 42.\nfunc ComputeBodySample() int {\n\treturn 42\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-sym-body")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)
	res, err := eng.SearchSymbols(ctx, search.SymbolOptions{
		Name:        "ComputeBodySample",
		DefsOnly:    true,
		IncludeBody: true,
		TopK:        5,
	})
	if err != nil {
		t.Fatalf("SearchSymbols: %v", err)
	}
	if len(res.Hits) == 0 {
		t.Fatalf("expected at least 1 symbol hit for ComputeBodySample")
	}
	if !strings.Contains(res.Hits[0].Body, "return 42") {
		t.Fatalf("expected Body containing 'return 42', got %+v", res.Hits[0])
	}
}

func TestSearchCodeArchiveMirrorDedupAndRanking(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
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

	modelBody := "# Contract Model\n\nThe holonomic_mirror_contract_v9 specification defines the canonical boundary invariants and carrier conservation laws across all layers.\n"
	theoryBody := "# Unified Theory\n\nThe spacetime_foliation_axiom_z4 establishes causal invariance and energy-momentum conservation on discrete hypersurfaces.\n"
	sharedPassage := "The passage_dedup_anchor_q7 invariant requires every boundary flux term to conserve local symplectic structure across all refined spacetime triangulations without introducing spurious gauge modes."

	writeFile("c01-contract/MODEL.md", modelBody)
	writeFile("g02-native-carrier/sources/MODEL.md", modelBody)
	writeFile("THEORY.md", theoryBody)
	writeFile("sources/M9.md", theoryBody)
	writeFile("docs/diverse_alpha.md", "# Alpha Notes\n\nIndependent analysis of holonomic_mirror_contract_v9 focusing on alpha lattice discretization.\n")
	writeFile("docs/diverse_beta.md", "# Beta Notes\n\nIndependent analysis of holonomic_mirror_contract_v9 focusing on beta boundary stability.\n")
	writeFile("docs/passage_canon.md", "# Canonical Header\n\n"+sharedPassage+"\n")
	writeFile("historical/passage_copy.md", "# Archived Snapshot Header v0\n\n"+sharedPassage+"\n")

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
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	containsStr := func(xs []string, want string) bool {
		for _, x := range xs {
			if x == want {
				return true
			}
		}
		return false
	}

	// 1. Lexical SearchHybrid path: canonical wins over archive even when archive path matches extra query token ("carrier").
	res, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "holonomic_mirror_contract_v9 carrier",
		Mode:  "lexical",
		TopK:  2,
	})
	if err != nil {
		t.Fatalf("SearchCode lexical: %v", err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("expected 2 diverse hits, got %d: %+v", len(res.Hits), res.Hits)
	}
	if res.Hits[0].Path != "c01-contract/MODEL.md" {
		t.Fatalf("expected canonical c01-contract/MODEL.md at rank 1, got %q (hits=%+v)", res.Hits[0].Path, res.Hits)
	}
	if !containsStr(res.Hits[0].DuplicatePaths, "g02-native-carrier/sources/MODEL.md") {
		t.Fatalf("expected g02-native-carrier/sources/MODEL.md in DuplicatePaths, got %v", res.Hits[0].DuplicatePaths)
	}
	if res.Hits[1].Path != "docs/diverse_alpha.md" && res.Hits[1].Path != "docs/diverse_beta.md" {
		t.Fatalf("expected freed top_k slot to be filled by diverse doc, got %q", res.Hits[1].Path)
	}
	if res.Stats == nil || res.Stats.ReturnedHits != 2 || res.Stats.OmittedByPostFilter < 1 || !res.Stats.Truncated {
		t.Fatalf("expected ReturnedHits=2, OmittedByPostFilter>=1, Truncated=true; got %+v", res.Stats)
	}

	// 2. When all unique files fit in top_k, Truncated must be false.
	resAll, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "holonomic_mirror_contract_v9",
		Mode:  "lexical",
		TopK:  3,
	})
	if err != nil {
		t.Fatalf("SearchCode lexical topK=3: %v", err)
	}
	if len(resAll.Hits) != 3 {
		t.Fatalf("expected 3 unique hits, got %d", len(resAll.Hits))
	}
	if resAll.Stats == nil || resAll.Stats.Truncated {
		t.Fatalf("expected Truncated=false when all 3 unique hits fit in topK=3, got %+v", resAll.Stats)
	}

	// 3. THEORY.md vs sources/M9.md collapse cleanly.
	resTheory, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "spacetime_foliation_axiom_z4",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode theory: %v", err)
	}
	if len(resTheory.Hits) != 1 || resTheory.Hits[0].Path != "THEORY.md" || !containsStr(resTheory.Hits[0].DuplicatePaths, "sources/M9.md") {
		t.Fatalf("expected THEORY.md with DuplicatePaths=[sources/M9.md], got %+v", resTheory.Hits)
	}
	if resTheory.Stats == nil || resTheory.Stats.Truncated {
		t.Fatalf("expected Truncated=false for THEORY.md, got %+v", resTheory.Stats)
	}

	// 4. dedupe_content=false preserves raw duplicate hits while keeping 0.85x archive down-weighting.
	falseVal := false
	resRaw, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:         "holonomic_mirror_contract_v9",
		Mode:          "lexical",
		TopK:          5,
		DedupeContent: &falseVal,
	})
	if err != nil {
		t.Fatalf("SearchCode dedupe_content=false: %v", err)
	}
	if len(resRaw.Hits) != 4 {
		t.Fatalf("expected all 4 raw hits when dedupe_content=false, got %d: %+v", len(resRaw.Hits), resRaw.Hits)
	}
	canonIdx, archIdx := -1, -1
	for i, h := range resRaw.Hits {
		if len(h.DuplicatePaths) != 0 {
			t.Fatalf("expected empty DuplicatePaths when dedupe_content=false, got %v on %s", h.DuplicatePaths, h.Path)
		}
		if h.Path == "c01-contract/MODEL.md" {
			canonIdx = i
		}
		if h.Path == "g02-native-carrier/sources/MODEL.md" {
			archIdx = i
		}
	}
	if canonIdx < 0 || archIdx < 0 || canonIdx >= archIdx {
		t.Fatalf("expected canonical c01-contract/MODEL.md (%d) to rank ahead of archive g02-native-carrier/sources/MODEL.md (%d)", canonIdx, archIdx)
	}

	// 5. Direct SearchText Explain path.
	resExplain, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:   "holonomic_mirror_contract_v9 carrier",
		Mode:    "lexical",
		TopK:    2,
		Explain: true,
	})
	if err != nil {
		t.Fatalf("SearchCode explain: %v", err)
	}
	if len(resExplain.Hits) != 2 || resExplain.Hits[0].Path != "c01-contract/MODEL.md" || !containsStr(resExplain.Hits[0].DuplicatePaths, "g02-native-carrier/sources/MODEL.md") {
		t.Fatalf("explain path failed canonical-over-archive dedup: %+v", resExplain.Hits)
	}
	if resExplain.Stats == nil || resExplain.Stats.OmittedByPostFilter < 1 || !resExplain.Stats.Truncated {
		t.Fatalf("explain path stats mismatch: %+v", resExplain.Stats)
	}

	// 6. response_mode="passage": contentHash is populated before Body is cleared, AND normalized passage dedup works.
	resPassage, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:        "holonomic_mirror_contract_v9 carrier",
		Mode:         "lexical",
		ResponseMode: "passage",
		TopK:         2,
	})
	if err != nil {
		t.Fatalf("SearchCode passage: %v", err)
	}
	if len(resPassage.Hits) != 2 || resPassage.Hits[0].Path != "c01-contract/MODEL.md" || !containsStr(resPassage.Hits[0].DuplicatePaths, "g02-native-carrier/sources/MODEL.md") {
		t.Fatalf("passage mode failed contentHash dedup: %+v", resPassage.Hits)
	}
	if resPassage.Hits[0].Body != "" || resPassage.Hits[0].Passage == "" {
		t.Fatalf("expected passage mode to clear Body and set Passage, got body=%q passage=%q", resPassage.Hits[0].Body, resPassage.Hits[0].Passage)
	}

	resPassageDedup, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:           "passage_dedup_anchor_q7",
		Mode:            "lexical",
		ResponseMode:    "passage",
		MaxPassageRunes: 220,
		TopK:            5,
	})
	if err != nil {
		t.Fatalf("SearchCode passage dedup: %v", err)
	}
	if len(resPassageDedup.Hits) != 1 || resPassageDedup.Hits[0].Path != "docs/passage_canon.md" || !containsStr(resPassageDedup.Hits[0].DuplicatePaths, "historical/passage_copy.md") {
		t.Fatalf("expected normalized passage dedup to collapse historical/passage_copy.md into docs/passage_canon.md, got %+v", resPassageDedup.Hits)
	}

	// 7. SearchUnified forwards DedupeContent.
	uniDefault, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "spacetime_foliation_axiom_z4",
		Sources: []string{"repo"},
		Mode:    "lexical",
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("SearchUnified default: %v", err)
	}
	if len(uniDefault.Hits) != 1 || uniDefault.Hits[0].Path != "THEORY.md" {
		t.Fatalf("expected SearchUnified default to dedupe to THEORY.md, got %+v", uniDefault.Hits)
	}
	uniRaw, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:         "spacetime_foliation_axiom_z4",
		Sources:       []string{"repo"},
		Mode:          "lexical",
		TopK:          5,
		DedupeContent: &falseVal,
	})
	if err != nil {
		t.Fatalf("SearchUnified dedupe_content=false: %v", err)
	}
	if len(uniRaw.Hits) != 2 {
		t.Fatalf("expected SearchUnified dedupe_content=false to return 2 hits, got %+v", uniRaw.Hits)
	}
}

func TestSearchCodeCommitOverlayDedupMasksDeletedDuplicates(t *testing.T) {
	ctx := context.Background()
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

	modelBody := "# Overlay Model\n\nThe overlay_mirror_invariant_k3 contract guarantees commit-exact deduplication without leaking deleted copies.\n"
	writeFile("c01-contract/MODEL.md", modelBody)
	writeFile("g02-native-carrier/sources/MODEL.md", modelBody)
	writeFile("docs/diverse.md", "# Diverse\n\nIndependent discussion of overlay_mirror_invariant_k3 boundary conditions.\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base commit")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Branch A: delete the archive mirror copy without re-syncing TreeDB.
	runGitCommit(t, repoDir, "checkout", "-b", "del-archive", baseSHA)
	if err := os.Remove(filepath.Join(repoDir, "g02-native-carrier/sources/MODEL.md")); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "delete archive mirror")
	delArchiveSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Branch B: delete the canonical copy while keeping the archive copy.
	runGitCommit(t, repoDir, "checkout", "-b", "del-canon", baseSHA)
	if err := os.Remove(filepath.Join(repoDir, "c01-contract/MODEL.md")); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "delete canonical copy")
	delCanonSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Branch C: add a third archive mirror in the overlay.
	runGitCommit(t, repoDir, "checkout", "-b", "add-mirror", baseSHA)
	writeFile("archive/MODEL.md", modelBody)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "add archive mirror")
	addMirrorSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	runGitCommit(t, repoDir, "checkout", "main")
	eng := search.NewEngine(st)

	// Deleted archive duplicate must NOT leak into DuplicatePaths.
	resDelArch, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "overlay_mirror_invariant_k3",
		Ref:   delArchiveSHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode delArchiveSHA: %v", err)
	}
	if len(resDelArch.Hits) != 2 {
		t.Fatalf("expected 2 hits at delArchiveSHA, got %d: %+v", len(resDelArch.Hits), resDelArch.Hits)
	}
	for _, h := range resDelArch.Hits {
		if h.Path == "g02-native-carrier/sources/MODEL.md" {
			t.Fatalf("deleted archive copy must not appear in hits: %+v", resDelArch.Hits)
		}
		if len(h.DuplicatePaths) != 0 {
			t.Fatalf("deleted archive copy leaked into DuplicatePaths for %s: %v", h.Path, h.DuplicatePaths)
		}
	}

	// Deleted canonical copy must NOT hide the surviving archive copy.
	resDelCanon, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "overlay_mirror_invariant_k3",
		Ref:   delCanonSHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode delCanonSHA: %v", err)
	}
	foundArchive := false
	for _, h := range resDelCanon.Hits {
		if h.Path == "c01-contract/MODEL.md" {
			t.Fatalf("deleted canonical copy must not appear in hits: %+v", resDelCanon.Hits)
		}
		if h.Path == "g02-native-carrier/sources/MODEL.md" {
			foundArchive = true
			if len(h.DuplicatePaths) != 0 {
				t.Fatalf("deleted canonical copy leaked into DuplicatePaths: %v", h.DuplicatePaths)
			}
		}
	}
	if !foundArchive {
		t.Fatalf("surviving archive copy hidden by deleted canonical copy: %+v", resDelCanon.Hits)
	}

	// Overlay-added mirror collapses cleanly into canonical hit (including in passage mode).
	resAddMirror, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:        "overlay_mirror_invariant_k3",
		Ref:          addMirrorSHA,
		Mode:         "lexical",
		ResponseMode: "passage",
		TopK:         5,
	})
	if err != nil {
		t.Fatalf("SearchCode addMirrorSHA: %v", err)
	}
	if len(resAddMirror.Hits) != 2 {
		t.Fatalf("expected 2 unique hits at addMirrorSHA, got %d: %+v", len(resAddMirror.Hits), resAddMirror.Hits)
	}
	var canonHit *search.Hit
	for i := range resAddMirror.Hits {
		if resAddMirror.Hits[i].Path == "c01-contract/MODEL.md" {
			canonHit = &resAddMirror.Hits[i]
		}
	}
	if canonHit == nil {
		t.Fatalf("expected c01-contract/MODEL.md in hits, got %+v", resAddMirror.Hits)
	}
	if len(canonHit.DuplicatePaths) != 2 {
		t.Fatalf("expected 2 collapsed archive paths in DuplicatePaths, got %v", canonHit.DuplicatePaths)
	}
}

func TestSearchCodeSingleIdentifierDefBoostArchiveMirrorDedup(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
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

	defSrc := "package mirrorpkg\n\n// ComputeMirrorContract evaluates the canonical invariant.\nfunc ComputeMirrorContract(x int) int {\n\treturn x*2 + 1\n}\n"
	callerSrc := "package callerpkg\n\nfunc InvokeCaller() int {\n\t// Calls ComputeMirrorContract from another package.\n\treturn ComputeMirrorContract(21)\n}\n"

	// Canonical path sorts lexicographically AFTER archive/a.go and sources/a.go.
	writeFile("z_pkg/a.go", defSrc)
	writeFile("archive/a.go", defSrc)
	writeFile("sources/a.go", defSrc)
	writeFile("a_caller/caller.go", callerSrc)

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
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	containsStr := func(xs []string, want string) bool {
		for _, x := range xs {
			if x == want {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name         string
		explain      bool
		responseMode string
	}{
		{name: "lexical_compact", explain: false, responseMode: "compact"},
		{name: "lexical_explain", explain: true, responseMode: "compact"},
		{name: "lexical_passage", explain: false, responseMode: "passage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := eng.SearchCode(ctx, search.CodeOptions{
				Query:        "ComputeMirrorContract",
				Mode:         "lexical",
				ResponseMode: tc.responseMode,
				Explain:      tc.explain,
				TopK:         5,
			})
			if err != nil {
				t.Fatalf("SearchCode(%s): %v", tc.name, err)
			}
			if len(res.Hits) != 2 {
				t.Fatalf("expected 2 unique hits (z_pkg/a.go + a_caller/caller.go), got %d: %+v", len(res.Hits), res.Hits)
			}
			if res.Hits[0].Path != "z_pkg/a.go" || res.Hits[0].Rank != 1 {
				t.Fatalf("expected canonical z_pkg/a.go at rank 1, got path=%q rank=%d (hits=%+v)", res.Hits[0].Path, res.Hits[0].Rank, res.Hits)
			}
			if !containsStr(res.Hits[0].DuplicatePaths, "archive/a.go") || !containsStr(res.Hits[0].DuplicatePaths, "sources/a.go") {
				t.Fatalf("expected archive/a.go and sources/a.go in DuplicatePaths, got %v", res.Hits[0].DuplicatePaths)
			}
			for _, h := range res.Hits {
				if h.Path == "archive/a.go" || h.Path == "sources/a.go" {
					t.Fatalf("archive mirror %q was re-injected as a separate hit: %+v", h.Path, res.Hits)
				}
			}
		})
	}
}

func TestIsArchiveOrMirrorPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		// Positive cases: leading and nested archive/mirror segments
		{"sources/MODEL.md", true},
		{"g02-native-carrier/sources/MODEL.md", true},
		{"historical/v1/notes.md", true},
		{"docs/historical/old.md", true},
		{"archive/a.go", true},
		{"pkg/archives/old.go", true},
		{"vendor/github.com/foo/bar.go", true},
		{"third_party/protobuf/a.proto", true},
		{"snapshots/2026-01/state.md", true},
		// Windows separators, ./ and / prefixes, uppercase/mixed-case
		{`g02\sources\MODEL.md`, true},
		{`Vendor\pkg\a.go`, true},
		{"./sources/M9.md", true},
		{"/archive/legacy.go", true},
		{"DOCS/ARCHIVE/README.md", true},
		{"Sources/M9.md", true},
		{"pkg/Third_Party/lib.go", true},
		// Negative cases
		{"", false},
		{"sources", false},
		{"archive.md", false},
		{"my_sources_file.go", false},
		{"pkg/archive_utils.go", false},
		{"pkg/sources_helper/main.go", false},
		{"c01-contract/MODEL.md", false},
		{"THEORY.md", false},
	}
	for _, tc := range cases {
		if got := search.IsArchiveOrMirrorPath(tc.path); got != tc.want {
			t.Errorf("IsArchiveOrMirrorPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestSearchCodePassageDedupPreservesCase(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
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

	// Two >= 80-rune Go passages that differ only in case ("ALLOW" vs "allow").
	writeFile("policy/upper.go", "package policy\n\n// EvaluateCaseSensitivePolicy checks case_sensitive_passage_token_p2 and returns the uppercase verdict string.\nfunc EvaluateUpper() string {\n\treturn \"ALLOW\"\n}\n")
	writeFile("policy/lower.go", "package policy\n\n// EvaluateCaseSensitivePolicy checks case_sensitive_passage_token_p2 and returns the uppercase verdict string.\nfunc EvaluateLower() string {\n\treturn \"allow\"\n}\n")
	// Also test identical function names in different packages differing only in "ALLOW" vs "allow".
	writeFile("pkg_upper/verdict.go", "package pkgupper\n\n// case_sensitive_verdict_marker_z9 enforces exact policy verdict token formatting across gateways.\nfunc Verdict() string {\n\treturn \"ALLOW\"\n}\n")
	writeFile("pkg_lower/verdict.go", "package pkglower\n\n// case_sensitive_verdict_marker_z9 enforces exact policy verdict token formatting across gateways.\nfunc Verdict() string {\n\treturn \"allow\"\n}\n")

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
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	res, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:           "case_sensitive_verdict_marker_z9",
		Mode:            "lexical",
		ResponseMode:    "passage",
		MaxPassageRunes: 240,
		TopK:            5,
	})
	if err != nil {
		t.Fatalf("SearchCode passage: %v", err)
	}
	if len(res.Hits) != 2 {
		t.Fatalf("expected both case-distinct code passages to be preserved, got %d: %+v", len(res.Hits), res.Hits)
	}
	for _, h := range res.Hits {
		if len(h.DuplicatePaths) != 0 {
			t.Fatalf("case-distinct passage %s should not have DuplicatePaths, got %v", h.Path, h.DuplicatePaths)
		}
	}
}

func TestSearchCodePassageDedupPreservesCodeWhitespace(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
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

	// Two >= 80-rune Go passages differing only in internal string-literal whitespace ("hello  world" vs "hello world").
	writeFile("pkg_a/msg.go", "package pkga\n\n// whitespace_sensitive_code_marker_w4 verifies literal spacing is preserved in code passages.\nfunc Banner() string {\n\treturn \"hello  world\"\n}\n")
	writeFile("pkg_b/msg.go", "package pkgb\n\n// whitespace_sensitive_code_marker_w4 verifies literal spacing is preserved in code passages.\nfunc Banner() string {\n\treturn \"hello world\"\n}\n")

	// Two >= 80-rune Markdown prose passages differing only in line wrapping / spacing should still collapse.
	writeFile("docs/prose_ws.md", "# Prose Invariant\n\nThe prose_whitespace_mirror_w8 invariant guarantees that wrapped markdown documentation paragraphs collapse cleanly across mirror copies.\n")
	writeFile("sources/prose_ws.md", "# Prose Invariant\n\nThe prose_whitespace_mirror_w8   invariant\nguarantees that wrapped   markdown documentation paragraphs collapse cleanly across mirror copies.\n")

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
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	// 1. Code passages differing only in whitespace must NOT collapse.
	codeRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:           "whitespace_sensitive_code_marker_w4",
		Mode:            "lexical",
		ResponseMode:    "passage",
		MaxPassageRunes: 240,
		TopK:            5,
	})
	if err != nil {
		t.Fatalf("SearchCode code whitespace: %v", err)
	}
	if len(codeRes.Hits) != 2 {
		t.Fatalf("expected both whitespace-distinct code passages to be preserved, got %d: %+v", len(codeRes.Hits), codeRes.Hits)
	}
	for _, h := range codeRes.Hits {
		if len(h.DuplicatePaths) != 0 {
			t.Fatalf("whitespace-distinct code passage %s should not have DuplicatePaths, got %v", h.Path, h.DuplicatePaths)
		}
	}

	// 2. Prose passages differing only in whitespace/line-wrapping MUST still collapse.
	proseRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:           "prose_whitespace_mirror_w8",
		Mode:            "lexical",
		ResponseMode:    "passage",
		MaxPassageRunes: 240,
		TopK:            5,
	})
	if err != nil {
		t.Fatalf("SearchCode prose whitespace: %v", err)
	}
	if len(proseRes.Hits) != 1 || proseRes.Hits[0].Path != "docs/prose_ws.md" || len(proseRes.Hits[0].DuplicatePaths) != 1 || proseRes.Hits[0].DuplicatePaths[0] != "sources/prose_ws.md" {
		t.Fatalf("expected prose mirror to collapse into docs/prose_ws.md with DuplicatePaths=[sources/prose_ws.md], got %+v", proseRes.Hits)
	}
}
