package ingest_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type countingSyncPageOCR struct {
	version string
	fail    atomic.Bool
	calls   atomic.Int64
}

func (c *countingSyncPageOCR) Name() string    { return "counting-ocr" }
func (c *countingSyncPageOCR) Version() string { return c.version }
func (c *countingSyncPageOCR) OCRPage(_ context.Context, _ string, pageNum int) (string, error) {
	c.calls.Add(1)
	if c.fail.Load() {
		return "", fmt.Errorf("%w: simulated transient ocr outage", extract.ErrOCRTransient)
	}
	return fmt.Sprintf("OCR_VERBATIM_FORMULA_PAGE_%d_QUANTUM_9941", pageNum), nil
}

func writeFakeSyncLit(t *testing.T, dir string) string {
	t.Helper()
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "lit 2.21.5 (liteparse)"
  exit 0
fi
if [ "$1" = "is-complex" ]; then
  echo '[{"page_number":1,"text_length":200,"needs_ocr":false,"reasons":[]},{"page_number":2,"text_length":8,"image_coverage":0.95,"needs_ocr":true,"reasons":["scanned"]}]'
  exit 1
fi
if [ "$1" = "parse" ]; then
  echo '{"total_pages":2,"title":"OCR Sync Paper","pages":[{"page":1,"text":"Born digital intro_token_7711."},{"page":2,"text":"Fallback sparse page 2."}]}'
  exit 0
fi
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
    printf '\211PNG\r\n\032\npage_%s' "$p" > "$out/page_${p}.png"
  done
  IFS="$OLDIFS"
  exit 0
fi
exit 2
`
	p := filepath.Join(dir, "fake-lit")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPDFSelectiveOCRUnchangedSyncSkipsAndRetentionGuardPreservesChunks(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()
	toolDir := t.TempDir()
	fakeLit := writeFakeSyncLit(t, toolDir)

	pdfPath := filepath.Join(corpusDir, "paper.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.PDFOCR = "auto"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ext := &extract.LiteParseExtractor{
		BinPath:             fakeLit,
		DisableAutoDownload: true,
		SkipPATH:            true,
	}
	ocr := &countingSyncPageOCR{version: "ocr-v1"}

	// 1. First sync runs selective OCR on page 2 only (1 call) and indexes OCR text.
	s1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{
		PDFExtractor: ext,
		PageOCR:      ocr,
	})
	if err != nil {
		t.Fatalf("SyncRepo 1: %v", err)
	}
	if s1.FilesIndexed != 1 || ocr.calls.Load() != 1 {
		t.Fatalf("sync 1 expected 1 indexed and 1 OCR call, got stats=%+v calls=%d", s1, ocr.calls.Load())
	}

	eng := search.NewEngine(st)
	hits, err := eng.SearchCode(ctx, search.CodeOptions{Query: "QUANTUM_9941", TopK: 5})
	if err != nil || len(hits.Hits) == 0 {
		t.Fatalf("expected OCR text searchable after sync 1, err=%v hits=%+v", err, hits.Hits)
	}

	// 2. Second sync on unchanged OCR-indexed PDF skips OCR completely (0 new calls!).
	s2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{
		PDFExtractor: ext,
		PageOCR:      ocr,
	})
	if err != nil {
		t.Fatalf("SyncRepo 2: %v", err)
	}
	if s2.FilesUnchanged != 1 || s2.FilesIndexed != 0 || ocr.calls.Load() != 1 {
		t.Fatalf("sync 2 expected unchanged skip (0 new OCR calls), got stats=%+v calls=%d", s2, ocr.calls.Load())
	}

	// 3. The PDF changes while OCR is down: its new text is indexed at once, the
	// unread page keeps its own text, and a retry is recorded so that the gap is
	// not taken for finished.
	ocr.fail.Store(true)
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n% modified bytes\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s3, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{
		PDFExtractor: ext,
		PageOCR:      ocr,
	})
	if err != nil || s3.FilesIndexed != 1 || s3.OCRPagesFailed != 1 || s3.FilesDeferred != 0 || s3.NextRetryAt == 0 {
		t.Fatalf("sync 3 = %+v, %v; want the file indexed, one failed page and a retry", s3, err)
	}
	for _, q := range []string{"intro_token_7711", "Fallback sparse page"} {
		if hits, err := eng.SearchCode(ctx, search.CodeOptions{Query: q, TopK: 5}); err != nil || len(hits.Hits) == 0 {
			t.Fatalf("%q not found after a failed page: err=%v hits=%+v", q, err, hits.Hits)
		}
	}

	// 4. In a git repo the state moves on to commit B, because the text of B is
	// what is indexed now. The missing page is recorded with the file.
	gitDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", gitDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, gErr := cmd.CombinedOutput()
		if gErr != nil {
			t.Fatalf("git %v: %v\n%s", args, gErr, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	gitPDF := filepath.Join(gitDir, "tracked.pdf")
	if err := os.WriteFile(gitPDF, []byte("%PDF-1.7\n% commit A\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tracked.pdf")
	runGit("commit", "-m", "commit A")
	commitA := runGit("rev-parse", "HEAD")

	gitCfg, err := config.DefaultConfig(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	gitCfg.DataDir = filepath.Join(t.TempDir(), "git-db")
	gitCfg.DisableGitHub = true
	gitCfg.SetIndexPDFs(true)
	gitCfg.PDFOCR = "auto"

	gitStore, err := store.Open(gitCfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer gitStore.Close()

	ocr.fail.Store(false)
	if _, err := ingest.SyncRepo(ctx, gitStore, ingest.RepoSyncOptions{PDFExtractor: ext, PageOCR: ocr}); err != nil {
		t.Fatalf("git SyncRepo commit A: %v", err)
	}
	ssA, ok, err := gitStore.GetSyncState("repo")
	if err != nil || !ok || ssA.HeadSHA != commitA {
		t.Fatalf("expected sync_state HeadSHA=%s after commit A, got ok=%v ss=%+v err=%v", commitA, ok, ssA, err)
	}

	if err := os.WriteFile(gitPDF, []byte("%PDF-1.7\n% commit B\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tracked.pdf")
	runGit("commit", "-m", "commit B")

	ocr.fail.Store(true)
	commitB := runGit("rev-parse", "HEAD")
	sB, err := ingest.SyncRepo(ctx, gitStore, ingest.RepoSyncOptions{PDFExtractor: ext, PageOCR: ocr})
	if err != nil || sB.OCRPagesFailed != 1 || sB.NextRetryAt == 0 {
		t.Fatalf("commit B with failing OCR = %+v, %v", sB, err)
	}
	ssB, ok, err := gitStore.GetSyncState("repo")
	if err != nil || !ok || ssB.HeadSHA != commitB {
		t.Fatalf("sync_state HeadSHA = %+v, want %s", ssB, commitB)
	}
	if at, err := ingest.NextPDFRetry(gitStore, time.Time{}); err != nil || at != sB.NextRetryAt {
		t.Fatalf("stored retry = %d, %v; want %d", at, err, sB.NextRetryAt)
	}
}

func TestPDFOfflineFallbackPdftotextSkipsUnchangedOnSecondSyncWithAutoOCR(t *testing.T) {
	ctx := context.Background()
	corpusDir := t.TempDir()
	binDir := t.TempDir()
	callsFile := filepath.Join(t.TempDir(), "pdftotext_calls.log")

	// Force LiteParse offline and isolate tools cache & PATH so default extractor
	// falls back to our fake pdftotext regardless of host-installed binaries.
	emptyCache := filepath.Join(t.TempDir(), "empty-tools-cache")
	t.Setenv("TREEDB_LIT_BIN", "")
	t.Setenv("TREEDB_LIT_OFFLINE", "1")
	t.Setenv("TREEDB_TOOLS_CACHE_DIR", emptyCache)
	t.Setenv("TREEDB_LIT_CACHE_DIR", emptyCache)

	fakePDFToText := filepath.Join(binDir, "pdftotext")
	script := fmt.Sprintf("#!/bin/sh\necho call >> %q\nprintf 'Offline fallback digital text token_offline_4412\\f'\n", callsFile)
	if err := os.WriteFile(fakePDFToText, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	pdfPath := filepath.Join(corpusDir, "offline_doc.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-offline")
	cfg.DisableGitHub = true
	// Default pdf_ocr="auto" (empty) with default pdf_extractor="auto".
	cfg.PDFOCR = "auto"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// First sync indexes via offline pdftotext fallback.
	s1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo offline 1: %v", err)
	}
	if s1.FilesIndexed != 1 {
		t.Fatalf("offline sync 1 expected FilesIndexed=1, got %+v", s1)
	}

	// Second sync on unchanged PDF MUST skip extraction (0 new pdftotext calls).
	s2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo offline 2: %v", err)
	}
	if s2.FilesUnchanged != 1 || s2.FilesIndexed != 0 {
		t.Fatalf("offline sync 2 expected unchanged skip, got %+v", s2)
	}
	rawCalls, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatalf("read pdftotext call log: %v", err)
	}
	lines := 0
	for _, b := range rawCalls {
		if b == '\n' {
			lines++
		}
	}
	if lines != 1 {
		t.Fatalf("expected exactly 1 pdftotext invocation across 2 syncs, got %d (%q)", lines, string(rawCalls))
	}
}
