package search_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func copyDirRecursive(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	})
	if err != nil {
		t.Fatalf("copyDirRecursive(%s -> %s): %v", src, dst, err)
	}
}

func openAcmeRetailCorpus(t *testing.T, extraFiles map[string]string) (*store.Store, *search.Engine, string) {
	t.Helper()
	tmp := t.TempDir()
	corpusDir := filepath.Join(tmp, "corpus")
	copyDirRecursive(t, filepath.Join("..", "okf", "testdata", "acme_retail"), corpusDir)

	for rel, content := range extraFiles {
		full := filepath.Join(corpusDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SourceKind = config.SourceKindCorpus
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	return st, search.NewEngine(st), corpusDir
}

func TestSearchOKFQualifiersAndDeprecationRanking(t *testing.T) {
	ctx := context.Background()
	st, eng, _ := openAcmeRetailCorpus(t, map[string]string{
		"code/sample.go": "package sample\n\n// type: string status: \"ok\" tag:v1 okf:other\nfunc GrossMarginSample() string { return \"type: string\" }\n",
	})

	// Seed a synthetic GitHub issue mentioning "revenue" and "gross margin" to prove
	// SearchUnified automatically skips ColGHItems when okf:* qualifiers are present.
	ghRaw, err := json.Marshal(map[string]any{
		"title":        "Revenue and Gross Margin Issue",
		"labels_text":  "finance",
		"files_changed": "",
		"body":         "Investigate gross margin and revenue calculation discrepancy",
		"chunk_ordinal": 0,
		"meta": map[string]any{
			"kind":        "issue",
			"number":      999,
			"state":       "open",
			"author":      "alice",
			"is_bot":      false,
			"chunk_count": 1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doccodec.InsertJSON(st.GHItems, []byte("gh:issue:999#0"), ghRaw); err != nil {
		t.Fatalf("insert synthetic gh item: %v", err)
	}

	// 1. Quoted multi-word okf:type="Attested Computation" (qualifier-only in SearchCode & SearchUnified)
	for _, via := range []string{"code", "unified"} {
		var resp search.Response
		var sErr error
		if via == "code" {
			resp, sErr = eng.SearchCode(ctx, search.CodeOptions{
				Query: `okf:type="Attested Computation"`,
				Mode:  "lexical",
				TopK:  10,
			})
		} else {
			resp, sErr = eng.SearchUnified(ctx, search.UnifiedOptions{
				Query: `okf:type="Attested Computation"`,
				Mode:  "lexical",
				TopK:  10,
			})
		}
		if sErr != nil {
			t.Fatalf("%s qualifier-only Attested Computation: %v", via, sErr)
		}
		if len(resp.Hits) < 2 {
			t.Fatalf("%s expected >=2 Attested Computation hits, got %d", via, len(resp.Hits))
		}
		for _, h := range resp.Hits {
			if h.Source != "repo" {
				t.Fatalf("%s expected only repo hits, got source=%q", via, h.Source)
			}
			if h.OKFType != "Attested Computation" {
				t.Fatalf("%s expected okf_type=Attested Computation, got %q for %s", via, h.OKFType, h.Path)
			}
			if h.OKFStatus != "" {
				t.Fatalf("%s expected omitted okf_status for stable concept %s, got %q", via, h.Path, h.OKFStatus)
			}
		}
	}

	// 2. SearchUnified with okf:* + explicit GitHub-only source must return 0 hits cleanly.
	ghOnlyResp, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "okf:type=Metric revenue",
		Sources: []string{"issues"},
		Mode:    "lexical",
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchUnified okf:* with sources=[issues]: %v", err)
	}
	if len(ghOnlyResp.Hits) != 0 {
		t.Fatalf("expected 0 hits when okf:* combined with issues-only source, got %d", len(ghOnlyResp.Hits))
	}

	// 3. Default deprecation down-ranking on acme_retail:
	// "gross margin" MUST rank metrics/gross-margin.md #1 ahead of metrics/gross-margin-legacy.md.
	gmResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "gross margin",
		Mode:  "lexical",
		TopK:  15,
	})
	if err != nil {
		t.Fatalf("SearchCode gross margin: %v", err)
	}
	if len(gmResp.Hits) < 2 {
		t.Fatalf("expected >=2 hits for gross margin, got %d", len(gmResp.Hits))
	}
	if gmResp.Hits[0].Path != "metrics/gross-margin.md" {
		t.Fatalf("expected metrics/gross-margin.md ranked #1 ahead of legacy, got #1=%s (score=%.4f), hits=%+v",
			gmResp.Hits[0].Path, gmResp.Hits[0].Score, gmResp.Hits)
	}
	foundLegacy := false
	for _, h := range gmResp.Hits {
		if h.Path == "metrics/gross-margin-legacy.md" {
			foundLegacy = true
			if h.OKFStatus != "deprecated" {
				t.Fatalf("expected okf_status=deprecated on legacy hit, got %q", h.OKFStatus)
			}
			if h.OKFSupersededBy != "metrics/gross-margin.md" {
				t.Fatalf("expected okf_superseded_by=metrics/gross-margin.md, got %q", h.OKFSupersededBy)
			}
		}
	}
	if !foundLegacy {
		var paths []string
		for _, h := range gmResp.Hits {
			paths = append(paths, h.Path)
		}
		t.Fatalf("expected metrics/gross-margin-legacy.md to appear in results (down-ranked, not hidden), got paths=%v", paths)
	}

	// 4. Explicit okf:status=deprecated returns ONLY deprecated concepts.
	depResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:status=deprecated gross margin",
		Mode:  "lexical",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:status=deprecated: %v", err)
	}
	if len(depResp.Hits) == 0 || depResp.Hits[0].Path != "metrics/gross-margin-legacy.md" {
		t.Fatalf("expected metrics/gross-margin-legacy.md for okf:status=deprecated, got %+v", depResp.Hits)
	}

	// 5. okf:trust=human and okf:fresh and okf:bundle=.
	humanResp, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query: "okf:type=Metric okf:trust=human okf:fresh okf:bundle=.",
		Mode:  "lexical",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchUnified trust/fresh/bundle: %v", err)
	}
	if len(humanResp.Hits) == 0 {
		t.Fatalf("expected >=1 human-reviewed fresh Metric in root bundle")
	}
	for _, h := range humanResp.Hits {
		if h.OKFTrust != "human_reviewed" {
			t.Fatalf("expected human_reviewed trust for %s, got %q", h.Path, h.OKFTrust)
		}
		if h.OKFStale {
			t.Fatalf("expected non-stale hit for okf:fresh, got stale=true on %s", h.Path)
		}
	}

	// 6. Code query non-collision (`type: string`) & ZERO okf_* JSON keys on .go hits!
	codeResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: `type: string status: "ok" tag:v1 okf:other`,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode non-collision query: %v", err)
	}
	if len(codeResp.Hits) == 0 || codeResp.Hits[0].Path != "code/sample.go" {
		t.Fatalf("expected code/sample.go hit for non-collision query, got %+v", codeResp.Hits)
	}
	hitJSON, err := json.Marshal(codeResp.Hits[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(hitJSON), `"okf_`) {
		t.Fatalf("non-OKF .go hit MUST emit zero okf_* JSON keys, got: %s", string(hitJSON))
	}
}

func TestSearchOKFBatchEmbeddingStripsQualifiers(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	corpusDir := filepath.Join(tmp, "corpus")
	copyDirRecursive(t, filepath.Join("..", "okf", "testdata", "acme_retail"), corpusDir)

	var mu sync.Mutex
	var recordedInputs []string
	recording := false

	embedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var inputs []string
		switch v := req.Input.(type) {
		case string:
			inputs = []string{v}
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					inputs = append(inputs, s)
				}
			}
		}
		mu.Lock()
		if recording {
			recordedInputs = append(recordedInputs, inputs...)
		}
		mu.Unlock()

		data := make([]map[string]any, len(inputs))
		for i := range inputs {
			data[i] = map[string]any{
				"index":     i,
				"embedding": []float32{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedSrv.Close()

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SourceKind = config.SourceKindCorpus
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.Embedding.Provider = "openai_compat"
	cfg.Embedding.BaseURL = embedSrv.URL + "/v1"
	cfg.Embedding.Model = "okf-embed-strip-test"
	cfg.Embedding.Dimensions = 8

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

	mu.Lock()
	recording = true
	recordedInputs = nil
	mu.Unlock()

	// Batch with one qualified text query and one qualifier-only query:
	// embedQueryBatch MUST receive ONLY "revenue" (never "okf:type=Metric revenue", never "").
	if _, err := eng.SearchCode(ctx, search.CodeOptions{
		Queries: []string{"okf:type=Metric revenue", "okf:type=Metric okf:fresh"},
		Mode:    "hybrid",
		TopK:    5,
	}); err != nil {
		t.Fatalf("SearchCode hybrid batch: %v", err)
	}
	if _, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Queries: []string{"okf:type=Policy margin", "okf:trust=human"},
		Mode:    "hybrid",
		TopK:    5,
	}); err != nil {
		t.Fatalf("SearchUnified hybrid batch: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), recordedInputs...)
	mu.Unlock()

	for _, inp := range got {
		if strings.Contains(inp, "okf:") {
			t.Fatalf("embedQueryBatch received raw okf:* qualifier %q (must be stripped!)", inp)
		}
		if strings.TrimSpace(inp) == "" {
			t.Fatalf("embedQueryBatch received empty input for qualifier-only query")
		}
	}
	foundRev := false
	foundMargin := false
	for _, inp := range got {
		if inp == "revenue" {
			foundRev = true
		}
		if inp == "margin" {
			foundMargin = true
		}
	}
	if !foundRev || !foundMargin {
		t.Fatalf("expected stripped residual texts 'revenue' and 'margin' in embed inputs, got %v", got)
	}
}

func TestSearchOKFSingleFileCommitOverlayNestedBundle(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Base commit: nested OKF bundle under knowledge/finance/
	writeFile("knowledge/finance/index.md", "---\nokf_version: \"0.3\"\ntitle: Finance Bundle\nlicense: CC-BY-4.0\n---\n\n# Finance Bundle\n")
	writeFile("knowledge/finance/metrics/ebitda.md", "---\ntype: Metric\ntitle: EBITDA\ntags: [finance, quarterly]\nstatus: stable\nverified:\n  - by: human:cfo@example.com\n    at: \"2026-01-10T00:00:00Z\"\n---\n\n# EBITDA\n\nBaseline EBITDA formula.\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base okf nested bundle")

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

	// Commit 2: modify ONLY metrics/ebitda.md (index.md is UNCHANGED!), adding a new
	// tag and body line, without re-syncing TreeDB.
	writeFile("knowledge/finance/metrics/ebitda.md", strings.Join([]string{
		"---",
		"type: Metric",
		"title: Adjusted EBITDA",
		"tags: [finance, overlay_tag]",
		"status: draft",
		"verified:",
		"  - by: human:cfo@example.com",
		"    at: \"2026-02-01T00:00:00Z\"",
		"---",
		"",
		"# Adjusted EBITDA",
		"",
		"Overlay sentinel token overlay_ebitda_v2.",
	}, "\n")+"\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "update single concept in nested bundle")
	overlaySHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:bundle=knowledge/finance okf:tag=overlay_tag okf:status=draft overlay_ebitda_v2",
		Ref:   overlaySHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode overlay OKF: %v", err)
	}
	if len(resp.Hits) != 1 {
		t.Fatalf("expected 1 overlay OKF hit, got %d (%+v)", len(resp.Hits), resp.Hits)
	}
	h := resp.Hits[0]
	if h.Path != "knowledge/finance/metrics/ebitda.md" {
		t.Fatalf("unexpected hit path %q", h.Path)
	}
	if h.OKFType != "Metric" || h.OKFStatus != "draft" || h.OKFTrust != "human_reviewed" {
		t.Fatalf("unexpected overlay OKF metadata: type=%q status=%q trust=%q", h.OKFType, h.OKFStatus, h.OKFTrust)
	}
	// Frontmatter occupies lines 1..9 (9 newlines before body line 10), so body must start at >= 10!
	if h.StartLine < 10 {
		t.Fatalf("expected frontmatter-stripped 1-based StartLine >= 10, got %d", h.StartLine)
	}

	// Qualifier-only query with commit-pinned Ref must also verify overlay base stability and stamp snapshot.
	qualOverlayResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:bundle=knowledge/finance okf:tag=overlay_tag okf:status=draft",
		Ref:   overlaySHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode qualifier-only overlay OKF: %v", err)
	}
	if len(qualOverlayResp.Hits) != 1 || qualOverlayResp.Hits[0].Path != "knowledge/finance/metrics/ebitda.md" {
		t.Fatalf("expected 1 qualifier-only overlay hit, got %+v", qualOverlayResp.Hits)
	}
	if qualOverlayResp.Snapshot == nil || qualOverlayResp.Snapshot.VerifiedCommit != overlaySHA {
		t.Fatalf("expected stamped VerifiedCommit=%s on qualifier-only overlay response, got %+v", overlaySHA, qualOverlayResp.Snapshot)
	}
}

func TestDocGraphOKFZeroFSAndMultiHopPath(t *testing.T) {
	ctx := context.Background()
	_, eng, corpusDir := openAcmeRetailCorpus(t, nil)

	// Delete ALL on-disk source files to prove 100% TreeDB-native zero-FS execution!
	if err := os.RemoveAll(corpusDir); err != nil {
		t.Fatalf("remove corpusDir: %v", err)
	}

	// 1. doc_graph(mode="okf") with zero FS access
	okfResp, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "okf",
		TopK: 10,
	})
	if err != nil {
		t.Fatalf("DocGraph mode=okf: %v", err)
	}
	if okfResp.Mode != "okf" || len(okfResp.OKFBundles) != 1 {
		t.Fatalf("expected 1 OKF bundle summary, got mode=%q len=%d", okfResp.Mode, len(okfResp.OKFBundles))
	}
	b := okfResp.OKFBundles[0]
	if !b.Conformant || b.ErrorCount != 0 {
		t.Fatalf("expected acme_retail conformant with 0 errors, got conformant=%v errors=%d findings=%+v",
			b.Conformant, b.ErrorCount, b.Findings)
	}
	if b.ConceptCount == 0 || b.BrokenLinkCount != 0 {
		t.Fatalf("expected ConceptCount>0 and BrokenLinkCount=0, got concepts=%d broken=%d (%+v)",
			b.ConceptCount, b.BrokenLinkCount, b.BrokenLinks)
	}
	if len(b.Superseded) == 0 {
		t.Fatalf("expected superseded redirect for gross-margin-legacy.md, got 0")
	}

	// 2. doc_graph(mode="path") multi-hop across okf_computation -> okf_attester to non-.md Python asset!
	pathResp, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode:       "path",
		Path:       "metrics/revenue.md",
		TargetPath: "attesters/sql_equality.py",
		Depth:      4,
	})
	if err != nil {
		t.Fatalf("DocGraph mode=path: %v", err)
	}
	if !pathResp.Found || len(pathResp.PathHops) != 2 {
		t.Fatalf("expected 2-hop path metrics/revenue.md -> computations/revenue-ytd.md -> attesters/sql_equality.py, got found=%v hops=%+v note=%q",
			pathResp.Found, pathResp.PathHops, pathResp.Note)
	}
	if pathResp.PathHops[0].ResolvedPath != "computations/revenue-ytd.md" ||
		pathResp.PathHops[1].ResolvedPath != "attesters/sql_equality.py" {
		t.Fatalf("unexpected path hops: %+v", pathResp.PathHops)
	}
}

func TestDocGraphOKFBoundedMultiBundleTopK(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	corpusDir := filepath.Join(tmp, "corpus")
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(corpusDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Create 3 distinct OKF bundles: gamma, alpha, beta (out of order).
	for _, b := range []string{"gamma", "alpha", "beta"} {
		writeFile(b+"/index.md", "---\nokf_version: \"0.3\"\ntitle: "+b+" bundle\nlicense: CC-BY-4.0\n---\n\n# "+b+"\n\n- [Concept A](concepts/a.md)\n")
		writeFile(b+"/concepts/a.md", "---\ntype: Metric\ntitle: "+b+" A\nstatus: stable\n---\n\n# A\n\nSee [Concept B](./b.md).\n")
		writeFile(b+"/concepts/b.md", "---\ntype: Policy\ntitle: "+b+" B\nstatus: stable\n---\n\n# B\n\nPolicy body.\n")
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SourceKind = config.SourceKindCorpus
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

	// top_k=1 must return ONLY lexicographically smallest bundle "alpha" with Truncated=true.
	resp1, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "okf", TopK: 1})
	if err != nil {
		t.Fatalf("DocGraph mode=okf top_k=1: %v", err)
	}
	if !resp1.Truncated || len(resp1.OKFBundles) != 1 {
		t.Fatalf("expected 1 bundle with Truncated=true, got len=%d truncated=%v", len(resp1.OKFBundles), resp1.Truncated)
	}
	if resp1.OKFBundles[0].BundleRoot != "alpha" || resp1.OKFBundles[0].ConceptCount != 2 || resp1.OKFBundles[0].BrokenLinkCount != 0 {
		t.Fatalf("unexpected top_k=1 bundle summary: %+v", resp1.OKFBundles[0])
	}

	// top_k=2 must return "alpha", "beta" in deterministic order with Truncated=true.
	resp2, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "okf", TopK: 2})
	if err != nil {
		t.Fatalf("DocGraph mode=okf top_k=2: %v", err)
	}
	if !resp2.Truncated || len(resp2.OKFBundles) != 2 || resp2.OKFBundles[0].BundleRoot != "alpha" || resp2.OKFBundles[1].BundleRoot != "beta" {
		t.Fatalf("expected [alpha, beta] truncated=true, got %+v truncated=%v", resp2.OKFBundles, resp2.Truncated)
	}
}

func TestSearchOKFQualifierOnlyAuthorAndPageFilters(t *testing.T) {
	ctx := context.Background()
	_, eng, _ := openAcmeRetailCorpus(t, nil)

	// page_min=1 must exclude Markdown OKF concepts (StartPage==0), matching text-bearing search.
	pageResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:   "okf:type=Metric",
		PageMin: 1,
		Mode:    "lexical",
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:type=Metric page_min=1: %v", err)
	}
	if len(pageResp.Hits) != 0 {
		t.Fatalf("expected 0 hits when page_min=1 applied to qualifier-only Markdown query, got %d (%+v)", len(pageResp.Hits), pageResp.Hits)
	}

	// Unmatched author filter must exclude Markdown OKF concepts in both SearchCode & SearchUnified.
	authCodeResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:  "okf:type=Metric",
		Author: "nonexistent-author-xyz",
		Mode:   "lexical",
		TopK:   10,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:type=Metric author: %v", err)
	}
	if len(authCodeResp.Hits) != 0 {
		t.Fatalf("expected 0 hits for unmatched author on qualifier-only SearchCode, got %d", len(authCodeResp.Hits))
	}

	authUnifiedResp, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "okf:type=Metric",
		Author:  "nonexistent-author-xyz",
		PageMin: 1,
		Mode:    "lexical",
		TopK:    10,
	})
	if err != nil {
		t.Fatalf("SearchUnified okf:type=Metric author/page_min: %v", err)
	}
	if len(authUnifiedResp.Hits) != 0 {
		t.Fatalf("expected 0 hits for unmatched author/page_min on qualifier-only SearchUnified, got %d", len(authUnifiedResp.Hits))
	}
}

func TestSearchOKFEpochZeroStaleAfterPersistence(t *testing.T) {
	ctx := context.Background()
	_, eng, _ := openAcmeRetailCorpus(t, map[string]string{
		"metrics/epoch-zero.md": strings.Join([]string{
			"---",
			"type: Metric",
			"title: Epoch Zero Stale Metric",
			"tags: [epoch-zero-tag]",
			"status: stable",
			"stale_after: \"1970-01-01T00:00:00Z\"",
			"---",
			"",
			"# Epoch Zero Stale Metric",
			"",
			"Unique sentinel token epoch_zero_stale_sentinel.",
		}, "\n") + "\n",
	})

	// 1. Text search without okf:fresh returns hit with OKFStale == true.
	res, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "epoch_zero_stale_sentinel",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode epoch_zero_stale_sentinel: %v", err)
	}
	if len(res.Hits) != 1 || res.Hits[0].Path != "metrics/epoch-zero.md" || !res.Hits[0].OKFStale {
		t.Fatalf("expected metrics/epoch-zero.md with OKFStale=true, got %+v", res.Hits)
	}

	// 2. okf:fresh excludes it in both text-bearing and qualifier-only queries.
	freshText, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:fresh epoch_zero_stale_sentinel",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:fresh text: %v", err)
	}
	if len(freshText.Hits) != 0 {
		t.Fatalf("expected okf:fresh text query to exclude epoch-zero stale concept, got %+v", freshText.Hits)
	}

	freshQualOnly, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:tag=epoch-zero-tag okf:fresh",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:fresh qualifier-only: %v", err)
	}
	if len(freshQualOnly.Hits) != 0 {
		t.Fatalf("expected okf:fresh qualifier-only query to exclude epoch-zero stale concept, got %+v", freshQualOnly.Hits)
	}

	// 3. doc_graph(mode="okf") counts it in StaleCount and emits I201.
	dg, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "okf", TopK: 10})
	if err != nil {
		t.Fatalf("DocGraph mode=okf: %v", err)
	}
	if len(dg.OKFBundles) != 1 || dg.OKFBundles[0].StaleCount < 1 {
		t.Fatalf("expected StaleCount >= 1 for epoch-zero stale_after, got %+v", dg.OKFBundles)
	}
	foundI201 := false
	for _, f := range dg.OKFBundles[0].Findings {
		if f.Code == "I201" && f.Path == "metrics/epoch-zero.md" {
			foundI201 = true
			break
		}
	}
	if !foundI201 {
		t.Fatalf("expected I201 finding for metrics/epoch-zero.md, got findings=%+v", dg.OKFBundles[0].Findings)
	}
}

func TestSearchOKFQualifierOnlyBoundedTopKOrder(t *testing.T) {
	ctx := context.Background()
	_, eng, _ := openAcmeRetailCorpus(t, nil)

	allResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:status=any",
		Mode:  "lexical",
		TopK:  20,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:status=any TopK=20: %v", err)
	}
	if len(allResp.Hits) < 5 {
		t.Fatalf("expected >=5 concepts in acme_retail, got %d", len(allResp.Hits))
	}

	top3Resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:status=any",
		Mode:  "lexical",
		TopK:  3,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:status=any TopK=3: %v", err)
	}
	if len(top3Resp.Hits) != 3 {
		t.Fatalf("expected 3 hits for TopK=3, got %d", len(top3Resp.Hits))
	}
	if top3Resp.Stats == nil || !top3Resp.Stats.Truncated {
		t.Fatalf("expected Stats.Truncated=true for TopK=3, got %+v", top3Resp.Stats)
	}
	for i := 0; i < 3; i++ {
		if top3Resp.Hits[i].Path != allResp.Hits[i].Path {
			t.Fatalf("top-3 hit[%d] mismatch: got %q, want %q", i, top3Resp.Hits[i].Path, allResp.Hits[i].Path)
		}
	}
}

func TestSearchOKFOverlaySubIndexBundleRootPrecedence(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	copyDirRecursive(t, filepath.Join("..", "okf", "testdata", "acme_retail"), repoDir)
	runGitCommit(t, repoDir, "init", "-b", "main")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base acme_retail")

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

	// Edit ONLY metrics/revenue.md (metrics/index.md is an unchanged sub-index;
	// root index.md has explicit okf_version: "0.3").
	revPath := filepath.Join(repoDir, "metrics", "revenue.md")
	origBytes, err := os.ReadFile(revPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := string(origBytes) + "\nOverlay revenue marker subindex_precedence_sentinel.\n"
	if err := os.WriteFile(revPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "edit metrics/revenue.md")
	overlaySHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:bundle=. subindex_precedence_sentinel",
		Ref:   overlaySHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode overlay okf:bundle=.: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].Path != "metrics/revenue.md" {
		t.Fatalf("expected metrics/revenue.md to resolve to explicit root bundle '.', got %+v", resp.Hits)
	}
}

func TestSearchOKFOverlayV02SupersededByTargetExists(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("index.md", "---\nokf_version: \"0.2\"\ntitle: Legacy v0.2 Bundle\nlicense: CC-BY-4.0\n---\n\n# Legacy Bundle\n")
	writeFile("metrics/new.md", "---\ntype: Metric\ntitle: New Metric\nstatus: stable\n---\n\n# New Metric\n\nActive definition.\n")
	writeFile("metrics/old.md", "---\ntype: Metric\ntitle: Old Metric\nstatus: stable\n---\n\n# Old Metric\n\nInitial definition.\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base v0.2 bundle")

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

	// Edit metrics/old.md in overlay to deprecate with bare root-relative v0.2 path "metrics/new.md".
	writeFile("metrics/old.md", "---\ntype: Metric\ntitle: Old Metric\nstatus: deprecated\nsuperseded_by: metrics/new.md\n---\n\n# Old Metric\n\nLegacy sentinel v02_redirect_sentinel.\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "deprecate old metric with v0.2 bare root-relative path")
	overlaySHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:status=deprecated v02_redirect_sentinel",
		Ref:   overlaySHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode v0.2 overlay redirect: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].Path != "metrics/old.md" {
		t.Fatalf("expected metrics/old.md hit, got %+v", resp.Hits)
	}
	if resp.Hits[0].OKFSupersededBy != "metrics/new.md" {
		t.Fatalf("expected OKFSupersededBy=%q (v0.2 root-relative target exists), got %q", "metrics/new.md", resp.Hits[0].OKFSupersededBy)
	}
}

func TestSearchOKFOverlayAddedSubBundleIndexRefreshesDescendants(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Base commit: root bundle containing metrics/revenue.md (NO metrics/index.md yet).
	writeFile("index.md", "---\nokf_version: \"0.3\"\ntitle: Root Bundle\nlicense: CC-BY-4.0\n---\n\n# Root Bundle\n")
	writeFile("metrics/revenue.md", "---\ntype: Metric\ntitle: Revenue\nstatus: stable\n---\n\n# Revenue\n\nDescendant refresh sentinel subbundle_refresh_sentinel.\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base root bundle")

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

	// Commit 2: add metrics/index.md with okf_version: "0.3" WITHOUT modifying metrics/revenue.md!
	writeFile("metrics/index.md", "---\nokf_version: \"0.3\"\ntitle: Metrics Sub-Bundle\nlicense: CC-BY-4.0\n---\n\n# Metrics Sub-Bundle\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "add metrics/index.md nested bundle root")
	overlaySHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)

	// At overlaySHA, metrics/revenue.md MUST now match okf:bundle=metrics...
	subResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:bundle=metrics subbundle_refresh_sentinel",
		Ref:   overlaySHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:bundle=metrics at overlaySHA: %v", err)
	}
	if len(subResp.Hits) != 1 || subResp.Hits[0].Path != "metrics/revenue.md" {
		t.Fatalf("expected metrics/revenue.md under okf:bundle=metrics at overlaySHA, got %+v", subResp.Hits)
	}

	// ...and MUST NOT match okf:bundle=. anymore!
	rootResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:bundle=. subbundle_refresh_sentinel",
		Ref:   overlaySHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode okf:bundle=. at overlaySHA: %v", err)
	}
	if len(rootResp.Hits) != 0 {
		t.Fatalf("expected 0 hits under okf:bundle=. at overlaySHA after adding metrics/index.md, got %+v", rootResp.Hits)
	}
}

func TestSearchOKFOverlayFrontmatterTitleTerms(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("index.md", "---\nokf_version: \"0.3\"\ntitle: Root Bundle\nlicense: CC-BY-4.0\n---\n\n# Root Bundle\n")
	writeFile("metrics/x.md", "---\ntype: Metric\ntitle: Initial Placeholder\nstatus: stable\n---\n\nInitial body.\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base commit")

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

	// Commit 2: frontmatter title contains "Revenue" ONLY in frontmatter (not in filename or body).
	writeFile("metrics/x.md", "---\ntype: Metric\ntitle: Revenue\nstatus: stable\n---\n\nSum of net settled order amounts.\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "set frontmatter-only title Revenue")
	overlaySHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:        "okf:type=Metric revenue",
		Ref:          overlaySHA,
		Mode:         "lexical",
		ResponseMode: "chunk",
		TopK:         5,
	})
	if err != nil {
		t.Fatalf("SearchCode overlay frontmatter title: %v", err)
	}
	if len(resp.Hits) != 1 || resp.Hits[0].Path != "metrics/x.md" {
		t.Fatalf("expected metrics/x.md via frontmatter title 'Revenue', got %+v", resp.Hits)
	}
	if strings.Contains(resp.Hits[0].Body, "type: Metric") {
		t.Fatalf("expected stripped body without YAML frontmatter, got %q", resp.Hits[0].Body)
	}
}

func TestDocGraphOKFExplicitRootBundleFilter(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	corpusDir := filepath.Join(tmp, "corpus")
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(corpusDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Root bundle "." AND nested explicit bundle "sub".
	writeFile("index.md", "---\nokf_version: \"0.3\"\ntitle: Root Bundle\nlicense: CC-BY-4.0\n---\n\n# Root\n")
	writeFile("root-metric.md", "---\ntype: Metric\ntitle: Root Metric\nstatus: stable\n---\n\nRoot metric.\n")
	writeFile("sub/index.md", "---\nokf_version: \"0.3\"\ntitle: Sub Bundle\nlicense: CC-BY-4.0\n---\n\n# Sub\n")
	writeFile("sub/sub-metric.md", "---\ntype: Metric\ntitle: Sub Metric\nstatus: stable\n---\n\nSub metric.\n")

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SourceKind = config.SourceKindCorpus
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

	// Unfiltered returns both "." and "sub".
	allResp, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "okf", TopK: 10})
	if err != nil {
		t.Fatalf("DocGraph mode=okf all: %v", err)
	}
	if len(allResp.OKFBundles) != 2 {
		t.Fatalf("expected 2 bundles without path filter, got %d (%+v)", len(allResp.OKFBundles), allResp.OKFBundles)
	}

	// Explicit path="." must scope strictly to the root bundle ".".
	for _, rootSel := range []string{".", "./"} {
		rootResp, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "okf", Path: rootSel, TopK: 10})
		if err != nil {
			t.Fatalf("DocGraph mode=okf path=%q: %v", rootSel, err)
		}
		if len(rootResp.OKFBundles) != 1 || rootResp.OKFBundles[0].BundleRoot != "." {
			t.Fatalf("expected ONLY root bundle '.' for path=%q, got %+v", rootSel, rootResp.OKFBundles)
		}
	}
}

func TestSearchOKFCodeRabbitRegressions(t *testing.T) {
	ctx := context.Background()

	// 1. Unicode whitespace (NBSP / em-space) in okf:* qualifier tokenizer.
	_, eng, _ := openAcmeRetailCorpus(t, nil)
	uniResp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "okf:type=Metric\u00a0okf:trust=human\u2003revenue",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode unicode whitespace qualifiers: %v", err)
	}
	if len(uniResp.Hits) == 0 || uniResp.Hits[0].Path != "metrics/revenue.md" {
		t.Fatalf("expected metrics/revenue.md with Unicode whitespace qualifiers, got %+v", uniResp.Hits)
	}

	// 2. Body-only edit to index.md MUST NOT expand unchanged descendant concepts in overlay.
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	copyDirRecursive(t, filepath.Join("..", "okf", "testdata", "acme_retail"), repoDir)
	runGitCommit(t, repoDir, "init", "-b", "main")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base acme_retail")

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

	idxPath := filepath.Join(repoDir, "index.md")
	origIdx, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idxPath, append(origIdx, []byte("\nBody-only note body_only_index_edit_marker.\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "body-only edit to index.md")
	bodyEditSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	gitEng := search.NewEngine(st)
	ovResp, err := gitEng.SearchCode(ctx, search.CodeOptions{
		Query: "body_only_index_edit_marker",
		Ref:   bodyEditSHA,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode body-only index.md edit: %v", err)
	}
	if ovResp.Snapshot == nil || ovResp.Snapshot.OverlayFiles != 1 {
		t.Fatalf("expected OverlayFiles==1 for body-only index.md edit (no descendant expansion), got %+v", ovResp.Snapshot)
	}
}

