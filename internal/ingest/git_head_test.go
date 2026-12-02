package ingest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveGitHeadFastMatchesGitRevParse(t *testing.T) {
	ctx := context.Background()
	nonGit := t.TempDir()
	if sha, ok := ResolveGitHeadFast(ctx, nonGit); ok || sha != "" {
		t.Fatalf("expected non-git dir to return empty, got (%q, %v)", sha, ok)
	}

	repo := t.TempDir()
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	run(repo, "init", "-q")
	sub := filepath.Join(repo, "pkg", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(repo, "add", ".")
	run(repo, "commit", "-q", "-m", "initial")

	want := run(repo, "rev-parse", "HEAD")

	// 1. Loose ref at repo root.
	if got, ok := ResolveGitHeadFast(ctx, repo); !ok || got != want {
		t.Fatalf("loose ref root: got (%q, %v), want (%q, true)", got, ok, want)
	}
	// 2. Subdirectory inside repo.
	if got, ok := ResolveGitHeadFast(ctx, sub); !ok || got != want {
		t.Fatalf("subdir: got (%q, %v), want (%q, true)", got, ok, want)
	}
	// 3. Packed refs (after git pack-refs --all --prune).
	run(repo, "pack-refs", "--all", "--prune")
	if got, ok := ResolveGitHeadFast(ctx, repo); !ok || got != want {
		t.Fatalf("packed ref: got (%q, %v), want (%q, true)", got, ok, want)
	}
	// 4. Linked worktree.
	wt := filepath.Join(t.TempDir(), "wt")
	run(repo, "worktree", "add", "-q", "--detach", wt, "HEAD")
	if got, ok := ResolveGitHeadFast(ctx, wt); !ok || got != want {
		t.Fatalf("worktree detached: got (%q, %v), want (%q, true)", got, ok, want)
	}
	// 5. Detached HEAD in main repo.
	run(repo, "checkout", "-q", "--detach", "HEAD")
	if got, ok := ResolveGitHeadFast(ctx, repo); !ok || got != want {
		t.Fatalf("detached HEAD: got (%q, %v), want (%q, true)", got, ok, want)
	}
}
