package search_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"
	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/ingest/extract"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

type docGraphMockPDFExtractor struct {
	docs map[string]*extract.ExtractedDoc
}

func (m *docGraphMockPDFExtractor) Name() string    { return "mock-doc-graph-pdf" }
func (m *docGraphMockPDFExtractor) Version() string { return "mock-doc-graph-pdf-v1" }
func (m *docGraphMockPDFExtractor) Extract(_ context.Context, path string, _ extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for key, doc := range m.docs {
		if strings.Contains(string(raw), key) {
			return doc, nil
		}
	}
	return nil, extract.ErrScannedNoText
}

func TestDocGraphCitationsAndCitedByE2E(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()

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

	writeFile("papers/attention.pdf", "%PDF-1.7\n%MARKER_ATTENTION\n%%EOF\n")
	writeFile("papers/followup.pdf", "%PDF-1.7\n%MARKER_FOLLOWUP\n%%EOF\n")
	writeFile("notes/summary.md", strings.Join([]string{
		"# Gravitational Wave Summary",
		"DOI: 10.1103/PhysRevLett.116.061102",
		"",
		"This note reviews [Followup Paper](../papers/followup.pdf) and HTTP semantics in RFC 9110.",
		"Ignore malicious traversal link [escape](../../../../etc/passwd).",
	}, "\n")+"\n")
	writeFile("notes/paper.tex", strings.Join([]string{
		`\title{Followup Analysis}`,
		`\begin{document}`,
		`We extend arXiv:2301.01234v2 and include \input{summary.md}.`,
		`\end{document}`,
	}, "\n")+"\n")

	mockPDF := &docGraphMockPDFExtractor{
		docs: map[string]*extract.ExtractedDoc{
			"MARKER_ATTENTION": {
				Title:            "Attention Is All You Need",
				Author:           "Ashish Vaswani",
				PageCount:        2,
				ExtractorVersion: "mock-doc-graph-pdf-v1",
				Pages: []extract.ExtractedPage{
					{
						PageNum: 1,
						Text:    "arXiv:1706.03762v7 [cs.CL]\nAttention Is All You Need\n\nAbstract\nSelf reference arXiv:1706.03762v1 must be excluded.",
					},
					{
						PageNum: 2,
						Text:    "References\n[1] Abbott et al., DOI: 10.1103/PhysRevLett.116.061102.\n[2] Fielding et al., RFC 9110 HTTP Semantics.",
					},
				},
			},
			"MARKER_FOLLOWUP": {
				Title:            "Sparse Attention Followup",
				Author:           "Jane Researcher",
				PageCount:        3,
				ExtractorVersion: "mock-doc-graph-pdf-v1",
				Pages: []extract.ExtractedPage{
					{
						PageNum: 1,
						Text:    "arXiv:2301.01234v2 [cs.LG]\nDOI: 10.1000/Followup.2023\nSparse Attention Followup\n\nAbstract\nBuilding upon transformers.",
					},
					{
						PageNum: 2,
						Text:    "We compare directly against Vaswani et al. (arXiv:1706.03762v5) for long sequences.",
					},
					{
						PageNum: 3,
						Text:    "See also the companion summary at [summary](../notes/summary.md).",
					},
				},
			},
		},
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "doc-graph-db")
	cfg.DisableGitHub = true
	if !cfg.IsCorpus() {
		t.Fatalf("expected corpusDir to auto-detect source_kind=corpus")
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: mockPDF}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Summary mode (default when Mode == "").
	sumResp, err := eng.DocGraph(ctx, search.DocGraphOptions{})
	if err != nil {
		t.Fatalf("DocGraph(summary): %v", err)
	}
	if sumResp.Mode != "summary" || sumResp.Summary == nil {
		t.Fatalf("expected summary response, got %+v", sumResp)
	}
	if sumResp.Summary.DocsWithIDs != 3 {
		t.Fatalf("DocsWithIDs = %d, want 3 (attention.pdf, followup.pdf, summary.md)", sumResp.Summary.DocsWithIDs)
	}
	if sumResp.Summary.TotalEdges < 7 {
		t.Fatalf("TotalEdges = %d, want >= 7", sumResp.Summary.TotalEdges)
	}
	topByKey := make(map[string]search.DocGraphTargetSummary, len(sumResp.Summary.TopCited))
	for _, tc := range sumResp.Summary.TopCited {
		topByKey[tc.TargetKey] = tc
	}
	if got := topByKey["arxiv:1706.03762"]; got.ResolvedPath != "papers/attention.pdf" || got.Count != 1 {
		t.Fatalf("top_cited[arxiv:1706.03762] = %+v, want resolved_path=papers/attention.pdf count=1", got)
	}
	if got := topByKey["doi:10.1103/physrevlett.116.061102"]; got.ResolvedPath != "notes/summary.md" {
		t.Fatalf("top_cited[doi:10.1103/physrevlett.116.061102] = %+v, want resolved_path=notes/summary.md", got)
	}
	if got := topByKey["rfc:9110"]; got.Count != 2 || got.ResolvedPath != "" {
		t.Fatalf("top_cited[rfc:9110] = %+v, want count=2 resolved_path=''", got)
	}

	// 2. Outgoing citations from papers/attention.pdf (self-citation excluded, local DOI dynamically resolved).
	citAtt, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "citations",
		Path: "papers/attention.pdf",
	})
	if err != nil {
		t.Fatalf("DocGraph(citations attention): %v", err)
	}
	if len(citAtt.Edges) != 2 {
		t.Fatalf("expected 2 outgoing citations from attention.pdf, got %d: %+v", len(citAtt.Edges), citAtt.Edges)
	}
	for _, e := range citAtt.Edges {
		if e.TargetKey == "arxiv:1706.03762" {
			t.Fatalf("self-citation arxiv:1706.03762 was not excluded: %+v", e)
		}
		if e.TargetKey == "doi:10.1103/physrevlett.116.061102" && e.ResolvedPath != "notes/summary.md" {
			t.Fatalf("expected doi resolved to notes/summary.md, got %+v", e)
		}
	}

	// 3. Outgoing citations from notes/summary.md (relative path normalized, traversal rejected).
	citSum, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "citations",
		Path: "notes/summary.md",
	})
	if err != nil {
		t.Fatalf("DocGraph(citations summary.md): %v", err)
	}
	foundFollowupPath := false
	for _, e := range citSum.Edges {
		if strings.Contains(e.TargetKey, "passwd") || strings.Contains(e.TargetKey, "..") {
			t.Fatalf("path traversal edge should have been rejected: %+v", e)
		}
		if e.Kind == "cites_path" && e.TargetKey == "papers/followup.pdf" && e.ResolvedPath == "papers/followup.pdf" {
			foundFollowupPath = true
		}
	}
	if !foundFollowupPath {
		t.Fatalf("expected cites_path -> papers/followup.pdf in summary.md citations, got %+v", citSum.Edges)
	}

	// 4. cited_by on path="papers/attention.pdf" dynamically matches followup.pdf via attention's DocID arxiv:1706.03762.
	cbAtt, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "cited_by",
		Path: "papers/attention.pdf",
	})
	if err != nil {
		t.Fatalf("DocGraph(cited_by attention): %v", err)
	}
	if len(cbAtt.Edges) != 1 || cbAtt.Edges[0].SourcePath != "papers/followup.pdf" || cbAtt.Edges[0].TargetKey != "arxiv:1706.03762" {
		t.Fatalf("unexpected cited_by(attention.pdf): %+v", cbAtt.Edges)
	}

	// 5. cited_by on path="papers/followup.pdf" matches BOTH cites_path (summary.md) AND cites_arxiv (paper.tex).
	cbFol, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "cited_by",
		Path: "papers/followup.pdf",
	})
	if err != nil {
		t.Fatalf("DocGraph(cited_by followup): %v", err)
	}
	if len(cbFol.Edges) != 2 {
		t.Fatalf("expected 2 incoming citations to followup.pdf (summary.md + paper.tex), got %d: %+v", len(cbFol.Edges), cbFol.Edges)
	}

	// 6. cited_by on raw external target (with version stripping).
	cbRaw, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode:   "cited_by",
		Target: "arXiv:1706.03762v7",
	})
	if err != nil {
		t.Fatalf("DocGraph(cited_by raw target): %v", err)
	}
	if len(cbRaw.Edges) != 1 || cbRaw.Edges[0].SourcePath != "papers/followup.pdf" {
		t.Fatalf("unexpected cited_by(raw arxiv): %+v", cbRaw.Edges)
	}

	// 7. Shortest directed citation path: notes/paper.tex -> papers/followup.pdf -> papers/attention.pdf (2 hops).
	pathResp, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode:       "path",
		Path:       "notes/paper.tex",
		TargetPath: "papers/attention.pdf",
		Depth:      4,
	})
	if err != nil {
		t.Fatalf("DocGraph(path): %v", err)
	}
	if !pathResp.Found || len(pathResp.PathHops) != 2 {
		t.Fatalf("expected 2-hop citation path, got found=%v hops=%+v", pathResp.Found, pathResp.PathHops)
	}
	if pathResp.PathHops[0].SourcePath != "notes/paper.tex" || pathResp.PathHops[0].ResolvedPath != "papers/followup.pdf" {
		t.Fatalf("unexpected hop 0: %+v", pathResp.PathHops[0])
	}
	if pathResp.PathHops[1].SourcePath != "papers/followup.pdf" || pathResp.PathHops[1].ResolvedPath != "papers/attention.pdf" {
		t.Fatalf("unexpected hop 1: %+v", pathResp.PathHops[1])
	}

	// 8. Zero cross-doc staleness: delete papers/attention.pdf and re-sync.
	if err := os.Remove(filepath.Join(corpusDir, "papers", "attention.pdf")); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: mockPDF}); err != nil {
		t.Fatalf("SyncRepo after delete: %v", err)
	}
	citFolAfter, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "citations",
		Path: "papers/followup.pdf",
	})
	if err != nil {
		t.Fatalf("DocGraph(citations followup after delete): %v", err)
	}
	for _, e := range citFolAfter.Edges {
		if e.TargetKey == "arxiv:1706.03762" && e.ResolvedPath != "" {
			t.Fatalf("stale resolved_path persisted after target doc deleted: %+v", e)
		}
	}
	citAttAfter, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "citations",
		Path: "papers/attention.pdf",
	})
	if err != nil {
		t.Fatalf("DocGraph(citations deleted attention): %v", err)
	}
	if len(citAttAfter.Edges) != 0 {
		t.Fatalf("expected 0 outgoing edges for deleted doc, got %+v", citAttAfter.Edges)
	}

	// 9. Validation errors.
	if _, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "bogus"}); err == nil || !strings.Contains(err.Error(), "invalid doc_graph mode") {
		t.Fatalf("expected invalid mode error, got %v", err)
	}
	if _, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "citations"}); err == nil {
		t.Fatalf("expected error for citations without path")
	}
	if _, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "cited_by"}); err == nil {
		t.Fatalf("expected error for cited_by without path or target")
	}
	if _, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "path", Path: "notes/paper.tex"}); err == nil {
		t.Fatalf("expected error for path without target_path")
	}

	// 10. Legacy RO store without doc_edges returns clean empty response with Note.
	legacyCfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	legacyCfg.DataDir = filepath.Join(t.TempDir(), "legacy-ro-doc-graph")
	legacyCfg.DisableGitHub = true
	if err := os.MkdirAll(legacyCfg.DBDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	dbOpts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, legacyCfg.DBDir())
	dbOpts.BackgroundCheckpointInterval = -1
	dbOpts.BackgroundCheckpointIdleDuration = -1
	dbOpts.BackgroundIndexVacuumInterval = -1
	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(dbOpts)
	if err != nil {
		t.Fatal(err)
	}
	mgr := collections.NewCollectionManager(backend)
	for _, meta := range []*collections.CollectionMeta{
		{
			Name:    store.ColRepoChunks,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1},
			TextIndexes: []collections.TextIndexDefinition{{
				Name: store.TextIndexName, Version: collections.TextIndexVersionV2,
				Analyzer: store.TextAnalyzer, AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions: true, Fields: []collections.TextIndexField{{Field: "body", Weight: 1.0}},
			}},
		},
		{Name: store.ColRepoFilesMeta, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1}},
		{
			Name:    store.ColGHItems,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1, AllowArrayValuesInIndex: true},
			TextIndexes: []collections.TextIndexDefinition{{
				Name: store.TextIndexName, Version: collections.TextIndexVersionV2,
				Analyzer: store.TextAnalyzer, AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions: true, Fields: []collections.TextIndexField{{Field: "body", Weight: 1.0}},
			}},
		},
		{
			Name:    store.ColGHComments,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1},
			TextIndexes: []collections.TextIndexDefinition{{
				Name: store.TextIndexName, Version: collections.TextIndexVersionV2,
				Analyzer: store.TextAnalyzer, AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions: true, Fields: []collections.TextIndexField{{Field: "body", Weight: 1.0}},
			}},
		},
		{Name: store.ColSyncState, Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1}},
	} {
		if _, err := mgr.CreateCollection(meta); err != nil {
			t.Fatal(err)
		}
	}
	if err := mgr.FlushAll(); err != nil {
		t.Fatal(err)
	}
	_ = mgr.Close()
	_ = closeDB()

	legacyRO, err := store.Open(legacyCfg, true)
	if err != nil {
		t.Fatalf("open legacy RO: %v", err)
	}
	defer legacyRO.Close()
	legacyEng := search.NewEngine(legacyRO)
	legacyResp, err := legacyEng.DocGraph(ctx, search.DocGraphOptions{Mode: "summary"})
	if err != nil {
		t.Fatalf("legacy RO DocGraph returned error: %v", err)
	}
	if legacyResp.Note != "doc_edges not populated in this store" {
		t.Fatalf("legacy RO Note = %q, want %q", legacyResp.Note, "doc_edges not populated in this store")
	}
}

func TestDecodeDocGraphOptionsRejectsRef(t *testing.T) {
	var opts search.DocGraphOptions
	if err := search.DecodeDocGraphOptions([]byte(`{"mode":"citations","path":"a.pdf","depth":2,"top_k":10}`), &opts); err != nil {
		t.Fatalf("DecodeDocGraphOptions valid: %v", err)
	}
	if opts.Mode != "citations" || opts.Path != "a.pdf" || opts.Depth != 2 || opts.TopK != 10 {
		t.Fatalf("unexpected decoded opts: %+v", opts)
	}
	if err := search.DecodeDocGraphOptions([]byte(`{"mode":"summary","ref":"HEAD"}`), &opts); err == nil || !strings.Contains(err.Error(), "ref") {
		t.Fatalf("expected DecodeDocGraphOptions to reject ref, got %v", err)
	}
}

func BenchmarkDocGraphCitedBy(b *testing.B) {
	ctx := context.Background()
	corpusDir := b.TempDir()
	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg.DataDir = filepath.Join(b.TempDir(), "bench-doc-graph")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	// Seed target paper outline + 200 citing papers (~1000 total edges, 40 citing target).
	targetPath := "papers/attention.pdf"
	targetOutline := []byte(`{"path":"papers/attention.pdf","doc_title":"Attention","page_count":15,"doc_ids":["arxiv:1706.03762","doi:10.48550/arxiv.1706.03762"]}`)
	if _, err := doccodec.UpsertJSON(st.DocOutlines, []byte(store.EncodeParentID(targetPath)), targetOutline); err != nil {
		b.Fatal(err)
	}

	var ids, docs [][]byte
	for i := 0; i < 200; i++ {
		src := fmt.Sprintf("papers/paper_%03d.pdf", i)
		parent := store.EncodeParentID(src)
		ord := 0
		if i%5 == 0 {
			ids = append(ids, []byte(chunking.ChildDocumentID(parent, ord)))
			docs = append(docs, []byte(fmt.Sprintf(`{"chunk_parent":%q,"source_path":%q,"target_key":"arxiv:1706.03762","kind":"cites_arxiv","page":2,"excerpt":"extends arXiv:1706.03762"}`, parent, src)))
			ord++
		}
		for j := 0; j < 4; j++ {
			ids = append(ids, []byte(chunking.ChildDocumentID(parent, ord)))
			docs = append(docs, []byte(fmt.Sprintf(`{"chunk_parent":%q,"source_path":%q,"target_key":"arxiv:2301.%05d","kind":"cites_arxiv","page":%d,"excerpt":"ref %d"}`, parent, src, i*10+j, j+1, j)))
			ord++
		}
	}
	if _, err := doccodec.InsertBatchJSON(st.DocEdges, ids, docs); err != nil {
		b.Fatal(err)
	}
	if err := st.Checkpoint(); err != nil {
		b.Fatal(err)
	}

	eng := search.NewEngine(st)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := eng.DocGraph(ctx, search.DocGraphOptions{
			Mode: "cited_by",
			Path: targetPath,
			TopK: 20,
		})
		if err != nil {
			b.Fatal(err)
		}
		if res.TotalEdges != 40 || len(res.Edges) != 20 {
			b.Fatalf("unexpected cited_by counts: total=%d len=%d", res.TotalEdges, len(res.Edges))
		}
	}
}

func TestDocGraphResolvesOKFPathEdges(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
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

	writeFile("bundle/index.md", "---\nokf_version: \"0.3\"\ntitle: OKF Demo\n---\n# OKF Demo\nStart at [KPI](metrics/kpi.md).\n")
	writeFile("bundle/metrics/kpi.md", "---\ntype: Metric\ntitle: KPI\nsources:\n  - resource: /tables/orders.md\n---\n# KPI\nDerived from [Orders](/tables/orders.md).\n")
	writeFile("bundle/tables/orders.md", "---\ntype: Table\ntitle: Orders\n---\n# Orders\nBase table.\n")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "okf-doc-graph-db")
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

	// 1. summary mode must resolve OKF local-path targets to ResolvedPath.
	sumResp, err := eng.DocGraph(ctx, search.DocGraphOptions{Mode: "summary", TopK: 10})
	if err != nil {
		t.Fatalf("DocGraph(summary): %v", err)
	}
	foundResolvedOrders := false
	for _, tc := range sumResp.Summary.TopCited {
		if tc.TargetKey == "bundle/tables/orders.md" && tc.ResolvedPath == "bundle/tables/orders.md" {
			foundResolvedOrders = true
		}
	}
	if !foundResolvedOrders {
		t.Fatalf("expected summary top_cited to resolve bundle/tables/orders.md, got %+v", sumResp.Summary.TopCited)
	}

	// 2. citations mode must set ResolvedPath on okf_link / okf_source edges.
	citResp, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode: "citations",
		Path: "bundle/metrics/kpi.md",
	})
	if err != nil {
		t.Fatalf("DocGraph(citations): %v", err)
	}
	resolvedOKFLink := false
	for _, e := range citResp.Edges {
		if e.Kind == "okf_link" && e.TargetKey == "bundle/tables/orders.md" && e.ResolvedPath == "bundle/tables/orders.md" {
			resolvedOKFLink = true
		}
	}
	if !resolvedOKFLink {
		t.Fatalf("expected okf_link resolved_path=bundle/tables/orders.md, got %+v", citResp.Edges)
	}

	// 3. path BFS must traverse 2 hops: bundle/index.md -(okf_index_link)-> bundle/metrics/kpi.md -(okf_link/okf_source)-> bundle/tables/orders.md.
	pathResp, err := eng.DocGraph(ctx, search.DocGraphOptions{
		Mode:       "path",
		Path:       "bundle/index.md",
		TargetPath: "bundle/tables/orders.md",
		Depth:      3,
	})
	if err != nil {
		t.Fatalf("DocGraph(path): %v", err)
	}
	if !pathResp.Found || len(pathResp.PathHops) != 2 {
		t.Fatalf("expected 2-hop OKF path, got found=%v hops=%+v", pathResp.Found, pathResp.PathHops)
	}
	if pathResp.PathHops[0].SourcePath != "bundle/index.md" || pathResp.PathHops[0].ResolvedPath != "bundle/metrics/kpi.md" {
		t.Fatalf("unexpected hop 0: %+v", pathResp.PathHops[0])
	}
	if pathResp.PathHops[1].SourcePath != "bundle/metrics/kpi.md" || pathResp.PathHops[1].ResolvedPath != "bundle/tables/orders.md" {
		t.Fatalf("unexpected hop 1: %+v", pathResp.PathHops[1])
	}
}
