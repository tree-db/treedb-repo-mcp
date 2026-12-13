package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

func TestCLIPDFPortablePackZeroCloneDocsProfileE2E(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake lit fixture requires Unix")
	}

	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Create a non-git local PDF corpus directory (auto-detects source_kind=corpus, index_pdfs=true).
	corpusDir := filepath.Join(tmp, "pdf-corpus")
	pdfRel := "papers/attention_fixture.pdf"
	pdfPath := filepath.Join(corpusDir, filepath.FromSlash(pdfRel))
	if err := os.MkdirAll(filepath.Dir(pdfPath), 0o755); err != nil {
		t.Fatalf("mkdir corpus: %v", err)
	}
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write dummy pdf: %v", err)
	}

	// 2. Provision a hermetic fake `lit` binary via TREEDB_LIT_BIN so CI runs fast offline.
	fakeLit := filepath.Join(tmp, "bin", "lit")
	if err := os.MkdirAll(filepath.Dir(fakeLit), 0o755); err != nil {
		t.Fatalf("mkdir fake bin: %v", err)
	}
	fakeLitScript := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "--help" ]; then
  echo "OSS document parsing tool (supports PDF, DOCX, XLSX, images, and more)"
  echo "Commands: parse, screenshot, is-complex"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  echo '[{"page_number":1,"text_length":350,"image_coverage":0.02,"needs_ocr":false,"reasons":[]},{"page_number":2,"text_length":410,"image_coverage":0.04,"needs_ocr":false,"reasons":[]},{"page_number":3,"text_length":390,"image_coverage":0.55,"needs_ocr":true,"reasons":["dense_diagram"]},{"page_number":4,"text_length":420,"image_coverage":0.03,"needs_ocr":false,"reasons":[]}]'
  exit 1
fi
if [ "$1" = "parse" ]; then
  cat <<'EOF'
{
  "total_pages": 4,
  "title": "Attention Mechanism Fixture",
  "author": "Ashish Vaswani et al.",
  "outline": [
    {"title": "1 Introduction", "page": 1},
    {"title": "2 Background", "page": 2},
    {"title": "3 Scaled Dot-Product Attention", "page": 3},
    {"title": "4 Multi-Head Results", "page": 4}
  ],
  "pages": [
    {
      "page": 1,
      "page_label": "1",
      "text": "# 1 Introduction\n\nSequence transduction models based solely on attention mechanisms dispense with recurrence entirely."
    },
    {
      "page": 2,
      "page_label": "2",
      "text": "# 2 Background\n\nSelf-attention relates different positions of a single sequence in order to compute a representation."
    },
    {
      "page": 3,
      "page_label": "3",
      "text": "# 3 Scaled Dot-Product Attention\n\nWe compute the dot products of the query with all keys, divide each by sqrt(d_k), and apply a softmax function to obtain attention weights."
    },
    {
      "page": 4,
      "page_label": "4",
      "text": "# 4 Multi-Head Results\n\nMulti-head attention allows the model to jointly attend to information from different representation subspaces at different positions."
    }
  ]
}
EOF
  exit 0
fi
exit 2
`
	if err := os.WriteFile(fakeLit, []byte(fakeLitScript), 0o755); err != nil {
		t.Fatalf("write fake lit: %v", err)
	}
	t.Setenv("TREEDB_LIT_BIN", fakeLit)

	// 3. Run public CLI flow: `pack --dir <pdf-corpus> --sync --out <pack-out-dir>`.
	dataDir := filepath.Join(tmp, "pack-data")
	packOutDir := filepath.Join(tmp, "pack-out")
	var packOut, packErr bytes.Buffer
	if err := runPackWithWriters(ctx, []string{
		"--dir", corpusDir,
		"--sync",
		"--data-dir", dataDir,
		"--pdf-ocr", "off",
		"--out", packOutDir,
	}, &packOut, &packErr); err != nil {
		t.Fatalf("pack --dir --sync failed: %v\nstderr:\n%s", err, packErr.String())
	}

	var manifest releasepack.Manifest
	if err := json.Unmarshal(packOut.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal pack manifest JSON: %v\nraw:\n%s", err, packOut.String())
	}
	if manifest.ArchiveName != "treedb-index-snapshot.tar.zst" {
		t.Fatalf("ArchiveName = %q, want treedb-index-snapshot.tar.zst", manifest.ArchiveName)
	}
	if !manifest.WALExcluded {
		t.Fatalf("expected WALExcluded=true")
	}
	if manifest.FilesIndexed != 1 || manifest.ChunksIndexed == 0 {
		t.Fatalf("expected 1 indexed PDF file and >0 chunks, got files=%d chunks=%d", manifest.FilesIndexed, manifest.ChunksIndexed)
	}
	for _, wantFile := range []string{
		"treedb-index-snapshot.tar.zst",
		releasepack.ManifestFileName,
		releasepack.ChecksumFileName,
	} {
		if _, err := os.Stat(filepath.Join(packOutDir, wantFile)); err != nil {
			t.Fatalf("expected pack artifact %s: %v", wantFile, err)
		}
	}

	// 4. Verify pack via public CLI `verify-pack --dir <pack-out-dir> --smoke-query <pdf-term>`.
	var verifyOut, verifyErr bytes.Buffer
	if err := runVerifyPackWithWriters(ctx, []string{
		"--dir", packOutDir,
		"--smoke-query", "softmax",
	}, &verifyOut, &verifyErr); err != nil {
		t.Fatalf("verify-pack failed: %v\nstderr:\n%s", err, verifyErr.String())
	}
	var vres releasepack.VerifyResult
	if err := json.Unmarshal(verifyOut.Bytes(), &vres); err != nil {
		t.Fatalf("unmarshal verify-pack JSON: %v\nraw:\n%s", err, verifyOut.String())
	}
	if !vres.OK || !vres.ChecksumVerified || !vres.SyncStateFound || vres.SmokeHits == 0 {
		t.Fatalf("unexpected verify-pack result: %+v", vres)
	}

	// 5. Unpack snapshot to <unpacked-dir> (containing treedb/index.db).
	unpackedDir := filepath.Join(tmp, "unpacked-pack")
	extRes, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
		ArchivePath:      filepath.Join(packOutDir, manifest.ArchiveName),
		DestDir:          unpackedDir,
		ExpectedManifest: &manifest,
		ChecksumPath:     filepath.Join(packOutDir, releasepack.ChecksumFileName),
	})
	if err != nil {
		t.Fatalf("ExtractVerified failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unpackedDir, "treedb", "index.db")); err != nil {
		t.Fatalf("expected unpacked treedb/index.db: %v (extRes=%+v)", err, extRes)
	}

	// 6. Delete <pdf-corpus> and the build data dir completely, and switch CWD to an empty non-git dir!
	if err := os.RemoveAll(corpusDir); err != nil {
		t.Fatalf("remove corpusDir: %v", err)
	}
	if err := os.RemoveAll(dataDir); err != nil {
		t.Fatalf("remove dataDir: %v", err)
	}
	if _, err := os.Stat(corpusDir); !os.IsNotExist(err) {
		t.Fatalf("expected corpusDir to be completely deleted, stat err=%v", err)
	}
	emptyCWD := filepath.Join(tmp, "empty-cwd")
	if err := os.MkdirAll(emptyCWD, 0o755); err != nil {
		t.Fatalf("mkdir emptyCWD: %v", err)
	}
	t.Chdir(emptyCWD)

	// 7. Serve/query via `mcp --pack <unpacked-dir> --profile=docs` over JSON-RPC stdio.
	stdioIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"query":"scaled dot-product softmax","response_mode":"passage","top_k":5}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"phrase_search","arguments":{"phrase":"different representation subspaces","top_k":5}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_file_context","arguments":{"path":"papers/attention_fixture.pdf","outline":true}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"get_file_context","arguments":{"path":"papers/attention_fixture.pdf","start_page":3,"end_page":4}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_file_context","arguments":{"path":"papers/attention_fixture.pdf","start_page":3,"end_page":3,"include_image":true}}}`,
	}, "\n") + "\n"

	var mcpOut, mcpErr bytes.Buffer
	if err := runMCPWithIO(ctx, []string{"--pack", unpackedDir, "--profile=docs"}, strings.NewReader(stdioIn), &mcpOut, &mcpErr, nil); err != nil {
		t.Fatalf("mcp --pack --profile=docs stdio failed: %v\nstderr:\n%s", err, mcpErr.String())
	}

	lines := strings.Split(strings.TrimSpace(mcpOut.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 JSON-RPC stdio responses, got %d:\n%s", len(lines), mcpOut.String())
	}

	// Verify 7a: tools/list is lean docs surface (< 6,000 B, exact 6 tools).
	toolsListLine := lines[1]
	if len(toolsListLine) >= 6000 {
		t.Fatalf("docs profile tools/list = %d B, want < 6000 B", len(toolsListLine))
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(toolsListLine), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v\nraw=%s", err, toolsListLine)
	}
	if len(listResp.Result.Tools) != 6 {
		t.Fatalf("expected 6 docs-profile tools in single-pack mode, got %d: %+v", len(listResp.Result.Tools), listResp.Result.Tools)
	}
	gotTools := make(map[string]bool, len(listResp.Result.Tools))
	for _, td := range listResp.Result.Tools {
		gotTools[td.Name] = true
	}
	for _, want := range []string{"search", "phrase_search", "get_file_context", "doc_graph", "list_repos", "status"} {
		if !gotTools[want] {
			t.Fatalf("docs profile missing expected tool %q (got %+v)", want, gotTools)
		}
	}

	type toolCallResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	parseToolResp := func(line string, label string) toolCallResp {
		t.Helper()
		var r toolCallResp
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal %s response: %v\nraw=%s", label, err, line)
		}
		if r.Result.IsError {
			t.Fatalf("%s returned isError=true: %s", label, line)
		}
		if len(r.Result.Content) == 0 {
			t.Fatalf("%s returned empty content: %s", label, line)
		}
		return r
	}

	// Verify 7b: `search` returns PDF hit with page citation (`p.3`).
	searchResp := parseToolResp(lines[2], "search")
	searchText := searchResp.Result.Content[0].Text
	if !strings.Contains(searchText, pdfRel) || !strings.Contains(searchText, "p.3") {
		t.Fatalf("expected PDF path %q and p.3 citation in search hit, got:\n%s", pdfRel, searchText)
	}

	// Verify 7c: `phrase_search` returns exact PDF phrase hit on page 4.
	phraseResp := parseToolResp(lines[3], "phrase_search")
	phraseText := phraseResp.Result.Content[0].Text
	if !strings.Contains(phraseText, pdfRel) || !strings.Contains(phraseText, "different representation subspaces") {
		t.Fatalf("expected exact phrase hit for %q, got:\n%s", pdfRel, phraseText)
	}

	// Verify 7d: `get_file_context(outline=true)` returns DocOutlineRecord from TreeDB.
	outlineResp := parseToolResp(lines[4], "get_file_context(outline=true)")
	var outlineCtx search.FileContextResponse
	if err := json.Unmarshal([]byte(outlineResp.Result.Content[0].Text), &outlineCtx); err != nil {
		t.Fatalf("unmarshal outline FileContextResponse: %v\nraw=%s", err, outlineResp.Result.Content[0].Text)
	}
	if outlineCtx.Outline == nil || outlineCtx.Outline.PageCount != 4 || len(outlineCtx.Outline.Outline) != 4 {
		t.Fatalf("expected DocOutlineRecord with 4 pages and 4 outline nodes, got %+v", outlineCtx.Outline)
	}
	if outlineCtx.Outline.DocTitle != "Attention Mechanism Fixture" || outlineCtx.Outline.DocAuthor != "Ashish Vaswani et al." {
		t.Fatalf("unexpected DocOutlineRecord metadata: %+v", outlineCtx.Outline)
	}
	if len(outlineCtx.Outline.ComplexPages) != 1 || outlineCtx.Outline.ComplexPages[0] != 3 {
		t.Fatalf("expected ComplexPages=[3] from is-complex, got %+v", outlineCtx.Outline.ComplexPages)
	}

	// Verify 7e: `get_file_context(start_page=3, end_page=4)` returns page 3-4 slice.
	sliceResp := parseToolResp(lines[5], "get_file_context(start_page=3,end_page=4)")
	var sliceCtx search.FileContextResponse
	if err := json.Unmarshal([]byte(sliceResp.Result.Content[0].Text), &sliceCtx); err != nil {
		t.Fatalf("unmarshal page-slice FileContextResponse: %v\nraw=%s", err, sliceResp.Result.Content[0].Text)
	}
	if sliceCtx.StartPage != 3 || sliceCtx.EndPage != 4 || len(sliceCtx.Chunks) == 0 {
		t.Fatalf("expected start_page=3 end_page=4 with chunks, got start=%d end=%d chunks=%d", sliceCtx.StartPage, sliceCtx.EndPage, len(sliceCtx.Chunks))
	}
	var sliceJoined strings.Builder
	for _, ch := range sliceCtx.Chunks {
		sliceJoined.WriteString(ch.Body)
		sliceJoined.WriteByte('\n')
	}
	if !strings.Contains(sliceJoined.String(), "softmax") || !strings.Contains(sliceJoined.String(), "representation subspaces") {
		t.Fatalf("expected pages 3 and 4 text in slice, got:\n%s", sliceJoined.String())
	}

	// Verify 7f: `get_file_context(start_page=3, end_page=3, include_image=true)` fails closed cleanly
	// with indexed text + diagnostic note when raw PDFs are absent.
	imgResp := parseToolResp(lines[6], "get_file_context(include_image=true)")
	if len(imgResp.Result.Content) != 1 || imgResp.Result.Content[0].Type != "text" {
		t.Fatalf("expected text-only fail-closed response when raw PDFs are deleted, got %+v", imgResp.Result.Content)
	}
	var imgCtx search.FileContextResponse
	if err := json.Unmarshal([]byte(imgResp.Result.Content[0].Text), &imgCtx); err != nil {
		t.Fatalf("unmarshal include_image FileContextResponse: %v\nraw=%s", err, imgResp.Result.Content[0].Text)
	}
	if len(imgCtx.Chunks) == 0 || len(imgCtx.Notes) == 0 || !strings.Contains(strings.Join(imgCtx.Notes, "\n"), "include_image unavailable") {
		t.Fatalf("expected indexed text + include_image unavailable note, got chunks=%d notes=%v", len(imgCtx.Chunks), imgCtx.Notes)
	}
}

type rangeCountingResponseWriter struct {
	http.ResponseWriter
	bytesWritten *atomic.Int64
}

func (w *rangeCountingResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 && w.bytesWritten != nil {
		w.bytesWritten.Add(int64(n))
	}
	return n, err
}

func TestCLIPDFRemoteRangePackZeroCloneDocsProfileE2E(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake lit fixture requires Unix")
	}

	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Create a non-git local PDF corpus directory (auto-detects source_kind=corpus, index_pdfs=true).
	corpusDir := filepath.Join(tmp, "pdf-corpus")
	pdfRel := "papers/attention_fixture.pdf"
	pdfPath := filepath.Join(corpusDir, filepath.FromSlash(pdfRel))
	if err := os.MkdirAll(filepath.Dir(pdfPath), 0o755); err != nil {
		t.Fatalf("mkdir corpus: %v", err)
	}
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write dummy pdf: %v", err)
	}

	// 2. Provision a hermetic fake `lit` binary via TREEDB_LIT_BIN.
	fakeLit := filepath.Join(tmp, "bin", "lit")
	if err := os.MkdirAll(filepath.Dir(fakeLit), 0o755); err != nil {
		t.Fatalf("mkdir fake bin: %v", err)
	}
	fakeLitScript := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "--help" ]; then
  echo "OSS document parsing tool (supports PDF, DOCX, XLSX, images, and more)"
  echo "Commands: parse, screenshot, is-complex"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  echo '[{"page_number":1,"text_length":350,"image_coverage":0.02,"needs_ocr":false,"reasons":[]},{"page_number":2,"text_length":410,"image_coverage":0.04,"needs_ocr":false,"reasons":[]},{"page_number":3,"text_length":390,"image_coverage":0.55,"needs_ocr":true,"reasons":["dense_diagram"]},{"page_number":4,"text_length":420,"image_coverage":0.03,"needs_ocr":false,"reasons":[]}]'
  exit 1
fi
if [ "$1" = "parse" ]; then
  cat <<'EOF'
{
  "total_pages": 4,
  "title": "Attention Mechanism Fixture",
  "author": "Ashish Vaswani et al.",
  "outline": [
    {"title": "1 Introduction", "page": 1},
    {"title": "2 Background", "page": 2},
    {"title": "3 Scaled Dot-Product Attention", "page": 3},
    {"title": "4 Multi-Head Results", "page": 4}
  ],
  "pages": [
    {
      "page": 1,
      "page_label": "1",
      "text": "# 1 Introduction\n\nSequence transduction models based solely on attention mechanisms dispense with recurrence entirely."
    },
    {
      "page": 2,
      "page_label": "2",
      "text": "# 2 Background\n\nSelf-attention relates different positions of a single sequence in order to compute a representation."
    },
    {
      "page": 3,
      "page_label": "3",
      "text": "# 3 Scaled Dot-Product Attention\n\nWe compute the dot products of the query with all keys, divide each by sqrt(d_k), and apply a softmax function to obtain attention weights."
    },
    {
      "page": 4,
      "page_label": "4",
      "text": "# 4 Multi-Head Results\n\nMulti-head attention allows the model to jointly attend to information from different representation subspaces at different positions."
    }
  ]
}
EOF
  exit 0
fi
exit 2
`
	if err := os.WriteFile(fakeLit, []byte(fakeLitScript), 0o755); err != nil {
		t.Fatalf("write fake lit: %v", err)
	}
	t.Setenv("TREEDB_LIT_BIN", fakeLit)

	// 3. Run public CLI flow: `pack --dir <pdf-corpus> --sync --emit-remote-layout=true --out <out>`.
	dataDir := filepath.Join(tmp, "pack-data")
	packOutDir := filepath.Join(tmp, "pack-out")
	var packOut, packErr bytes.Buffer
	if err := runPackWithWriters(ctx, []string{
		"--dir", corpusDir,
		"--sync",
		"--data-dir", dataDir,
		"--pdf-ocr", "off",
		"--emit-remote-layout=true",
		"--out", packOutDir,
	}, &packOut, &packErr); err != nil {
		t.Fatalf("pack --dir --sync --emit-remote-layout=true failed: %v\nstderr:\n%s", err, packErr.String())
	}

	var manifest releasepack.Manifest
	if err := json.Unmarshal(packOut.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal pack manifest JSON: %v\nraw:\n%s", err, packOut.String())
	}
	if manifest.ArchiveName != "treedb-index-snapshot.tar.zst" {
		t.Fatalf("ArchiveName = %q, want treedb-index-snapshot.tar.zst", manifest.ArchiveName)
	}
	if manifest.SourceKind != "corpus" {
		t.Fatalf("SourceKind = %q, want corpus", manifest.SourceKind)
	}
	if manifest.RemoteIndexArchiveName != "treedb-index-meta-snapshot.tar.zst" {
		t.Fatalf("RemoteIndexArchiveName = %q, want treedb-index-meta-snapshot.tar.zst", manifest.RemoteIndexArchiveName)
	}
	if len(manifest.RemoteSegments) == 0 {
		t.Fatalf("expected non-empty RemoteSegments for --emit-remote-layout=true")
	}

	// 4. Verify pack via public CLI `verify-pack --dir <out>` (no --smoke-query; tests corpus smoke + remote layout).
	var verifyOut, verifyErr bytes.Buffer
	if err := runVerifyPackWithWriters(ctx, []string{"--dir", packOutDir}, &verifyOut, &verifyErr); err != nil {
		t.Fatalf("verify-pack failed: %v\nstderr:\n%s", err, verifyErr.String())
	}
	var vres releasepack.VerifyResult
	if err := json.Unmarshal(verifyOut.Bytes(), &vres); err != nil {
		t.Fatalf("unmarshal verify-pack JSON: %v\nraw:\n%s", err, verifyOut.String())
	}
	if !vres.OK || !vres.ChecksumVerified || !vres.RemoteLayoutVerified || !vres.SyncStateFound {
		t.Fatalf("unexpected verify-pack result: %+v", vres)
	}

	// 5. Serve <packOutDir> over a Range-counting httptest.Server (pack-output layout only; no /treedb/...).
	var rangeReqs atomic.Int64
	var rangeBytes atomic.Int64
	var fullArchiveReqs atomic.Int64
	fileServer := http.FileServer(http.Dir(packOutDir))
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/")
		if rel == manifest.ArchiveName {
			fullArchiveReqs.Add(1)
			http.Error(w, "full archive must not be downloaded in remote-range mode", http.StatusForbidden)
			return
		}
		if r.Header.Get("Range") != "" {
			rangeReqs.Add(1)
			fileServer.ServeHTTP(&rangeCountingResponseWriter{ResponseWriter: w, bytesWritten: &rangeBytes}, r)
			return
		}
		fileServer.ServeHTTP(w, r)
	}))
	defer httpSrv.Close()

	// 6. Delete raw PDFs and build data dir completely, and switch CWD to an empty non-git dir.
	if err := os.RemoveAll(corpusDir); err != nil {
		t.Fatalf("remove corpusDir: %v", err)
	}
	if err := os.RemoveAll(dataDir); err != nil {
		t.Fatalf("remove dataDir: %v", err)
	}
	emptyCWD := filepath.Join(tmp, "empty-cwd")
	if err := os.MkdirAll(emptyCWD, 0o755); err != nil {
		t.Fatalf("mkdir emptyCWD: %v", err)
	}
	t.Chdir(emptyCWD)

	stdioIn := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"query":"scaled dot-product softmax","response_mode":"passage","top_k":5}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"phrase_search","arguments":{"phrase":"different representation subspaces","top_k":5}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"get_file_context","arguments":{"path":"papers/attention_fixture.pdf","outline":true}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"get_file_context","arguments":{"path":"papers/attention_fixture.pdf","start_page":3,"end_page":4}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"get_file_context","arguments":{"path":"papers/attention_fixture.pdf","start_page":3,"end_page":3,"include_image":true}}}`,
	}, "\n") + "\n"

	verifyResponses := func(rawOut string, label string) {
		t.Helper()
		lines := strings.Split(strings.TrimSpace(rawOut), "\n")
		if len(lines) != 7 {
			t.Fatalf("%s: expected 7 JSON-RPC stdio responses, got %d:\n%s", label, len(lines), rawOut)
		}
		if len(lines[1]) >= 6000 {
			t.Fatalf("%s: docs profile tools/list = %d B, want < 6000 B", label, len(lines[1]))
		}
		type toolCallResp struct {
			Result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		parseTool := func(line, name string) toolCallResp {
			t.Helper()
			var r toolCallResp
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("%s %s unmarshal: %v\nraw=%s", label, name, err, line)
			}
			if r.Result.IsError || len(r.Result.Content) == 0 {
				t.Fatalf("%s %s failed: %s", label, name, line)
			}
			return r
		}
		searchText := parseTool(lines[2], "search").Result.Content[0].Text
		if !strings.Contains(searchText, pdfRel) || !strings.Contains(searchText, "p.3") {
			t.Fatalf("%s search missing pdf/p.3: %s", label, searchText)
		}
		phraseText := parseTool(lines[3], "phrase_search").Result.Content[0].Text
		if !strings.Contains(phraseText, pdfRel) || !strings.Contains(phraseText, "different representation subspaces") {
			t.Fatalf("%s phrase_search mismatch: %s", label, phraseText)
		}
		var outlineCtx search.FileContextResponse
		if err := json.Unmarshal([]byte(parseTool(lines[4], "outline").Result.Content[0].Text), &outlineCtx); err != nil {
			t.Fatalf("%s unmarshal outline: %v", label, err)
		}
		if outlineCtx.Outline == nil || outlineCtx.Outline.PageCount != 4 || len(outlineCtx.Outline.Outline) != 4 {
			t.Fatalf("%s unexpected outline: %+v", label, outlineCtx.Outline)
		}
		var sliceCtx search.FileContextResponse
		if err := json.Unmarshal([]byte(parseTool(lines[5], "page-slice").Result.Content[0].Text), &sliceCtx); err != nil {
			t.Fatalf("%s unmarshal page-slice: %v", label, err)
		}
		if sliceCtx.StartPage != 3 || sliceCtx.EndPage != 4 || len(sliceCtx.Chunks) == 0 {
			t.Fatalf("%s unexpected page slice: start=%d end=%d chunks=%d", label, sliceCtx.StartPage, sliceCtx.EndPage, len(sliceCtx.Chunks))
		}
		imgResp := parseTool(lines[6], "include_image")
		if len(imgResp.Result.Content) != 1 || imgResp.Result.Content[0].Type != "text" {
			t.Fatalf("%s expected text-only fail-closed include_image, got %+v", label, imgResp.Result.Content)
		}
		var imgCtx search.FileContextResponse
		if err := json.Unmarshal([]byte(imgResp.Result.Content[0].Text), &imgCtx); err != nil {
			t.Fatalf("%s unmarshal include_image: %v", label, err)
		}
		if len(imgCtx.Chunks) == 0 || !strings.Contains(strings.Join(imgCtx.Notes, "\n"), "include_image unavailable") {
			t.Fatalf("%s expected include_image unavailable note, got chunks=%d notes=%v", label, len(imgCtx.Chunks), imgCtx.Notes)
		}
	}

	// 7. Cold run: `mcp --pack http://... --cache-dir <cacheDir> --profile=docs` (auto-enables --remote-range).
	cacheDir := filepath.Join(tmp, "pack-cache")
	var coldOut, coldErr bytes.Buffer
	if err := runMCPWithIO(ctx, []string{
		"--pack", httpSrv.URL,
		"--cache-dir", cacheDir,
		"--profile=docs",
	}, strings.NewReader(stdioIn), &coldOut, &coldErr, nil); err != nil {
		t.Fatalf("cold mcp --pack http://... --profile=docs failed: %v\nstderr:\n%s", err, coldErr.String())
	}
	verifyResponses(coldOut.String(), "cold")

	if got := fullArchiveReqs.Load(); got != 0 {
		t.Fatalf("full archive was requested %d times in remote-range mode, want 0", got)
	}

	// Assert 0 local .log / .tca files anywhere in the unpacked cache dir.
	if err := filepath.WalkDir(cacheDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		lower := strings.ToLower(d.Name())
		if strings.HasSuffix(lower, ".log") || strings.HasSuffix(lower, ".tca") {
			t.Fatalf("unexpected local segment/column-asset file in remote-range cache dir: %s", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk cacheDir: %v", err)
	}

	coldRangeReqs := rangeReqs.Load()
	coldRangeBytes := rangeBytes.Load()
	if coldRangeReqs == 0 || coldRangeBytes == 0 {
		t.Fatalf("expected non-zero cold HTTP Range requests/bytes, got reqs=%d bytes=%d", coldRangeReqs, coldRangeBytes)
	}
	var totalRemoteSegBytes int64
	for _, seg := range manifest.RemoteSegments {
		totalRemoteSegBytes += seg.Bytes
	}
	t.Logf("remote-range PDF pack metrics: meta_archive=%d B, full_archive=%d B, unpacked=%d B, remote_segments=%d (%d B), cold_range_reqs=%d, cold_range_bytes=%d B",
		manifest.RemoteIndexArchiveBytes, manifest.ArchiveBytes, manifest.UnpackedBytes,
		len(manifest.RemoteSegments), totalRemoteSegBytes, coldRangeReqs, coldRangeBytes)

	// 8. Warm repeat run against the same cache dir: assert 0 HTTP Range requests!
	rangeReqs.Store(0)
	rangeBytes.Store(0)
	var warmOut, warmErr bytes.Buffer
	if err := runMCPWithIO(ctx, []string{
		"--pack", httpSrv.URL,
		"--cache-dir", cacheDir,
		"--profile=docs",
	}, strings.NewReader(stdioIn), &warmOut, &warmErr, nil); err != nil {
		t.Fatalf("warm mcp --pack http://... --profile=docs failed: %v\nstderr:\n%s", err, warmErr.String())
	}
	verifyResponses(warmOut.String(), "warm")

	warmRangeReqs := rangeReqs.Load()
	warmRangeBytes := rangeBytes.Load()
	t.Logf("warm repeat metrics: warm_range_reqs=%d, warm_range_bytes=%d B", warmRangeReqs, warmRangeBytes)
	if warmRangeReqs != 0 || warmRangeBytes != 0 {
		t.Fatalf("expected 0 HTTP Range requests/bytes on warm repeat queries, got reqs=%d bytes=%d", warmRangeReqs, warmRangeBytes)
	}
}
