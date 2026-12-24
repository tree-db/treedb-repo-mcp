package search_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// contentExtractor returns the bytes after the header as the text of the PDF, or
// err if they contain "broken".
type contentExtractor struct{ err error }

func (contentExtractor) Name() string    { return "test-pdf" }
func (contentExtractor) Version() string { return "test-v1" }
func (e contentExtractor) Extract(_ context.Context, pdfPath string, _ extract.ExtractOptions) (*extract.ExtractedDoc, error) {
	raw, err := os.ReadFile(pdfPath)
	if err != nil {
		return nil, err
	}
	_, text, _ := strings.Cut(string(raw), "\n")
	if e.err != nil && strings.Contains(text, "broken") {
		return nil, e.err
	}
	return &extract.ExtractedDoc{PageCount: 1, ExtractorVersion: "test-v1", Pages: []extract.ExtractedPage{{PageNum: 1, Text: text}}}, nil
}

// TestPinnedReadsHideOldPDFText: if a changed PDF cannot be read, its older text
// must not appear as text of the new commit. Everything else stays available.
func TestPinnedReadsHideOldPDFText(t *testing.T) {
	embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i, text := range req.Input {
			vec := []float32{0, 0, 0, 1}
			for j, word := range []string{"oldwordalpha", "otherwordbeta"} {
				if strings.Contains(text, word) {
					vec = []float32{0, 0, 0, 0.1}
					vec[j] = 1
				}
			}
			data[i] = item{i, vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embed.Close()
	for name, failure := range map[string]error{"failed": context.DeadlineExceeded, "unavailable": extract.ErrExtractorUnavailable} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			cfg, err := config.DefaultConfig(dir)
			if err != nil {
				t.Fatal(err)
			}
			cfg.DataDir = filepath.Join(t.TempDir(), "db")
			cfg.DisableGitHub = true
			cfg.SetIndexPDFs(true)
			cfg.Embedding = config.EmbeddingConfig{Provider: "openai_compat", Dimensions: 4, BaseURL: embed.URL + "/v1", Model: "m"}
			st, err := store.Open(cfg, false)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			eng := search.NewEngine(st)
			sync := func(failure error) {
				t.Helper()
				if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: contentExtractor{err: failure}}); err != nil {
					t.Fatal(err)
				}
			}
			want := func(step, ref, word string, want bool) {
				t.Helper()
				resp, err := eng.SearchCode(context.Background(), search.CodeOptions{Query: word, Mode: "lexical", Ref: ref, TopK: 5})
				if err != nil {
					t.Fatalf("%s: %s at %q: %v", step, word, ref, err)
				}
				if got := len(resp.Hits) > 0; got != want {
					t.Errorf("%s: %s at %q found = %v, want %v", step, word, ref, got, want)
				}
			}

			git("init", "-q")
			write("changed.pdf", "%PDF-1.7\noldwordalpha")
			write("other.pdf", "%PDF-1.7\notherwordbeta")
			write("main.go", "package main\n\n// codewordgamma\nfunc main() {}\n")
			git("add", ".")
			git("commit", "-qm", "one")
			sync(nil)
			want("first commit", "HEAD", "oldwordalpha", true)

			write("changed.pdf", "%PDF-1.7\nbroken newworddelta")
			git("add", ".")
			git("commit", "-qm", "two")
			for _, step := range []string{"cannot be read", "still waiting"} {
				sync(failure)
				want(step, "", "oldwordalpha", true)
				want(step, "HEAD", "oldwordalpha", false)
				want(step, "HEAD", "otherwordbeta", true)
				want(step, "HEAD", "codewordgamma", true)
				if _, err := eng.GetFileContextWithOptions(context.Background(), search.FileContextOptions{Path: "changed.pdf", Ref: "HEAD"}); err == nil {
					t.Errorf("%s: older text returned for HEAD", step)
				}
			}

			// The hidden file does not stop searches that cannot look into changed files.
			for word, opts := range map[string]search.CodeOptions{
				"by page":   {Query: "otherwordbeta", Mode: "lexical", PageMin: 1, PageMax: 1},
				"by vector": {Query: "oldwordalpha", Mode: "vector"},
			} {
				opts.Ref, opts.TopK = "HEAD", 5
				resp, err := eng.SearchCode(context.Background(), opts)
				if err != nil {
					t.Fatalf("%s: %v", word, err)
				}
				found := map[string]bool{}
				for _, h := range resp.Hits {
					found[h.Path] = true
				}
				if !found["other.pdf"] || found["changed.pdf"] {
					t.Errorf("%s: found %v, want other.pdf and not changed.pdf", word, found)
				}
			}

			// A later commit that does not touch the PDF.
			write("main.go", "package main\n\n// codewordepsilon\nfunc main() {}\n")
			git("add", ".")
			git("commit", "-qm", "three")
			want("other commit", "HEAD", "oldwordalpha", false)
			want("other commit", "HEAD", "codewordepsilon", true)

			// Changed again and readable.
			write("changed.pdf", "%PDF-1.7\nnewworddelta")
			git("add", ".")
			git("commit", "-qm", "four")
			sync(nil)
			want("read", "HEAD", "newworddelta", true)
			want("read", "HEAD", "oldwordalpha", false)
		})
	}
}

// TestReviewContextHidesOldPDFText verifies that resolveReviewOverlay hides a
// changed PDF whose stored text is older than the indexed commit across every
// return path: base == target, uncached overlay build, cached reviewKey, and
// cached fullKey (populated by SearchCode).
func TestReviewContextHidesOldPDFText(t *testing.T) {
	embed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i, text := range req.Input {
			vec := []float32{0, 0, 0, 1}
			if strings.Contains(text, "oldwordalpha") {
				vec = []float32{1, 0, 0, 0.1}
			}
			data[i] = item{i, vec}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embed.Close()

	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitOut := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	cfg, err := config.DefaultConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.SetIndexPDFs(true)
	cfg.Embedding = config.EmbeddingConfig{Provider: "openai_compat", Dimensions: 4, BaseURL: embed.URL + "/v1", Model: "m"}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := search.NewEngine(st)

	sync := func(failure error) {
		t.Helper()
		if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{PDFExtractor: contentExtractor{err: failure}}); err != nil {
			t.Fatal(err)
		}
	}
	helperFunc := func(name string) string {
		// >= 8 lines so selectSemanticCloneCandidates includes the added function.
		return "\nfunc " + name + "(s string) string {\n" +
			"\t// oldwordalpha\n" +
			"\ta := strings.TrimSpace(s)\n" +
			"\tb := strings.ToLower(a)\n" +
			"\tc := strings.ReplaceAll(b, \" \", \"-\")\n" +
			"\td := strings.Trim(c, \"-\")\n" +
			"\treturn d\n" +
			"}\n"
	}
	checkReview := func(step, baseRef, ref string) {
		t.Helper()
		resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
			BaseRef: baseRef,
			Ref:     ref,
		})
		if err != nil {
			t.Fatalf("%s: ReviewContext(%s..%s): %v", step, baseRef, ref, err)
		}
		found := map[string]bool{}
		for _, c := range resp.PotentialClones {
			found[c.MatchPath] = true
		}
		if !found["other.pdf"] || found["changed.pdf"] {
			t.Errorf("%s: PotentialClones match paths = %v (clones=%+v), want other.pdf and not changed.pdf", step, found, resp.PotentialClones)
		}
	}

	gitOut("init", "-q")
	mainSrc := "package main\n\nimport \"strings\"\n\nfunc main() { _ = strings.TrimSpace(\"\") }\n"
	write("changed.pdf", "%PDF-1.7\noldwordalpha")
	write("other.pdf", "%PDF-1.7\noldwordalpha")
	write("main.go", mainSrc)
	gitOut("add", ".")
	gitOut("commit", "-qm", "c1: initial readable pdfs")
	sync(nil)

	// c2: changed.pdf is modified and fails extraction, so its older text stays
	// in the index and is recorded in OldTextDocs.
	write("changed.pdf", "%PDF-1.7\nbroken newworddelta")
	gitOut("add", ".")
	gitOut("commit", "-qm", "c2: broken changed.pdf")
	c2 := gitOut("rev-parse", "HEAD")
	sync(context.DeadlineExceeded)

	// c3: add a Go helper without touching changed.pdf, then sync so indexed
	// baseSHA == c3 while changed.pdf remains in OldTextDocs.
	mainSrc += helperFunc("HelperSameCommit")
	write("main.go", mainSrc)
	gitOut("add", ".")
	gitOut("commit", "-qm", "c3: helper at indexed head")
	c3 := gitOut("rev-parse", "HEAD")
	sync(context.DeadlineExceeded)

	// 1. Base and target at the same commit (indexed baseSHA == targetSHA == c3).
	checkReview("same commit (base == target)", c2, c3)

	// c4: unindexed commit touching only main.go (baseSHA c3 != targetSHA c4).
	mainSrc += helperFunc("HelperUncachedAndReviewCache")
	write("main.go", mainSrc)
	gitOut("add", ".")
	gitOut("commit", "-qm", "c4: unindexed helper for review overlay")
	c4 := gitOut("rev-parse", "HEAD")

	// 2. First call (uncached overlay resolution).
	checkReview("first call (uncached)", c3, c4)

	// 3. Second call (cached reviewKey).
	checkReview("cached call (reviewKey)", c3, c4)

	// c5: unindexed commit whose fullKey overlay is warmed by SearchCode before ReviewContext.
	mainSrc += helperFunc("HelperFullCache")
	write("main.go", mainSrc)
	gitOut("add", ".")
	gitOut("commit", "-qm", "c5: unindexed helper for full overlay cache")
	c5 := gitOut("rev-parse", "HEAD")

	if _, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "oldwordalpha",
		Mode:  "lexical",
		Ref:   c5,
		TopK:  5,
	}); err != nil {
		t.Fatalf("warm fullKey overlay: %v", err)
	}
	// 4. Cached call hitting fullKey.
	checkReview("cached call (fullKey)", c4, c5)
}
