package search

import (
	"strings"
	"testing"
)

func TestNormalizedPassageHashAndContentBodyHash(t *testing.T) {
	codePassage := "func ExecuteQuery(ctx context.Context, q string) ([]Hit, error) {\n\treturn runLexicalSearch(ctx, q)\n}"
	codeCRLF := strings.ReplaceAll(codePassage, "\n", "\r\n")

	hCode := normalizedPassageHash("internal/search/engine.go", codePassage)
	if len(hCode) != 32 {
		t.Fatalf("expected 32-char hex digest for code passage, got len=%d (%q)", len(hCode), hCode)
	}
	if got := normalizedPassageHash("internal/search/engine.go", "  \n"+codeCRLF+"  \t"); got != hCode {
		t.Fatalf("expected CRLF/trim normalization parity for code passage: %q vs %q", got, hCode)
	}

	// Same text under a prose extension must be domain-separated from code.
	hProse := normalizedPassageHash("docs/engine.md", codePassage)
	if len(hProse) != 32 {
		t.Fatalf("expected 32-char hex digest for prose passage, got len=%d (%q)", len(hProse), hProse)
	}
	if hProse == hCode {
		t.Fatalf("expected code and prose hashes to be domain-separated, both=%q", hCode)
	}

	// Prose collapses arbitrary whitespace runs identically.
	proseA := "TreeDB stores persistent value-log pointers inside the B-Tree index for durable retrieval and fast scans."
	proseB := "  TreeDB\tstores   persistent\n\nvalue-log pointers   inside\r\nthe B-Tree index for durable retrieval and fast scans.  "
	if gotA, gotB := normalizedPassageHash("README.md", proseA), normalizedPassageHash("README.md", proseB); gotA == "" || gotA != gotB {
		t.Fatalf("expected prose whitespace collapse parity: %q vs %q", gotA, gotB)
	}

	// Short passages below minPassageDedupRunes return empty string.
	if got := normalizedPassageHash("a.go", "short text"); got != "" {
		t.Fatalf("expected empty hash for short code passage, got %q", got)
	}
	if got := normalizedPassageHash("README.md", "short   prose   text"); got != "" {
		t.Fatalf("expected empty hash for short prose passage, got %q", got)
	}

	// contentBodyHash trims and normalizes CRLF -> LF.
	cb1 := contentBodyHash("  " + codePassage + "\n")
	cb2 := contentBodyHash(codeCRLF)
	if len(cb1) != 32 {
		t.Fatalf("expected 32-char hex digest for contentBodyHash, got len=%d (%q)", len(cb1), cb1)
	}
	if cb1 != cb2 {
		t.Fatalf("expected contentBodyHash CRLF/trim parity: %q vs %q", cb1, cb2)
	}
}

var benchHashSink string

func BenchmarkNormalizedPassageHash(b *testing.B) {
	codePassage := strings.Repeat(
		"func hybridSearchCode(ctx context.Context, st *store.Store, q string, topK int) ([]Hit, error) {\n"+
			"\tresults, err := st.RepoChunks.SearchText(ctx, q, topK*4)\n"+
			"\tif err != nil {\n\t\treturn nil, err\n\t}\n"+
			"\treturn deduplicateNormalizedPassages(results, topK), nil\n}\n",
		4,
	)
	prosePassage := strings.Repeat(
		"TreeDB   combines   persistent\nvalue-log   storage with\ta copy-on-write B-Tree index "+
			"so   large   documents, AST symbols, and quantized vector indexes remain durable across reopens.  ",
		5,
	)

	b.Run("code", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var out string
		for i := 0; i < b.N; i++ {
			out = normalizedPassageHash("internal/search/search.go", codePassage)
		}
		benchHashSink = out
	})

	b.Run("prose", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var out string
		for i := 0; i < b.N; i++ {
			out = normalizedPassageHash("docs/architecture.md", prosePassage)
		}
		benchHashSink = out
	})
}

func BenchmarkContentBodyHash(b *testing.B) {
	body := strings.Repeat(
		"package search\n\n// ProcessCandidate scores and deduplicates lexical/vector hits.\n"+
			"func ProcessCandidate(id string, score float64) bool { return id != \"\" && score > 0 }\n",
		8,
	)
	b.ReportAllocs()
	b.ResetTimer()
	var out string
	for i := 0; i < b.N; i++ {
		out = contentBodyHash(body)
	}
	benchHashSink = out
}
