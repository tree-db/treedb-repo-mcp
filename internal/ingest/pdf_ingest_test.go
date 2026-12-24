package ingest_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"treedb.dev/collections/chunking"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type mockPDFExtractor struct {
	version           string
	calls             atomic.Int64
	extractFn         func(pdfPath string) (*extract.ExtractedDoc, error)
	extractWithOptsFn func(pdfPath string, opts extract.ExtractOptions) (*extract.ExtractedDoc, error)
}

func (m *mockPDFExtractor) Name() string    { return "mock-pdf" }
func (m *mockPDFExtractor) Version() string { return m.version }
func (m *mockPDFExtractor) Extract(_ context.Context, pdfPath string, opts extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	m.calls.Add(1)
	if m.extractWithOptsFn != nil {
		return m.extractWithOptsFn(pdfPath, opts)
	}
	if m.extractFn != nil {
		return m.extractFn(pdfPath)
	}
	return &extract.ExtractedDoc{
		Title:            "Default Mock Doc",
		Author:           "Dr. Tester",
		PageCount:        2,
		ExtractorVersion: m.version,
		Outline: []extract.OutlineNode{
			{Title: "Overview", Level: 1, Page: 1},
			{Title: "Results", Level: 1, Page: 2},
		},
		Pages: []extract.ExtractedPage{
			{PageNum: 1, PageLabel: "1", Text: "# Overview\n\nQuantum entanglement theorem_alpha_9912 verified."},
			{PageNum: 2, PageLabel: "2", Text: "# Results\n\nLatency improved across all benchmarks."},
		},
	}, nil
}

func TestPDFIngestLifecycleDefaultOffIncrementalVersionBumpAndDelete(t *testing.T) {
	// Create a git-marked repo dir containing a Go file and a binary PDF payload (with NUL bytes!).
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	codePath := filepath.Join(repoDir, "main.go")
	if err := os.WriteFile(codePath, []byte("package main\n\nfunc HelloWorld() string { return \"hello_code_token\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pdfRel := "papers/theorem.pdf"
	pdfFull := filepath.Join(repoDir, pdfRel)
	if err := os.MkdirAll(filepath.Dir(pdfFull), 0o755); err != nil {
		t.Fatal(err)
	}
	// Include NUL bytes to verify LooksBinary is bypassed for enabled PDFs.
	rawPDF := append([]byte("%PDF-1.7\n"), 0x00, 0x01, 0x02, 0x00, '%', '%', 'E', 'O', 'F', '\n')
	if err := os.WriteFile(pdfFull, rawPDF, 0o644); err != nil {
		t.Fatal(err)
	}

	// (a) Default-off on git_repo skips .pdf completely and keeps code chunk JSON clean (0 PDF fields).
	cfgOff, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfgOff.DataDir = filepath.Join(t.TempDir(), "db-off")
	cfgOff.DisableGitHub = true
	stOff, err := store.Open(cfgOff, false)
	if err != nil {
		t.Fatalf("open stOff: %v", err)
	}
	extOff := &mockPDFExtractor{version: "lit-v1"}
	statsOff, err := ingest.SyncRepo(context.Background(), stOff, ingest.RepoSyncOptions{PDFExtractor: extOff})
	if err != nil {
		t.Fatalf("SyncRepo default-off: %v", err)
	}
	if statsOff.FilesIndexed != 1 || extOff.calls.Load() != 0 {
		t.Fatalf("default-off expected 1 code file and 0 PDF extractor calls, got stats=%+v calls=%d", statsOff, extOff.calls.Load())
	}
	rawCodeChunk, err := doccodec.GetJSON(stOff.RepoChunks, []byte(chunking.ChildDocumentID(store.EncodeParentID("main.go"), 0)))
	if err != nil || len(rawCodeChunk) == 0 {
		t.Fatalf("expected main.go chunk stored, err=%v", err)
	}
	for _, pdfKey := range []string{"media_kind", "start_page", "end_page", "page_label", "is_references"} {
		if strings.Contains(string(rawCodeChunk), `"`+pdfKey+`"`) {
			t.Fatalf("code chunk must omit %q via omitempty, got: %s", pdfKey, string(rawCodeChunk))
		}
	}
	_ = stOff.Close()

	// (b) Enabling IndexPDFs indexes both main.go and papers/theorem.pdf (including doc_outlines) and makes PDF searchable.
	cfgOn, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfgOn.DataDir = filepath.Join(t.TempDir(), "db-on")
	cfgOn.DisableGitHub = true
	cfgOn.SetIndexPDFs(true)
	stOn, err := store.Open(cfgOn, false)
	if err != nil {
		t.Fatalf("open stOn: %v", err)
	}
	defer stOn.Close()

	extV1 := &mockPDFExtractor{version: "lit-v1"}
	stats1, err := ingest.SyncRepo(context.Background(), stOn, ingest.RepoSyncOptions{PDFExtractor: extV1})
	if err != nil {
		t.Fatalf("SyncRepo PDF enabled: %v", err)
	}
	if stats1.FilesIndexed != 2 || extV1.calls.Load() != 1 {
		t.Fatalf("sync 1 expected 2 indexed files and 1 PDF extract call, got stats=%+v calls=%d", stats1, extV1.calls.Load())
	}

	// Verify doc_outlines persisted in TreeDB.
	outlineRaw, err := doccodec.GetJSON(stOn.DocOutlines, []byte(store.EncodeParentID(pdfRel)))
	if err != nil || len(outlineRaw) == 0 {
		t.Fatalf("expected doc_outline persisted for %s, err=%v", pdfRel, err)
	}
	var outline ingest.DocOutlineRecord
	if err := ingest.DecodeDocOutlineRecord(outlineRaw, &outline); err != nil {
		t.Fatalf("DecodeDocOutlineRecord: %v", err)
	}
	if outline.DocTitle != "Default Mock Doc" || outline.PageCount != 2 || len(outline.Pages) != 2 || len(outline.Outline) != 2 {
		t.Fatalf("unexpected persisted doc_outline: %+v", outline)
	}

	// Verify PDF content is searchable via search.Engine.
	eng := search.NewEngine(stOn)
	resp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "theorem_alpha_9912",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode PDF token: %v", err)
	}
	if len(resp.Hits) == 0 || resp.Hits[0].Path != pdfRel {
		t.Fatalf("expected search hit for %s, got %+v", pdfRel, resp.Hits)
	}

	// (c) Unchanged second sync skips extraction completely (call count stays 1).
	stats2, err := ingest.SyncRepo(context.Background(), stOn, ingest.RepoSyncOptions{PDFExtractor: extV1})
	if err != nil {
		t.Fatalf("SyncRepo unchanged: %v", err)
	}
	if stats2.FilesIndexed != 0 || stats2.FilesUnchanged != 2 || extV1.calls.Load() != 1 {
		t.Fatalf("sync 2 expected 0 indexed, 2 unchanged, 1 total extract call; got stats=%+v calls=%d", stats2, extV1.calls.Load())
	}

	// (d) ExtractorVersion bump re-indexes ONLY the PDF (main.go remains untouched!).
	extV2 := &mockPDFExtractor{version: "lit-v2"}
	stats3, err := ingest.SyncRepo(context.Background(), stOn, ingest.RepoSyncOptions{PDFExtractor: extV2})
	if err != nil {
		t.Fatalf("SyncRepo ExtractorVersion bump: %v", err)
	}
	if stats3.FilesIndexed != 1 || stats3.FilesUnchanged != 1 || extV2.calls.Load() != 1 {
		t.Fatalf("sync 3 expected 1 indexed (PDF only), 1 unchanged (code), 1 extract call; got stats=%+v calls=%d", stats3, extV2.calls.Load())
	}
	metaRaw, err := doccodec.GetJSON(stOn.RepoFilesMeta, []byte(store.EncodeParentID(pdfRel)))
	if err != nil {
		t.Fatalf("GetJSON meta: %v", err)
	}
	var meta ingest.RepoFileMeta
	if err := ingest.DecodeRepoFileMeta(metaRaw, &meta); err != nil {
		t.Fatalf("DecodeRepoFileMeta: %v", err)
	}
	if meta.ExtractorVersion != "lit-v2" || meta.PageCount != 2 || meta.OutlineCount != 2 {
		t.Fatalf("unexpected updated RepoFileMeta: %+v", meta)
	}

	// (e) Deleting the PDF removes its chunks, RepoFilesMeta, and doc_outlines atomically.
	if err := os.Remove(pdfFull); err != nil {
		t.Fatal(err)
	}
	stats4, err := ingest.SyncRepo(context.Background(), stOn, ingest.RepoSyncOptions{PDFExtractor: extV2})
	if err != nil {
		t.Fatalf("SyncRepo after delete: %v", err)
	}
	if stats4.FilesDeleted != 1 {
		t.Fatalf("expected FilesDeleted=1, got %+v", stats4)
	}
	if gotOutline, _ := doccodec.GetJSON(stOn.DocOutlines, []byte(store.EncodeParentID(pdfRel))); len(gotOutline) != 0 {
		t.Fatalf("expected doc_outline deleted, still present: %s", string(gotOutline))
	}
	respAfter, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: "theorem_alpha_9912", TopK: 5})
	if err != nil {
		t.Fatalf("SearchCode after delete: %v", err)
	}
	if len(respAfter.Hits) != 0 {
		t.Fatalf("expected 0 hits after PDF delete, got %+v", respAfter.Hits)
	}
}

func TestPDFIngestScannedNoTextRecordsMetaAndSkipsReextract(t *testing.T) {
	corpusDir := t.TempDir()
	pdfFull := filepath.Join(corpusDir, "scanned.pdf")
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\n\x00\x00%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-scanned")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ext := &mockPDFExtractor{
		version: "lit-v1",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return &extract.ExtractedDoc{
				PageCount:         5,
				ExtractorVersion:  "lit-v1",
				ExtractionQuality: "scanned_no_text",
				Pages:             []extract.ExtractedPage{{PageNum: 1, Text: "   "}},
			}, extract.ErrScannedNoText
		},
	}

	s1, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("SyncRepo scanned: %v", err)
	}
	if s1.FilesIndexed != 0 || s1.FilesSkipped != 1 || ext.calls.Load() != 1 {
		t.Fatalf("unexpected scanned sync1: stats=%+v calls=%d", s1, ext.calls.Load())
	}
	rawMeta, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(store.EncodeParentID("scanned.pdf")))
	if err != nil || len(rawMeta) == 0 {
		t.Fatalf("expected RepoFileMeta persisted for scanned.pdf, err=%v", err)
	}
	var m ingest.RepoFileMeta
	if err := ingest.DecodeRepoFileMeta(rawMeta, &m); err != nil {
		t.Fatalf("DecodeRepoFileMeta: %v", err)
	}
	if m.ExtractionQuality != "scanned_no_text" || m.SkippedReason != "scanned_no_text" || m.PageCount != 5 {
		t.Fatalf("unexpected scanned meta: %+v", m)
	}

	// Second sync on unchanged scanned.pdf must NOT re-extract.
	s2, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("SyncRepo scanned 2: %v", err)
	}
	if s2.FilesUnchanged != 1 || ext.calls.Load() != 1 {
		t.Fatalf("expected unchanged skip on scanned.pdf, got stats=%+v calls=%d", s2, ext.calls.Load())
	}
}

func TestPDFIngestExtractLimitChangeInvalidatesOnlyPDFs(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nfunc KeepUnchanged() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "paper.pdf"), []byte("%PDF-1.7\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(t.TempDir(), "db-limits")
	cfg1, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg1.DataDir = dataDir
	cfg1.DisableGitHub = true
	cfg1.SetIndexPDFs(true)
	cfg1.PDFMaxPages = 10
	cfg1.PDFMaxExtractedBytes = 4096

	st1, err := store.Open(cfg1, false)
	if err != nil {
		t.Fatalf("open st1: %v", err)
	}
	ext := &mockPDFExtractor{version: "lit-v1"}
	s1, err := ingest.SyncRepo(context.Background(), st1, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if s1.FilesIndexed != 2 || ext.calls.Load() != 1 {
		t.Fatalf("sync 1 unexpected: stats=%+v calls=%d", s1, ext.calls.Load())
	}
	_ = st1.Close()

	// Reopen with increased PDFMaxPages -> ONLY paper.pdf re-extracts; main.go stays unchanged!
	cfg2 := cfg1
	cfg2.PDFMaxPages = 100
	st2, err := store.Open(cfg2, false)
	if err != nil {
		t.Fatalf("open st2: %v", err)
	}
	s2, err := ingest.SyncRepo(context.Background(), st2, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if s2.FilesIndexed != 1 || s2.FilesUnchanged != 1 || ext.calls.Load() != 2 {
		t.Fatalf("PDFMaxPages bump expected 1 PDF indexed + 1 code unchanged + 2 calls, got stats=%+v calls=%d", s2, ext.calls.Load())
	}
	_ = st2.Close()

	// Reopen with increased PDFMaxExtractedBytes -> ONLY paper.pdf re-extracts; main.go stays unchanged!
	cfg3 := cfg2
	cfg3.PDFMaxExtractedBytes = 65536
	st3, err := store.Open(cfg3, false)
	if err != nil {
		t.Fatalf("open st3: %v", err)
	}
	defer st3.Close()
	s3, err := ingest.SyncRepo(context.Background(), st3, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("sync 3: %v", err)
	}
	if s3.FilesIndexed != 1 || s3.FilesUnchanged != 1 || ext.calls.Load() != 3 {
		t.Fatalf("PDFMaxExtractedBytes bump expected 1 PDF indexed + 1 code unchanged + 3 calls, got stats=%+v calls=%d", s3, ext.calls.Load())
	}
}

func TestPDFIngestRetainsIndexedContentOnTransientAndUnavailableFailure(t *testing.T) {
	corpusDir := t.TempDir()
	pdfPath := filepath.Join(corpusDir, "durable.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-transient")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 1. Initial sync indexes durable.pdf cleanly.
	extOK := &mockPDFExtractor{version: "lit-v1"}
	if s1, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: extOK}); err != nil || s1.FilesIndexed != 1 {
		t.Fatalf("initial sync failed: stats=%+v err=%v", s1, err)
	}

	// 2. A transient failure on a version bump costs only this file: the sync goes
	// on, keeps the chunks and doc_outlines of the same content, and schedules a
	// retry. The content is indexed, so nothing counts as missing.
	extTransient := &mockPDFExtractor{
		version: "lit-v2",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return nil, context.DeadlineExceeded
		},
	}
	if s2, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: extTransient}); err != nil || s2.FilesUnchanged != 1 || s2.NextRetryAt == 0 || s2.IncompleteError() != nil {
		t.Fatalf("transient failure: stats=%+v err=%v, want an unchanged file and a retry", s2, err)
	}
	eng := search.NewEngine(st)
	if resp, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: "theorem_alpha_9912", TopK: 5}); err != nil || len(resp.Hits) == 0 {
		t.Fatalf("previously indexed PDF chunk was wiped on transient error: hits=%d err=%v", len(resp.Hits), err)
	}
	if rawOutline, err := doccodec.GetJSON(st.DocOutlines, []byte(store.EncodeParentID("durable.pdf"))); err != nil || len(rawOutline) == 0 {
		t.Fatalf("previously indexed doc_outline was wiped on transient error: err=%v", err)
	}

	// 3. ErrExtractorUnavailable on an already-indexed PDF must ALSO preserve existing chunks/outlines.
	extUnavail := &mockPDFExtractor{
		version: "fallback-unavailable-v1",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return nil, extract.ErrExtractorUnavailable
		},
	}
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: extUnavail}); err != nil {
		t.Fatalf("sync with ErrExtractorUnavailable on already-indexed PDF returned error: %v", err)
	}
	if resp, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: "theorem_alpha_9912", TopK: 5}); err != nil || len(resp.Hits) == 0 {
		t.Fatalf("previously indexed PDF chunk was wiped on ErrExtractorUnavailable: hits=%d err=%v", len(resp.Hits), err)
	}
	if rawOutline, err := doccodec.GetJSON(st.DocOutlines, []byte(store.EncodeParentID("durable.pdf"))); err != nil || len(rawOutline) == 0 {
		t.Fatalf("previously indexed doc_outline was wiped on ErrExtractorUnavailable: err=%v", err)
	}
}

func TestPDFIngestSkippedPDFSkipsReextractWhenEmbeddingsEnabled(t *testing.T) {
	corpusDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corpusDir, "scanned.pdf"), []byte("%PDF-1.7\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-scanned-embed")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open embed store: %v", err)
	}
	defer st.Close()

	ext := &mockPDFExtractor{
		version: "lit-v1",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return &extract.ExtractedDoc{
				PageCount:         2,
				ExtractorVersion:  "lit-v1",
				ExtractionQuality: "scanned_no_text",
				Pages:             []extract.ExtractedPage{{PageNum: 1, Text: ""}},
			}, extract.ErrScannedNoText
		},
	}

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if ext.calls.Load() != 1 {
		t.Fatalf("sync 1 expected 1 extract call, got %d", ext.calls.Load())
	}

	// Second sync with embeddings enabled must still skip re-extraction for zero-chunk scanned_no_text PDF!
	s2, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if s2.FilesUnchanged != 1 || ext.calls.Load() != 1 {
		t.Fatalf("expected unchanged skip with embeddings enabled, got stats=%+v calls=%d", s2, ext.calls.Load())
	}
}

func TestPDFIngestExtractsFromImmutableTempSnapshot(t *testing.T) {
	corpusDir := t.TempDir()
	pdfFull := filepath.Join(corpusDir, "snapshot.pdf")
	wantBytes := []byte("%PDF-1.7\n\x00immutable-snapshot-bytes-42\n%%EOF\n")
	if err := os.WriteFile(pdfFull, wantBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-snapshot")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var capturedPath string
	var capturedBytes []byte
	var capturedMode os.FileMode
	ext := &mockPDFExtractor{
		version: "lit-v1",
		extractFn: func(pdfPath string) (*extract.ExtractedDoc, error) {
			capturedPath = pdfPath
			info, statErr := os.Stat(pdfPath)
			if statErr != nil {
				return nil, statErr
			}
			capturedMode = info.Mode().Perm()
			raw, readErr := os.ReadFile(pdfPath)
			if readErr != nil {
				return nil, readErr
			}
			capturedBytes = raw
			return &extract.ExtractedDoc{
				Title:            "Snapshot Verified",
				PageCount:        1,
				ExtractorVersion: "lit-v1",
				Pages:            []extract.ExtractedPage{{PageNum: 1, Text: "Verified immutable snapshot extraction."}},
			}, nil
		},
	}

	stats, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if stats.FilesIndexed != 1 {
		t.Fatalf("expected 1 file indexed, got %+v", stats)
	}
	if capturedPath == "" || filepath.Clean(capturedPath) == filepath.Clean(pdfFull) {
		t.Fatalf("expected extractor to receive temp snapshot path, got %q (workspace=%q)", capturedPath, pdfFull)
	}
	if string(capturedBytes) != string(wantBytes) {
		t.Fatalf("snapshot bytes mismatch: got %q, want %q", string(capturedBytes), string(wantBytes))
	}
	if capturedMode&0o077 != 0 {
		t.Fatalf("expected private 0600 snapshot permissions, got %#o", capturedMode)
	}
	if _, statErr := os.Stat(capturedPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp snapshot %q removed after SyncRepo, statErr=%v", capturedPath, statErr)
	}
}

func TestPDFIngestReplaceIndexedWithScannedOrCorruptReportsMutationAndUpdatesWatermark(t *testing.T) {
	corpusDir := t.TempDir()
	notePath := filepath.Join(corpusDir, "note.md")
	pdfPath := filepath.Join(corpusDir, "report.pdf")
	if err := os.WriteFile(notePath, []byte("# Note\n\nSurviving markdown note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\nversion-1\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-pdf-clear-mutation")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// 1. Initial sync indexes note.md (1 chunk) and report.pdf (2 chunks).
	extOK := &mockPDFExtractor{version: "lit-v1"}
	s1, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: extOK})
	if err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if s1.FilesIndexed != 2 || s1.ChunksWritten < 3 {
		t.Fatalf("unexpected initial stats: %+v", s1)
	}
	stateBefore, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || stateBefore.FilesIndexed != 2 || stateBefore.ChunksIndexed < 3 {
		t.Fatalf("unexpected initial sync_state: ok=%v err=%v rec=%+v", ok, err, stateBefore)
	}

	// 2. Overwrite report.pdf with a scanned PDF (no text) and sync incrementally via SyncRepoPaths.
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\nversion-2-scanned\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	extScanned := &mockPDFExtractor{
		version: "lit-v1",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return &extract.ExtractedDoc{
				PageCount:         4,
				ExtractorVersion:  "lit-v1",
				ExtractionQuality: "scanned_no_text",
				Pages:             []extract.ExtractedPage{{PageNum: 1, Text: ""}},
			}, extract.ErrScannedNoText
		},
	}
	s2, err := ingest.SyncRepoPaths(context.Background(), st, []string{"report.pdf"}, ingest.RepoSyncOptions{PDFExtractor: extScanned})
	if err != nil {
		t.Fatalf("SyncRepoPaths scanned replacement: %v", err)
	}
	if s2.FilesDeleted != 1 || s2.FilesIndexed != 0 {
		t.Fatalf("expected FilesDeleted=1 FilesIndexed=0 when indexed PDF becomes scanned_no_text, got %+v", s2)
	}

	// Verify old chunks and doc_outlines were removed and sync_state totals were updated.
	eng := search.NewEngine(st)
	if resp, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: "theorem_alpha_9912", TopK: 5}); err != nil || len(resp.Hits) != 0 {
		t.Fatalf("expected 0 hits for cleared PDF, got hits=%d err=%v", len(resp.Hits), err)
	}
	if rawOutline, _ := doccodec.GetJSON(st.DocOutlines, []byte(store.EncodeParentID("report.pdf"))); len(rawOutline) != 0 {
		t.Fatalf("expected doc_outline deleted on scanned replacement, got %s", string(rawOutline))
	}
	stateAfterScanned, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState after scanned replacement: ok=%v err=%v", ok, err)
	}
	if stateAfterScanned.FilesIndexed != 1 || stateAfterScanned.ChunksIndexed != 1 {
		t.Fatalf("sync_state totals not updated after scanned replacement: got files=%d chunks=%d (want 1, 1)",
			stateAfterScanned.FilesIndexed, stateAfterScanned.ChunksIndexed)
	}

	// 3. Re-index report.pdf cleanly, then replace with a corrupt PDF via SyncRepoPaths.
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\nversion-3-good\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s3, err := ingest.SyncRepoPaths(context.Background(), st, []string{"report.pdf"}, ingest.RepoSyncOptions{PDFExtractor: extOK}); err != nil || s3.FilesIndexed != 1 {
		t.Fatalf("re-index good PDF failed: stats=%+v err=%v", s3, err)
	}
	if err := os.WriteFile(pdfPath, []byte("not-a-pdf-corrupt-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	extCorrupt := &mockPDFExtractor{
		version: "lit-v1",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return nil, extract.ErrCorruptPDF
		},
	}
	s4, err := ingest.SyncRepoPaths(context.Background(), st, []string{"report.pdf"}, ingest.RepoSyncOptions{PDFExtractor: extCorrupt})
	if err != nil {
		t.Fatalf("SyncRepoPaths corrupt replacement: %v", err)
	}
	if s4.FilesDeleted != 1 || s4.FilesIndexed != 0 {
		t.Fatalf("expected FilesDeleted=1 FilesIndexed=0 when indexed PDF becomes corrupt, got %+v", s4)
	}
	stateAfterCorrupt, ok, err := st.GetSyncState("repo")
	if err != nil || !ok || stateAfterCorrupt.FilesIndexed != 1 || stateAfterCorrupt.ChunksIndexed != 1 {
		t.Fatalf("sync_state totals not updated after corrupt replacement: ok=%v err=%v rec=%+v", ok, err, stateAfterCorrupt)
	}
}

func TestPDFIngestTruncatedNoTextAndOrphanCleanup(t *testing.T) {
	corpusDir := t.TempDir()
	pdfPath := filepath.Join(corpusDir, "late_text.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\nlate-text-doc\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(corpusDir, "orphan_scanned.pdf")
	if err := os.WriteFile(orphanPath, []byte("%PDF-1.7\norphan-scanned\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-trunc-orphan")
	cfg.DisableGitHub = true
	cfg.PDFMaxPages = 1

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// 1. Truncated extraction with zero text in the first page -> recorded as truncated_no_text,
	// skips re-extract when unchanged, and re-extracts once PDFMaxPages is raised.
	var calls int
	ext := &mockPDFExtractor{
		version: "lit-v1",
		extractWithOptsFn: func(_ string, opts extract.ExtractOptions) (*extract.ExtractedDoc, error) {
			calls++
			if opts.MaxPages <= 1 {
				return &extract.ExtractedDoc{
					PageCount: 2,
					Truncated: true,
					Pages:     []extract.ExtractedPage{{PageNum: 1, Text: ""}},
				}, extract.ErrTruncatedNoText
			}
			return &extract.ExtractedDoc{
				Title:            "Recovered Late Text",
				PageCount:        2,
				ExtractorVersion: "lit-v1",
				Pages: []extract.ExtractedPage{
					{PageNum: 1, Text: ""},
					{PageNum: 2, Text: "# Chapter 1\n\nBody text starts on page 2."},
				},
			}, nil
		},
	}

	if _, err := ingest.SyncRepoPaths(context.Background(), st, []string{"late_text.pdf"}, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatalf("SyncRepoPaths truncated: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls after first truncated sync = %d, want 1", calls)
	}
	rawMeta, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(store.EncodeParentID("late_text.pdf")))
	if err != nil {
		t.Fatalf("get truncated meta: %v", err)
	}
	if !strings.Contains(string(rawMeta), `"extraction_quality":"truncated_no_text"`) {
		t.Fatalf("expected truncated_no_text meta, got %s", string(rawMeta))
	}

	// Second sync with same PDFMaxPages=1 must skip re-extraction.
	if _, err := ingest.SyncRepoPaths(context.Background(), st, []string{"late_text.pdf"}, ingest.RepoSyncOptions{PDFExtractor: ext}); err != nil {
		t.Fatalf("SyncRepoPaths repeat truncated: %v", err)
	}
	if calls != 1 {
		t.Fatalf("unchanged truncated_no_text PDF should skip re-extraction, got calls=%d", calls)
	}

	// Raise PDFMaxPages to 5 -> fingerprint changes -> re-extracts and indexes page 2!
	_ = st.Close()
	cfg.PDFMaxPages = 5
	st, err = store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen store with PDFMaxPages=5: %v", err)
	}
	defer st.Close()
	s2, err := ingest.SyncRepoPaths(context.Background(), st, []string{"late_text.pdf"}, ingest.RepoSyncOptions{PDFExtractor: ext})
	if err != nil {
		t.Fatalf("SyncRepoPaths raised max pages: %v", err)
	}
	if calls != 2 || s2.FilesIndexed != 1 {
		t.Fatalf("expected re-extract and index after raising PDFMaxPages, calls=%d stats=%+v", calls, s2)
	}

	// 2. Simulate orphaned chunks + outline without RepoFilesMeta (partial failure), then sync as scanned_no_text:
	// orphaned chunks and doc_outline must be purged while FilesDeleted stays 0 (no prior indexed meta).
	goodOrphanExt := &mockPDFExtractor{
		version: "lit-v1",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return &extract.ExtractedDoc{
				Title:            "Orphan",
				PageCount:        1,
				ExtractorVersion: "lit-v1",
				Pages:            []extract.ExtractedPage{{PageNum: 1, Text: "# Orphan\n\nTemporary orphan chunk."}},
			}, nil
		},
	}
	if _, err := ingest.SyncRepoPaths(context.Background(), st, []string{"orphan_scanned.pdf"}, ingest.RepoSyncOptions{PDFExtractor: goodOrphanExt}); err != nil {
		t.Fatalf("seed orphan_scanned.pdf: %v", err)
	}
	orphanParent := []byte(store.EncodeParentID("orphan_scanned.pdf"))
	// Remove RepoFilesMeta only, leaving orphaned chunks and doc_outline behind.
	if _, err := st.RepoFilesMeta.DeleteBatch([][]byte{orphanParent}); err != nil {
		t.Fatalf("delete orphan meta: %v", err)
	}
	scannedExt := &mockPDFExtractor{
		version: "lit-v1",
		extractFn: func(string) (*extract.ExtractedDoc, error) {
			return &extract.ExtractedDoc{PageCount: 1}, extract.ErrScannedNoText
		},
	}
	sOrphan, err := ingest.SyncRepoPaths(context.Background(), st, []string{"orphan_scanned.pdf"}, ingest.RepoSyncOptions{PDFExtractor: scannedExt})
	if err != nil {
		t.Fatalf("SyncRepoPaths orphan scanned: %v", err)
	}
	if sOrphan.FilesDeleted != 0 {
		t.Fatalf("brand-new/no-prev-meta scanned PDF must not inflate FilesDeleted, got %+v", sOrphan)
	}
	if rawChunk, gErr := doccodec.GetJSON(st.RepoChunks, []byte(store.EncodeParentID("orphan_scanned.pdf")+"#0")); gErr == nil && len(rawChunk) > 0 {
		t.Fatalf("expected orphaned chunk purged, still present: %s", string(rawChunk))
	}
	if rawOutline, gErr := doccodec.GetJSON(st.DocOutlines, orphanParent); gErr == nil && len(rawOutline) > 0 {
		t.Fatalf("expected orphaned doc_outline purged, still present: %s", string(rawOutline))
	}
}
