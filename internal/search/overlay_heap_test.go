package search

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/okf"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"treedb.dev/collections"
	"treedb.dev/collections/chunking"
)

func TestAnalyzeTermFreqs_SinkParity(t *testing.T) {
	spec := store.TextAnalyzerSpec{Analyzer: collections.TextAnalyzerCode}
	text := "func buildOverlayFile(cfg config.Config) { return cfg.MaxFileBytes + cfg.MaxFileBytes }"
	got := make(map[string]int)
	totalGot := fillTermFreqs(spec, text, got)

	toks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, text)
	if err != nil {
		t.Fatalf("AnalyzeTextWithOptions: %v", err)
	}
	want := make(map[string]int)
	totalWant := 0
	for _, tok := range toks {
		if tok.Term != "" {
			want[tok.Term]++
			totalWant++
		}
	}
	if totalGot != totalWant {
		t.Fatalf("totalGot=%d want=%d", totalGot, totalWant)
	}
	if len(got) != len(want) {
		t.Fatalf("len(got)=%d want=%d (got=%v want=%v)", len(got), len(want), got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("term %q: got=%d want=%d", k, got[k], v)
		}
	}

	// Verify query-filtered fillQueryTermFreqs preserves exact total token count (BM25 dl)
	// while recording only matching exact and fuzzy-candidate terms.
	qFiltered := make(map[string]int)
	exact := map[string]struct{}{"cfg": {}}
	fuzzy := []overlayFuzzyTermSpec{{firstRune: 'm', byteLen: len("maxfilebyte")}}
	if dl := fillQueryTermFreqs(spec, text, exact, fuzzy, qFiltered); dl != totalWant {
		t.Fatalf("fillQueryTermFreqs total=%d want=%d", dl, totalWant)
	}
	if qFiltered["cfg"] != want["cfg"] {
		t.Fatalf("fillQueryTermFreqs cfg=%d want=%d", qFiltered["cfg"], want["cfg"])
	}
	if _, leaked := qFiltered["return"]; leaked {
		t.Fatalf("fillQueryTermFreqs unexpectedly retained non-query token 'return': %v", qFiltered)
	}
}

func m5ReferenceChunkOverlayText(cfg config.Config, lang, text string) []simpleOverlayChunk {
	size := cfg.ChunkSizeRunes
	if size <= 0 {
		size = 3000
	}
	overlap := cfg.ChunkOverlapRunes
	if overlap < 0 || overlap >= size {
		overlap = size / 10
	}
	seps := chunking.MarkdownSeparators()
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "go", "python", "lean", "coq", "rust", "typescript", "ts", "javascript", "js",
		"c", "cpp", "java", "kotlin", "ruby", "php", "shell", "sql":
		seps = chunking.CodeSeparators()
	case "tex", "latex":
		seps = chunking.LaTeXSeparators()
	}
	rawChunks, err := chunking.SplitChunks("overlay", text, chunking.Config{
		Strategy:              chunking.StrategyRecursive,
		SizeUnit:              chunking.SizeUnitRunes,
		Size:                  size,
		Overlap:               overlap,
		Separators:            seps,
		SeparatorPlacement:    chunking.SeparatorPlacementStart,
		SnapOverlapToBoundary: true,
	})
	if err != nil || len(rawChunks) == 0 {
		lines := strings.Count(text, "\n") + 1
		return []simpleOverlayChunk{{text: text, startLine: 1, endLine: lines}}
	}
	runes := []rune(text)
	lineAtRune := make([]int, len(runes)+1)
	line := 1
	for i, r := range runes {
		lineAtRune[i] = line
		if r == '\n' {
			line++
		}
	}
	lineAtRune[len(runes)] = line
	out := make([]simpleOverlayChunk, 0, len(rawChunks))
	for _, rc := range rawChunks {
		sIdx := min(max(rc.StartOffset, 0), len(runes))
		eIdx := min(max(rc.EndOffset, sIdx), len(runes))
		startLine := lineAtRune[sIdx]
		endIdx := eIdx
		if endIdx > sIdx && endIdx > 0 && runes[endIdx-1] == '\n' {
			endIdx--
		}
		endLine := max(lineAtRune[endIdx], startLine)
		out = append(out, simpleOverlayChunk{
			text:      rc.Text,
			startLine: startLine,
			endLine:   endLine,
		})
	}
	return out
}

func TestChunkOverlayText_ZeroRuneCursorParityWithSplitChunksOracle(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		lang string
		text string
	}{
		{
			name: "empty",
			cfg:  config.Config{ChunkSizeRunes: 60, ChunkOverlapRunes: 10},
			lang: "go",
			text: "",
		},
		{
			name: "newlines_only",
			cfg:  config.Config{ChunkSizeRunes: 4, ChunkOverlapRunes: 1},
			lang: "markdown",
			text: "\n\n\n\n\n",
		},
		{
			name: "multibyte_utf8_go_overlapping",
			cfg:  config.Config{ChunkSizeRunes: 120, ChunkOverlapRunes: 25},
			lang: "go",
			text: m5Build1MiBOverlaySource(true)[:16384],
		},
		{
			name: "multibyte_utf8_markdown_headings",
			cfg:  config.Config{ChunkSizeRunes: 90, ChunkOverlapRunes: 18},
			lang: "markdown",
			text: strings.Repeat("# 見出し αβγ 🦀\n\n段落テキスト with ≥ and × and 🚀 across lines.\n\n## Subheading Ω\nMore prose here.\n\n", 30),
		},
		{
			name: "latex_sections_utf8",
			cfg:  config.Config{ChunkSizeRunes: 85, ChunkOverlapRunes: 15},
			lang: "latex",
			text: strings.Repeat("\\section{量子力学 α×β}\n\\begin{equation}\nE \\ge \\hbar \\omega\n\\end{equation}\n\n", 25),
		},
		{
			name: "hard_rune_split_mid_multibyte_no_spaces",
			cfg:  config.Config{ChunkSizeRunes: 37, ChunkOverlapRunes: 9},
			lang: "text",
			text: strings.Repeat("α日本語🦀🚀Ωλ", 60),
		},
		{
			name: "zero_overlap",
			cfg:  config.Config{ChunkSizeRunes: 100, ChunkOverlapRunes: 0},
			lang: "go",
			text: m5Build1MiBOverlaySource(true)[:8192],
		},
		{
			name: "invalid_utf8_fallback",
			cfg:  config.Config{ChunkSizeRunes: 32, ChunkOverlapRunes: 8},
			lang: "text",
			text: strings.Repeat("line1\xff\xfeline2\n日本語\x80tail\n", 12),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := chunkOverlayText(tc.cfg, tc.lang, tc.text)
			want := m5ReferenceChunkOverlayText(tc.cfg, tc.lang, tc.text)
			if len(got) != len(want) {
				t.Fatalf("chunk count=%d want=%d", len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("chunk[%d] mismatch:\ngot  lines=[%d,%d] text=%q\nwant lines=[%d,%d] text=%q",
						i, got[i].startLine, got[i].endLine, got[i].text,
						want[i].startLine, want[i].endLine, want[i].text)
				}
			}
		})
	}
}

func TestCommitOverlayCache_ByteBudgetTTLAndStaleBase(t *testing.T) {
	now := time.Unix(1000, 0)
	c := newCommitOverlayCache(16)
	c.now = func() time.Time { return now }
	c.maxBytes = 2000
	c.ttl = 5 * time.Minute

	makeOverlay := func(bodyLen int) *commitOverlay {
		return &commitOverlay{
			Files: map[string]*overlayFile{
				"a.go": {
					Status: "indexed",
					Chunks: []overlayChunk{{Body: strings.Repeat("x", bodyLen)}},
				},
			},
		}
	}

	k1 := overlayKey{repoDir: "/r", baseSHA: "base1", targetSHA: "t1"}
	k2 := overlayKey{repoDir: "/r", baseSHA: "base1", targetSHA: "t2"}
	c.put(k1, makeOverlay(900))
	c.put(k2, makeOverlay(900))
	if _, ok := c.get(k1); ok {
		t.Fatal("expected k1 evicted when byte budget exceeded even below maxCap")
	}
	if _, ok := c.get(k2); !ok {
		t.Fatal("expected k2 retained")
	}

	// Single entry exceeding maxBytes must not be admitted or evict k2.
	kHuge := overlayKey{repoDir: "/r", baseSHA: "base1", targetSHA: "huge"}
	c.put(kHuge, makeOverlay(5000))
	if _, ok := c.get(kHuge); ok {
		t.Fatal("expected oversized entry rejected from cache")
	}
	if _, ok := c.get(k2); !ok {
		t.Fatal("expected k2 retained after rejecting oversized entry")
	}

	// Advancing baseSHA prunes superseded entries for that repo only.
	kOther := overlayKey{repoDir: "/other", baseSHA: "base1", targetSHA: "t3"}
	c.put(kOther, makeOverlay(100))
	c.pruneStaleBase("/r", "base2", time.Time{})
	if _, ok := c.get(k2); ok {
		t.Fatal("expected k2 pruned when repo baseSHA advanced")
	}
	if _, ok := c.get(kOther); !ok {
		t.Fatal("expected unrelated repo entry retained")
	}

	// TTL expiry evicts idle entries.
	now = now.Add(6 * time.Minute)
	if _, ok := c.get(kOther); ok {
		t.Fatal("expected kOther evicted after TTL")
	}

	// Timer-driven TTL reclamation releases idle entries without another get/put.
	cReal := newCommitOverlayCache(16)
	cReal.ttl = 25 * time.Millisecond
	kIdle := overlayKey{repoDir: "/idle", baseSHA: "b1", targetSHA: "t1"}
	cReal.put(kIdle, makeOverlay(100))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cReal.mu.Lock()
		n := len(cReal.entries)
		cReal.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cReal.mu.Lock()
	rem := len(cReal.entries)
	cReal.mu.Unlock()
	if rem != 0 {
		t.Fatalf("expected background TTL timer to reclaim idle overlay, still have %d entries", rem)
	}
}

func TestCommitOverlayCache_AccountsOKFMetadataWithoutChunks(t *testing.T) {
	c := newCommitOverlayCache(16)
	c.maxBytes = 2000

	makeMetaOnlyOverlay := func(tagBytes int) *commitOverlay {
		return &commitOverlay{
			Files: map[string]*overlayFile{
				"docs/concept.md": {
					Path:            "docs/concept.md",
					Status:          "indexed",
					OKFParsed:       true,
					OKFBundle:       strings.Repeat("b", 128),
					OKFType:         "concept",
					OKFStatus:       "active",
					OKFTrust:        "high",
					OKFSupersededBy: strings.Repeat("s", 128),
					OKFTags:         []string{strings.Repeat("t", tagBytes), "second-tag"},
				},
			},
		}
	}

	kSmall := overlayKey{repoDir: "/r", baseSHA: "b1", targetSHA: "t1"}
	c.put(kSmall, makeMetaOnlyOverlay(400))
	if _, ok := c.get(kSmall); !ok {
		t.Fatal("expected small metadata-only overlay admitted")
	}

	// Metadata-heavy overlay with zero chunks exceeding maxBytes must be rejected.
	kOversize := overlayKey{repoDir: "/r", baseSHA: "b1", targetSHA: "t2"}
	c.put(kOversize, makeMetaOnlyOverlay(2500))
	if _, ok := c.get(kOversize); ok {
		t.Fatal("expected metadata-heavy chunkless overlay exceeding maxBytes to be rejected")
	}

	// Second metadata-only overlay that pushes total over maxBytes must evict kSmall.
	kEvictor := overlayKey{repoDir: "/r", baseSHA: "b1", targetSHA: "t3"}
	c.put(kEvictor, makeMetaOnlyOverlay(900))
	if _, ok := c.get(kSmall); ok {
		t.Fatal("expected kSmall evicted when OKF metadata bytes exceeded maxBytes")
	}
	if _, ok := c.get(kEvictor); !ok {
		t.Fatal("expected kEvictor retained")
	}
}

func m5Build1MiBOverlaySource(withUTF8 bool) string {
	const targetBytes = 1 << 20 // 1 MiB
	var sb strings.Builder
	sb.Grow(targetBytes + 256)
	sb.WriteString("package overlaybench\n\n")
	for i := 0; sb.Len() < targetBytes; i++ {
		if withUTF8 {
			fmt.Fprintf(&sb, "// 関数_%04d: λ×Ω ≥ Δ — 🦀🚀 commit-pinned overlay chunk benchmark line\n", i)
		} else {
			fmt.Fprintf(&sb, "// Function_%04d: commit-pinned overlay chunk benchmark header comment line\n", i)
		}
		fmt.Fprintf(&sb, "func OverlayBenchHandler_%04d(input string, count int) string {\n", i)
		fmt.Fprintf(&sb, "\tif count <= 0 || input == \"\" {\n\t\treturn \"default_fallback_%04d\"\n\t}\n", i)
		fmt.Fprintf(&sb, "\treturn input + \"_processed_%04d\"\n}\n\n", i)
	}
	s := sb.String()
	if len(s) > targetBytes {
		// Trim cleanly on a UTF-8 boundary (ASCII newline/byte tail).
		s = s[:targetBytes]
		for len(s) > 0 && (s[len(s)-1]&0xc0) == 0x80 {
			s = s[:len(s)-1]
		}
	}
	return s
}

var m5BenchSinkChunks []simpleOverlayChunk
var m5BenchSinkHits []Hit

func BenchmarkChunkOverlayText_1MiBFile(b *testing.B) {
	cfg := config.Config{ChunkSizeRunes: 3000, ChunkOverlapRunes: 300}
	src := m5Build1MiBOverlaySource(true)
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m5BenchSinkChunks = chunkOverlayText(cfg, "go", src)
	}
}

func BenchmarkChunkOverlayText_1MiBFile_ASCII(b *testing.B) {
	cfg := config.Config{ChunkSizeRunes: 3000, ChunkOverlapRunes: 300}
	src := m5Build1MiBOverlaySource(false)
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m5BenchSinkChunks = chunkOverlayText(cfg, "go", src)
	}
}

func BenchmarkSearchOverlayCode_1MiBFile(b *testing.B) {
	cfg := config.Config{ChunkSizeRunes: 3000, ChunkOverlapRunes: 300, MaxFileBytes: 2 << 20}
	spec := store.TextAnalyzerSpec{Analyzer: collections.TextAnalyzerCode}
	src := m5Build1MiBOverlaySource(true)
	f := buildOverlayFile(cfg, spec, "internal/bench/handler.go", []byte(src))
	ov := &commitOverlay{
		BaseSHA:     "0000000000000000000000000000000000000001",
		TargetSHA:   "0000000000000000000000000000000000000002",
		MaskedPaths: map[string]struct{}{"internal/bench/handler.go": {}},
		Files:       map[string]*overlayFile{"internal/bench/handler.go": f},
	}
	eng := &Engine{}
	opts := CodeOptions{Query: "OverlayBenchHandler_0128 processed", TopK: 10}
	okfQ := parseOKFQuery(opts.Query)
	df := defaultDecodeFormat()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m5BenchSinkHits = eng.searchOverlayCode(ov, opts, okfQ, df, spec, 3)
	}
}

func TestBuildOverlayFileReviewOnly_ParityAndZeroChunkAlloc(t *testing.T) {
	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.MaxFileBytes = 512 << 10
	spec := store.TextAnalyzerSpec{Analyzer: collections.TextAnalyzerCode}

	cases := []struct {
		name     string
		path     string
		raw      []byte
		bundle   okf.BundleInfo
		inBundle bool
	}{
		{
			name: "go_with_symbols_edges_and_http_contract",
			path: "internal/api/server.go",
			raw: []byte(`package api

import "net/http"

func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/items", handleItems)
}

func handleItems(w http.ResponseWriter, r *http.Request) {}
`),
		},
		{
			name: "python_with_functions",
			path: "service/worker.py",
			raw:  []byte("def helper(x):\n    return x + 1\n\ndef run(v):\n    return helper(v)\n"),
		},
		{
			name: "plain_markdown_no_okf_frontmatter",
			path: "docs/architecture.md",
			raw:  []byte("# Architecture\n\nPlain markdown body without frontmatter.\n\n## Details\nMore prose.\n"),
		},
		{
			name: "okf_concept_markdown_with_frontmatter",
			path: "docs/concepts/storage.md",
			raw: []byte(`---
okf_version: "0.2"
role: concept
id: storage-engine
type: architecture
status: active
trust: high
tags: [treedb, vlog]
superseded_by: next-storage.md
title: Storage Engine Concept
---

# Storage Engine

Detailed body text for OKF concept verification.
`),
			bundle:   okf.BundleInfo{Root: "docs/concepts", OKFVersion: "0.2"},
			inBundle: true,
		},
		{
			name: "okf_non_concept_frontmatter_only_markdown",
			path: "docs/notes/empty.md",
			raw: []byte(`---
title: Empty Note
---
   
`),
			bundle:   okf.BundleInfo{Root: "docs/notes", OKFVersion: "0.2"},
			inBundle: true,
		},
		{
			name: "whitespace_only_go",
			path: "internal/empty/blank.go",
			raw:  []byte("   \n\t  \n\n"),
		},
		{
			name: "invalid_utf8_code",
			path: "internal/raw/bad_utf8.py",
			raw:  []byte("def f():\n    # \xff\xfe invalid utf8 comment\n    return 1\n"),
		},
		{
			name: "empty_file",
			path: "internal/empty/zero.go",
			raw:  nil,
		},
		{
			name: "binary_nul_file",
			path: "internal/bin/blob.go",
			raw:  []byte("package bin\x00binary"),
		},
		{
			name: "excluded_extension",
			path: "assets/logo.png",
			raw:  []byte("not-actually-indexed"),
		},
		{
			name: "oversized_file",
			path: "internal/huge/big.go",
			raw:  []byte(strings.Repeat("a", int(cfg.MaxFileBytes)+16)),
		},
	}

	existsFn := func(p string) bool { return p == "docs/concepts/next-storage.md" }
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			full := buildOverlayFileWithOKFAndChunks(cfg, spec, tc.path, tc.raw, tc.bundle, tc.inBundle, existsFn, true)
			rev := buildOverlayFileWithOKFAndChunks(cfg, spec, tc.path, tc.raw, tc.bundle, tc.inBundle, existsFn, false)
			if rev.Chunks != nil {
				t.Fatalf("expected review-only overlay Chunks == nil, got %d chunks", len(rev.Chunks))
			}
			want := *full
			want.Chunks = nil
			if !reflect.DeepEqual(*rev, want) {
				t.Fatalf("review-only overlay mismatch:\ngot:  %+v\nwant: %+v", *rev, want)
			}
		})
	}
}

var m16BenchSinkOverlayFile *overlayFile

func BenchmarkBuildOverlayFileReviewOnly_256KiBPlainMarkdown(b *testing.B) {
	cfg, err := config.DefaultConfig(b.TempDir())
	if err != nil {
		b.Fatalf("DefaultConfig: %v", err)
	}
	cfg.MaxFileBytes = 2 << 20
	spec := store.TextAnalyzerSpec{Analyzer: collections.TextAnalyzerCode}
	raw := []byte(strings.Repeat("# Section Heading αβγ\n\nParagraph text for review-only commit overlay benchmarking without OKF frontmatter.\n\n", 2400))
	b.Run("before_with_chunks", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			m16BenchSinkOverlayFile = buildOverlayFile(cfg, spec, "docs/large_guide.md", raw)
		}
	})
	b.Run("after_review_only", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			m16BenchSinkOverlayFile = buildOverlayFileReviewOnly(cfg, spec, "docs/large_guide.md", raw)
		}
	})
}

func BenchmarkBuildOverlayFileReviewOnly_256KiBGo(b *testing.B) {
	cfg, err := config.DefaultConfig(b.TempDir())
	if err != nil {
		b.Fatalf("DefaultConfig: %v", err)
	}
	cfg.MaxFileBytes = 2 << 20
	spec := store.TextAnalyzerSpec{Analyzer: collections.TextAnalyzerCode}
	raw := []byte(m5Build1MiBOverlaySource(true)[:256<<10])
	b.Run("before_with_chunks", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			m16BenchSinkOverlayFile = buildOverlayFile(cfg, spec, "internal/bench/handler.go", raw)
		}
	})
	b.Run("after_review_only", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			m16BenchSinkOverlayFile = buildOverlayFileReviewOnly(cfg, spec, "internal/bench/handler.go", raw)
		}
	})
}
