package search

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// SetBeforeMergeBaseHookForTest installs a test-only callback invoked immediately
// before git merge-base --all runs (after snapBefore and pinned boundary setup)
// in gitResolveUniqueMergeBaseScrubbed, and returns a cleanup function.
func SetBeforeMergeBaseHookForTest(fn func()) func() {
	var ptr *func()
	if fn != nil {
		f := fn
		ptr = &f
	}
	prev := testBeforeMergeBaseHook.Swap(ptr)
	return func() {
		testBeforeMergeBaseHook.Store(prev)
	}
}

// SetAfterMergeBaseHookForTest installs a test-only callback invoked immediately
// after git merge-base --all returns in gitResolveUniqueMergeBaseScrubbed, and
// returns a cleanup function restoring the previous hook.
func SetAfterMergeBaseHookForTest(fn func()) func() {
	var ptr *func()
	if fn != nil {
		f := fn
		ptr = &f
	}
	prev := testAfterMergeBaseHook.Swap(ptr)
	return func() {
		testAfterMergeBaseHook.Store(prev)
	}
}

func TestReviewContext_UnshadowedCallFunDirectCalls(t *testing.T) {
	const src = `package demo

import (
	"example.com/factory"
	"example.com/pkg"
	alias "example.com/aliased"
)

func example() {
	defer factory.Make()()
	defer factory.Make[int]()()
	defer func() { pkg.Fn() }()
	func(pkg interface{ Fn() }) { pkg.Fn() }(nil)
	(factory.Make())()
	(func() { alias.Run() })()
}
`
	aliases := map[string]string{
		"factory": "example.com/factory",
		"pkg":     "example.com/pkg",
		"alias":   "example.com/aliased",
	}
	got, ok := collectGoUnshadowedImportCalls("demo/example.go", []byte(src), aliases)
	if !ok {
		t.Fatal("collectGoUnshadowedImportCalls returned ok=false")
	}

	wantQual := map[string]bool{
		"factory.Make": true,
		"pkg.Fn":       true,
		"alias.Run":    true,
	}
	for q := range wantQual {
		if !got.byQual[q] {
			t.Errorf("expected byQual[%q]=true, got %+v", q, got.byQual)
		}
	}

	wantLines := []goUnshadowedCallKey{
		{line: 10, prefix: "factory", sel: "Make"},
		{line: 11, prefix: "factory", sel: "Make"},
		{line: 12, prefix: "pkg", sel: "Fn"},
		{line: 14, prefix: "factory", sel: "Make"},
		{line: 15, prefix: "alias", sel: "Run"},
	}
	for _, key := range wantLines {
		if !got.byLine[key] {
			t.Errorf("expected byLine[%+v]=true, got %+v", key, got.byLine)
		}
	}

	// Line 13 shadows pkg via the immediately invoked FuncLit parameter.
	shadowedKey := goUnshadowedCallKey{line: 13, prefix: "pkg", sel: "Fn"}
	if got.byLine[shadowedKey] {
		t.Errorf("did not expect shadowed call %+v to be recorded, got %+v", shadowedKey, got.byLine)
	}
}

type failingRevListReader struct {
	prefix []byte
	offset int
	err    error
}

func (r *failingRevListReader) Read(p []byte) (int, error) {
	if r.offset < len(r.prefix) {
		n := copy(p, r.prefix[r.offset:])
		r.offset += n
		return n, nil
	}
	return 0, r.err
}

func TestScanRevListForShallowBoundary_ConstantMemoryAndFailClosed(t *testing.T) {
	shallowTarget := strings.Repeat("d", 40)
	shallowSet := map[string]struct{}{
		shallowTarget: {},
	}

	// 1. Clean 5,000-line stream scans in O(1) memory without hitting a shallow boundary.
	var cleanBuf bytes.Buffer
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&cleanBuf, "%040x\n", i+1)
	}
	cleanBytes := cleanBuf.Bytes()
	hit, seen, err := scanRevListForShallowBoundary(bytes.NewReader(cleanBytes), shallowSet)
	if err != nil || hit || seen != 5000 {
		t.Fatalf("clean stream: hit=%v seen=%d err=%v, want hit=false seen=5000 err=nil", hit, seen, err)
	}
	var reader bytes.Reader
	allocs := testing.AllocsPerRun(5, func() {
		reader.Reset(cleanBytes)
		h, s, e := scanRevListForShallowBoundary(&reader, shallowSet)
		if e != nil || h || s != 5000 {
			t.Fatalf("unexpected alloc run result: h=%v s=%d e=%v", h, s, e)
		}
	})
	if allocs > 4 {
		t.Fatalf("expected O(1) allocations across 5000 rev-list lines, got %.1f allocs/run", allocs)
	}

	// 2. Mid-stream shallow boundary hit stops immediately without buffering remaining lines.
	midStream := strings.Repeat("a", 40) + "\n" + strings.ToUpper(shallowTarget) + "\r\n" + "not-even-hex-after-hit\n"
	hit, seen, err = scanRevListForShallowBoundary(strings.NewReader(midStream), shallowSet)
	if err != nil || !hit || seen != 2 {
		t.Fatalf("mid-stream hit: hit=%v seen=%d err=%v, want hit=true seen=2 err=nil", hit, seen, err)
	}

	// 3. Malformed SHA, blank line, oversized line (>1024B), and mid-stream I/O error all fail closed.
	for _, tc := range []struct {
		name string
		r    io.Reader
		want error
	}{
		{
			name: "malformed_hex",
			r:    strings.NewReader(strings.Repeat("a", 40) + "\nnot_a_sha\n"),
		},
		{
			name: "blank_line",
			r:    strings.NewReader(strings.Repeat("a", 40) + "\n\n"),
		},
		{
			name: "oversized_line",
			r:    strings.NewReader(strings.Repeat("a", 2048) + "\n"),
			want: bufio.ErrTooLong,
		},
		{
			name: "mid_stream_read_error",
			r: &failingRevListReader{
				prefix: []byte(strings.Repeat("b", 40) + "\n"),
				err:    io.ErrUnexpectedEOF,
			},
			want: io.ErrUnexpectedEOF,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hit, _, err := scanRevListForShallowBoundary(tc.r, shallowSet)
			if err == nil || hit {
				t.Fatalf("expected fail-closed error for %s, got hit=%v err=%v", tc.name, hit, err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("expected error wrapping %v, got %v", tc.want, err)
			}
		})
	}
}

func TestGitRevListIntersectsShallowScrubbed_StreamingAndIncompleteWalk(t *testing.T) {
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(
			os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	repoDir := t.TempDir()
	runGit(repoDir, "init", "-b", "main")
	writeCommit := func(file, body, msg string) string {
		if err := os.WriteFile(filepath.Join(repoDir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(repoDir, "add", file)
		runGit(repoDir, "commit", "-m", msg)
		return strings.ToLower(runGit(repoDir, "rev-parse", "HEAD"))
	}

	mergeBase := writeCommit("base.txt", "base\n", "base")
	indexedSHA := writeCommit("main.txt", "main\n", "indexed")
	runGit(repoDir, "checkout", "-b", "pr", mergeBase)
	c1 := writeCommit("pr.txt", "1\n", "c1")
	c2 := writeCommit("pr.txt", "2\n", "c2")
	headSHA := writeCommit("pr.txt", "3\n", "head")

	ctx := context.Background()

	// 1. Complete walk without hitting shallowSet returns (false, nil).
	hit, err := gitRevListIntersectsShallowScrubbed(ctx, repoDir, mergeBase, indexedSHA, headSHA, map[string]struct{}{
		mergeBase: {},
	}, nil)
	if err != nil || hit {
		t.Fatalf("clean walk: hit=%v err=%v, want hit=false err=nil", hit, err)
	}

	// 2. Shallow boundary hit mid-stream cancels early and returns (true, nil).
	hit, err = gitRevListIntersectsShallowScrubbed(ctx, repoDir, mergeBase, indexedSHA, headSHA, map[string]struct{}{
		c2: {},
	}, nil)
	if err != nil || !hit {
		t.Fatalf("mid-stream shallow hit: hit=%v err=%v, want hit=true err=nil", hit, err)
	}

	// 2b. Pinned boundary env overrides live .git/shallow: poison live .git/shallow at headSHA
	// (which would hide c1 if Git read live .git/shallow) while pinning GIT_SHALLOW_FILE to an
	// absent path so rev-list still traverses c2 -> c1 and detects c1 in shallowSet.
	liveShallow := filepath.Join(repoDir, ".git", "shallow")
	if err := os.WriteFile(liveShallow, []byte(headSHA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pinDir := t.TempDir()
	pinnedEnv := []string{
		"GIT_SHALLOW_FILE=" + filepath.Join(pinDir, "no.shallow"),
		"GIT_GRAFT_FILE=" + filepath.Join(pinDir, "no.grafts"),
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	hit, err = gitRevListIntersectsShallowScrubbed(ctx, repoDir, mergeBase, indexedSHA, headSHA, map[string]struct{}{
		c1: {},
	}, pinnedEnv)
	_ = os.Remove(liveShallow)
	if err != nil || !hit {
		t.Fatalf("pinned boundary override: expected rev-list to ignore live .git/shallow and hit c1, got hit=%v err=%v", hit, err)
	}

	// 3. Empty walk (mergeBase == indexedSHA == headSHA) fails closed as incomplete.
	if hit, err := gitRevListIntersectsShallowScrubbed(ctx, repoDir, headSHA, headSHA, headSHA, map[string]struct{}{
		mergeBase: {},
	}, nil); err == nil || hit {
		t.Fatalf("expected empty rev-list walk to fail closed, got hit=%v err=%v", hit, err)
	}

	// 4. Incomplete walk (missing parent commit object mid-traversal after emitting headSHA and c2)
	// fails closed on non-zero git exit.
	objPath := filepath.Join(repoDir, ".git", "objects", c1[:2], c1[2:])
	if err := os.Chmod(objPath, 0o644); err == nil {
		if err := os.Remove(objPath); err != nil {
			t.Fatalf("remove loose object %s: %v", objPath, err)
		}
	} else {
		t.Fatalf("expected loose commit object at %s: %v", objPath, err)
	}
	if hit, err := gitRevListIntersectsShallowScrubbed(ctx, repoDir, mergeBase, indexedSHA, headSHA, map[string]struct{}{
		mergeBase: {},
	}, nil); err == nil || hit {
		t.Fatalf("expected incomplete walk on missing object to fail closed, got hit=%v err=%v", hit, err)
	}
}
