package ingest

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestRepoDirRootCacheAndSymlinkReplacementImmunity(t *testing.T) {
	repoDir := t.TempDir()
	outsideDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repoDir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "a", "secret_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a", "b", "ok1.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a", "b", "ok2.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "a", "secret_dir", "ok2.txt"), []byte("SYMLINKED_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repoDir, "a", "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(repoDir, "a", "b", "filelink.txt")); err != nil {
		t.Fatal(err)
	}

	root, err := openRepoRoot(repoDir)
	if err != nil {
		t.Fatalf("openRepoRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	cache := newRepoDirRootCache()
	defer cache.Close()

	if info, ok := lstatSafeRegularRepoFileWithDirCache(root, "a/b/ok1.txt", cache); !ok || info == nil {
		t.Fatalf("expected a/b/ok1.txt to pass")
	}
	if _, ok := lstatSafeRegularRepoFileWithDirCache(root, "a/b/filelink.txt", cache); ok {
		t.Fatalf("expected symlinked file inside cached dir to be rejected")
	}
	if _, ok := lstatSafeRegularRepoFileWithDirCache(root, "a/dirlink/secret.txt", cache); ok {
		t.Fatalf("expected symlinked dir to be rejected")
	}
	if _, ok := lstatSafeRegularRepoFileWithDirCache(root, "../outside/secret.txt", cache); ok {
		t.Fatalf("expected parent traversal to be rejected")
	}

	// Concurrent verification under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, ok := lstatSafeRegularRepoFileWithDirCache(root, "a/b/ok1.txt", cache); !ok {
					t.Errorf("concurrent ok1 failed")
				}
				if _, ok := lstatSafeRegularRepoFileWithDirCache(root, "a/dirlink/secret.txt", cache); ok {
					t.Errorf("concurrent dirlink unexpectedly succeeded")
				}
			}
		}()
	}
	wg.Wait()

	// Mid-sync directory-to-symlink replacement immunity:
	// Replace a/b with an in-repo symlink pointing to a/secret_dir. Because
	// repoDirRootCache pins the original directory FD via OpenRoot, subsequent
	// reads under a/b MUST still read from the original pinned directory inode
	// and NEVER follow the newly planted symlink.
	if err := os.Rename(filepath.Join(repoDir, "a", "b"), filepath.Join(repoDir, "a", "b_moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repoDir, "a", "secret_dir"), filepath.Join(repoDir, "a", "b")); err != nil {
		t.Fatal(err)
	}
	_, raw, safeOK, tooLarge, err := readSafeRepoFileWithDirCache(root, "a/b/ok2.txt", 1024, cache)
	if err != nil || !safeOK || tooLarge {
		t.Fatalf("readSafeRepoFileWithDirCache after dir swap: safeOK=%v tooLarge=%v err=%v", safeOK, tooLarge, err)
	}
	if !bytes.Equal(raw, []byte("two")) {
		t.Fatalf("pinned dir cache followed replaced symlink: got %q, want %q", string(raw), "two")
	}
	// A fresh cache (next sync) must reject the replaced symlink directory.
	freshCache := newRepoDirRootCache()
	defer freshCache.Close()
	if _, _, ok, _, _ := readSafeRepoFileWithDirCache(root, "a/b/ok2.txt", 1024, freshCache); ok {
		t.Fatalf("expected fresh sync to reject symlinked directory a/b")
	}
}
