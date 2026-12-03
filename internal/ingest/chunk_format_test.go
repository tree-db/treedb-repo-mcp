package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestNearestMarkdownHeadingNoOverCapture(t *testing.T) {
	chunkText := strings.Join([]string{
		"Intro paragraph line 1.",
		"Continuation line 2.",
		"Line 3 before heading.",
		"## Target Section",
		"Body paragraph line 5 that must never appear in heading.",
		"Body paragraph line 6.",
		"Body paragraph line 7.",
	}, "\n")

	got := nearestMarkdownHeading("markdown", chunkText, 0, chunkText)
	if strings.Contains(got, "\n") {
		t.Fatalf("nearestMarkdownHeading over-captured multiple lines: %q", got)
	}
	if got != "Target Section" {
		t.Fatalf("nearestMarkdownHeading = %q, want %q", got, "Target Section")
	}

	// Line 5 (index 4) heading must NOT be picked up from chunkText[0..3].
	line5Doc := strings.Join([]string{
		"Line 1",
		"Line 2",
		"Line 3",
		"Line 4",
		"## Line 5 Heading Should Be Ignored",
		"Line 6",
	}, "\n")
	if got5 := nearestMarkdownHeading("markdown", line5Doc, 0, line5Doc); got5 != "" {
		t.Fatalf("expected empty heading when first ATX heading is on line 5, got %q", got5)
	}
}

func TestMarkdownBreadcrumbAndFenceGuard(t *testing.T) {
	// 1. Hierarchical breadcrumb (H1 > H2 > H3) + fenced code # comments ignored + invalid ATX ignored.
	doc := strings.Join([]string{
		"# Quantum Foundations",
		"",
		"## Bell Inequalities",
		"",
		"```python",
		"# not a markdown heading inside fence",
		"def check():",
		"    return 2.0",
		"```",
		"",
		"#nospace_invalid",
		"####### seven_hashes_invalid",
		"    # four_space_indented_code",
		"",
		"### CHSH Bound",
		"",
		"Body text in CHSH section.",
	}, "\n")

	bodyOff := strings.Index(doc, "Body text in CHSH section.")
	if bodyOff < 0 {
		t.Fatal("missing target body")
	}
	got := nearestMarkdownHeading("markdown", doc, bodyOff, doc[bodyOff:])
	want := "Quantum Foundations > Bell Inequalities > CHSH Bound"
	if got != want {
		t.Fatalf("breadcrumb = %q, want %q", got, want)
	}

	// 2. Breadcrumb length capped at <= 240 runes.
	longH1 := "# " + strings.Repeat("Alpha", 25)
	longH2 := "## " + strings.Repeat("Beta", 25)
	longH3 := "### " + strings.Repeat("Gamma", 25)
	longDoc := longH1 + "\n\n" + longH2 + "\n\n" + longH3 + "\n\nLeaf body paragraph.\n"
	leafOff := strings.Index(longDoc, "Leaf body paragraph.")
	gotLong := nearestMarkdownHeading("markdown", longDoc, leafOff, longDoc[leafOff:])
	if n := utf8.RuneCountInString(gotLong); n == 0 || n > 240 {
		t.Fatalf("expected capped breadcrumb in (0, 240] runes, got %d runes: %q", n, gotLong)
	}
	if !strings.Contains(gotLong, "Gamma") {
		t.Fatalf("expected deepest heading preserved when capping breadcrumb, got %q", gotLong)
	}

	// 3. Fence guard keeps fenced code block intact when it fits within ChunkSizeRunes.
	cfg := config.Config{ChunkSizeRunes: 160, ChunkOverlapRunes: 20}
	mdCfg := chunkConfigForLang(cfg, "markdown")
	if mdCfg.SeparatorPlacement != chunking.SeparatorPlacementStart || !mdCfg.SnapOverlapToBoundary {
		t.Fatalf("expected SeparatorPlacementStart + SnapOverlapToBoundary, got %+v", mdCfg)
	}

	proseA := strings.Repeat("word ", 22) + "\n" // ~111 runes
	codeBlock := "```python\ndef verify(x):\n    return x * x + 1\n```\n"
	proseB := strings.Repeat("tail ", 24) + "\n"
	fencedDoc := proseA + codeBlock + proseB

	chunks, err := splitFormattedChunks("doc.md", fencedDoc, "markdown", mdCfg)
	if err != nil {
		t.Fatalf("splitFormattedChunks: %v", err)
	}
	assertChunksValid(t, fencedDoc, chunks, mdCfg.Size)
	foundIntactCode := false
	for _, ch := range chunks {
		if strings.Contains(ch.Text, codeBlock) {
			foundIntactCode = true
		}
		if strings.Count(ch.Text, "```")%2 != 0 {
			t.Fatalf("fence guard split fenced code block across chunks:\nchunk %d: %q", ch.Ordinal, ch.Text)
		}
	}
	if !foundIntactCode {
		t.Fatalf("expected complete fenced code block in a single chunk, got chunks: %+v", chunks)
	}

	// 4. Display-math $$...$$ boundary guard in LaTeX and Markdown.
	texCfg := chunkConfigForLang(cfg, "latex")
	mathBlock := "$$\nS = E(a,b) + E(a,b') + E(a',b) - E(a',b') \\le 2\n$$\n"
	texDoc := strings.Repeat("lemma ", 19) + "\n" + mathBlock + strings.Repeat("proof ", 20) + "\n"
	texChunks, err := splitFormattedChunks("paper.tex", texDoc, "latex", texCfg)
	if err != nil {
		t.Fatalf("splitFormattedChunks(latex): %v", err)
	}
	assertChunksValid(t, texDoc, texChunks, texCfg.Size)
	foundIntactMath := false
	for _, ch := range texChunks {
		if strings.Contains(ch.Text, mathBlock) {
			foundIntactMath = true
		}
		if strings.Count(ch.Text, "$$")%2 != 0 {
			t.Fatalf("display-math guard split $$...$$ block:\nchunk %d: %q", ch.Ordinal, ch.Text)
		}
	}
	if !foundIntactMath {
		t.Fatalf("expected complete $$...$$ math block in a single chunk")
	}

	// 5. Oversized fenced block (> ChunkSizeRunes) falls back cleanly to SplitChunks.
	hugeFence := "```go\n" + strings.Repeat("x := x + 1\n", 30) + "```\n"
	hugeDoc := "Lead prose.\n\n" + hugeFence + "\nTrailing prose.\n"
	hugeChunks, err := splitFormattedChunks("huge.md", hugeDoc, "markdown", mdCfg)
	if err != nil {
		t.Fatalf("splitFormattedChunks(oversized fence): %v", err)
	}
	assertChunksValid(t, hugeDoc, hugeChunks, mdCfg.Size)

	// 6. Format-aware separator preset selection for code vs markdown vs latex.
	goCfg := chunkConfigForLang(cfg, "go")
	if len(goCfg.Separators) == 0 || goCfg.Separators[0] != "\nfunc " {
		t.Fatalf("expected CodeSeparators for go, got %v", goCfg.Separators)
	}
	if len(texCfg.Separators) == 0 || texCfg.Separators[0] != "\n\\section" {
		t.Fatalf("expected LaTeXSeparators for latex, got %v", texCfg.Separators)
	}
}

func assertChunksValid(t *testing.T, text string, chunks []chunking.Chunk, maxSize int) {
	t.Helper()
	if len(chunks) == 0 {
		t.Fatalf("expected non-empty chunks")
	}
	totalRunes := utf8.RuneCountInString(text)
	if chunks[0].StartOffset != 0 {
		t.Fatalf("first chunk StartOffset=%d, want 0", chunks[0].StartOffset)
	}
	if chunks[len(chunks)-1].EndOffset != totalRunes {
		t.Fatalf("last chunk EndOffset=%d, want %d", chunks[len(chunks)-1].EndOffset, totalRunes)
	}
	for i, ch := range chunks {
		if ch.Ordinal != i {
			t.Fatalf("chunk %d ordinal=%d", i, ch.Ordinal)
		}
		n := utf8.RuneCountInString(ch.Text)
		if n == 0 || n > maxSize {
			t.Fatalf("chunk %d length=%d outside (0, %d]", i, n, maxSize)
		}
		if ch.EndOffset-ch.StartOffset != n {
			t.Fatalf("chunk %d offset span %d != rune count %d", i, ch.EndOffset-ch.StartOffset, n)
		}
		if i > 0 {
			if ch.StartOffset > chunks[i-1].EndOffset {
				t.Fatalf("gap between chunk %d (end=%d) and chunk %d (start=%d)", i-1, chunks[i-1].EndOffset, i, ch.StartOffset)
			}
			if ch.StartOffset <= chunks[i-1].StartOffset {
				t.Fatalf("non-increasing start offset at chunk %d: %d <= %d", i, ch.StartOffset, chunks[i-1].StartOffset)
			}
		}
	}
}

func TestGitHubUsesConfiguredChunkSize(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-gh-chunk")
	cfg.GitHubRepo = "snissn/test-chunk"
	cfg.DisableGitHub = false
	cfg.ChunkSizeRunes = 300
	cfg.ChunkOverlapRunes = 30

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	longBody := strings.Repeat("Paragraph sentence describing experimental dispersion measurements.\n\n", 18) // ~1200 runes
	longComment := strings.Repeat("Review note checking boundary normalization and reproducibility.\n\n", 16)
	item := GitHubItem{
		Kind:      "pr",
		Number:    17,
		Title:     "Boundary chunking for GitHub",
		Body:      longBody,
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/snissn/test-chunk/pull/17",
		Labels:    []string{"retrieval", "chunking"},
		CreatedAt: time.Now().UTC().Add(-time.Hour),
		UpdatedAt: time.Now().UTC(),
		Comments: []GitHubComment{{
			ID:          "RC_17",
			CommentKind: "review_comment",
			Author:      "bob",
			Body:        longComment,
			ReviewPath:  "internal/ingest/github_index.go",
			ReviewLine:  42,
			URL:         "https://github.com/snissn/test-chunk/pull/17#discussion_r17",
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		}},
	}

	if err := AppendGitHubCache(cfg.GitHubCacheDir(), []GitHubItem{item}); err != nil {
		t.Fatalf("AppendGitHubCache: %v", err)
	}
	if _, err := SyncGitHub(ctx, st, nil, true); err != nil {
		t.Fatalf("SyncGitHub fromCacheOnly: %v", err)
	}

	itemIDs, err := doccodec.ChunkChildren(st.GHItems, []byte("pr:17"))
	if err != nil {
		t.Fatalf("ChunkChildren(pr:17): %v", err)
	}
	if len(itemIDs) < 4 {
		t.Fatalf("expected >=4 chunks for ~1200-rune PR body with ChunkSizeRunes=300, got %d", len(itemIDs))
	}
	for _, id := range itemIDs {
		raw, err := doccodec.GetJSON(st.GHItems, id)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Body string `json:"body"`
			Meta struct {
				ChunkConfigFingerprint string `json:"chunk_config_fingerprint"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		if n := utf8.RuneCountInString(doc.Body); n > 300 {
			t.Fatalf("gh_item chunk %s has %d runes > 300", string(id), n)
		}
		if doc.Meta.ChunkConfigFingerprint != cfg.ChunkConfigFingerprint() {
			t.Fatalf("gh_item chunk_config_fingerprint=%q, want %q", doc.Meta.ChunkConfigFingerprint, cfg.ChunkConfigFingerprint())
		}
	}

	cmIDs, err := doccodec.ChunkChildren(st.GHComments, []byte("comment:pr:17:RC_17"))
	if err != nil {
		t.Fatalf("ChunkChildren(comment): %v", err)
	}
	if len(cmIDs) < 3 {
		t.Fatalf("expected >=3 chunks for ~1000-rune comment with ChunkSizeRunes=300, got %d", len(cmIDs))
	}

	ghState, ok, err := st.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState(github): ok=%v err=%v", ok, err)
	}
	if ghState.ChunkConfigFingerprint != cfg.ChunkConfigFingerprint() {
		t.Fatalf("github sync state ChunkConfigFingerprint=%q, want %q", ghState.ChunkConfigFingerprint, cfg.ChunkConfigFingerprint())
	}
}

func TestEnrichedSanitizedEmbedTextAndOversizedTelemetry(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var embeddedInputs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		embeddedInputs = append(embeddedInputs, req.Input...)
		mu.Unlock()
		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 0, 0, 0}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	repoDir := t.TempDir()
	// MaxContextTokens=200 => safe budget = 200*2.5 - 256 = 244 runes for chunk size,
	// while total text budget (HeaderReserveRunes=0) is 500 runes.
	// Use a 240-rune chunk plus long path+heading+title (~340 runes) so the prepared
	// embed text exceeds 500 runes and triggers OversizedEmbedTexts telemetry without
	// mutating chunk boundaries!
	longDir := filepath.Join(
		"research-archive-directory-alpha",
		"subproject-quantum-dispersion-beta",
		"experimental-verification-gamma",
		"supplementary-appendices-delta",
		"numerical-tables-epsilon",
		"long-path-segment-zeta",
		"final-manuscript-eta",
	)
	relFile := filepath.ToSlash(filepath.Join(longDir, "paper.md"))
	fullFile := filepath.Join(repoDir, relFile)
	if err := os.MkdirAll(filepath.Dir(fullFile), 0o755); err != nil {
		t.Fatal(err)
	}
	mdBody := "# Quantum Carrier Paper\n\n## Derivation Section\n\n### Exact Bound\n\n" +
		strings.Repeat("dispersion ", 20) + "\n"
	if err := os.WriteFile(fullFile, []byte(mdBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-enriched-embed")
	cfg.GitHubRepo = "snissn/test-enrich"
	cfg.DisableGitHub = false
	cfg.ChunkSizeRunes = 240
	cfg.ChunkOverlapRunes = 24
	cfg.Embedding = config.EmbeddingConfig{
		Provider:         "openai_compat",
		Dimensions:       4,
		BaseURL:          srv.URL,
		Model:            "test-4d",
		Normalize:        true,
		MaxContextTokens: 200,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	var logs []string
	rStats, err := SyncRepo(ctx, st, RepoSyncOptions{
		Logf: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if rStats.OversizedEmbedTexts == 0 {
		t.Fatalf("expected OversizedEmbedTexts > 0 for chunk with long header, got %+v", rStats)
	}
	foundWarn := false
	for _, l := range logs {
		if strings.Contains(l, "exceeded embedder context window") {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("expected bounded warning log for oversized embed texts, got logs: %v", logs)
	}

	// Verify repo embedded text includes title + path + heading breadcrumb + body.
	mu.Lock()
	repoInputs := append([]string(nil), embeddedInputs...)
	embeddedInputs = nil
	mu.Unlock()
	if len(repoInputs) == 0 {
		t.Fatalf("expected captured repo embedded inputs")
	}
	foundRepoHeader := false
	for _, s := range repoInputs {
		if strings.Contains(s, "Quantum Carrier Paper\n"+relFile+"\nQuantum Carrier Paper > Derivation Section > Exact Bound\n\n") {
			foundRepoHeader = true
			break
		}
	}
	if !foundRepoHeader {
		t.Fatalf("expected enriched repo embed text with title+path+breadcrumb, got: %q", repoInputs)
	}

	// When heading matches title exactly (e.g. single-H1 markdown doc), formatRepoEmbedText
	// omits the duplicate heading line while preserving title, path, and body.
	dedup := string(formatRepoEmbedText("Exact Title", "docs/a.md", "Exact Title", "# Exact Title\n\nBody text"))
	if strings.Count(dedup, "Exact Title") != 2 { // once in header, once in body; NOT duplicated as heading
		t.Fatalf("expected formatRepoEmbedText to omit duplicate heading matching title, got: %q", dedup)
	}

	// Index GitHub PR + review comment and verify enriched embed formats.
	item := GitHubItem{
		Kind:      "pr",
		Number:    99,
		Title:     "Add weighted RRF fusion",
		Body:      "Improves symbol ranking across physics scripts.",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"Search", "Eval"},
		URL:       "https://github.com/snissn/test-enrich/pull/99",
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
		Comments: []GitHubComment{{
			ID:          "RC_99",
			CommentKind: "review_comment",
			Author:      "bob",
			Body:        "Check boundary guard on fenced blocks.",
			ReviewPath:  "internal/ingest/chunk_format.go",
			ReviewLine:  88,
			URL:         "https://github.com/snissn/test-enrich/pull/99#r99",
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		}},
	}
	if err := AppendGitHubCache(cfg.GitHubCacheDir(), []GitHubItem{item}); err != nil {
		t.Fatal(err)
	}
	if _, err := SyncGitHub(ctx, st, nil, true); err != nil {
		t.Fatalf("SyncGitHub: %v", err)
	}

	mu.Lock()
	ghInputs := append([]string(nil), embeddedInputs...)
	mu.Unlock()
	wantItem := "pr #99: Add weighted RRF fusion\nsearch eval\n\nImproves symbol ranking across physics scripts."
	wantComment := "Add weighted RRF fusion\ninternal/ingest/chunk_format.go\n\nCheck boundary guard on fenced blocks."
	var sawItem, sawComment bool
	for _, s := range ghInputs {
		if s == wantItem {
			sawItem = true
		}
		if s == wantComment {
			sawComment = true
		}
	}
	if !sawItem || !sawComment {
		t.Fatalf("missing expected enriched GH embed texts (sawItem=%v sawComment=%v):\ngot: %#v", sawItem, sawComment, ghInputs)
	}
}
