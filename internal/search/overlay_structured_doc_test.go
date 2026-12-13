package search

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestCommitOverlayFirstChangedStructuredDoc(t *testing.T) {
	ov := &commitOverlay{
		MaskedPaths: map[string]struct{}{
			"docs/deleted.docx": {},
			"docs/guide.html":   {},
			"docs/report.docx":  {},
			"pkg/main.go":       {},
		},
		Files: map[string]*overlayFile{
			"docs/deleted.docx": {Status: "deleted"},
		},
	}
	if p, ok := ov.firstChangedStructuredDoc(false); !ok || p != "docs/report.docx" {
		t.Fatalf("firstChangedStructuredDoc(false) = (%q, %v), want (docs/report.docx, true)", p, ok)
	}
	if p, ok := ov.firstChangedStructuredDoc(true); !ok || p != "docs/guide.html" {
		t.Fatalf("firstChangedStructuredDoc(true) = (%q, %v), want (docs/guide.html, true)", p, ok)
	}

	ovHTMLOnly := &commitOverlay{
		MaskedPaths: map[string]struct{}{"docs/guide.html": {}},
	}
	if p, ok := ovHTMLOnly.firstChangedStructuredDoc(false); ok {
		t.Fatalf("firstChangedStructuredDoc(false) on html-only = (%q, %v), want (\"\", false)", p, ok)
	}
	if p, ok := ovHTMLOnly.firstChangedStructuredDoc(true); !ok || p != "docs/guide.html" {
		t.Fatalf("firstChangedStructuredDoc(true) on html-only = (%q, %v), want (docs/guide.html, true)", p, ok)
	}
}

func makeMinimalDOCXForOverlayTest(t *testing.T, author, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	files := map[string]string{
		"docProps/core.xml": `<?xml version="1.0" encoding="UTF-8"?><cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>Overlay Spec</dc:title><dc:creator>` + author + `</dc:creator></cp:coreProperties>`,
		"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + body + `</w:t></w:r></w:p></w:body></w:document>`,
	}
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func runGitOverlayCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestCommitOverlayRichDocMetadataFiltersFailClosed(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGitOverlayCmd(t, repoDir, "init")

	docxPath := filepath.Join(repoDir, "spec.docx")
	if err := os.WriteFile(docxPath, makeMinimalDOCXForOverlayTest(t, "Alice", "Initial specification content."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitOverlayCmd(t, repoDir, "add", ".")
	runGitOverlayCmd(t, repoDir, "commit", "-m", "initial")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.SetIndexRichDocs(true)
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Commit a modified spec.docx without re-indexing.
	if err := os.WriteFile(docxPath, makeMinimalDOCXForOverlayTest(t, "Bob", "Updated specification content."), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitOverlayCmd(t, repoDir, "add", "spec.docx")
	runGitOverlayCmd(t, repoDir, "commit", "-m", "update docx")
	newSHA := runGitOverlayCmd(t, repoDir, "rev-parse", "HEAD")

	eng := NewEngine(st)

	// 1. SearchCode with Author filter fails closed on changed .docx.
	if _, err := eng.SearchCode(ctx, CodeOptions{Query: "specification", Ref: newSHA, Author: "Alice"}); err == nil || !strings.Contains(err.Error(), "spec.docx") {
		t.Fatalf("SearchCode with Author filter expected fail-closed error mentioning spec.docx, got %v", err)
	}
	// 2. Empty-query listCodeFiles with PageMin filter fails closed on changed .docx.
	if _, err := eng.SearchCode(ctx, CodeOptions{Ref: newSHA, PageMin: 1}); err == nil || !strings.Contains(err.Error(), "spec.docx") {
		t.Fatalf("listCodeFiles with PageMin filter expected fail-closed error mentioning spec.docx, got %v", err)
	}
	// 3. SearchUnified with Author filter fails closed on changed .docx.
	if _, err := eng.SearchUnified(ctx, UnifiedOptions{Query: "specification", Ref: newSHA, Author: "Alice", Sources: []string{"code"}}); err == nil || !strings.Contains(err.Error(), "spec.docx") {
		t.Fatalf("SearchUnified with Author filter expected fail-closed error mentioning spec.docx, got %v", err)
	}
}
