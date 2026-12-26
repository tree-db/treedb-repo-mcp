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

func TestReviewContext_PythonCallersInheritanceValueRefsConftestAndDecoratorDiff(t *testing.T) {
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

	// Base commit: multi-package Python repo with Temporal-style callable value-ref,
	// class inheritance + super() call, aliased imports, conftest.py fixture, and tests.
	writeFile("app/core/locks.py", `def acquire_v3_lock(job_id: str) -> bool:
    return bool(job_id)

class BaseCoordinator:
    async def _async_update_data(self) -> dict:
        return {}
`)
	writeFile("app/workflows/pipeline.py", `from app.core.locks import acquire_v3_lock as lock_activity, BaseCoordinator

class VizioCoordinator(BaseCoordinator):
    async def _async_update_data(self) -> dict:
        return await super()._async_update_data()

def run_workflow(wf):
    return wf.execute_activity(lock_activity)
`)
	writeFile("conftest.py", `import pytest
from app.core.locks import acquire_v3_lock

@pytest.fixture
def lock_helper():
    return acquire_v3_lock("seed")
`)
	writeFile("tests/test_locks.py", `from app.core.locks import acquire_v3_lock

def test_lock_basic():
    assert acquire_v3_lock("abc")
`)

	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base python repo")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Index baseSHA in TreeDB.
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

	// Head commit: modify acquire_v3_lock (add decorator + asyncio.gather branch)
	// and BaseCoordinator._async_update_data without touching pipeline.py or tests.
	writeFile("app/core/locks.py", `import asyncio

@traced
def acquire_v3_lock(job_id: str, force: bool = False) -> bool:
    if force:
        return True
    return bool(job_id)

class BaseCoordinator:
    async def _async_update_data(self) -> dict:
        try:
            return await asyncio.gather()
        except RuntimeError:
            return {}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "update python lock and coordinator")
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

	// 1. Decorator change must be preserved in HeadSig independently of parameter changes.
	foundLockSig := false
	for _, sym := range res.ChangedSymbols {
		if sym.QualifiedName == "acquire_v3_lock" &&
			sym.SignatureChanged &&
			strings.Contains(sym.HeadSig, "@traced") &&
			!strings.Contains(sym.BaseSig, "@traced") {
			foundLockSig = true
		}
	}
	if !foundLockSig {
		t.Fatalf("expected acquire_v3_lock SignatureChanged=true with @traced in HeadSig (not BaseSig), got %+v", res.ChangedSymbols)
	}

	// 2. Untouched callers must include BOTH Temporal-style callable value-ref
	//    (run_workflow via aliased lock_activity) AND subclass super() caller (VizioCoordinator._async_update_data).
	if res.Impact == nil {
		t.Fatalf("expected non-nil impact")
	}
	hasCaller := func(path, callerQual string) bool {
		for _, c := range res.Impact.UntouchedCallers {
			if c.Path == path && c.CallerQualifiedName == callerQual {
				return true
			}
		}
		return false
	}
	if !hasCaller("app/workflows/pipeline.py", "run_workflow") {
		t.Fatalf("expected untouched caller run_workflow via aliased callable value-ref; got %+v", res.Impact.UntouchedCallers)
	}
	if !hasCaller("app/workflows/pipeline.py", "VizioCoordinator._async_update_data") {
		t.Fatalf("expected untouched caller VizioCoordinator._async_update_data via super(); got %+v", res.Impact.UntouchedCallers)
	}

	// 3. Test coverage must classify BOTH conftest.py and tests/test_locks.py as existing test callers,
	//    and flag asyncio.gather / except uncovered branches inside BaseCoordinator._async_update_data.
	if res.TestCoverage == nil {
		t.Fatalf("expected non-nil test_coverage")
	}
	if !slices.Contains(res.TestCoverage.ExistingTestCallers, "conftest.py") {
		t.Fatalf("expected conftest.py in ExistingTestCallers, got %+v", res.TestCoverage.ExistingTestCallers)
	}
	if !slices.Contains(res.TestCoverage.ExistingTestCallers, "tests/test_locks.py") {
		t.Fatalf("expected tests/test_locks.py in ExistingTestCallers, got %+v", res.TestCoverage.ExistingTestCallers)
	}
	hasSelectHint := false
	hasErrHint := false
	for _, h := range res.TestCoverage.UncoveredBranches {
		if h.Path == "app/core/locks.py" && h.Kind == "select" {
			hasSelectHint = true
		}
		if h.Path == "app/core/locks.py" && h.Kind == "err_check" {
			hasErrHint = true
		}
	}
	if !hasSelectHint || !hasErrHint {
		t.Fatalf("expected asyncio.gather (select) and except (err_check) uncovered branch hints, got %+v", res.TestCoverage.UncoveredBranches)
	}
}
