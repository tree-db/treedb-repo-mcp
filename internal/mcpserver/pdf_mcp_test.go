package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type mcpMockPDFExtractor struct{}

func (mcpMockPDFExtractor) Name() string    { return "mock-liteparse" }
func (mcpMockPDFExtractor) Version() string { return "liteparse-mock-v1" }
func (mcpMockPDFExtractor) Extract(_ context.Context, _ string, _ extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	return &extract.ExtractedDoc{
		Title:             "Distributed Consensus Notes",
		Author:            "Leslie Lamport",
		PageCount:         5,
		ExtractorVersion:  "liteparse-mock-v1",
		ExtractionQuality: "liteparse",
		ComplexPageCount:  1,
		Outline: []extract.OutlineNode{
			{Title: "Overview", Level: 1, Page: 1},
			{Title: "Paxos Protocol", Level: 1, Page: 3},
		},
		Pages: []extract.ExtractedPage{
			{PageNum: 1, PageLabel: "1", Text: "# Overview\n\nConsensus problem introduction page_one_token."},
			{PageNum: 2, PageLabel: "2", Text: "## Model\n\nAsynchronous network assumptions page_two_token."},
			{PageNum: 3, PageLabel: "3", Text: "# Paxos Protocol\n\nProposer acceptor learner diagram page_three_token.", Complex: true, ComplexityReason: "dense_diagram"},
			{PageNum: 4, PageLabel: "4", Text: "## Safety\n\nMajority quorum intersection proof page_four_token."},
			{PageNum: 5, PageLabel: "5", Text: "## Liveness\n\nLeader election failure detector page_five_token."},
		},
	}, nil
}

type rawToolCallEnvelope struct {
	Result struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			MimeType string `json:"mimeType"`
			Data     string `json:"data"`
		} `json:"content"`
		IsError bool `json:"isError"`
	} `json:"result"`
}

func callMCPToolFull(t *testing.T, srv *mcpserver.Server, name string, args map[string]any) rawToolCallEnvelope {
	t.Helper()
	reqBytes, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := srv.HandleMessage(context.Background(), reqBytes)
	if err != nil {
		t.Fatalf("HandleMessage(%s): %v", name, err)
	}
	var env rawToolCallEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal response for %s: %v\nraw=%s", name, err, string(raw))
	}
	return env
}

func TestMCPPDFUXOutlinePageSliceIncludeImageAndPackFailClosed(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()
	pdfRel := "papers/paxos.pdf"
	pdfFull := filepath.Join(corpusDir, pdfRel)
	if err := os.MkdirAll(filepath.Dir(pdfFull), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "helper.go"), []byte("package p\nfunc Helper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fake `lit` script for RenderPagesPNG (`lit screenshot`).
	binDir := t.TempDir()
	fakeLit := filepath.Join(binDir, "lit")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "lit 2.21.5 (liteparse)"; exit 0; fi
if [ "$1" = "screenshot" ]; then
  out=""
  pages=""
  prev=""
  for arg in "$@"; do
    if [ "$prev" = "-o" ]; then out="$arg"; fi
    if [ "$prev" = "--target-pages" ]; then pages="$arg"; fi
    prev="$arg"
  done
  mkdir -p "$out"
  OLDIFS="$IFS"
  IFS=","
  for p in $pages; do
    printf '\211PNG\r\n\032\nrendered_page_%s' "$p" > "$out/page_${p}.png"
  done
  IFS="$OLDIFS"
  exit 0
fi
exit 2
`
	if err := os.WriteFile(fakeLit, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TREEDB_LIT_BIN", fakeLit)

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "pdf-mcp-db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: mcpMockPDFExtractor{}}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if err := st.Checkpoint(); err != nil {
		t.Fatal(err)
	}

	srv := mcpserver.New(st, nil)
	if err := srv.SetProfile(mcpserver.ProfileDocs); err != nil {
		t.Fatal(err)
	}

	// 1. search tool in docs profile supports author + page_min/page_max filters.
	searchEnv := callMCPToolFull(t, srv, "search", map[string]any{
		"query":         "page_three_token",
		"author":        "lamport",
		"page_min":      2,
		"page_max":      4,
		"response_mode": "passage",
	})
	if searchEnv.Result.IsError || len(searchEnv.Result.Content) == 0 {
		t.Fatalf("search failed: %+v", searchEnv)
	}
	if !strings.Contains(searchEnv.Result.Content[0].Text, "p.3") || !strings.Contains(searchEnv.Result.Content[0].Text, "Paxos Protocol") {
		t.Fatalf("expected p.3 and TOC heading in passage hit, got: %s", searchEnv.Result.Content[0].Text)
	}

	// 2. Smart PDF default via MCP get_file_context (must NOT clamp to code 1..120 lines; returns outline + pp.1-2).
	defEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path": pdfRel,
	})
	if defEnv.Result.IsError {
		t.Fatalf("smart PDF default error: %+v", defEnv)
	}
	var defResp search.FileContextResponse
	if err := json.Unmarshal([]byte(defEnv.Result.Content[0].Text), &defResp); err != nil {
		t.Fatal(err)
	}
	if defResp.Outline == nil || defResp.StartPage != 1 || defResp.EndPage != 2 || len(defResp.Chunks) == 0 {
		t.Fatalf("expected smart PDF default outline + pp.1-2, got %+v", defResp)
	}

	// 2b. doc_graph tool works in docs profile and rejects ref parameter.
	dgEnv := callMCPToolFull(t, srv, "doc_graph", map[string]any{
		"mode": "summary",
	})
	if dgEnv.Result.IsError || len(dgEnv.Result.Content) == 0 {
		t.Fatalf("doc_graph summary failed: %+v", dgEnv)
	}
	var dgResp search.DocGraphResponse
	if err := json.Unmarshal([]byte(dgEnv.Result.Content[0].Text), &dgResp); err != nil {
		t.Fatalf("unmarshal doc_graph summary: %v", err)
	}
	if dgResp.Mode != "summary" || dgResp.Summary == nil {
		t.Fatalf("unexpected doc_graph summary response: %+v", dgResp)
	}
	dgRefErr := callMCPToolFull(t, srv, "doc_graph", map[string]any{
		"mode": "summary",
		"ref":  "HEAD",
	})
	if !dgRefErr.Result.IsError || !strings.Contains(dgRefErr.Result.Content[0].Text, "ref") {
		t.Fatalf("expected doc_graph ref rejection error, got %+v", dgRefErr)
	}

	// 3. get_file_context(include_image=true, start_page=3, end_page=4) returns text + 2 MCP image/png base64 blocks!
	imgEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path":          pdfRel,
		"start_page":    3,
		"end_page":      4,
		"include_image": true,
	})
	if imgEnv.Result.IsError {
		t.Fatalf("get_file_context include_image error: %+v", imgEnv)
	}
	if len(imgEnv.Result.Content) != 3 {
		t.Fatalf("expected 1 text + 2 image blocks, got %d: %+v", len(imgEnv.Result.Content), imgEnv.Result.Content)
	}
	if imgEnv.Result.Content[0].Type != "text" || !strings.Contains(imgEnv.Result.Content[0].Text, "page_three_token") {
		t.Fatalf("unexpected text content block: %+v", imgEnv.Result.Content[0])
	}
	for i, wantSuffix := range []string{"rendered_page_3", "rendered_page_4"} {
		blk := imgEnv.Result.Content[i+1]
		if blk.Type != "image" || blk.MimeType != "image/png" {
			t.Fatalf("block %d expected image/png, got type=%q mimeType=%q", i+1, blk.Type, blk.MimeType)
		}
		decoded, err := base64.StdEncoding.DecodeString(blk.Data)
		if err != nil {
			t.Fatalf("block %d base64 decode: %v", i+1, err)
		}
		if !bytes.HasPrefix(decoded, []byte{0x89, 'P', 'N', 'G'}) || !strings.HasSuffix(string(decoded), wantSuffix) {
			t.Fatalf("block %d unexpected PNG payload: %q", i+1, string(decoded))
		}
	}

	// 4. include_image > 3 pages cap fails cleanly with error.
	capEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path":          pdfRel,
		"start_page":    1,
		"end_page":      4,
		"include_image": true,
	})
	if !capEnv.Result.IsError || !strings.Contains(capEnv.Result.Content[0].Text, "at most 3 pages") {
		t.Fatalf("expected >3 page include_image cap error, got %+v", capEnv)
	}

	// 4b. include_image on non-PDF path skips rendering cleanly without invoking lit screenshot.
	nonPDFEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path":          "helper.go",
		"include_image": true,
	})
	if nonPDFEnv.Result.IsError || len(nonPDFEnv.Result.Content) != 1 || !strings.Contains(nonPDFEnv.Result.Content[0].Text, "path is not a PDF") {
		t.Fatalf("expected non-PDF include_image skip note, got %+v", nonPDFEnv)
	}

	// 4c. PDF-only args rejected in batch `paths` mode instead of silently ignored.
	batchPDFEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"paths":   []string{pdfRel},
		"outline": true,
	})
	if !batchPDFEnv.Result.IsError || !strings.Contains(batchPDFEnv.Result.Content[0].Text, "single-path") {
		t.Fatalf("expected batch paths + outline error, got %+v", batchPDFEnv)
	}

	// 4d. Invalid HTTP X-TreeDB-Profile / ?profile= returns 400 Bad Request (does not silently widen to full).
	httpSrv := mcpserver.New(st, nil)
	listBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	badHdrReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(listBody))
	badHdrReq.Header.Set("Content-Type", "application/json")
	badHdrReq.Header.Set("X-TreeDB-Profile", "bogus")
	badHdrRec := httptest.NewRecorder()
	httpSrv.ServeHTTP(badHdrRec, badHdrReq)
	if badHdrRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for invalid X-TreeDB-Profile, got %d body=%s", badHdrRec.Code, badHdrRec.Body.String())
	}
	badQReq := httptest.NewRequest(http.MethodPost, "/mcp?profile=invalid", bytes.NewReader(listBody))
	badQReq.Header.Set("Content-Type", "application/json")
	badQRec := httptest.NewRecorder()
	httpSrv.ServeHTTP(badQRec, badQReq)
	if badQRec.Code != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 for invalid ?profile=, got %d body=%s", badQRec.Code, badQRec.Body.String())
	}

	// 4e. Modifying a synced PDF on disk causes include_image=true to omit images with a stale-revision diagnostic note.
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\n%modified_after_sync\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path":          pdfRel,
		"start_page":    3,
		"end_page":      3,
		"include_image": true,
	})
	if staleEnv.Result.IsError {
		t.Fatalf("expected non-error text fallback when PDF modified on disk, got error: %+v", staleEnv)
	}
	if len(staleEnv.Result.Content) != 1 || staleEnv.Result.Content[0].Type != "text" {
		t.Fatalf("expected images omitted when on-disk PDF SHA-256 differs from indexed SHA, got %d blocks: %+v", len(staleEnv.Result.Content), staleEnv.Result.Content)
	}
	var staleResp search.FileContextResponse
	if err := json.Unmarshal([]byte(staleEnv.Result.Content[0].Text), &staleResp); err != nil {
		t.Fatal(err)
	}
	if len(staleResp.Chunks) == 0 || len(staleResp.Notes) == 0 || !strings.Contains(staleResp.Notes[0], "local PDF modified since last sync") {
		t.Fatalf("expected indexed text + stale-revision diagnostic note, got chunks=%d notes=%v", len(staleResp.Chunks), staleResp.Notes)
	}

	// 5. Repo-less --pack mode with include_image=true fails closed with diagnostic note while still returning indexed text!
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	packCfg := config.ReadOnlyPackConfig(cfg.DataDir, "demo/paxos", "v1")
	packStore, err := store.Open(packCfg, true)
	if err != nil {
		t.Fatal(err)
	}
	defer packStore.Close()
	packSrv := mcpserver.New(packStore, nil)

	packEnv := callMCPToolFull(t, packSrv, "get_file_context", map[string]any{
		"path":          pdfRel,
		"start_page":    3,
		"end_page":      3,
		"include_image": true,
	})
	if packEnv.Result.IsError {
		t.Fatalf("expected fail-closed non-error response in repo-less pack mode, got error: %+v", packEnv)
	}
	if len(packEnv.Result.Content) != 1 || packEnv.Result.Content[0].Type != "text" {
		t.Fatalf("expected text-only block in repo-less pack mode, got %+v", packEnv.Result.Content)
	}
	var packResp search.FileContextResponse
	if err := json.Unmarshal([]byte(packEnv.Result.Content[0].Text), &packResp); err != nil {
		t.Fatal(err)
	}
	if len(packResp.Chunks) == 0 || len(packResp.Notes) == 0 || !strings.Contains(packResp.Notes[0], "include_image unavailable") {
		t.Fatalf("expected indexed text + include_image unavailable note, got chunks=%d notes=%v", len(packResp.Chunks), packResp.Notes)
	}
}

func TestMCPDocsProfileMultiRepoAndDynamicRegisterCorpus(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Seed one base repo + one PDF corpus directory to dynamically register via MCP register_repo.
	baseDir := filepath.Join(tmp, "base")
	if err := os.MkdirAll(filepath.Join(baseDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "README.md"), []byte("# Base Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	corpusDir := filepath.Join(tmp, "pdf-library")
	if err := os.MkdirAll(corpusDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corpusDir, "notes.md"), []byte("# Corpus Notes\n\nDynamic corpus token_dyn_42.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		AllowRepoAdmin:    true,
		ManagedDataDir:    filepath.Join(tmp, "data"),
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ControlDBDir:      filepath.Join(tmp, "control"),
		Repos: []config.RepoEntry{
			{
				Name:         "base",
				Path:         baseDir,
				DataDir:      filepath.Join(tmp, "data", "base"),
				Pinned:       true,
				RepoSettings: config.RepoSettings{DisableGitHub: boolPtr(true)},
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sockPath, httpAddr, daemon.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer md.Close()

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.SetProfile(mcpserver.ProfileDocs); err != nil {
		t.Fatal(err)
	}

	// Verify multi-repo docs profile exposes exact 7 tools (< 6,000 B).
	listRaw, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("wire tools/list docs multi-repo (7 tools): %d B", len(listRaw))
	if len(listRaw) >= 6000 {
		t.Fatalf("multi-repo docs tools/list = %d B, want < 6000 B", len(listRaw))
	}
	var listOut struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listRaw, &listOut); err != nil {
		t.Fatal(err)
	}
	if len(listOut.Result.Tools) != 7 {
		t.Fatalf("expected 7 docs tools in multi-repo mode, got %d: %+v", len(listOut.Result.Tools), listOut.Result.Tools)
	}

	// Dynamically register local PDF corpus folder via MCP register_repo with PDF fields!
	regEnv := callMCPToolFull(t, srv, "register_repo", map[string]any{
		"path":             corpusDir,
		"name":             "physics-corpus",
		"source_kind":      "corpus",
		"index_pdfs":       true,
		"max_doc_bytes":    67108864,
		"pdf_ocr":          "off",
		"wait_lexical_sec": 10,
	})
	if regEnv.Result.IsError {
		t.Fatalf("register_repo corpus error: %+v", regEnv)
	}
	var regRes daemon.RegisterRepoResult
	if err := json.Unmarshal([]byte(regEnv.Result.Content[0].Text), &regRes); err != nil {
		t.Fatal(err)
	}
	if regRes.SourceKind != config.SourceKindCorpus || !regRes.IndexPDFs || !regRes.LexicalReady {
		t.Fatalf("unexpected register_repo result: %+v", regRes)
	}

	// Verify persisted into repos.toml cleanly.
	reloaded, err := config.LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry after dynamic register_repo: %v", err)
	}
	var found *config.RepoEntry
	for i := range reloaded.Repos {
		if reloaded.Repos[i].Name == "physics-corpus" {
			found = &reloaded.Repos[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("physics-corpus not persisted in repos.toml")
	}
	if found.SourceKind != config.SourceKindCorpus || found.IndexPDFs == nil || !*found.IndexPDFs || found.MaxDocBytes != 67108864 || found.PDFOCR != "off" {
		t.Fatalf("persisted RepoEntry mismatch: %+v", found)
	}

	// Security regression: remote MCP register_repo MUST reject pdf_ocr="cmd" and pdf_ocr_cmd.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{
			name: "pdf_ocr=cmd",
			args: map[string]any{
				"path":        corpusDir,
				"name":        "cmd-rejected-1",
				"source_kind": "corpus",
				"pdf_ocr":     "cmd",
			},
		},
		{
			name: "pdf_ocr_cmd",
			args: map[string]any{
				"path":        corpusDir,
				"name":        "cmd-rejected-2",
				"source_kind": "corpus",
				"pdf_ocr_cmd": "echo pwned {image}",
			},
		},
	} {
		env := callMCPToolFull(t, srv, "register_repo", tc.args)
		if !env.Result.IsError || !strings.Contains(env.Result.Content[0].Text, "not via remote MCP register_repo") {
			t.Fatalf("expected remote MCP rejection for %s, got %+v", tc.name, env)
		}
	}

	// Verify register_repo schema enum omits "cmd".
	listReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	listReq.Header.Set("Content-Type", "application/json")
	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("tools/list HTTP %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	for _, tool := range listResp.Result.Tools {
		if tool.Name != "register_repo" {
			continue
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		ocrProp, _ := props["pdf_ocr"].(map[string]any)
		enumVals, _ := ocrProp["enum"].([]any)
		for _, v := range enumVals {
			if s, _ := v.(string); s == "cmd" {
				t.Fatalf("MCP register_repo pdf_ocr schema must NOT advertise \"cmd\": %v", enumVals)
			}
		}
		if _, hasCmd := props["pdf_ocr_cmd"]; hasCmd {
			t.Fatalf("MCP register_repo schema must NOT advertise pdf_ocr_cmd")
		}
	}
}

func boolPtr(v bool) *bool { return &v }
