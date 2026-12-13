package search_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type scannedAndUnavailableExtractor struct {
	mode string
}

func (e scannedAndUnavailableExtractor) Name() string    { return "test-pdf" }
func (e scannedAndUnavailableExtractor) Version() string { return "test-v1" }
func (e scannedAndUnavailableExtractor) Extract(_ context.Context, pdfPath string, _ extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	switch e.mode {
	case "unavailable":
		return nil, extract.ErrExtractorUnavailable
	case "truncated":
		return &extract.ExtractedDoc{
			PageCount:         5,
			Truncated:         true,
			ExtractorVersion:  "test-v1",
			ExtractionQuality: "truncated_no_text",
			Pages:             []extract.ExtractedPage{{PageNum: 1, Text: ""}},
		}, extract.ErrTruncatedNoText
	default:
		return &extract.ExtractedDoc{
			PageCount:         3,
			ExtractorVersion:  "test-v1",
			ExtractionQuality: "scanned_no_text",
			Pages:             []extract.ExtractedPage{{PageNum: 1, Text: ""}},
		}, extract.ErrScannedNoText
	}
}

func TestPDFUnindexedProvenanceClassification(t *testing.T) {
	corpusDir := t.TempDir()
	// 1. Scanned PDF containing NUL bytes (would look binary if LooksBinary ran).
	scannedPath := filepath.Join(corpusDir, "scanned.pdf")
	if err := os.WriteFile(scannedPath, append([]byte("%PDF-1.7\n"), 0x00, 0x00, '%', '%', 'E', 'O', 'F'), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2. Oversized PDF exceeding MaxDocBytes (but small enough for a fast test).
	bigPath := filepath.Join(corpusDir, "huge.pdf")
	if err := os.WriteFile(bigPath, append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("A"), 2048)...), 0o644); err != nil {
		t.Fatal(err)
	}
	// 3. Eligible PDF larger than MaxFileBytes (512B) but within MaxDocBytes (1024B).
	midPath := filepath.Join(corpusDir, "mid.pdf")
	if err := os.WriteFile(midPath, append([]byte("%PDF-1.7\n\x00"), bytes.Repeat([]byte("B"), 700)...), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db-pdf-prov")
	cfg.DisableGitHub = true
	cfg.MaxFileBytes = 512
	cfg.MaxDocBytes = 1024

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Sync scanned.pdf with scanned extractor, leave mid.pdf unindexed by syncing only scanned.pdf.
	if _, err := ingest.SyncRepoPaths(context.Background(), st, []string{"scanned.pdf"}, ingest.RepoSyncOptions{
		PDFExtractor: scannedAndUnavailableExtractor{mode: "scanned"},
	}); err != nil {
		t.Fatalf("SyncRepoPaths scanned: %v", err)
	}

	eng := search.NewEngine(st)

	// scanned.pdf -> scanned_no_text (NOT empty_or_binary!)
	respScanned, err := eng.GetFileContextDetailed("scanned.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed scanned: %v", err)
	}
	if respScanned.Status != "excluded" || respScanned.SkipReason != "scanned_no_text" {
		t.Fatalf("scanned.pdf provenance = (%q, %q), want (excluded, scanned_no_text)", respScanned.Status, respScanned.SkipReason)
	}

	// huge.pdf -> too_large (respects MaxDocBytes=1024)
	respBig, err := eng.GetFileContextDetailed("huge.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed huge: %v", err)
	}
	if respBig.Status != "excluded" || respBig.SkipReason != "too_large" {
		t.Fatalf("huge.pdf provenance = (%q, %q), want (excluded, too_large)", respBig.Status, respBig.SkipReason)
	}

	// mid.pdf (> MaxFileBytes=512, <= MaxDocBytes=1024, contains NUL bytes) -> not_indexed_yet (NOT too_large and NOT empty_or_binary!)
	respMid, err := eng.GetFileContextDetailed("mid.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed mid: %v", err)
	}
	if respMid.Status != "unindexed" || respMid.SkipReason != "not_indexed_yet" {
		t.Fatalf("mid.pdf provenance = (%q, %q), want (unindexed, not_indexed_yet)", respMid.Status, respMid.SkipReason)
	}

	// Sync mid.pdf with unavailable extractor -> extractor_unavailable
	if _, err := ingest.SyncRepoPaths(context.Background(), st, []string{"mid.pdf"}, ingest.RepoSyncOptions{
		PDFExtractor: scannedAndUnavailableExtractor{mode: "unavailable"},
	}); err != nil {
		t.Fatalf("SyncRepoPaths unavailable: %v", err)
	}
	respUnavail, err := eng.GetFileContextDetailed("mid.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed unavailable: %v", err)
	}
	if respUnavail.Status != "excluded" || respUnavail.SkipReason != "extractor_unavailable" {
		t.Fatalf("mid.pdf unavailable provenance = (%q, %q), want (excluded, extractor_unavailable)", respUnavail.Status, respUnavail.SkipReason)
	}

	// Sync mid.pdf with truncated_no_text -> truncated_no_text
	if _, err := ingest.SyncRepoPaths(context.Background(), st, []string{"mid.pdf"}, ingest.RepoSyncOptions{
		PDFExtractor: scannedAndUnavailableExtractor{mode: "truncated"},
	}); err != nil {
		t.Fatalf("SyncRepoPaths truncated: %v", err)
	}
	respTrunc, err := eng.GetFileContextDetailed("mid.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed truncated: %v", err)
	}
	if respTrunc.Status != "excluded" || respTrunc.SkipReason != "truncated_no_text" {
		t.Fatalf("mid.pdf truncated provenance = (%q, %q), want (excluded, truncated_no_text)", respTrunc.Status, respTrunc.SkipReason)
	}

	// Modify scanned.pdf on disk without re-syncing -> must NOT return stale scanned_no_text!
	if err := os.WriteFile(scannedPath, []byte("%PDF-1.7\nreplaced-with-searchable-text\n%%EOF"), 0o644); err != nil {
		t.Fatal(err)
	}
	respModified, err := eng.GetFileContextDetailed("scanned.pdf", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextDetailed modified scanned.pdf: %v", err)
	}
	if respModified.Status != "unindexed" || respModified.SkipReason != "not_indexed_yet" {
		t.Fatalf("modified scanned.pdf provenance = (%q, %q), want (unindexed, not_indexed_yet)", respModified.Status, respModified.SkipReason)
	}
}
