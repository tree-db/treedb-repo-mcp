package memory_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type corpusMockPDFExtractor struct{}

func (corpusMockPDFExtractor) Name() string    { return "mock-corpus-pdf" }
func (corpusMockPDFExtractor) Version() string { return "mock-corpus-pdf-v1" }
func (corpusMockPDFExtractor) Extract(_ context.Context, pdfPath string, _ extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	raw, err := os.ReadFile(pdfPath)
	if err != nil {
		return nil, err
	}
	return &extract.ExtractedDoc{
		Title:            filepath.Base(pdfPath),
		PageCount:        12,
		ExtractorVersion: "mock-corpus-pdf-v1",
		Pages: []extract.ExtractedPage{
			{PageNum: 1, Text: "Abstract: " + string(raw)},
			{PageNum: 4, Text: "Scaled dot-product attention equation on page 4."},
			{PageNum: 12, Text: "Appendix ablation results on page 12."},
		},
	}, nil
}

func TestSplitPathPageAnchor(t *testing.T) {
	cases := []struct {
		in         string
		wantBase   string
		wantAnchor string
	}{
		{"papers/attention.pdf#p4", "papers/attention.pdf", "#p4"},
		{"papers/attention.pdf#P4", "papers/attention.pdf", "#p4"},
		{"papers/SPEC.PDF#p4", "papers/SPEC.PDF", "#p4"},
		{"papers/attention.pdf#page=12", "papers/attention.pdf", "#page=12"},
		{"papers/attention.pdf#PAGE=12", "papers/attention.pdf", "#page=12"},
		{"papers/attention.pdf", "papers/attention.pdf", ""},
		{"papers/attention.pdf#p0", "papers/attention.pdf#p0", ""},
		{"papers/attention.pdf#page=0", "papers/attention.pdf#page=0", ""},
		{"papers/attention.pdf#section-intro", "papers/attention.pdf#section-intro", ""},
		{"docs/note#1.md", "docs/note#1.md", ""},
		{"docs/revision#p3", "docs/revision#p3", ""},
		{"notes/issue#page=2", "notes/issue#page=2", ""},
	}
	for _, tc := range cases {
		gotBase, gotAnchor := memory.SplitPathPageAnchor(tc.in)
		if gotBase != tc.wantBase || gotAnchor != tc.wantAnchor {
			t.Fatalf("SplitPathPageAnchor(%q) = (%q, %q), want (%q, %q)", tc.in, gotBase, gotAnchor, tc.wantBase, tc.wantAnchor)
		}
	}
}

func TestNonGitCorpusDocHashDriftAndPageAnchors(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	corpusDir := filepath.Join(tmp, "corpus")
	papersDir := filepath.Join(corpusDir, "papers")
	if err := os.MkdirAll(papersDir, 0o755); err != nil {
		t.Fatal(err)
	}

	pdfRel := "papers/attention.pdf"
	pdfFull := filepath.Join(corpusDir, pdfRel)
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\nAttention v1 body\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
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

	// Sync initial corpus so repo_files_meta has papers/attention.pdf SHA-256.
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: corpusMockPDFExtractor{}}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	svc := memory.NewService(st)

	// 1. Retain memory with #p4 page anchor and verify linked_file_hashes captured cleanly.
	mem1, err := svc.Retain(ctx, memory.RetainInput{
		Kind:        "fact",
		Title:       "Attention scaling factor",
		Body:        "Scaled dot-product attention divides by sqrt(d_k) on page 4.",
		LinkedPaths: []string{"./papers/attention.pdf#p4", "papers/attention.pdf#PAGE=12"},
	})
	if err != nil {
		t.Fatalf("Retain anchored PDF memory: %v", err)
	}
	if len(mem1.LinkedPaths) != 2 || mem1.LinkedPaths[0] != "papers/attention.pdf#p4" || mem1.LinkedPaths[1] != "papers/attention.pdf#page=12" {
		t.Fatalf("unexpected normalized anchored linked_paths: %+v", mem1.LinkedPaths)
	}
	wantSHA := mem1.LinkedFileHashes[pdfRel]
	if len(wantSHA) != 64 {
		t.Fatalf("expected 64-char SHA-256 stored in linked_file_hashes[%q], got %+v", pdfRel, mem1.LinkedFileHashes)
	}

	// Verify handoff also captures linked_file_hashes.
	h1, err := svc.Handoff(ctx, memory.HandoffInput{
		Branch:      "research",
		Summary:     "Reviewed attention.pdf page 4 equations.",
		LinkedPaths: []string{"papers/attention.pdf#p4"},
	})
	if err != nil {
		t.Fatalf("Handoff anchored PDF: %v", err)
	}
	if h1.LinkedFileHashes[pdfRel] != wantSHA {
		t.Fatalf("handoff linked_file_hashes mismatch: got %+v want %q", h1.LinkedFileHashes, wantSHA)
	}

	// Verify omitempty: a memory with no linked files incurs 0 bytes for linked_file_hashes.
	plainMem, err := svc.Retain(ctx, memory.RetainInput{
		Kind: "fact",
		Body: "General note without file links.",
	})
	if err != nil {
		t.Fatal(err)
	}
	rawPlain, err := doccodec.GetJSON(st.AgentMemories, []byte(plainMem.ID))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawPlain), "linked_file_hashes") {
		t.Fatalf("expected linked_file_hashes omitted when empty, got: %s", string(rawPlain))
	}

	// 2. Clean recall (both bare path and anchored path lookups match) with NO drift warning.
	for _, lookup := range []string{"papers/attention.pdf", "papers/attention.pdf#p4", "papers/attention.pdf#page=12"} {
		rec, err := svc.Recall(ctx, memory.RecallOptions{LinkedPath: lookup})
		if err != nil {
			t.Fatalf("Recall(LinkedPath=%q): %v", lookup, err)
		}
		foundMem1 := false
		for _, mv := range rec.Memories {
			if mv.ID == mem1.ID {
				foundMem1 = true
				if mv.StaleCodeWarning {
					t.Fatalf("expected clean recall before modification, got drift: %+v", mv)
				}
			}
		}
		if !foundMem1 {
			t.Fatalf("Recall(LinkedPath=%q) missed mem1; got %+v", lookup, rec.Memories)
		}
	}

	// 3. Modify papers/attention.pdf and resync -> recall & pack MUST emit stale_code_warning + [STALE_DOC_DRIFT].
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\nAttention v2 revised equations\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: corpusMockPDFExtractor{}}); err != nil {
		t.Fatalf("SyncRepo after PDF modify: %v", err)
	}

	recMod, err := svc.Recall(ctx, memory.RecallOptions{Query: "sqrt d_k attention"})
	if err != nil {
		t.Fatalf("Recall after modify: %v", err)
	}
	if len(recMod.Memories) == 0 || !recMod.Memories[0].StaleCodeWarning || !strings.Contains(recMod.Memories[0].StaleCodeReason, "[STALE_DOC_DRIFT]") {
		t.Fatalf("expected stale_code_warning=true and [STALE_DOC_DRIFT] after modify, got %+v", recMod.Memories)
	}
	if len(recMod.Memories[0].ChangedPaths) != 1 || recMod.Memories[0].ChangedPaths[0] != pdfRel {
		t.Fatalf("expected ChangedPaths=[%s], got %+v", pdfRel, recMod.Memories[0].ChangedPaths)
	}

	packMod, err := svc.Pack(ctx, memory.PackOptions{Query: "sqrt d_k attention", Branch: "research"})
	if err != nil {
		t.Fatalf("Pack after modify: %v", err)
	}
	if len(packMod.DriftWarnings) == 0 || !strings.Contains(strings.Join(packMod.DriftWarnings, "\n"), "[STALE_DOC_DRIFT]") {
		t.Fatalf("expected [STALE_DOC_DRIFT] in pack.DriftWarnings after modify, got %+v", packMod.DriftWarnings)
	}
	if !strings.Contains(packMod.PackedMarkdown, "[STALE_DOC_DRIFT]") {
		t.Fatalf("expected [STALE_DOC_DRIFT] in pack.PackedMarkdown after modify, got:\n%s", packMod.PackedMarkdown)
	}

	// 4. Delete papers/attention.pdf and resync -> recall & pack MUST ALSO trigger [STALE_DOC_DRIFT].
	if err := os.Remove(pdfFull); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: corpusMockPDFExtractor{}}); err != nil {
		t.Fatalf("SyncRepo after PDF delete: %v", err)
	}

	recDel, err := svc.Recall(ctx, memory.RecallOptions{Query: "sqrt d_k attention"})
	if err != nil {
		t.Fatalf("Recall after delete: %v", err)
	}
	if len(recDel.Memories) == 0 || !recDel.Memories[0].StaleCodeWarning || !strings.Contains(recDel.Memories[0].StaleCodeReason, "[STALE_DOC_DRIFT]") {
		t.Fatalf("expected stale_code_warning=true and [STALE_DOC_DRIFT] after delete, got %+v", recDel.Memories)
	}

	packDel, err := svc.Pack(ctx, memory.PackOptions{Query: "sqrt d_k attention", Branch: "research"})
	if err != nil {
		t.Fatalf("Pack after delete: %v", err)
	}
	if len(packDel.DriftWarnings) == 0 || !strings.Contains(packDel.PackedMarkdown, "[STALE_DOC_DRIFT]") {
		t.Fatalf("expected [STALE_DOC_DRIFT] in Pack after delete, got warnings=%+v md=\n%s", packDel.DriftWarnings, packDel.PackedMarkdown)
	}
}

func TestUntrackedPDFDocDriftInGitRepo(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "papers"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "main.go")
	runGit(t, repoDir, "commit", "-m", "initial")

	// Add an untracked PDF file (not committed to git).
	pdfRel := "papers/untracked.pdf"
	pdfFull := filepath.Join(repoDir, pdfRel)
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\nUntracked spec v1\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: corpusMockPDFExtractor{}}); err != nil {
		t.Fatalf("SyncRepo initial: %v", err)
	}

	svc := memory.NewService(st)
	if _, err := svc.Retain(ctx, memory.RetainInput{
		Kind:        "fact",
		Title:       "Untracked PDF spec",
		Body:        "Protocol constraint documented in untracked PDF page 4.",
		LinkedPaths: []string{"papers/untracked.pdf#p4"},
	}); err != nil {
		t.Fatalf("Retain untracked PDF memory: %v", err)
	}

	// Modify untracked PDF and resync (git HEAD does not move!).
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\nUntracked spec v2 changed\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: corpusMockPDFExtractor{}}); err != nil {
		t.Fatalf("SyncRepo after untracked PDF edit: %v", err)
	}

	rec, err := svc.Recall(ctx, memory.RecallOptions{Query: "Protocol constraint untracked PDF"})
	if err != nil {
		t.Fatalf("Recall untracked PDF: %v", err)
	}
	if len(rec.Memories) == 0 || !rec.Memories[0].StaleCodeWarning || !strings.Contains(rec.Memories[0].StaleCodeReason, "[STALE_DOC_DRIFT]") {
		t.Fatalf("expected [STALE_DOC_DRIFT] for modified untracked PDF in git repo, got %+v", rec.Memories)
	}

	// Mixed memory linked to BOTH git-tracked main.go and untracked PDF:
	// when BOTH main.go (git commit) and untracked PDF (SHA-256) drift, BOTH
	// paths and [STALE_DOC_DRIFT] are merged cleanly!
	mixedMem, err := svc.Retain(ctx, memory.RetainInput{
		Kind:        "fact",
		Title:       "Mixed code and PDF constraint",
		Body:        "Mixed constraint referencing main.go and untracked PDF page 4.",
		LinkedPaths: []string{"main.go", "papers/untracked.pdf#p4"},
		DedupeMode:  "off",
	})
	if err != nil {
		t.Fatalf("Retain mixed memory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", "main.go")
	runGit(t, repoDir, "commit", "-m", "update main.go")
	if err := os.WriteFile(pdfFull, []byte("%PDF-1.7\nUntracked spec v3 changed again\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: corpusMockPDFExtractor{}}); err != nil {
		t.Fatalf("SyncRepo mixed drift: %v", err)
	}
	recMixed, err := svc.Recall(ctx, memory.RecallOptions{Query: "Mixed constraint referencing main.go"})
	if err != nil {
		t.Fatalf("Recall mixed: %v", err)
	}
	var gotMixed *memory.MemoryView
	for i := range recMixed.Memories {
		if recMixed.Memories[i].ID == mixedMem.ID {
			gotMixed = &recMixed.Memories[i]
			break
		}
	}
	if gotMixed == nil || !gotMixed.StaleCodeWarning ||
		!strings.Contains(gotMixed.StaleCodeReason, "[STALE_DOC_DRIFT]") ||
		len(gotMixed.ChangedPaths) != 2 {
		t.Fatalf("expected merged git + [STALE_DOC_DRIFT] with 2 changed paths for %s, got %+v", mixedMem.ID, recMixed.Memories)
	}
}

func TestBarePathLexicalRecallNotTruncatedByHigherScoringMemories(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	corpusDir := filepath.Join(tmp, "corpus")
	if err := os.MkdirAll(filepath.Join(corpusDir, "papers"), 0o755); err != nil {
		t.Fatal(err)
	}
	pdfRel := "papers/attention.pdf"
	if err := os.WriteFile(filepath.Join(corpusDir, pdfRel), []byte("%PDF-1.7\nAttention\n%%EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(corpusDir)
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

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{PDFExtractor: corpusMockPDFExtractor{}}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	svc := memory.NewService(st)

	// Insert 65 unrelated memories packed with repeated query tokens so they score
	// higher lexically and would crowd out topK*3 (=48) if scalar path filtering
	// were not applied BEFORE SearchHybrid top-K truncation.
	for i := 0; i < 65; i++ {
		if _, err := svc.Retain(ctx, memory.RetainInput{
			Kind:       "fact",
			Title:      "transformer attention scaling transformer attention scaling",
			Body:       "transformer attention scaling transformer attention scaling unrelated note " + strings.Repeat("scaling ", i%5+1),
			DedupeMode: "off",
		}); err != nil {
			t.Fatalf("Retain unrelated %d: %v", i, err)
		}
	}

	// Retain 1 anchored memory with a single occurrence of the query terms and an
	// explicit caller-provided LinkedFileHashes override to verify precedence.
	customHash := strings.Repeat("a", 64)
	target, err := svc.Retain(ctx, memory.RetainInput{
		Kind:             "fact",
		Title:            "Page 4 note",
		Body:             "Concise note mentioning transformer attention scaling.",
		LinkedPaths:      []string{"papers/attention.pdf#p4"},
		LinkedFileHashes: map[string]string{"papers/attention.pdf": customHash},
		DedupeMode:       "off",
	})
	if err != nil {
		t.Fatalf("Retain target anchored memory: %v", err)
	}
	if target.LinkedFileHashes[pdfRel] != customHash {
		t.Fatalf("expected caller-supplied LinkedFileHashes to take precedence, got %+v", target.LinkedFileHashes)
	}
	if len(target.LinkedPaths) != 1 || target.LinkedPaths[0] != "papers/attention.pdf#p4" {
		t.Fatalf("expected displayed LinkedPaths to preserve exact anchored path, got %+v", target.LinkedPaths)
	}

	// Bare-path lexical recall MUST find target despite 65 higher-scoring unrelated memories!
	rec, err := svc.Recall(ctx, memory.RecallOptions{
		Query:      "transformer attention scaling",
		LinkedPath: "papers/attention.pdf",
		TopK:       5,
	})
	if err != nil {
		t.Fatalf("Recall bare linked_path lexical: %v", err)
	}
	if len(rec.Memories) != 1 || rec.Memories[0].ID != target.ID {
		t.Fatalf("expected target memory %s via bare linked_path scalar filter, got %+v", target.ID, rec.Memories)
	}
}
