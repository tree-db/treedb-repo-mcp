package mcpserver_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func buildMCPTestZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func TestRichDocMCPFileContextIncludeImageGuardAndRefFailClosed(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")

	docxV1 := buildMCPTestZip(t, map[string]string{
		"docProps/core.xml": `<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Rich Design</dc:title><dc:creator>Ada</dc:creator></cp:coreProperties>`,
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
			<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Page One Heading</w:t></w:r></w:p>
			<w:p><w:r><w:t>First page content token_p1.</w:t></w:r></w:p>
			<w:p><w:r><w:br w:type="page"/></w:r></w:p>
			<w:p><w:pPr><w:pStyle w:val="Heading2"/></w:pPr><w:r><w:t>Page Two Heading</w:t></w:r></w:p>
			<w:p><w:r><w:t>Second page content token_p2.</w:t></w:r></w:p>
		</w:body></w:document>`,
	})
	if err := os.WriteFile(filepath.Join(repoDir, "design.docx"), docxV1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "guide.html"), []byte(`<html><head><title>HTML Guide</title></head><body><h1>Section Alpha</h1><p>Alpha body content.</p></body></html>`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "v1")
	shaV1 := runGit("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.SetIndexRichDocs(true)

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	srv := mcpserver.New(st, nil)

	// 1. Smart default (no explicit line/page/full): bypasses 1..120 code line clamp and returns outline + pages 1..2!
	smartEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path": "design.docx",
	})
	if smartEnv.Result.IsError || len(smartEnv.Result.Content) != 1 {
		t.Fatalf("smart default get_file_context error: %+v", smartEnv)
	}
	var smartResp search.FileContextResponse
	if err := json.Unmarshal([]byte(smartEnv.Result.Content[0].Text), &smartResp); err != nil {
		t.Fatalf("unmarshal smartResp: %v", err)
	}
	if smartResp.Outline == nil || smartResp.PageCount != 2 || len(smartResp.Chunks) == 0 {
		t.Fatalf("expected outline + pages 1..2 on smart default, got %+v", smartResp)
	}

	// 2. HTML indexed as rich doc also gets smart default via HasDocOutline!
	htmlSmartEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path": "guide.html",
	})
	if htmlSmartEnv.Result.IsError {
		t.Fatalf("html smart default error: %+v", htmlSmartEnv)
	}
	var htmlResp search.FileContextResponse
	if err := json.Unmarshal([]byte(htmlSmartEnv.Result.Content[0].Text), &htmlResp); err != nil {
		t.Fatalf("unmarshal htmlResp: %v", err)
	}
	if htmlResp.Outline == nil || htmlResp.Outline.DocTitle != "HTML Guide" {
		t.Fatalf("expected HTML doc_outline on smart default, got %+v", htmlResp)
	}

	// 3. include_image=true on non-PDF rich doc returns indexed text + clear diagnostic note, 0 image blocks!
	imgEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path":          "design.docx",
		"start_page":    2,
		"end_page":      2,
		"include_image": true,
	})
	if imgEnv.Result.IsError || len(imgEnv.Result.Content) != 1 {
		t.Fatalf("include_image on docx should return text + note (not error/image), got %+v", imgEnv)
	}
	var imgResp search.FileContextResponse
	if err := json.Unmarshal([]byte(imgEnv.Result.Content[0].Text), &imgResp); err != nil {
		t.Fatalf("unmarshal imgResp: %v", err)
	}
	if len(imgResp.Chunks) == 0 || !strings.Contains(imgResp.Chunks[0].Body, "token_p2") {
		t.Fatalf("expected page 2 text returned with include_image guard, got %+v", imgResp)
	}
	notesJoined := strings.Join(imgResp.Notes, "\n")
	if !strings.Contains(notesJoined, "include_image is only supported for PDF documents") {
		t.Fatalf("expected PDF-only include_image note, got notes=%v", imgResp.Notes)
	}

	// 4. Commit-pinned ref matching indexed HEAD succeeds; modified commit fails closed cleanly!
	okRefEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path":    "design.docx",
		"outline": true,
		"ref":     shaV1,
	})
	if okRefEnv.Result.IsError {
		t.Fatalf("ref=shaV1 should succeed when blob matches indexed HEAD: %+v", okRefEnv)
	}

	docxV2 := buildMCPTestZip(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Modified v2 content.</w:t></w:r></w:p></w:body></w:document>`,
	})
	if err := os.WriteFile(filepath.Join(repoDir, "design.docx"), docxV2, 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "design.docx")
	runGit("commit", "-m", "v2")
	shaV2 := runGit("rev-parse", "HEAD")

	badRefEnv := callMCPToolFull(t, srv, "get_file_context", map[string]any{
		"path":    "design.docx",
		"outline": true,
		"ref":     shaV2,
	})
	if !badRefEnv.Result.IsError || !strings.Contains(badRefEnv.Result.Content[0].Text, "failed closed") {
		t.Fatalf("expected commit-pinned ref=shaV2 to fail closed for modified docx, got %+v", badRefEnv)
	}
}

func TestRichDocMCPRegisterRepoPropagationAndConflict(t *testing.T) {
	tmp := t.TempDir()
	baseDir := filepath.Join(tmp, "base")
	if err := os.MkdirAll(filepath.Join(baseDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(baseDir, "README.md"), []byte("# Base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	docsDir := filepath.Join(tmp, "docs-corpus")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(docsDir, "notes.html"), []byte("<html><head><title>Notes</title></head><body><h1>Hello</h1><p>richdoc_mcp_reg_token</p></body></html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	regPath := filepath.Join(tmp, "repos.toml")
	disableGH := true
	disableWatch := true
	initReg := config.RegistryConfig{
		SocketPath:     filepath.Join(tmp, "multi.sock"),
		ManagedDataDir: filepath.Join(tmp, "managed-data"),
		ControlDBDir:   filepath.Join(tmp, "control-db"),
		AllowRepoAdmin: true,
		DefaultRepo:    "base",
		Defaults:       config.RepoSettings{DisableGitHub: &disableGH, DisableWatch: &disableWatch},
		Repos:          []config.RepoEntry{{Name: "base", Path: baseDir, DataDir: filepath.Join(tmp, "base-db"), Pinned: true}},
	}
	if err := config.SaveRegistry(regPath, initReg); err != nil {
		t.Fatal(err)
	}
	resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(initReg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, initReg, resolved, sockPath, httpAddr, daemon.Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	srv, err := mcpserver.NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}
	regEnv := callMCPToolFull(t, srv, "register_repo", map[string]any{
		"name":             "docs-corpus",
		"path":             docsDir,
		"source_kind":      "corpus",
		"index_rich_docs":  true,
		"wait_lexical_sec": 15,
	})
	if regEnv.Result.IsError {
		t.Fatalf("register_repo error: %+v", regEnv)
	}
	var regRes daemon.RegisterRepoResult
	if err := json.Unmarshal([]byte(regEnv.Result.Content[0].Text), &regRes); err != nil {
		t.Fatalf("unmarshal RegisterRepoResult: %v", err)
	}
	if !regRes.IndexRichDocs || !regRes.LexicalReady {
		t.Fatalf("unexpected RegisterRepoResult: %+v", regRes)
	}

	// Re-registering same repo with conflicting index_rich_docs=false must fail cleanly.
	conflictEnv := callMCPToolFull(t, srv, "register_repo", map[string]any{
		"name":            "docs-corpus",
		"path":            docsDir,
		"index_rich_docs": false,
	})
	if !conflictEnv.Result.IsError || !strings.Contains(conflictEnv.Result.Content[0].Text, "index_rich_docs") {
		t.Fatalf("expected index_rich_docs conflict error, got %+v", conflictEnv)
	}
}
