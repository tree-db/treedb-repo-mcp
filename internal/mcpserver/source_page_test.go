package mcpserver_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type sourceRange struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

type sourcePageResult struct {
	search.BatchFileContextResponse
	Next *struct {
		PathIndex int `json:"path_index"`
		StartLine int `json:"start_line"`
	} `json:"next"`
}

func TestMCPSourcePageReconstructsPinnedRanges(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "main")
	for _, dir := range []string{" src", "src"} {
		if err := os.Mkdir(filepath.Join(repo, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write(" src/ok.go", "package spaced\n")
	write("src/ok.go", "package canonical\n")
	longLines := []string{"package example", ""}
	clampLines := []string{"package example", ""}
	for i := 3; i <= 155; i++ {
		longLines = append(longLines, fmt.Sprintf("// line %03d %s", i, strings.Repeat("\\\"\t世🌱", 10)))
	}
	for i := 3; i <= 600; i++ {
		clampLines = append(clampLines, fmt.Sprintf("// %03d", i))
	}
	longLines[63] = ""
	write("escaped.go", strings.Join(longLines, "\n")+"\n")
	write("clamp.go", strings.Join(clampLines, "\n")+"\n")
	write("invalid.go", "package example\n// before \xff\n")
	write("with-body.md", "---\ntype: Metric\ntitle: Indexed\n---\nBody.\n")
	write("blank.go", "package example\n\n// final")
	splitLine := "//" + strings.Repeat("\"", 3000)
	write("split.go", "package example\n"+splitLine+"\n")
	write("huge.go", "package example\n//"+strings.Repeat("\"", 9000)+"\n")
	git("add", ".")
	git("commit", "-m", "base")
	base := git("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DisableGitHub = true
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.ChunkSizeRunes = 900
	cfg.ChunkOverlapRunes = 150
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(t.Context(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	srv := mcpserver.New(st, nil)

	git("checkout", "-b", "changed")
	overlayLines := append([]string(nil), longLines...)
	overlayLines[3] = "// overlay-only version"
	write("invalid.go", "package example\n// overlay \xfe\n")
	write("with-body.md", "---\ntype: Metric\ntitle: Overlay\n---\nBody.\n")
	write("concept.md", "---\ntype: Metric\ntitle: Revenue\nstatus: stable\n---\n")
	write("escaped.go", strings.Join(overlayLines, "\n")+"\n")
	git("add", ".")
	git("commit", "-m", "change the source")
	head := git("rev-parse", "HEAD")
	git("checkout", "main")

	page := func(t *testing.T, args map[string]any, ref string, limit int) sourcePageResult {
		t.Helper()
		args["ref"], args["max_bytes"] = ref, limit
		raw, isErr := callMCPToolRaw(t, srv, "get_file_context", args)
		if isErr || len(raw) > limit {
			t.Fatalf("get_file_context: length=%d cap=%d error=%v body=%q", len(raw), limit, isErr, raw)
		}
		var result sourcePageResult
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			t.Fatalf("decode source page: %v", err)
		}
		if result.Snapshot == nil || result.Snapshot.VerifiedCommit != ref || result.Snapshot.Drift == nil || *result.Snapshot.Drift {
			t.Fatalf("unverified page: %+v", result.Snapshot)
		}
		t.Logf("source page: %d/%d bytes, %d items", len(raw), limit, len(result.Files))
		return result
	}

	t.Run("ignore local replacement objects after indexing", func(t *testing.T) {
		oid := git("rev-parse", base+":src/ok.go")
		alt := git("rev-parse", base+":blank.go")
		git("replace", oid, alt)
		defer git("replace", "-d", oid)
		if got := git("cat-file", "blob", oid); !strings.Contains(got, "// final") {
			t.Fatalf("ineffective replacement fixture: %q", got)
		}
		for _, ref := range []string{base, head} {
			result := page(t, map[string]any{"path": "src/ok.go", "start_line": 1, "end_line": 1}, ref, 4096)
			if len(result.Files) != 1 || result.Files[0].Content != "package canonical" {
				t.Fatalf("certified local replacement: %+v", result.Files)
			}
		}
	})

	t.Run("exact source never substitutes a normalized sibling", func(t *testing.T) {
		for _, ref := range []string{base, head} {
			for _, path := range []string{" src/ok.go", "src/ok.go ", "./src/ok.go", "src//ok.go", `src\ok.go`} {
				args := map[string]any{"path": path, "start_line": 1, "end_line": 1, "ref": ref, "max_bytes": 4096}
				raw, isErr := callMCPToolRaw(t, srv, "get_file_context", args)
				if !isErr || !strings.Contains(raw, "canonical repository-relative path") {
					t.Fatalf("unexpected response for %q: %s", path, raw)
				}
			}
			result := page(t, map[string]any{"paths": []sourceRange{{"src/ok.go", 1, 1}}}, ref, 4096)
			if len(result.Files) != 1 || result.Files[0].Path != "src/ok.go" || result.Files[0].Content != "package canonical" {
				t.Fatalf("wrong sibling: %+v", result.Files)
			}
		}
	})

	t.Run("escaped batch reconstruction", func(t *testing.T) {
		paths := []sourceRange{{"escaped.go", 1, 121}, {"missing.go", 1, 5}, {"blank.go", 2, 999}, {"escaped.go", 30, 155}}
		legacy, legacyError := callMCPToolRaw(t, srv, "get_file_context", map[string]any{"paths": paths, "ref": head})
		if legacyError || len(legacy) <= 20480 || strings.Contains(legacy, `"next":`) {
			t.Fatalf("expected legacy oversized JSON without a cursor; bytes=%d error=%v", len(legacy), legacyError)
		}
		t.Logf("legacy escaped batch: %d bytes", len(legacy))
		want := [][]string{overlayLines[:121], nil, {"", "// final"}, overlayLines[29:]}
		got := make([][]string, len(paths))
		offset, missing := 0, 0
		for attempt := 0; ; attempt++ {
			if attempt > 30 {
				t.Fatal("source paging did not terminate")
			}
			result := page(t, map[string]any{"paths": paths[offset:]}, head, 4096)
			if len(result.Files) == 0 {
				t.Fatal("empty source page")
			}
			for i, item := range result.Files {
				index := offset + i
				if item.Path != paths[index].Path || item.ChunkOrdinal != nil {
					t.Fatalf("unexpected bounded file: %+v", item)
				}
				if index == 1 {
					if item.Status != "not_found" || item.Error == "" || item.StartLine != 0 {
						t.Fatalf("missing sibling must be terminal: %+v", item)
					}
					missing++
					continue
				}
				lines := strings.Split(item.Content, "\n")
				if item.Error != "" || item.Status != "indexed" || item.StartLine != paths[index].StartLine ||
					item.EndLine-item.StartLine+1 != len(lines) {
					t.Fatalf("bad range at path index %d: %+v", index, item)
				}
				got[index] = append(got[index], lines...)
			}
			if result.Next == nil {
				break
			}
			last := result.Files[len(result.Files)-1]
			switch result.Next.PathIndex {
			case len(result.Files) - 1:
				if result.Next.StartLine != last.EndLine+1 {
					t.Fatalf("continuation skips or repeats source lines: %+v", result.Next)
				}
			case len(result.Files):
				if result.Next.StartLine != paths[offset+result.Next.PathIndex].StartLine {
					t.Fatalf("continuation moved start line of a later path: %+v", result.Next)
				}
			default:
				t.Fatalf("continuation skips or repeats an input path: %+v", result.Next)
			}
			offset += result.Next.PathIndex
			paths[offset].StartLine = result.Next.StartLine
		}
		if missing != 1 {
			t.Fatalf("expected one terminal status, received %d", missing)
		}
		for i := range want {
			if len(got[i]) != len(want[i]) {
				t.Fatalf("path %d reconstructed %d lines, want %d", i, len(got[i]), len(want[i]))
			}
			for j, line := range want[i] {
				if got[i][j] != line {
					t.Fatalf("path %d line %d: got %q, want %q", i, j+1, got[i][j], line)
				}
			}
		}
	})

	t.Run("single path clamp and EOF", func(t *testing.T) {
		result := page(t, map[string]any{"path": "clamp.go", "start_line": 1, "end_line": 999}, base, 16384)
		if len(result.Files) != 1 || result.Files[0].Content != strings.Join(clampLines[:512], "\n") ||
			result.Next == nil || result.Next.PathIndex != 0 || result.Next.StartLine != 513 {
			t.Fatalf("clamped page must resume at line 513: %+v", result)
		}
		result = page(t, map[string]any{"path": "clamp.go", "start_line": 513, "end_line": 999}, base, 16384)
		if len(result.Files) != 1 || result.Files[0].Content != strings.Join(clampLines[512:], "\n") ||
			result.Files[0].EndLine != len(clampLines) || result.Next != nil {
			t.Fatalf("EOF must terminate the range: %+v", result)
		}
		result = page(t, map[string]any{"path": "blank.go", "start_line": 2, "end_line": 2}, base, 4096)
		if len(result.Files) != 1 || result.Files[0].Content != "" || result.Files[0].Error != "" ||
			result.Files[0].StartLine != 2 || result.Files[0].EndLine != 2 || result.Next != nil {
			t.Fatalf("a blank line is a successful range: %+v", result)
		}
		result = page(t, map[string]any{"path": "blank.go", "start_line": 4, "end_line": 8}, base, 4096)
		if len(result.Files) != 1 || result.Files[0].Error == "" || result.Next != nil {
			t.Fatalf("range past EOF must terminate: %+v", result)
		}
	})

	t.Run("frontmatter only concept", func(t *testing.T) {
		result := page(t, map[string]any{"path": "concept.md", "start_line": 5, "end_line": 5}, head, 4096)
		if len(result.Files) != 1 || result.Files[0].Content != "---" || result.Files[0].Error != "" {
			t.Fatalf("expected closing delimiter from pinned blob, got %+v", result.Files)
		}
	})

	t.Run("commit bytes before chunk normalization", func(t *testing.T) {
		for _, tc := range []struct{ ref, title string }{{base, "Indexed"}, {head, "Overlay"}} {
			result := page(t, map[string]any{"paths": []sourceRange{
				{"invalid.go", 1, 2}, {"with-body.md", 1, 3}, {"with-body.md", 3, 5},
			}}, tc.ref, 4096)
			if len(result.Files) != 3 || result.Next != nil {
				t.Fatalf("expected all three statuses: %+v", result)
			}
			if bad := result.Files[0]; bad.Error == "" || bad.Content != "" || bad.StartLine != 0 || bad.EndLine != 0 {
				t.Errorf("certified invalid source at %s: %+v", tc.title, bad)
			}
			if result.Files[1].Content != "---\ntype: Metric\ntitle: "+tc.title ||
				result.Files[2].Content != "title: "+tc.title+"\n---\nBody." {
				t.Errorf("incomplete Markdown at %s: %+v", tc.title, result.Files)
			}
		}
		result := page(t, map[string]any{"path": "concept.md", "start_line": 1, "end_line": 5}, head, 4096)
		if len(result.Files) != 1 || result.Files[0].Content != "---\ntype: Metric\ntitle: Revenue\nstatus: stable\n---" {
			t.Fatalf("missing concept metadata: %+v", result.Files)
		}
	})

	t.Run("indivisible line", func(t *testing.T) {
		fit := page(t, map[string]any{"path": "split.go", "start_line": 2, "end_line": 2}, base, 16384)
		if len(fit.Files) != 1 || fit.Files[0].StartLine != 2 || fit.Files[0].EndLine != 2 ||
			fit.Files[0].Content != splitLine || fit.Next != nil {
			t.Fatalf("split chunk must preserve the entire long line, got %d items", len(fit.Files))
		}
		raw, isErr := callMCPToolRaw(t, srv, "get_file_context", map[string]any{
			"path": "huge.go", "start_line": 2, "end_line": 2, "ref": base, "max_bytes": 4096,
		})
		if !isErr || len(raw) > 4096 || !strings.Contains(raw, "start_line 2") || !strings.Contains(raw, "increase max_bytes") {
			t.Fatalf("expected a bounded error and no continuation for an indivisible line: %q", raw)
		}
	})

	t.Run("legacy single default", func(t *testing.T) {
		raw, isErr := callMCPToolRaw(t, srv, "get_file_context", map[string]any{"path": "blank.go"})
		if isErr {
			t.Fatal(raw)
		}
		var result search.FileContextResponse
		if err := json.Unmarshal([]byte(raw), &result); err != nil || result.Status != "indexed" ||
			len(result.Chunks) == 0 || result.Snapshot != nil || strings.Contains(raw, `"files":`) {
			t.Fatalf("legacy response changed: %s", raw)
		}
	})
}

func TestMCPSourcePageValidatesBeforeRepositoryReads(t *testing.T) {
	srv := mcpserver.New(nil, nil)
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		label string
		extra map[string]any
		want  string
	}{
		{"zero cap", map[string]any{"max_bytes": 0}, "4096"},
		{"over cap", map[string]any{"max_bytes": 16385}, "16384"},
		{"null cap", map[string]any{"max_bytes": nil}, "4096"},
		{"floating cap", map[string]any{"max_bytes": 4096.5}, "invalid arguments"},
		{"short SHA", map[string]any{"ref": "aabbcc"}, "full commit SHA"},
		{"symbolic ref", map[string]any{"ref": "HEAD"}, "full commit SHA"},
		{"no end", map[string]any{"end_line": 0}, "explicit 1-based"},
		{"negative start", map[string]any{"start_line": -1}, "explicit 1-based"},
		{"inverted", map[string]any{"start_line": 4}, "explicit 1-based"},
		{"ordinal", map[string]any{"chunk_ordinal": 0}, "chunk_ordinal"},
		{"outline", map[string]any{"outline": true}, "outline"},
		{"start page", map[string]any{"start_page": 1}, "start_page"},
		{"negative end page", map[string]any{"end_page": -1}, "end_page"},
		{"image", map[string]any{"include_image": true}, "include_image"},
		{"full", map[string]any{"full": true}, "full"},
		{"PDF", map[string]any{"path": "source.PDF"}, "document context"},
		{"document sibling", map[string]any{"paths": []sourceRange{{"source.go", 1, 2}, {"doc.EPUB", 3, 4}}}, "path index 1"},
		{"bare path sibling", map[string]any{"paths": []any{sourceRange{"source.go", 1, 2}, "bare.go"}}, "path index 1"},
		{"full sibling", map[string]any{"paths": []any{map[string]any{"path": "full.go", "start_line": 1, "end_line": 2, "full": true}}}, "full on path index 0"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			args := map[string]any{"ref": sha, "max_bytes": 4096}
			if _, hasPaths := tc.extra["paths"]; !hasPaths {
				args["path"], args["start_line"], args["end_line"] = "source.go", 1, 2
			}
			for key, value := range tc.extra {
				args[key] = value
			}
			raw, isErr := callMCPToolRaw(t, srv, "get_file_context", args)
			if !isErr || !strings.Contains(raw, tc.want) {
				t.Fatalf("expected error containing %q, got %q", tc.want, raw)
			}
		})
	}
}
