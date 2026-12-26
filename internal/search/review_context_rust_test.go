package search_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestReviewContext_RustImplTraitPubUseSelfMacrosAndTests(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Base commit: Rust crate with trait, pub use re-export, impl Trait for Type,
	// custom macro, and integration test.
	writeFile("src/engine.rs", `pub trait StorageEngine {
    fn compact(&self) -> Result<(), String>;
}

pub fn open_engine() -> usize {
    1
}
`)
	writeFile("src/lib.rs", `pub mod engine;
pub mod wal;
pub mod consumer;
pub use crate::engine::open_engine as boot_api;
`)
	writeFile("src/consumer.rs", `use crate::boot_api;

pub fn start_app() -> usize {
    boot_api()
}
`)
	writeFile("src/wal.rs", `use crate::engine::{StorageEngine, open_engine as boot_engine};

pub struct WalStore;

impl StorageEngine for WalStore {
    fn compact(&self) -> Result<(), String> {
        let _ = boot_engine();
        Ok(())
    }
}
`)
	writeFile("tests/engine_test.rs", `use mycrate::engine::open_engine;

#[test]
fn test_open_engine() {
    assert_eq!(open_engine(), 1);
}
`)

	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base rust repo")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Head commit: add #[must_use] attribute + error branch to open_engine and modify StorageEngine.
	writeFile("src/engine.rs", `pub trait StorageEngine {
    fn compact(&self, force: bool) -> Result<(), String>;
}

#[must_use]
pub fn open_engine() -> usize {
    let res: Result<usize, &str> = Ok(2);
    if res.is_err() {
        return 0;
    }
    2
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "update rust engine")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	incTests := true
	res, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef:      baseSHA,
		Ref:          headSHA,
		Depth:        2,
		IncludeTests: &incTests,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	if res.Snapshot == nil || res.Snapshot.Drift {
		t.Fatalf("expected verified drift=false snapshot, got %+v", res.Snapshot)
	}

	// 1. Attribute change on open_engine must show in HeadSig / SignatureChanged.
	sawAttr := false
	for _, cs := range res.ChangedSymbols {
		if cs.Name == "open_engine" && cs.SignatureChanged && strings.Contains(cs.HeadSig, "#[must_use]") && !strings.Contains(cs.BaseSig, "#[must_use]") {
			sawAttr = true
		}
	}
	if !sawAttr {
		t.Fatalf("expected open_engine HeadSig to include #[must_use], got %+v", res.ChangedSymbols)
	}

	// 2. Impact must find untouched callers in src/lib.rs (renamed pub use),
	//    src/consumer.rs (2-hop consumer via renamed pub use), and src/wal.rs (impl StorageEngine & alias).
	callerPaths := make(map[string]bool)
	for _, c := range res.Impact.UntouchedCallers {
		callerPaths[c.Path] = true
	}
	for _, want := range []string{"src/lib.rs", "src/consumer.rs", "src/wal.rs"} {
		if !callerPaths[want] {
			t.Errorf("missing untouched Rust caller %q; got callers=%+v", want, res.Impact.UntouchedCallers)
		}
	}

	// 3. Test coverage must classify tests/engine_test.rs as an existing test caller.
	if res.TestCoverage == nil || !slices.Contains(res.TestCoverage.ExistingTestCallers, "tests/engine_test.rs") {
		t.Fatalf("expected tests/engine_test.rs in ExistingTestCallers, got %+v", res.TestCoverage)
	}
}
