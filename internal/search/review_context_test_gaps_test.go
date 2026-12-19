package search_test

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestReviewContext_TestReachabilityAndBranchGaps(t *testing.T) {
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

	// Base commit: indexed in TreeDB.
	writeFile("pkg/core/service.go", `package core

import "errors"

const SomeConst = 1

type SomeStruct struct {
	Value int
}

func doWork() error {
	return errors.New("boom")
}

func cleanup() {}
func replayWAL() {}

func ExistingTestedFunc(x int) int {
	return x + 1
}

func ExistingIndirectTarget(x int) int {
	return x + 2
}

func ExistingWrapper(x int) int {
	return ExistingIndirectTarget(x)
}

func PRTestedFunc(x int) int {
	return x + 3
}

func PRIndirectTarget(x int) int {
	return x + 4
}

func PRWrapper(x int) int {
	return PRIndirectTarget(x)
}

func UntestedModifiedFunc(ch <-chan struct{}) error {
	if err := doWork(); err != nil {
		return err
	}
	_ = ch
	return nil
}

func RemovedUnusedFunc() int {
	return 99
}
`)
	writeFile("pkg/core/existing_test.go", `package core

import "testing"

func TestExistingDirect(t *testing.T) {
	if ExistingTestedFunc(1) == 0 {
		t.Fatal("zero")
	}
}
`)
	writeFile("pkg/core/existing_indirect_test.go", `package core

import "testing"

func TestExistingIndirect(t *testing.T) {
	if ExistingWrapper(1) == 0 {
		t.Fatal("zero")
	}
}
`)
	writeFile("pkg/core/pr_modified_test.go", `package core

import "testing"

func TestPRModifiedPlaceholder(t *testing.T) {
	if 1 == 0 {
		t.Fatal("nope")
	}
}
`)
	writeFile("pkg/core/worker.py", `def py_unchanged():
    return 1
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base commit")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Index TreeDB at baseSHA.
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// PR commit (unindexed overlay path): modifies prod symbols, modifies/adds tests, adds high-risk branches.
	runGitCommit(t, repoDir, "checkout", "-b", "feat/test-gaps")
	writeFile("pkg/core/service.go", `package core

import "errors"

const SomeConst = 2

type SomeStruct struct {
	Value int
	Extra string
}

func doWork() error {
	return errors.New("boom")
}

func cleanup() {}
func replayWAL() {}

func ExistingTestedFunc(x int) int {
	if err := doWork(); err != nil {
		return -1
	}
	return x + 10
}

func ExistingIndirectTarget(x int) int {
	return x + 20
}

func ExistingWrapper(x int) int {
	return ExistingIndirectTarget(x)
}

func PRTestedFunc(x int) int {
	defer cleanup()
	if err := doWork(); err != nil {
		return -1
	}
	return x + 30
}

func PRIndirectTarget(x int) int {
	return x + 40
}

func PRWrapper(x int) int {
	return PRIndirectTarget(x)
}

func UntestedModifiedFunc(ch <-chan struct{}) error {
	if err := doWork(); err != nil {
		return err
	}
	// if err != nil { defer cleanup(); select { case <-ch: }; recover() }
	_ = "if err != nil defer select recover replay"
	defer func() {
		_ = recover()
	}()
	if err := doWork(); err != nil {
		return err
	}
	select {
	case <-ch:
		replayWAL()
	default:
	}
	return nil
}

func UntestedNewFunc() error {
	if err := doWork(); err != nil {
		return err
	}
	return nil
}
`)
	writeFile("pkg/core/pr_modified_test.go", `package core

import "testing"

func TestPRModified(t *testing.T) {
	if PRTestedFunc(1) == 0 {
		t.Fatal("zero")
	}
}
`)
	writeFile("pkg/core/pr_added_test.go", `package core

import "testing"

func TestPRAddedIndirect(t *testing.T) {
	if PRWrapper(1) == 0 {
		t.Fatal("zero")
	}
}
`)
	writeFile("pkg/core/worker.py", `def py_unchanged():
    return 1

def py_untested_risky(err):
    # if err is not None:
    if err is not None:
        return replay_batch(err)
    return 0
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "pr changes with test reachability and risky branches")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Switch back to main to guarantee zero reliance on working tree.
	runGitCommit(t, repoDir, "checkout", "main")

	eng := search.NewEngine(st)
	ctx := context.Background()

	// 1. Default (IncludeTests omitted => true): verify reachability and uncovered branches.
	resp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	if resp.TestCoverage == nil {
		t.Fatalf("expected non-nil TestCoverage when IncludeTests is default true")
	}
	tc := resp.TestCoverage

	// Verify #537 fields remain preserved.
	foundPublicAPI := false
	for _, cs := range resp.ChangedSymbols {
		if cs.Name == "ExistingTestedFunc" && cs.IsPublicAPI {
			foundPublicAPI = true
		}
	}
	if !foundPublicAPI {
		t.Errorf("expected #537 IsPublicAPI=true on ExistingTestedFunc, got %+v", resp.ChangedSymbols)
	}

	// pr_test_callers: modified & added PR tests (1-hop and 2-hop).
	for _, want := range []string{"pkg/core/pr_added_test.go", "pkg/core/pr_modified_test.go"} {
		if !slices.Contains(tc.PRTestCallers, want) {
			t.Errorf("expected %q in pr_test_callers, got %v", want, tc.PRTestCallers)
		}
	}
	// existing_test_callers: untouched existing tests (1-hop and 2-hop).
	for _, want := range []string{"pkg/core/existing_indirect_test.go", "pkg/core/existing_test.go"} {
		if !slices.Contains(tc.ExistingTestCallers, want) {
			t.Errorf("expected %q in existing_test_callers, got %v", want, tc.ExistingTestCallers)
		}
	}
	// Disjointness invariant.
	for _, p := range tc.PRTestCallers {
		if slices.Contains(tc.ExistingTestCallers, p) {
			t.Errorf("test file %q appeared in both pr_test_callers and existing_test_callers", p)
		}
	}

	// untested_changed_symbols.
	for _, want := range []string{"UntestedModifiedFunc", "UntestedNewFunc", "py_untested_risky"} {
		if !slices.Contains(tc.UntestedChangedSymbols, want) {
			t.Errorf("expected %q in untested_changed_symbols, got %v", want, tc.UntestedChangedSymbols)
		}
	}
	for _, forbidden := range []string{
		"ExistingTestedFunc",
		"ExistingIndirectTarget",
		"PRTestedFunc",
		"PRIndirectTarget",
		"RemovedUnusedFunc",
		"SomeConst",
		"SomeStruct",
	} {
		if slices.Contains(tc.UntestedChangedSymbols, forbidden) {
			t.Errorf("did not expect %q in untested_changed_symbols, got %v", forbidden, tc.UntestedChangedSymbols)
		}
	}

	// Uncovered branch hints: check helper.
	hasBranch := func(path, sym, kind string) bool {
		for _, h := range tc.UncoveredBranches {
			if h.Path == path && h.Symbol == sym && h.Kind == kind {
				return true
			}
		}
		return false
	}

	// Go AST hints inside UntestedModifiedFunc (0 pr_test_callers).
	for _, kind := range []string{"err_check", "select", "defer", "recover", "replay"} {
		if !hasBranch("pkg/core/service.go", "UntestedModifiedFunc", kind) {
			t.Errorf("expected uncovered branch (%s) in UntestedModifiedFunc, got %+v", kind, tc.UncoveredBranches)
		}
	}
	// Only the newly added `if err := doWork(); err != nil` inside UntestedModifiedFunc may be flagged (not the pre-existing one).
	untestedErrChecks := 0
	for _, h := range tc.UncoveredBranches {
		if h.Path == "pkg/core/service.go" && h.Symbol == "UntestedModifiedFunc" && h.Kind == "err_check" {
			untestedErrChecks++
		}
		// Comments and strings MUST NOT be flagged in Go.
		if strings.HasPrefix(strings.TrimSpace(h.Snippet), "//") || strings.Contains(h.Snippet, `"if err != nil defer select recover replay"`) {
			t.Errorf("comment or string literal must not be flagged as uncovered branch: %+v", h)
		}
		if strings.HasPrefix(strings.TrimSpace(h.Snippet), "#") {
			t.Errorf("python comment line must not be flagged as uncovered branch: %+v", h)
		}
	}
	if untestedErrChecks != 1 {
		t.Errorf("expected exactly 1 newly added err_check in UntestedModifiedFunc (skipping pre-existing line), got %d: %+v", untestedErrChecks, tc.UncoveredBranches)
	}
	// ExistingTestedFunc has 0 pr_test_callers, so its newly added err_check MUST be flagged.
	if !hasBranch("pkg/core/service.go", "ExistingTestedFunc", "err_check") {
		t.Errorf("expected uncovered err_check in ExistingTestedFunc (0 pr_test_callers), got %+v", tc.UncoveredBranches)
	}
	// UntestedNewFunc has 0 pr_test_callers, so its newly added err_check MUST be flagged.
	if !hasBranch("pkg/core/service.go", "UntestedNewFunc", "err_check") {
		t.Errorf("expected uncovered err_check in UntestedNewFunc, got %+v", tc.UncoveredBranches)
	}
	// PRTestedFunc HAS pr_test_callers, so none of its newly added branches may be flagged.
	for _, h := range tc.UncoveredBranches {
		if h.Symbol == "PRTestedFunc" {
			t.Errorf("symbol PRTestedFunc has pr_test_callers and must not emit uncovered branch hints: %+v", h)
		}
	}
	// Non-Go bounded token pattern hints in worker.py.
	if !hasBranch("pkg/core/worker.py", "py_untested_risky", "err_check") {
		t.Errorf("expected uncovered err_check in py_untested_risky, got %+v", tc.UncoveredBranches)
	}
	if !hasBranch("pkg/core/worker.py", "py_untested_risky", "replay") {
		t.Errorf("expected uncovered replay in py_untested_risky, got %+v", tc.UncoveredBranches)
	}

	// Wire JSON contract check.
	wire, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	wireStr := string(wire)
	for _, key := range []string{`"test_coverage"`, `"pr_test_callers"`, `"existing_test_callers"`, `"untested_changed_symbols"`, `"uncovered_branches"`} {
		if !strings.Contains(wireStr, key) {
			t.Errorf("expected JSON key %s on wire, got: %s", key, wireStr)
		}
	}

	// 2. IncludeTests == false must omit TestCoverage entirely.
	incFalse := false
	noTestResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:      baseSHA,
		Ref:          headSHA,
		IncludeTests: &incFalse,
	})
	if err != nil {
		t.Fatalf("ReviewContext(IncludeTests=false): %v", err)
	}
	if noTestResp.TestCoverage != nil {
		t.Fatalf("expected nil TestCoverage when IncludeTests=false, got %+v", noTestResp.TestCoverage)
	}
	noTestWire, err := json.Marshal(noTestResp)
	if err != nil {
		t.Fatalf("json.Marshal(IncludeTests=false): %v", err)
	}
	if strings.Contains(string(noTestWire), `"test_coverage"`) {
		t.Fatalf("expected test_coverage omitted from JSON when IncludeTests=false, got: %s", string(noTestWire))
	}

	// 3. 25-hint cap and deterministic ordering.
	runGitCommit(t, repoDir, "checkout", "feat/test-gaps")
	var b strings.Builder
	b.WriteString("package core\n\nfunc ManyUncoveredBranches() error {\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "\tif err := doWork(); err != nil { // branch %02d\n\t\treturn err\n\t}\n", i)
	}
	b.WriteString("\treturn nil\n}\n")
	writeFile("pkg/core/many_branches.go", b.String())
	runGitCommit(t, repoDir, "add", "pkg/core/many_branches.go")
	runGitCommit(t, repoDir, "commit", "-m", "add 30 uncovered branches")
	capSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")
	runGitCommit(t, repoDir, "checkout", "main")

	capResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: headSHA,
		Ref:     capSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(cap): %v", err)
	}
	if capResp.TestCoverage == nil {
		t.Fatalf("expected non-nil TestCoverage for cap test")
	}
	if len(capResp.TestCoverage.UncoveredBranches) != 25 {
		t.Fatalf("expected 25 uncovered branch hints (cap), got %d", len(capResp.TestCoverage.UncoveredBranches))
	}
	if !capResp.TestCoverage.Truncated {
		t.Fatalf("expected Truncated=true when uncovered branches exceed 25")
	}
	for i := 1; i < len(capResp.TestCoverage.UncoveredBranches); i++ {
		prev := capResp.TestCoverage.UncoveredBranches[i-1]
		cur := capResp.TestCoverage.UncoveredBranches[i]
		if prev.Path > cur.Path || (prev.Path == cur.Path && prev.Line > cur.Line) {
			t.Fatalf("uncovered_branches not deterministically sorted: prev=%+v cur=%+v", prev, cur)
		}
	}

	// Verify a newly added `case <-ch:` inside an unchanged existing select is still flagged.
	runGitCommit(t, repoDir, "checkout", "-b", "feat-existing-select", "main")
	writeFile("pkg/core/waiter.go", `package core

func WaitExisting(a, b <-chan struct{}) {
	select {
	case <-a:
		return
	}
}
`)
	runGitCommit(t, repoDir, "add", "pkg/core/waiter.go")
	runGitCommit(t, repoDir, "commit", "-m", "add existing select")
	selBaseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	writeFile("pkg/core/waiter.go", `package core

func WaitExisting(a, b <-chan struct{}) {
	select {
	case <-a:
		return
	case <-b:
		return
	}
}
`)
	runGitCommit(t, repoDir, "add", "pkg/core/waiter.go")
	runGitCommit(t, repoDir, "commit", "-m", "add case to existing select")
	selHeadSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")
	runGitCommit(t, repoDir, "checkout", "main")

	selResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: selBaseSHA,
		Ref:     selHeadSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(existing select): %v", err)
	}
	if selResp.TestCoverage == nil || len(selResp.TestCoverage.UncoveredBranches) == 0 {
		t.Fatalf("expected uncovered branch hint for new case in existing select, got %+v", selResp.TestCoverage)
	}
	foundCase := false
	for _, h := range selResp.TestCoverage.UncoveredBranches {
		if h.Path == "pkg/core/waiter.go" && h.Kind == "select" && h.Line == 7 {
			foundCase = true
		}
	}
	if !foundCase {
		t.Fatalf("expected select hint at pkg/core/waiter.go:7, got %+v", selResp.TestCoverage.UncoveredBranches)
	}

	// Verify standalone blocking channel send `ch <- v` is detected as a channel-wait hint.
	runGitCommit(t, repoDir, "checkout", "-b", "feat-chan-send", "main")
	writeFile("pkg/core/sender.go", `package core

func SendVal(ch chan<- int, v int) {
	ch <- v
}
`)
	runGitCommit(t, repoDir, "add", "pkg/core/sender.go")
	runGitCommit(t, repoDir, "commit", "-m", "add blocking channel send")
	sendHeadSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")
	runGitCommit(t, repoDir, "checkout", "main")

	sendResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     sendHeadSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(chan send): %v", err)
	}
	if sendResp.TestCoverage == nil {
		t.Fatalf("expected non-nil TestCoverage for channel send")
	}
	foundSend := false
	for _, h := range sendResp.TestCoverage.UncoveredBranches {
		if h.Path == "pkg/core/sender.go" && h.Kind == "select" && h.Line == 4 {
			foundSend = true
		}
	}
	if !foundSend {
		t.Fatalf("expected select hint for blocking send at pkg/core/sender.go:4, got %+v", sendResp.TestCoverage.UncoveredBranches)
	}
}
