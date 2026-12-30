package search_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestReviewContext_DiffSymbolsUntouchedCallersAndBaseRefNeqIndexed(t *testing.T) {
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

	// Commit 1: baseSHA
	writeFile("core.go", `package demo

func Compute(x int) int {
	return helperA(x)
}

func helperA(x int) int {
	return x + 1
}

func helperB(x int) int {
	return x * 2
}

func Obsolete() int {
	return 7
}

func Unchanged() int {
	return 42
}
`)
	writeFile("caller_prod.go", `package demo

func ProdEntry(x int) int {
	return Compute(x)
}

func TopEntry(x int) int {
	return ProdEntry(x)
}

func LegacyCaller() int {
	return Obsolete()
}
`)
	writeFile("caller_touched.go", `package demo

func TouchedCaller(x int) int {
	return Compute(x)
}
`)
	writeFile("core_test.go", `package demo

import "testing"

func TestComputeUntouched(t *testing.T) {
	if Compute(2) == 0 {
		t.Fatal("zero")
	}
}
`)
	writeFile("touched_test.go", `package demo

import "testing"

func TestComputeTouched(t *testing.T) {
	if Compute(3) == 0 {
		t.Fatal("zero")
	}
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base commit")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Commit 2: indexedSHA (different from baseSHA!)
	writeFile("mid.go", `package demo

func MidStep() int {
	return Unchanged()
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "intermediate indexed commit")
	indexedSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Index TreeDB at indexedSHA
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

	// Commit 3: PR head commit on feature branch (NOT re-indexed in TreeDB)
	runGitCommit(t, repoDir, "checkout", "-b", "feat/pr-review")
	writeFile("core.go", `package demo

func Compute(x int, scale int) int {
	return helperB(x) * scale
}

func helperA(x int) int {
	return x + 1
}

func helperB(x int) int {
	return x * 2
}

func NewFeature(v int) int {
	return helperB(v)
}

func Unchanged() int {
	return 42
}
`)
	writeFile("caller_touched.go", `package demo

func TouchedCaller(x int) int {
	return Compute(x, 2)
}
`)
	writeFile("touched_test.go", `package demo

import "testing"

func TestComputeTouched(t *testing.T) {
	if Compute(3, 2) == 0 {
		t.Fatal("zero")
	}
}
`)
	writeFile("added.go", `package demo

func FreshAdded() int {
	return helperB(10)
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "pr changes: change Compute sig/callee, remove Obsolete, add NewFeature & added.go")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Switch working tree back to main so review_context proves zero working-tree reliance/mutation.
	runGitCommit(t, repoDir, "checkout", "main")

	eng := search.NewEngine(st)
	ctx := context.Background()

	// A. BaseRef == baseSHA (!= indexedSHA), Ref == headSHA
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(baseSHA..headSHA): %v", err)
	}

	if res.Snapshot == nil {
		t.Fatalf("expected non-nil snapshot")
	}
	if res.Snapshot.VerifiedCommit != headSHA {
		t.Fatalf("expected verified_commit=%s, got %s", headSHA, res.Snapshot.VerifiedCommit)
	}
	if res.Snapshot.BaseCommit != baseSHA {
		t.Fatalf("expected base_commit=%s, got %s", baseSHA, res.Snapshot.BaseCommit)
	}
	if res.Snapshot.IndexedCommit != indexedSHA {
		t.Fatalf("expected indexed_commit=%s, got %s", indexedSHA, res.Snapshot.IndexedCommit)
	}
	if res.Snapshot.MergeBaseResolved {
		t.Fatalf("expected merge_base_resolved=false when explicit BaseRef is passed")
	}
	if res.Snapshot.Drift {
		t.Fatalf("expected drift=false, got true")
	}
	if res.Snapshot.OverlayFiles < 4 {
		t.Fatalf("expected overlay_files >= 4, got %d", res.Snapshot.OverlayFiles)
	}

	// Verify explicit "drift":false in JSON wire output and compact size (< 30 KB).
	wire, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal review_context: %v", err)
	}
	if !strings.Contains(string(wire), `"drift":false`) {
		t.Fatalf("expected explicit drift:false on wire, got: %s", string(wire))
	}
	if len(wire) >= 30000 {
		t.Fatalf("expected compact JSON < 30KB, got %d B", len(wire))
	}

	// Check changed_files (sorted, accurate statuses & hunks)
	fileByPath := make(map[string]search.ChangedFileSummary, len(res.ChangedFiles))
	for i, cf := range res.ChangedFiles {
		fileByPath[cf.Path] = cf
		if i > 0 && res.ChangedFiles[i-1].Path >= cf.Path {
			t.Fatalf("changed_files not sorted: %+v", res.ChangedFiles)
		}
	}
	for _, want := range []struct {
		path   string
		status string
	}{
		{"added.go", "A"},
		{"caller_touched.go", "M"},
		{"core.go", "M"},
		{"mid.go", "A"},
		{"touched_test.go", "M"},
	} {
		cf, ok := fileByPath[want.path]
		if !ok {
			t.Fatalf("missing changed file %q in %+v", want.path, res.ChangedFiles)
		}
		if cf.Status != want.status {
			t.Fatalf("changed file %q status=%q, want %q", want.path, cf.Status, want.status)
		}
		if cf.AddedLines == 0 && cf.DeletedLines == 0 {
			t.Fatalf("expected non-zero line stats for %q: %+v", want.path, cf)
		}
		if len(cf.Hunks) == 0 {
			t.Fatalf("expected non-empty hunks for %q: %+v", want.path, cf)
		}
	}

	// Check changed_symbols
	symByName := make(map[string]search.ChangedSymbolDelta, len(res.ChangedSymbols))
	for _, cs := range res.ChangedSymbols {
		symByName[cs.Path+":"+cs.Name] = cs
	}
	comp, ok := symByName["core.go:Compute"]
	if !ok {
		t.Fatalf("missing core.go:Compute in changed_symbols: %+v", res.ChangedSymbols)
	}
	if comp.ChangeKind != "modified" || !comp.SignatureChanged {
		t.Fatalf("expected Compute modified+signature_changed=true, got %+v", comp)
	}
	if !strings.Contains(comp.BaseSig, "Compute(x int)") || !strings.Contains(comp.HeadSig, "Compute(x int, scale int)") {
		t.Fatalf("unexpected Compute base/head sigs: base=%q head=%q", comp.BaseSig, comp.HeadSig)
	}
	if !slices.Contains(comp.AddedCallees, "helperB") || !slices.Contains(comp.RemovedCallees, "helperA") {
		t.Fatalf("expected Compute added_callees=[helperB] removed_callees=[helperA], got added=%v removed=%v", comp.AddedCallees, comp.RemovedCallees)
	}

	obs, ok := symByName["core.go:Obsolete"]
	if !ok || obs.ChangeKind != "removed" {
		t.Fatalf("expected core.go:Obsolete change_kind=removed, got %+v (ok=%v)", obs, ok)
	}
	if nf, ok := symByName["core.go:NewFeature"]; !ok || nf.ChangeKind != "added" {
		t.Fatalf("expected core.go:NewFeature change_kind=added, got %+v (ok=%v)", nf, ok)
	}
	if fa, ok := symByName["added.go:FreshAdded"]; !ok || fa.ChangeKind != "added" || !slices.Contains(fa.AddedCallees, "helperB") {
		t.Fatalf("expected added.go:FreshAdded added with callee helperB, got %+v (ok=%v)", fa, ok)
	}
	if _, bad := symByName["core.go:Unchanged"]; bad {
		t.Fatalf("expected core.go:Unchanged to be omitted from changed_symbols, got %+v", res.ChangedSymbols)
	}

	// Check impact: untouched_callers and untouched_test_files
	if res.Impact == nil {
		t.Fatalf("expected non-nil impact")
	}
	if res.Impact.Depth != 2 {
		t.Fatalf("expected depth=2, got %d", res.Impact.Depth)
	}
	foundProdEntry := -1
	foundLegacyCaller := -1
	foundTopEntry := -1
	for i, uc := range res.Impact.UntouchedCallers {
		if uc.Path == "caller_touched.go" || uc.Path == "core.go" || uc.Path == "touched_test.go" || uc.Path == "core_test.go" {
			t.Fatalf("unexpected path in untouched_callers: %+v", uc)
		}
		switch uc.CallerName {
		case "ProdEntry":
			foundProdEntry = i
			if uc.Hop != 1 || !uc.TargetSigChanged || uc.TargetSymbol != "Compute" {
				t.Fatalf("unexpected ProdEntry caller hit: %+v", uc)
			}
		case "LegacyCaller":
			foundLegacyCaller = i
			if uc.Hop != 1 || uc.TargetChangeKind != "removed" || uc.TargetSymbol != "Obsolete" {
				t.Fatalf("unexpected LegacyCaller hit: %+v", uc)
			}
		case "TopEntry":
			foundTopEntry = i
			if uc.Hop != 2 {
				t.Fatalf("unexpected TopEntry hop: %+v", uc)
			}
		}
	}
	if foundProdEntry < 0 || foundLegacyCaller < 0 || foundTopEntry < 0 {
		t.Fatalf("missing expected untouched_callers (ProdEntry=%d LegacyCaller=%d TopEntry=%d): %+v",
			foundProdEntry, foundLegacyCaller, foundTopEntry, res.Impact.UntouchedCallers)
	}
	// Ranking: hop 1 signature_changed (ProdEntry) before hop 1 non-sig-changed (LegacyCaller) before hop 2 (TopEntry).
	if !(foundProdEntry < foundLegacyCaller && foundLegacyCaller < foundTopEntry) {
		t.Fatalf("unexpected caller ranking: ProdEntry=%d LegacyCaller=%d TopEntry=%d (%+v)",
			foundProdEntry, foundLegacyCaller, foundTopEntry, res.Impact.UntouchedCallers)
	}
	if res.Impact.ByDepthCounts["1"] < 2 || res.Impact.ByDepthCounts["2"] < 1 {
		t.Fatalf("unexpected by_depth_counts: %+v", res.Impact.ByDepthCounts)
	}
	if !slices.Contains(res.Impact.UntouchedTestFiles, "core_test.go") {
		t.Fatalf("expected core_test.go in untouched_test_files, got %v", res.Impact.UntouchedTestFiles)
	}
	if slices.Contains(res.Impact.UntouchedTestFiles, "touched_test.go") {
		t.Fatalf("touched_test.go must NOT appear in untouched_test_files, got %v", res.Impact.UntouchedTestFiles)
	}

	// B. Default BaseRef (empty -> defaults to indexedSHA, so mid.go is NOT in changed_files)
	defRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		Ref: headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(default BaseRef): %v", err)
	}
	if defRes.Snapshot.BaseCommit != indexedSHA || defRes.Snapshot.IndexedCommit != "" || !defRes.Snapshot.MergeBaseResolved {
		t.Fatalf("unexpected default base snapshot: %+v", defRes.Snapshot)
	}
	for _, cf := range defRes.ChangedFiles {
		if cf.Path == "mid.go" {
			t.Fatalf("expected mid.go excluded when BaseRef defaults to indexedSHA")
		}
	}

	// C. Depth=1 and IncludeTests=false
	noTests := false
	d1Res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:      baseSHA,
		Ref:          headSHA,
		Depth:        1,
		IncludeTests: &noTests,
	})
	if err != nil {
		t.Fatalf("ReviewContext(depth=1, include_tests=false): %v", err)
	}
	if len(d1Res.Impact.UntouchedTestFiles) != 0 {
		t.Fatalf("expected empty untouched_test_files when include_tests=false, got %v", d1Res.Impact.UntouchedTestFiles)
	}
	for _, uc := range d1Res.Impact.UntouchedCallers {
		if uc.Hop > 1 {
			t.Fatalf("expected only hop 1 callers when depth=1, got %+v", uc)
		}
	}

	// D. MaxCallers truncation cap
	capRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:    baseSHA,
		Ref:        headSHA,
		MaxCallers: 1,
	})
	if err != nil {
		t.Fatalf("ReviewContext(max_callers=1): %v", err)
	}
	if len(capRes.Impact.UntouchedCallers) != 1 || !capRes.Impact.Truncated {
		t.Fatalf("expected 1 caller and truncated=true, got len=%d truncated=%v", len(capRes.Impact.UntouchedCallers), capRes.Impact.Truncated)
	}

	// E. Same commit (base == head) returns clean empty diff
	sameRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: indexedSHA,
		Ref:     indexedSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(same commit): %v", err)
	}
	if len(sameRes.ChangedFiles) != 0 || sameRes.Snapshot.Drift {
		t.Fatalf("expected empty diff for same commit, got %+v", sameRes)
	}
}

func TestReviewContext_RenameAndDelete(t *testing.T) {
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

	writeFile("old_service.go", `package svc

func Process(a int) int {
	return a + 1
}

func HelperStable() int {
	x := 3
	y := 6
	z := x + y
	return z
}
`)
	writeFile("to_delete.go", `package svc

func DroppedAPI() string {
	return "bye"
}
`)
	writeFile("consumer.go", `package svc

func UseAll() int {
	_ = DroppedAPI()
	return Process(5)
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "initial")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	runGitCommit(t, repoDir, "checkout", "-b", "feat/rename-delete")
	runGitCommit(t, repoDir, "mv", "old_service.go", "new_service.go")
	writeFile("new_service.go", `package svc

func Process(a int, b int) int {
	return a + b
}

func HelperStable() int {
	x := 3
	y := 6
	z := x + y
	return z
}
`)
	if err := os.Remove(filepath.Join(repoDir, "to_delete.go")); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "rename service and delete to_delete.go")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")
	runGitCommit(t, repoDir, "checkout", "main")

	eng := search.NewEngine(st)
	res, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(rename+delete): %v", err)
	}

	var sawRename, sawDelete bool
	for _, cf := range res.ChangedFiles {
		if cf.Path == "new_service.go" && cf.Status == "R" && cf.OldPath == "old_service.go" {
			sawRename = true
		}
		if cf.Path == "to_delete.go" && cf.Status == "D" {
			sawDelete = true
		}
	}
	if !sawRename || !sawDelete {
		t.Fatalf("expected rename and delete in changed_files (sawRename=%v sawDelete=%v): %+v", sawRename, sawDelete, res.ChangedFiles)
	}

	var sawProcessSig, sawDroppedRemoved bool
	for _, cs := range res.ChangedSymbols {
		if cs.Name == "Process" && cs.Path == "new_service.go" && cs.SignatureChanged {
			sawProcessSig = true
		}
		if cs.Name == "DroppedAPI" && cs.Path == "to_delete.go" && cs.ChangeKind == "removed" {
			sawDroppedRemoved = true
		}
	}
	if !sawProcessSig || !sawDroppedRemoved {
		t.Fatalf("expected Process sig change and DroppedAPI removed (proc=%v dropped=%v): %+v", sawProcessSig, sawDroppedRemoved, res.ChangedSymbols)
	}
	if res.Impact == nil || len(res.Impact.UntouchedCallers) < 2 {
		t.Fatalf("expected untouched callers in consumer.go for both Process and DroppedAPI, got %+v", res.Impact)
	}
}

func TestReviewContext_FailClosedValidation(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package a\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	eng := search.NewEngine(st)
	ctx := context.Background()

	cases := []struct {
		name string
		opts search.ReviewContextOptions
	}{
		{name: "missing_ref", opts: search.ReviewContextOptions{}},
		{name: "flag_injection_ref", opts: search.ReviewContextOptions{Ref: "--exec=bad"}},
		{name: "flag_injection_base_ref", opts: search.ReviewContextOptions{BaseRef: "-n", Ref: baseSHA}},
		{name: "nonexistent_ref", opts: search.ReviewContextOptions{Ref: "0123456789abcdef0123456789abcdef01234567"}},
		{name: "nonexistent_base_ref", opts: search.ReviewContextOptions{BaseRef: "0123456789abcdef0123456789abcdef01234567", Ref: baseSHA}},
		{name: "negative_depth", opts: search.ReviewContextOptions{Ref: baseSHA, Depth: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := eng.ReviewContext(ctx, tc.opts); err == nil {
				t.Fatalf("expected fail-closed error for %s, got nil", tc.name)
			}
		})
	}

	// Exceeding 500 changed files safety bound must fail closed even when ref == indexedSHA.
	runGitCommit(t, repoDir, "checkout", "-b", "feat/huge")
	for i := 0; i < 505; i++ {
		p := filepath.Join(repoDir, fmt.Sprintf("f_%03d.txt", i))
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "505 files")
	hugeSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Re-sync at hugeSHA so overlay itself is fast-path (0 files), proving review_context
	// independently enforces the 500-file bound on baseSHA..hugeSHA!
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo hugeSHA: %v", err)
	}
	if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     hugeSHA,
	}); err == nil || !strings.Contains(err.Error(), "exceeds safety limit") {
		t.Fatalf("expected fail-closed safety limit error for >500 changed files, got: %v", err)
	}
}

func TestReviewContext_DisablesTextconvAndDecodesQuotedPaths(t *testing.T) {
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

	// Configure a textconv filter that strips `return` lines so a naive git diff
	// without --no-textconv sees zero hunks for return-value edits.
	writeFile(".gitattributes", "*.go diff=strip_return\n")
	runGitCommit(t, repoDir, "config", "diff.strip_return.textconv", "grep -v return")

	tabPath := "core\tfile.go"
	writeFile("plain.go", "package demo\n\nfunc Value() int {\n\treturn 1\n}\n")
	writeFile(tabPath, "package demo\n\nfunc TabValue() int {\n\treturn 10\n}\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	// Body-only edits with unchanged signature and callees.
	writeFile("plain.go", "package demo\n\nfunc Value() int {\n\treturn 2\n}\n")
	writeFile(tabPath, "package demo\n\nfunc TabValue() int {\n\treturn 20\n}\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "body edits")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}

	gotSyms := make(map[string]string, len(resp.ChangedSymbols))
	for _, s := range resp.ChangedSymbols {
		gotSyms[s.Path+":"+s.Name] = s.ChangeKind
	}
	if gotSyms["plain.go:Value"] != "modified" {
		t.Fatalf("expected plain.go:Value modified despite textconv driver, got %+v", resp.ChangedSymbols)
	}
	if gotSyms[tabPath+":TabValue"] != "modified" {
		t.Fatalf("expected %q:TabValue modified via unquoted patch header, got %+v", tabPath, resp.ChangedSymbols)
	}
}

func TestReviewContext_ScrubbedHeadResolutionIgnoresInheritedGitEnv(t *testing.T) {
	tmp := t.TempDir()
	otherRepo := filepath.Join(tmp, "other")
	targetRepo := filepath.Join(tmp, "target")
	if err := os.MkdirAll(otherRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetRepo, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build targetRepo at commit B1, index it, then advance targetRepo to B2.
	runGitCommit(t, targetRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(targetRepo, "a.go"), []byte("package a\n\nfunc Alpha() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, targetRepo, "add", ".")
	runGitCommit(t, targetRepo, "commit", "-m", "B1")
	b1 := runGitCommit(t, targetRepo, "rev-parse", "HEAD")

	// Clone targetRepo at B1 into otherRepo so otherRepo's HEAD equals B1.
	runGitCommit(t, otherRepo, "clone", targetRepo, ".")
	if got := runGitCommit(t, otherRepo, "rev-parse", "HEAD"); got != b1 {
		t.Fatalf("expected otherRepo HEAD=%s, got %s", b1, got)
	}

	cfg, err := config.DefaultConfig(targetRepo)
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

	// Advance targetRepo to B2.
	if err := os.WriteFile(filepath.Join(targetRepo, "a.go"), []byte("package a\n\nfunc Alpha() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, targetRepo, "add", ".")
	runGitCommit(t, targetRepo, "commit", "-m", "B2")
	b2 := runGitCommit(t, targetRepo, "rev-parse", "HEAD")

	// Poison inherited Git location variables to point at otherRepo (still at B1).
	t.Setenv("GIT_DIR", filepath.Join(otherRepo, ".git"))
	t.Setenv("GIT_WORK_TREE", otherRepo)

	eng := search.NewEngine(st)
	resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		Ref: "HEAD",
	})
	if err != nil {
		t.Fatalf("ReviewContext with poisoned GIT_DIR/GIT_WORK_TREE: %v", err)
	}
	if resp.Snapshot == nil || resp.Snapshot.VerifiedCommit != b2 {
		t.Fatalf("expected verified_commit=%s from targetRepo, got %+v", b2, resp.Snapshot)
	}
	if len(resp.ChangedFiles) != 1 || resp.ChangedFiles[0].Path != "a.go" {
		t.Fatalf("expected a.go in changed_files, got %+v", resp.ChangedFiles)
	}
}

func TestReviewContext_CombinedDelta32MiBBudget(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	// Base commit has an 18 MiB file (below 32 MiB individually).
	payload := strings.Repeat("a", 18<<20)
	if err := os.WriteFile(filepath.Join(repoDir, "old.bin"), []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base 18MiB")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Head commit deletes old.bin (18 MiB) and adds new.bin (18 MiB) -> 36 MiB combined.
	if err := os.Remove(filepath.Join(repoDir, "old.bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "new.bin"), []byte(strings.Repeat("b", 18<<20)), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", "-A")
	runGitCommit(t, repoDir, "commit", "-m", "swap 18MiB")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	eng := search.NewEngine(st)
	if _, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	}); err == nil || !strings.Contains(err.Error(), "combined delta") {
		t.Fatalf("expected combined delta safety limit error for 36 MiB diff, got: %v", err)
	}
}

func TestReviewContext_OversizedASTSideReportsIncompleteAnalysis(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	baseSrc := "package demo\n\nfunc KeepMe() int {\n\treturn 42\n}\n"
	if err := os.WriteFile(filepath.Join(repoDir, "big.go"), []byte(baseSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "small base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Grow big.go past the 1 MiB AST limit with comments while keeping KeepMe intact.
	pad := "// " + strings.Repeat("x", 100) + "\n"
	headSrc := baseSrc + strings.Repeat(pad, (1<<20)/len(pad)+64)
	if err := os.WriteFile(filepath.Join(repoDir, "big.go"), []byte(headSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "oversized head")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	eng := search.NewEngine(st)
	// Forward: base parsed, head > 1 MiB -> must NOT report KeepMe as removed.
	fwd, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext forward: %v", err)
	}
	if len(fwd.ChangedSymbols) != 0 {
		t.Fatalf("expected no false removals when head exceeds AST limit, got %+v", fwd.ChangedSymbols)
	}
	if !slices.ContainsFunc(fwd.Notes, func(n string) bool {
		return strings.Contains(n, "incomplete AST analysis") && strings.Contains(n, "big.go")
	}) {
		t.Fatalf("expected incomplete AST analysis note for big.go, got notes=%+v", fwd.Notes)
	}

	// Reverse: base > 1 MiB, head parsed -> must NOT report KeepMe as added.
	rev, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: headSHA,
		Ref:     baseSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext reverse: %v", err)
	}
	if len(rev.ChangedSymbols) != 0 {
		t.Fatalf("expected no false additions when base exceeds AST limit, got %+v", rev.ChangedSymbols)
	}
	if !slices.ContainsFunc(rev.Notes, func(n string) bool {
		return strings.Contains(n, "incomplete AST analysis") && strings.Contains(n, "big.go")
	}) {
		t.Fatalf("expected incomplete AST analysis note in reverse, got notes=%+v", rev.Notes)
	}
}

func TestReviewContext_UntouchedFilterBeforeBudgetAndHopTwoThroughTouched(t *testing.T) {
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

	writeFile("core.go", "package demo\n\nfunc CoreFn(x int) int {\n\treturn x + 1\n}\n")
	// 110 distinct production callers in a touched file (exceeds default 100 fetch cap).
	var touchedBuf strings.Builder
	touchedBuf.WriteString("package demo\n\n")
	for i := 0; i < 110; i++ {
		fmt.Fprintf(&touchedBuf, "func TouchedCaller%03d(x int) int { return CoreFn(x) }\n", i)
	}
	writeFile("touched_callers.go", touchedBuf.String())
	writeFile("untouched_hop2.go", "package demo\n\nfunc UntouchedHopTwo(x int) int {\n\treturn TouchedCaller000(x)\n}\n")
	writeFile("z_untouched_test.go", "package demo\n\nimport \"testing\"\n\nfunc TestCoreFnUntouched(t *testing.T) {\n\t_ = CoreFn(1)\n}\n")

	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	// Modify core.go AND touched_callers.go so the overlay BFS path runs and
	// touched_callers.go is in changedFilesSet.
	writeFile("core.go", "package demo\n\nfunc CoreFn(x int) int {\n\treturn x + 2\n}\n")
	writeFile("touched_callers.go", touchedBuf.String()+"// touched\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "head")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
		Depth:   2,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	if resp.Impact == nil {
		t.Fatalf("expected non-nil impact")
	}
	if !slices.Contains(resp.Impact.UntouchedTestFiles, "z_untouched_test.go") {
		t.Fatalf("expected z_untouched_test.go in untouched_test_files despite 110 touched callers, got %+v", resp.Impact.UntouchedTestFiles)
	}
	foundHop2 := false
	for _, c := range resp.Impact.UntouchedCallers {
		if c.Path == "touched_callers.go" {
			t.Fatalf("touched_callers.go must not appear in untouched_callers")
		}
		if c.CallerName == "UntouchedHopTwo" && c.Hop == 2 {
			foundHop2 = true
		}
	}
	if !foundHop2 {
		t.Fatalf("expected hop-2 UntouchedHopTwo traversed through touched caller, got %+v", resp.Impact.UntouchedCallers)
	}
}

func TestReviewContext_LongDiffLineOver4MiBDoesNotDropFollowingFile(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	if err := os.WriteFile(filepath.Join(repoDir, "a_long.txt"), []byte("short\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "z_code.go"), []byte("package demo\n\nfunc AfterLong() int {\n\treturn 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// First file has a single line > 4 MiB; second file has a body-only Go edit.
	longLine := strings.Repeat("x", (4<<20)+1024) + "\n"
	if err := os.WriteFile(filepath.Join(repoDir, "a_long.txt"), []byte(longLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "z_code.go"), []byte("package demo\n\nfunc AfterLong() int {\n\treturn 2\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "head")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	eng := search.NewEngine(st)
	resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	foundSym := false
	for _, s := range resp.ChangedSymbols {
		if s.Path == "z_code.go" && s.Name == "AfterLong" && s.ChangeKind == "modified" {
			foundSym = true
		}
	}
	if !foundSym {
		t.Fatalf("expected z_code.go:AfterLong modified after >4 MiB line in a_long.txt, got %+v", resp.ChangedSymbols)
	}
}

func TestReviewContext_Round2Regressions(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")
	// Set diff.interHunkContext=10 so an unchanged function between two edited
	// functions would be merged into one hunk without --inter-hunk-context=0.
	runGitCommit(t, repoDir, "config", "diff.interHunkContext", "10")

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

	// Mark *.go -diff so Git treats Go files as binary unless --text is passed.
	writeFile(".gitattributes", "*.go -diff\n")
	writeFile("nodiff.go", "package demo\n\nfunc First() int { return 1 }\nfunc Middle() int { return 2 }\nfunc Third() int { return 3 }\n")
	writeFile("a b.go", "package demo\n\nfunc SpaceFile() int { return 1 }\n")
	writeFile("a b.go\t", "package demo\n\nfunc TabFile() int { return 1 }\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Edit First & Third (leaving Middle untouched) and both space/tab files.
	writeFile("nodiff.go", "package demo\n\nfunc First() int { return 10 }\nfunc Middle() int { return 2 }\nfunc Third() int { return 30 }\n")
	writeFile("a b.go", "package demo\n\nfunc SpaceFile() int { return 2 }\n")
	writeFile("a b.go\t", "package demo\n\nfunc TabFile() int { return 2 }\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "head")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	eng := search.NewEngine(st)
	resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}

	syms := make(map[string]bool)
	for _, s := range resp.ChangedSymbols {
		syms[s.Path+":"+s.Name] = true
	}
	if !syms["nodiff.go:First"] || !syms["nodiff.go:Third"] {
		t.Fatalf("expected nodiff.go First and Third modified under *.go -diff, got %+v", resp.ChangedSymbols)
	}
	if syms["nodiff.go:Middle"] {
		t.Fatalf("expected nodiff.go Middle NOT marked modified with --inter-hunk-context=0, got %+v", resp.ChangedSymbols)
	}
	if !syms["a b.go:SpaceFile"] {
		t.Fatalf("expected 'a b.go:SpaceFile' modified (not merged into tab path), got %+v", resp.ChangedSymbols)
	}
	hunksByFile := make(map[string]int)
	for _, cf := range resp.ChangedFiles {
		hunksByFile[cf.Path] = len(cf.Hunks)
	}
	if hunksByFile["a b.go"] == 0 || hunksByFile["a b.go\t"] == 0 {
		t.Fatalf("expected non-empty hunks for both 'a b.go' and 'a b.go\\t', got %+v", hunksByFile)
	}
}

func TestReviewContext_BoundaryDiffAndPublicAPI(t *testing.T) {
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

	// Base commit: public, internal, nested internal, internal_api, _test.go, and cross-package callers.
	writeFile("pkg/api/client.go", `package api

import (
	"example.com/demo/pkg/kept"
	"example.com/demo/pkg/olddep"
)

func NewClient(x int) int {
	return olddep.DoOld(kept.DoKept(x))
}

func helper(x int) int {
	return x + 1
}
`)
	writeFile("pkg/api/shared_a.go", `package api

import "example.com/demo/pkg/shared"

func SharedA() int {
	return shared.Value()
}
`)
	writeFile("pkg/api/shared_b.go", `package api

import "example.com/demo/pkg/shared"

func SharedB() int {
	return shared.Value()
}
`)
	// Untouched sibling shared_c already imports & calls pkg/existing; adding it in shared_a must not be reported as added.
	writeFile("pkg/api/shared_c.go", `package api

import "example.com/demo/pkg/existing"

func SharedC() int {
	return existing.Value()
}
`)
	writeFile("pkg/api/wrapper.go", `package api

func WrapClient(x int) int {
	return NewClient(x)
}
`)
	writeFile("pkg/api/client_test.go", `package api

func TestHelper() int {
	return helper(1)
}
`)
	writeFile("pkg/consumer/app.go", `package consumer

import "example.com/demo/pkg/api"

func RunApp(x int) int {
	return api.NewClient(x)
}

func runPrivate(x int) int {
	return api.NewClient(x)
}
`)
	writeFile("internal/worker/worker.go", `package worker

import "example.com/demo/pkg/api"

func RunWorker(x int) int {
	return api.NewClient(x)
}
`)
	writeFile("internal/core/engine.go", `package core

func Compute(x int) int {
	return calc(x)
}

func calc(x int) int {
	return x * 2
}
`)
	writeFile("pkg/internal/sub/util.go", `package sub

func SubUtil(x int) int {
	return x
}
`)
	writeFile("pkg/internal_api/pub.go", `package internal_api

func PublicNearInternal(x int) int {
	return x
}
`)
	writeFile("pkg/sidefx/init.go", `package sidefx
`)
	writeFile("README.md", "hello\n")

	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base commit")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Index at baseSHA so head goes through review overlay reuse too.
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

	// Head commit 1: non-AST diff only -> package_graph_delta must be nil/omitted.
	writeFile("README.md", "hello docs\n")
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "docs only")
	docsSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)
	docsResp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     docsSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext docs-only: %v", err)
	}
	if docsResp.PackageGraphDelta != nil {
		t.Fatalf("expected nil package_graph_delta for non-AST diff, got %+v", docsResp.PackageGraphDelta)
	}
	docsJSON, err := json.Marshal(docsResp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(docsJSON), `"package_graph_delta"`) {
		t.Fatalf("expected package_graph_delta omitted on wire for non-AST diff, got %s", docsJSON)
	}

	// Empty diff (base == head) -> package_graph_delta must be nil/omitted.
	emptyResp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     baseSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext empty: %v", err)
	}
	if emptyResp.PackageGraphDelta != nil {
		t.Fatalf("expected nil package_graph_delta for empty diff, got %+v", emptyResp.PackageGraphDelta)
	}

	// Head commit 2: rich boundary diff, aliased imports, shared package retained in sibling, import-only file.
	runGitCommit(t, repoDir, "checkout", "-b", "feat/boundary", baseSHA)
	writeFile("pkg/api/client.go", `package api

import (
	"example.com/demo/pkg/kept"
	nd "example.com/demo/pkg/newdep"
)

func NewClient(x int, scale int) int {
	return nd.DoNew(kept.DoKept(x)) * scale
}

func helper(x int) int {
	return x + 2
}
`)
	// shared_a removes shared (retained in untouched shared_b) and adds existing (already in untouched shared_c).
	writeFile("pkg/api/shared_a.go", `package api

import "example.com/demo/pkg/existing"

func SharedA() int {
	return existing.Value()
}
`)
	writeFile("pkg/api/client_test.go", `package api

func TestHelper() int {
	return helper(2)
}
`)
	writeFile("internal/core/engine.go", `package core

func Compute(x int) int {
	return calc(x) + 1
}

func calc(x int) int {
	return x * 3
}
`)
	writeFile("pkg/internal/sub/util.go", `package sub

func SubUtil(x int) int {
	return x + 1
}
`)
	writeFile("pkg/internal_api/pub.go", `package internal_api

func PublicNearInternal(x int) int {
	return x + 1
}
`)
	// Import-only file with zero symbols.
	writeFile("pkg/api/sidefx.go", `package api

import _ "example.com/demo/pkg/sidefx"
`)
	// Aliased unchanged import call in touched file must NOT produce false removed edge!
	writeFile("pkg/api/aliased_kept.go", `package api

import kp "example.com/demo/pkg/kept"

func KeptAlias(x int) int {
	return kp.DoKept(x) + 1
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "boundary changes")
	// Add kept alias file first in base? Actually let's test unchanged aliased import explicitly below.
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext boundary: %v", err)
	}

	// 1. Check IsPublicAPI on ChangedSymbolDelta.
	wantSymPublic := map[string]bool{
		"pkg/api/client.go:NewClient":                true,
		"pkg/api/client.go:helper":                   false,
		"pkg/api/client_test.go:TestHelper":          false,
		"internal/core/engine.go:Compute":            false,
		"internal/core/engine.go:calc":               false,
		"pkg/internal/sub/util.go:SubUtil":           false,
		"pkg/internal_api/pub.go:PublicNearInternal": true,
	}
	gotSymPublic := make(map[string]bool, len(resp.ChangedSymbols))
	for _, s := range resp.ChangedSymbols {
		gotSymPublic[s.Path+":"+s.Name] = s.IsPublicAPI
	}
	for k, want := range wantSymPublic {
		got, ok := gotSymPublic[k]
		if !ok {
			t.Fatalf("missing changed symbol %s in %+v", k, resp.ChangedSymbols)
		}
		if got != want {
			t.Errorf("symbol %s: is_public_api=%v, want %v", k, got, want)
		}
	}

	// 2. Check IsPublicAPI and CrossesPackageBoundary on UntouchedCallerHit.
	if resp.Impact == nil {
		t.Fatalf("expected non-nil impact")
	}
	type callerExpect struct {
		isPublic bool
		crosses  bool
	}
	wantCallers := map[string]callerExpect{
		"pkg/consumer/app.go:RunApp":          {isPublic: true, crosses: true},
		"pkg/consumer/app.go:runPrivate":      {isPublic: false, crosses: true},
		"internal/worker/worker.go:RunWorker": {isPublic: false, crosses: true},
		"pkg/api/wrapper.go:WrapClient":       {isPublic: true, crosses: false},
	}
	gotCallers := make(map[string]callerExpect, len(resp.Impact.UntouchedCallers))
	for _, c := range resp.Impact.UntouchedCallers {
		gotCallers[c.Path+":"+c.CallerName] = callerExpect{
			isPublic: c.IsPublicAPI,
			crosses:  c.CrossesPackageBoundary,
		}
	}
	for k, want := range wantCallers {
		got, ok := gotCallers[k]
		if !ok {
			t.Fatalf("missing untouched caller %s in %+v", k, resp.Impact.UntouchedCallers)
		}
		if got != want {
			t.Errorf("caller %s: got %+v, want %+v", k, got, want)
		}
	}

	// 3. Check PackageGraphDelta added/removed edges and sorting.
	if resp.PackageGraphDelta == nil {
		t.Fatalf("expected non-nil package_graph_delta")
	}
	if resp.PackageGraphDelta.Truncated {
		t.Fatalf("unexpected truncation: %+v", resp.PackageGraphDelta)
	}
	hasEdge := func(edges []search.PackageEdgeDelta, from, to, kind, sample string) bool {
		for _, ed := range edges {
			if ed.FromPkg == from && ed.ToPkg == to && ed.Kind == kind && (sample == "" || ed.SampleSymbol == sample) {
				return true
			}
		}
		return false
	}
	if !hasEdge(resp.PackageGraphDelta.AddedEdges, "pkg/api", "example.com/demo/pkg/newdep", "imports", "") {
		t.Errorf("expected added import edge to newdep, got %+v", resp.PackageGraphDelta.AddedEdges)
	}
	if !hasEdge(resp.PackageGraphDelta.AddedEdges, "pkg/api", "example.com/demo/pkg/newdep", "calls", "nd.DoNew") {
		t.Errorf("expected added call edge nd.DoNew to newdep, got %+v", resp.PackageGraphDelta.AddedEdges)
	}
	if !hasEdge(resp.PackageGraphDelta.AddedEdges, "pkg/api", "example.com/demo/pkg/sidefx", "imports", "") {
		t.Errorf("expected added blank import edge to sidefx from symbol-less file, got %+v", resp.PackageGraphDelta.AddedEdges)
	}
	if !hasEdge(resp.PackageGraphDelta.RemovedEdges, "pkg/api", "example.com/demo/pkg/olddep", "imports", "") {
		t.Errorf("expected removed import edge to olddep, got %+v", resp.PackageGraphDelta.RemovedEdges)
	}
	if !hasEdge(resp.PackageGraphDelta.RemovedEdges, "pkg/api", "example.com/demo/pkg/olddep", "calls", "olddep.DoOld") {
		t.Errorf("expected removed call edge olddep.DoOld to olddep, got %+v", resp.PackageGraphDelta.RemovedEdges)
	}
	if hasEdge(resp.PackageGraphDelta.AddedEdges, "pkg/api", "example.com/demo/pkg/kept", "imports", "") ||
		hasEdge(resp.PackageGraphDelta.RemovedEdges, "pkg/api", "example.com/demo/pkg/kept", "imports", "") {
		t.Errorf("unchanged kept import should not appear in delta: %+v", resp.PackageGraphDelta)
	}
	if hasEdge(resp.PackageGraphDelta.RemovedEdges, "pkg/api", "example.com/demo/pkg/shared", "imports", "") ||
		hasEdge(resp.PackageGraphDelta.RemovedEdges, "pkg/api", "example.com/demo/pkg/shared", "calls", "") {
		t.Errorf("shared edge retained in untouched shared_b.go must not appear in removed_edges: %+v", resp.PackageGraphDelta.RemovedEdges)
	}
	if hasEdge(resp.PackageGraphDelta.AddedEdges, "pkg/api", "example.com/demo/pkg/existing", "imports", "") ||
		hasEdge(resp.PackageGraphDelta.AddedEdges, "pkg/api", "example.com/demo/pkg/existing", "calls", "") {
		t.Errorf("existing edge already present in untouched shared_c.go must not appear in added_edges: %+v", resp.PackageGraphDelta.AddedEdges)
	}
	if hasEdge(resp.PackageGraphDelta.AddedEdges, "pkg/api", "example.com/demo/pkg/kept", "calls", "") ||
		hasEdge(resp.PackageGraphDelta.RemovedEdges, "pkg/api", "example.com/demo/pkg/kept", "calls", "") {
		t.Errorf("unchanged kept call edge should not appear in delta: %+v", resp.PackageGraphDelta)
	}

	// Verify wire JSON contract.
	wire, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(wire, &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["package_graph_delta"]; !ok {
		t.Fatalf("expected package_graph_delta key in JSON: %s", wire)
	}

	// 4. Verify unchanged aliased import does NOT produce false removed edge when head uses overlay.
	aliasBaseSHA := headSHA
	// Sync at headSHA so next diff tests overlay reuse with unchanged aliased import kp.DoKept.
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo head: %v", err)
	}
	writeFile("pkg/api/aliased_kept.go", `package api

import kp "example.com/demo/pkg/kept"

func KeptAlias(x int) int {
	return kp.DoKept(x) + 42
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "touch aliased file without changing import")
	aliasHeadSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	aliasResp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: aliasBaseSHA,
		Ref:     aliasHeadSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext alias unchanged: %v", err)
	}
	if aliasResp.PackageGraphDelta != nil {
		t.Fatalf("expected nil package_graph_delta when aliased import call is unchanged, got %+v", aliasResp.PackageGraphDelta)
	}

	// 5. Verify 50-edge truncation cap and deterministic ordering.
	var sb strings.Builder
	sb.WriteString("package fanout\n\nimport (\n")
	for i := 54; i >= 0; i-- {
		fmt.Fprintf(&sb, "\t_ \"example.com/demo/p%02d\"\n", i)
	}
	sb.WriteString(")\n")
	writeFile("pkg/fanout/fanout.go", sb.String())
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "add 55 imports")
	fanoutSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	fanoutResp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
		BaseRef: aliasHeadSHA,
		Ref:     fanoutSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext fanout: %v", err)
	}
	if fanoutResp.PackageGraphDelta == nil {
		t.Fatalf("expected non-nil package_graph_delta for fanout")
	}
	if len(fanoutResp.PackageGraphDelta.AddedEdges) != 50 {
		t.Fatalf("expected 50 capped added_edges, got %d", len(fanoutResp.PackageGraphDelta.AddedEdges))
	}
	if !fanoutResp.PackageGraphDelta.Truncated {
		t.Fatalf("expected truncated=true for 55 added edges")
	}
	for i := 1; i < len(fanoutResp.PackageGraphDelta.AddedEdges); i++ {
		prev := fanoutResp.PackageGraphDelta.AddedEdges[i-1]
		cur := fanoutResp.PackageGraphDelta.AddedEdges[i]
		if prev.FromPkg > cur.FromPkg || (prev.FromPkg == cur.FromPkg && prev.ToPkg > cur.ToPkg) {
			t.Fatalf("added_edges not deterministically sorted at %d: %+v > %+v", i, prev, cur)
		}
	}
}

func TestPrepareReviewContext_EvidenceParityAndOverlayStability(t *testing.T) {
	ctx := context.Background()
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

	writeFile("pkg/core.go", `package pkg

func Compute(x int) int {
	return oldHelper(x)
}

func oldHelper(x int) int {
	return x + 1
}

func newHelper(x int, strict bool) int {
	if strict && x < 0 {
		return 0
	}
	return x + 2
}
`)
	writeFile("pkg/callers.go", `package pkg

func DirectCallerA(x int) int {
	return Compute(x)
}

func DirectCallerB(x int) int {
	return oldHelper(x)
}

func TopCaller(x int) int {
	return DirectCallerA(x) + DirectCallerB(x)
}
`)
	writeFile("pkg/core_test.go", `package pkg

import "testing"

func TestCompute(t *testing.T) {
	if Compute(1) == 0 {
		t.Fatal("unexpected")
	}
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Intermediate indexed commit so baseSHA != indexedSHA != headSHA.
	writeFile("pkg/mid.go", `package pkg

func Mid() int { return 7 }
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "indexed mid")
	indexedSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Head commit modifying Compute to call newHelper(x, false) instead of oldHelper(x).
	writeFile("pkg/core.go", `package pkg

func Compute(x int, strict bool) int {
	return newHelper(x, strict)
}

func oldHelper(x int) int {
	return x + 1
}

func newHelper(x int, strict bool) int {
	if strict && x < 0 {
		return 0
	}
	return x + 2
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "head")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Empty-tree commit on top of headSHA for zero-diff len(entries)==0 parity check.
	runGitCommit(t, repoDir, "commit", "--allow-empty", "-m", "empty diff commit")
	emptyCommitSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)

	t.Run("BitForBitParityAndConcurrentEvidenceSafety", func(t *testing.T) {
		baseOpts := search.ReviewContextOptions{
			BaseRef: baseSHA,
			Ref:     headSHA,
		}
		standaloneBase, err := eng.ReviewContext(ctx, baseOpts)
		if err != nil {
			t.Fatalf("ReviewContext(base): %v", err)
		}
		prep, err := eng.PrepareReviewContext(ctx, baseOpts)
		if err != nil {
			t.Fatalf("PrepareReviewContext: %v", err)
		}
		if prep.Response.Evidence != nil {
			t.Fatalf("expected PreparedReviewContext.Response.Evidence == nil, got %+v", prep.Response.Evidence)
		}
		respBytes := search.EstimateReviewContextResponseBytes(prep.Response)
		if respBytes <= 0 || prep.RetainedBytes() <= respBytes {
			t.Fatalf("expected prep.RetainedBytes() (%d) > EstimateReviewContextResponseBytes (%d) > 0", prep.RetainedBytes(), respBytes)
		}

		normBase1 := standaloneBase
		normBase2 := prep.Response
		normBase1.ElapsedMs = 0
		normBase2.ElapsedMs = 0
		if !reflect.DeepEqual(normBase1, normBase2) {
			t.Fatalf("PrepareReviewContext.Response differs from standalone ReviewContext:\nwant=%+v\ngot=%+v", normBase1, normBase2)
		}

		// Compare evidence pages 0 and 1 against standalone ReviewContext, including concurrent execution on shared prep.
		evOpts0 := &search.ReviewEvidenceOptions{PageSize: 1, Offset: 0}
		evOpts1 := &search.ReviewEvidenceOptions{PageSize: 1, Offset: 1}
		standaloneEv0, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef:         baseSHA,
			Ref:             headSHA,
			IncludeEvidence: true,
			Evidence:        evOpts0,
		})
		if err != nil {
			t.Fatalf("standalone ReviewContext(ev0): %v", err)
		}
		standaloneEv1, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef:         baseSHA,
			Ref:             headSHA,
			IncludeEvidence: true,
			Evidence:        evOpts1,
		})
		if err != nil {
			t.Fatalf("standalone ReviewContext(ev1): %v", err)
		}
		if standaloneEv0.Evidence == nil || len(standaloneEv0.Evidence.Candidates) == 0 {
			t.Fatalf("expected non-empty standalone evidence candidates, got %+v", standaloneEv0.Evidence)
		}

		const workers = 8
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func(id int) {
				defer wg.Done()
				opts := evOpts0
				want := standaloneEv0.Evidence
				if id%2 == 1 {
					opts = evOpts1
					want = standaloneEv1.Evidence
				}
				got, cErr := eng.ComputePreparedReviewEvidence(ctx, prep, opts)
				if cErr != nil {
					t.Errorf("worker %d ComputePreparedReviewEvidence: %v", id, cErr)
					return
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("worker %d evidence mismatch:\ngot=%+v\nwant=%+v", id, got, want)
				}
			}(w)
		}
		wg.Wait()
	})

	t.Run("ZeroDiffParityEvenWithoutGraphIndex", func(t *testing.T) {
		// Open a separate store with sync_state set but ZERO graph edges ingested to verify
		// empty diffs return Status=="complete" & Work.Backend=="none" (not "unavailable").
		noIdxCfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		noIdxCfg.DataDir = filepath.Join(t.TempDir(), "data-noidx")
		noIdxCfg.DisableGitHub = true
		noIdxStore, err := store.Open(noIdxCfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer noIdxStore.Close()
		clean := true
		syncedAt := time.Unix(1700000123, 0).UTC()
		if err := noIdxStore.PutSyncState("repo", store.SyncStateRecord{
			HeadSHA:          indexedSHA,
			WorkingTreeClean: &clean,
			BaseInvalidated:  false,
			SyncedAt:         syncedAt,
		}); err != nil {
			t.Fatal(err)
		}
		noIdxEng := search.NewEngine(noIdxStore)
		evOpts := &search.ReviewEvidenceOptions{PageSize: 8, Offset: 2}

		for _, tc := range []struct {
			name string
			base string
			head string
		}{
			{name: "SameCommit", base: headSHA, head: headSHA},
			{name: "EmptyTreeDiff", base: headSHA, head: emptyCommitSHA},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prep, err := noIdxEng.PrepareReviewContext(ctx, search.ReviewContextOptions{
					BaseRef: tc.base,
					Ref:     tc.head,
				})
				if err != nil {
					t.Fatalf("PrepareReviewContext: %v", err)
				}
				ev, err := noIdxEng.ComputePreparedReviewEvidence(ctx, prep, evOpts)
				if err != nil {
					t.Fatalf("ComputePreparedReviewEvidence: %v", err)
				}
				if ev.Status != search.ReviewEvidenceStatusComplete || ev.Work.Backend != "none" || ev.PageSize != 8 || ev.Offset != 2 {
					t.Fatalf("expected complete empty evidence with backend=none, got %+v", ev)
				}
				standalone, err := noIdxEng.ReviewContext(ctx, search.ReviewContextOptions{
					BaseRef:         tc.base,
					Ref:             tc.head,
					IncludeEvidence: true,
					Evidence:        evOpts,
				})
				if err != nil {
					t.Fatalf("standalone ReviewContext: %v", err)
				}
				if !reflect.DeepEqual(ev, standalone.Evidence) {
					t.Fatalf("zero-diff parity mismatch:\ntwo-stage=%+v\nstandalone=%+v", ev, standalone.Evidence)
				}
			})
		}
	})

	t.Run("CrossStageOverlayDriftFailsClosed", func(t *testing.T) {
		origRec, ok, err := st.GetSyncState("repo")
		if err != nil || !ok {
			t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
		}
		t.Cleanup(func() {
			_ = st.PutSyncState("repo", origRec)
		})

		prep, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: baseSHA,
			Ref:     headSHA,
		})
		if err != nil {
			t.Fatalf("PrepareReviewContext: %v", err)
		}

		// Case 1: BaseInvalidated flips true between PrepareReviewContext and ComputePreparedReviewEvidence.
		invRec := origRec
		invRec.BaseInvalidated = true
		if err := st.PutSyncState("repo", invRec); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.ComputePreparedReviewEvidence(ctx, prep, nil); err == nil || !strings.Contains(err.Error(), "base index changed concurrently during query; retry") {
			t.Fatalf("expected fail-closed base-index drift error on BaseInvalidated, got %v", err)
		}

		// Case 2: Base index advances cleanly to headSHA (C2) while prep.ov was built against indexedSHA (C1).
		advRec := origRec
		advRec.HeadSHA = headSHA
		advRec.SyncedAt = origRec.SyncedAt.Add(time.Second)
		if err := st.PutSyncState("repo", advRec); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.ComputePreparedReviewEvidence(ctx, prep, nil); err == nil || !strings.Contains(err.Error(), "base index changed concurrently during query; retry") {
			t.Fatalf("expected fail-closed base-index drift error on advanced HeadSHA, got %v", err)
		}

		// Restore original C1 sync state -> prep becomes valid again.
		if err := st.PutSyncState("repo", origRec); err != nil {
			t.Fatal(err)
		}
		ev, err := eng.ComputePreparedReviewEvidence(ctx, prep, nil)
		if err != nil || ev == nil || len(ev.Candidates) == 0 {
			t.Fatalf("expected ComputePreparedReviewEvidence to succeed once C1 sync state restored, ev=%+v err=%v", ev, err)
		}
	})

	t.Run("RetainedBytesIncludesCommitOverlayEvenOnEmptyDiff", func(t *testing.T) {
		// Create an unindexed commit with a ~64 KiB file relative to indexedSHA,
		// then request BaseRef == Ref == bigOverlaySHA (an empty diff whose response
		// is tiny, while p.ov retains the full 64 KiB commitOverlay).
		var big strings.Builder
		big.WriteString("package pkg\n\n")
		for i := 0; i < 900; i++ {
			fmt.Fprintf(&big, "func OverlayPayloadFunc%03d(x int) int { return x + %d }\n", i, i)
		}
		writeFile("pkg/big_overlay.go", big.String())
		runGitCommit(t, repoDir, "add", ".")
		runGitCommit(t, repoDir, "commit", "-m", "large overlay commit")
		bigOverlaySHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		emptyFastPrep, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: indexedSHA,
			Ref:     indexedSHA,
		})
		if err != nil {
			t.Fatalf("PrepareReviewContext(fast-path): %v", err)
		}

		emptyOverlayPrep, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: bigOverlaySHA,
			Ref:     bigOverlaySHA,
		})
		if err != nil {
			t.Fatalf("PrepareReviewContext(bigOverlay empty diff): %v", err)
		}

		minOverlayDelta := int64(big.Len())
		if emptyOverlayPrep.RetainedBytes() < emptyFastPrep.RetainedBytes()+minOverlayDelta {
			t.Fatalf(
				"expected PreparedReviewContext.RetainedBytes() (%d) to include commitOverlay footprint (>= %d + %d)",
				emptyOverlayPrep.RetainedBytes(), emptyFastPrep.RetainedBytes(), minOverlayDelta,
			)
		}
	})
}

func TestReviewContext_DefaultBaseRefResolvesMergeBaseOnDivergedMain(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	writeMergeBaseFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Commit 1 (mergeBaseSHA): shared ancestor of feature branch and advancing main.
	writeMergeBaseFile("core.go", `package demo

func Compute(x int) int {
	return x + 1
}
`)
	writeMergeBaseFile("caller.go", `package demo

func CallCompute(x int) int {
	return Compute(x)
}
`)
	writeMergeBaseFile("main_touched.go", `package demo

func MainStable() int {
	return 10
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "merge base commit")
	mergeBaseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Feature PR branch off mergeBaseSHA: modifies core.go and adds pr_feature.go.
	runGitCommit(t, repoDir, "checkout", "-b", "feat/pr-merge-base", mergeBaseSHA)
	writeMergeBaseFile("core.go", `package demo

func Compute(x int, scale int) int {
	return (x + 1) * scale
}
`)
	writeMergeBaseFile("pr_feature.go", `package demo

func PRFeature() int {
	return 99
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "pr head commit")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Advance main independently after feat/pr-merge-base branched: adds unrelated_main.go
	// and modifies main_touched.go, then index TreeDB at indexedSHA.
	runGitCommit(t, repoDir, "checkout", "main")
	writeMergeBaseFile("unrelated_main.go", `package demo

func UnrelatedMainOnly() int {
	return 777
}
`)
	writeMergeBaseFile("main_touched.go", `package demo

func MainStable() int {
	return 20
}
`)
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "unrelated commit on main")
	indexedSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	if indexedSHA == mergeBaseSHA || indexedSHA == headSHA {
		t.Fatalf("expected distinct SHAs: mergeBase=%s indexed=%s head=%s", mergeBaseSHA, indexedSHA, headSHA)
	}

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
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo at indexedSHA: %v", err)
	}

	eng := search.NewEngine(st)

	// 1. Default BaseRef == "" on diverged main must anchor diff to mergeBaseSHA..headSHA,
	// excluding target-branch-only commits (unrelated_main.go, main_touched.go).
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		Ref:             headSHA,
		IncludeEvidence: true,
	})
	if err != nil {
		t.Fatalf("ReviewContext(Ref=headSHA, BaseRef=\"\"): %v", err)
	}
	if res.Snapshot == nil {
		t.Fatal("expected non-nil snapshot")
	}
	if res.Snapshot.VerifiedCommit != headSHA {
		t.Fatalf("Snapshot.VerifiedCommit = %s, want %s", res.Snapshot.VerifiedCommit, headSHA)
	}
	if res.Snapshot.BaseCommit != mergeBaseSHA {
		t.Fatalf("Snapshot.BaseCommit = %s, want merge-base %s", res.Snapshot.BaseCommit, mergeBaseSHA)
	}
	if res.Snapshot.IndexedCommit != indexedSHA {
		t.Fatalf("Snapshot.IndexedCommit = %s, want %s", res.Snapshot.IndexedCommit, indexedSHA)
	}
	if !res.Snapshot.MergeBaseResolved {
		t.Fatalf("expected Snapshot.MergeBaseResolved=true when BaseRef is omitted on diverged history")
	}
	if res.Snapshot.Drift {
		t.Fatalf("expected Drift=false, got true")
	}

	var gotPaths []string
	for _, cf := range res.ChangedFiles {
		gotPaths = append(gotPaths, cf.Path)
		if cf.Path == "unrelated_main.go" || cf.Path == "main_touched.go" {
			t.Fatalf("target-branch-only file %q leaked into ChangedFiles: %+v", cf.Path, res.ChangedFiles)
		}
	}
	wantPaths := []string{"core.go", "pr_feature.go"}
	if !reflect.DeepEqual(gotPaths, wantPaths) {
		t.Fatalf("ChangedFiles paths = %v, want %v (full=%+v)", gotPaths, wantPaths, res.ChangedFiles)
	}
	for _, cs := range res.ChangedSymbols {
		if cs.Path == "unrelated_main.go" || cs.Path == "main_touched.go" || cs.Name == "UnrelatedMainOnly" || cs.Name == "MainStable" {
			t.Fatalf("target-branch-only symbol leaked into ChangedSymbols: %+v", cs)
		}
	}
	wireBytes, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	if strings.Contains(string(wireBytes), "unrelated_main.go") || strings.Contains(string(wireBytes), "UnrelatedMainOnly") {
		t.Fatalf("target-branch-only artifact leaked into review_context JSON: %s", wireBytes)
	}
	if !strings.Contains(string(wireBytes), `"merge_base_resolved":true`) {
		t.Fatalf("expected merge_base_resolved:true on wire for implicit merge-base resolution: %s", wireBytes)
	}

	// Verify two-stage PrepareReviewContext + ComputePreparedReviewEvidence stays 100% consistent when BaseRef == "".
	prep, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: headSHA})
	if err != nil {
		t.Fatalf("PrepareReviewContext(BaseRef=\"\"): %v", err)
	}
	if prep.Response.Snapshot == nil || prep.Response.Snapshot.BaseCommit != mergeBaseSHA || prep.Response.Snapshot.IndexedCommit != indexedSHA {
		t.Fatalf("unexpected PrepareReviewContext snapshot: %+v", prep.Response.Snapshot)
	}
	ev, err := eng.ComputePreparedReviewEvidence(ctx, prep, nil)
	if err != nil {
		t.Fatalf("ComputePreparedReviewEvidence(BaseRef=\"\"): %v", err)
	}
	if !reflect.DeepEqual(ev, res.Evidence) {
		t.Fatalf("ComputePreparedReviewEvidence mismatch:\ngot=%+v\nwant=%+v", ev, res.Evidence)
	}

	// 2. Explicit BaseRef != "" continues to perform exact two-commit comparison (indexedSHA..headSHA).
	explicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: indexedSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(explicit BaseRef=indexedSHA): %v", err)
	}
	if explicitRes.Snapshot.BaseCommit != indexedSHA || explicitRes.Snapshot.IndexedCommit != "" || explicitRes.Snapshot.MergeBaseResolved {
		t.Fatalf("unexpected explicit BaseRef snapshot: %+v", explicitRes.Snapshot)
	}
	foundUnrelatedInExplicit := false
	for _, cf := range explicitRes.ChangedFiles {
		if cf.Path == "unrelated_main.go" && cf.Status == "D" {
			foundUnrelatedInExplicit = true
		}
	}
	if !foundUnrelatedInExplicit {
		t.Fatalf("expected explicit two-commit diff indexedSHA..headSHA to report unrelated_main.go deleted, got %+v", explicitRes.ChangedFiles)
	}
}

func TestReviewContext_DefaultBaseRefFailsClosedOnOrphanAndCrissCross(t *testing.T) {
	ctx := context.Background()

	t.Run("OrphanHistoryZeroMergeBases", func(t *testing.T) {
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package demo\n\nfunc MainRoot() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "add", ".")
		runGitCommit(t, repoDir, "commit", "-m", "main root")
		indexedSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		// Create an unrelated orphan branch with 0 common ancestors.
		runGitCommit(t, repoDir, "checkout", "--orphan", "orphan-pr")
		runGitCommit(t, repoDir, "rm", "-rf", ".")
		if err := os.WriteFile(filepath.Join(repoDir, "orphan.go"), []byte("package demo\n\nfunc OrphanFunc() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "add", "orphan.go")
		runGitCommit(t, repoDir, "commit", "-m", "orphan root")
		orphanSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")
		runGitCommit(t, repoDir, "checkout", "main")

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
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}

		eng := search.NewEngine(st)
		if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: orphanSHA}); err == nil || !strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected fail-closed 'review requires one merge base' for orphan branch with empty BaseRef, got: %v", err)
		}

		// Explicit BaseRef still performs exact two-commit comparison without requiring a merge base.
		explicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: indexedSHA,
			Ref:     orphanSHA,
		})
		if err != nil {
			t.Fatalf("expected explicit BaseRef on orphan branch to succeed, got: %v", err)
		}
		if explicitRes.Snapshot == nil || explicitRes.Snapshot.BaseCommit != indexedSHA || explicitRes.Snapshot.VerifiedCommit != orphanSHA {
			t.Fatalf("unexpected explicit BaseRef snapshot on orphan branch: %+v", explicitRes.Snapshot)
		}
	})

	t.Run("CrissCrossAmbiguousMergeBases", func(t *testing.T) {
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "repo")
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "root.go"), []byte("package demo\n\nfunc Root() int { return 0 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "add", ".")
		runGitCommit(t, repoDir, "commit", "-m", "root")
		rootSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		// Branch A1 off rootSHA.
		runGitCommit(t, repoDir, "checkout", "-b", "side-a", rootSHA)
		if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package demo\n\nfunc SideA() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "add", "a.go")
		runGitCommit(t, repoDir, "commit", "-m", "A1")
		a1SHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		// Branch B1 off rootSHA.
		runGitCommit(t, repoDir, "checkout", "-b", "side-b", rootSHA)
		if err := os.WriteFile(filepath.Join(repoDir, "b.go"), []byte("package demo\n\nfunc SideB() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "add", "b.go")
		runGitCommit(t, repoDir, "commit", "-m", "B1")
		b1SHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		// Criss-cross side 1 (main / indexedSHA): merge B1 into A1, plus a main-only file.
		runGitCommit(t, repoDir, "checkout", "main")
		runGitCommit(t, repoDir, "reset", "--hard", a1SHA)
		runGitCommit(t, repoDir, "merge", "--no-ff", "-m", "M1: merge B1 into A1", b1SHA)
		if err := os.WriteFile(filepath.Join(repoDir, "m1.go"), []byte("package demo\n\nfunc MergeOne() int { return 11 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "add", "m1.go")
		runGitCommit(t, repoDir, "commit", "-m", "M1 tip")
		indexedSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		// Criss-cross side 2 (criss-pr / headSHA): merge A1 into B1, plus a PR-only file.
		runGitCommit(t, repoDir, "checkout", "-b", "criss-pr", b1SHA)
		runGitCommit(t, repoDir, "merge", "--no-ff", "-m", "M2: merge A1 into B1", a1SHA)
		if err := os.WriteFile(filepath.Join(repoDir, "m2.go"), []byte("package demo\n\nfunc MergeTwo() int { return 22 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, repoDir, "add", "m2.go")
		runGitCommit(t, repoDir, "commit", "-m", "M2 tip")
		crissHeadSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")
		runGitCommit(t, repoDir, "checkout", "main")

		// Sanity-check that git merge-base --all reports >1 merge bases (A1 and B1).
		mbOut := runGitCommit(t, repoDir, "merge-base", "--all", indexedSHA, crissHeadSHA)
		if lines := strings.Fields(mbOut); len(lines) < 2 {
			t.Fatalf("expected >=2 merge bases in criss-cross fixture, got %v (%q)", lines, mbOut)
		}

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
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}

		eng := search.NewEngine(st)
		if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: crissHeadSHA}); err == nil || !strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected fail-closed 'review requires one merge base' for criss-cross history with empty BaseRef, got: %v", err)
		}

		// Explicit BaseRef resolves cleanly even on criss-cross history.
		explicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: b1SHA,
			Ref:     crissHeadSHA,
		})
		if err != nil {
			t.Fatalf("expected explicit BaseRef on criss-cross history to succeed, got: %v", err)
		}
		if explicitRes.Snapshot == nil || explicitRes.Snapshot.BaseCommit != b1SHA || explicitRes.Snapshot.IndexedCommit != indexedSHA {
			t.Fatalf("unexpected explicit BaseRef snapshot on criss-cross history: %+v", explicitRes.Snapshot)
		}
	})
}

func TestReviewContext_DefaultBaseRefShallowHistoryBoundary(t *testing.T) {
	ctx := context.Background()

	t.Run("ShallowBoundaryHidingSecondCrissCrossMergeBaseFailsClosed", func(t *testing.T) {
		tmp := t.TempDir()
		origDir := filepath.Join(tmp, "origin")
		if err := os.MkdirAll(origDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(origDir, "root.go"), []byte("package demo\n\nfunc Root() int { return 0 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", ".")
		runGitCommit(t, origDir, "commit", "-m", "root")
		rootSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// side-a: root -> baseA
		runGitCommit(t, origDir, "checkout", "-b", "side-a", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "a.go"), []byte("package demo\n\nfunc BaseA() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "a.go")
		runGitCommit(t, origDir, "commit", "-m", "baseA")
		baseASHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// side-b: root -> baseB -> midB
		runGitCommit(t, origDir, "checkout", "-b", "side-b", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "b.go"), []byte("package demo\n\nfunc BaseB() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "b.go")
		runGitCommit(t, origDir, "commit", "-m", "baseB")
		baseBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(origDir, "mid_b.go"), []byte("package demo\n\nfunc MidB() int { return 3 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "mid_b.go")
		runGitCommit(t, origDir, "commit", "-m", "midB")
		midBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// main (indexedSHA): merge(baseA, midB)
		runGitCommit(t, origDir, "checkout", "main")
		runGitCommit(t, origDir, "reset", "--hard", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "indexed merge(baseA, midB)", midBSHA)
		indexedSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// pr (headSHA): merge(baseA, baseB) + pr_only.go
		runGitCommit(t, origDir, "checkout", "-b", "pr", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "head merge(baseA, baseB)", baseBSHA)
		if err := os.WriteFile(filepath.Join(origDir, "pr_only.go"), []byte("package demo\n\nfunc PROnly() int { return 4 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "pr_only.go")
		runGitCommit(t, origDir, "commit", "--amend", "--no-edit")
		headSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")
		runGitCommit(t, origDir, "checkout", "main")

		// Confirm full history has 2 merge bases (baseA and baseB).
		fullBases := strings.Fields(runGitCommit(t, origDir, "merge-base", "--all", indexedSHA, headSHA))
		if len(fullBases) != 2 {
			t.Fatalf("expected 2 merge bases in full history, got %v", fullBases)
		}

		// Create a genuine depth=2 shallow checkout where midB is a shallow graft boundary,
		// cutting off midB -> baseB on the indexed side so git merge-base --all returns ONLY baseA.
		shallowDir := filepath.Join(tmp, "shallow")
		runGitCommit(t, tmp, "-c", "protocol.file.allow=always", "clone", "--depth=2", "--branch", "main", "file://"+origDir, shallowDir)
		runGitCommit(t, shallowDir, "-c", "protocol.file.allow=always", "fetch", "--depth=2", "origin", "pr:refs/heads/pr")

		if got := runGitCommit(t, shallowDir, "rev-parse", "--is-shallow-repository"); got != "true" {
			t.Fatalf("expected shallow repository, got %q", got)
		}
		shallowBases := strings.Fields(runGitCommit(t, shallowDir, "merge-base", "--all", indexedSHA, headSHA))
		if len(shallowBases) != 1 || shallowBases[0] != baseASHA {
			t.Fatalf("expected shallow git merge-base --all to return single baseA (%s), got %v", baseASHA, shallowBases)
		}

		cfg, err := config.DefaultConfig(shallowDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data-shallow-criss")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}

		eng := search.NewEngine(st)

		// Default BaseRef == "" MUST fail closed because midB in baseA..indexedSHA is a shallow boundary.
		if _, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: headSHA}); err == nil ||
			!strings.Contains(err.Error(), "shallow history") || !strings.Contains(err.Error(), "base_ref") {
			t.Fatalf("expected PrepareReviewContext(BaseRef=\"\") to fail closed on shallow boundary hiding second merge base, got: %v", err)
		}
		if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: headSHA}); err == nil ||
			!strings.Contains(err.Error(), "shallow history") || !strings.Contains(err.Error(), "base_ref") {
			t.Fatalf("expected ReviewContext(BaseRef=\"\") to fail closed on shallow boundary hiding second merge base, got: %v", err)
		}

		// Explicit BaseRef != "" MUST continue to perform exact two-commit comparison cleanly.
		explicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: baseASHA,
			Ref:     headSHA,
		})
		if err != nil {
			t.Fatalf("expected explicit BaseRef=%s in shallow repo to succeed, got: %v", baseASHA, err)
		}
		if explicitRes.Snapshot == nil || explicitRes.Snapshot.BaseCommit != baseASHA || explicitRes.Snapshot.IndexedCommit != indexedSHA {
			t.Fatalf("unexpected explicit BaseRef snapshot in shallow repo: %+v", explicitRes.Snapshot)
		}
	})

	t.Run("ShallowBoundaryAtOrBehindMergeBaseSucceeds", func(t *testing.T) {
		tmp := t.TempDir()
		origDir := filepath.Join(tmp, "origin-linear")
		if err := os.MkdirAll(origDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(origDir, "root.go"), []byte("package demo\n\nfunc Root() int { return 0 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", ".")
		runGitCommit(t, origDir, "commit", "-m", "old root")

		if err := os.WriteFile(filepath.Join(origDir, "core.go"), []byte("package demo\n\nfunc Compute(x int) int { return x + 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "core.go")
		runGitCommit(t, origDir, "commit", "-m", "mergeBase")
		mergeBaseSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// PR branch off mergeBaseSHA with multiple commits so streaming rev-list walks a multi-commit chain.
		runGitCommit(t, origDir, "checkout", "-b", "pr", mergeBaseSHA)
		for step := 2; step <= 6; step++ {
			if err := os.WriteFile(filepath.Join(origDir, "core.go"), []byte(fmt.Sprintf("package demo\n\nfunc Compute(x int) int { return x + %d }\n", step)), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitCommit(t, origDir, "add", "core.go")
			runGitCommit(t, origDir, "commit", "-m", fmt.Sprintf("pr step %d", step))
		}
		headSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// Advance main with multiple unrelated commits
		runGitCommit(t, origDir, "checkout", "main")
		for step := 1; step <= 4; step++ {
			if err := os.WriteFile(filepath.Join(origDir, "unrelated_main.go"), []byte(fmt.Sprintf("package demo\n\nfunc MainOnly() int { return %d }\n", step)), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitCommit(t, origDir, "add", "unrelated_main.go")
			runGitCommit(t, origDir, "commit", "-m", fmt.Sprintf("main advance %d", step))
		}
		indexedSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// Shallow clone at depth=6 so mergeBaseSHA itself is the shallow root,
		// with zero shallow boundaries across the 9 commits in (mergeBaseSHA..indexedSHA) U (mergeBaseSHA..headSHA).
		shallowDir := filepath.Join(tmp, "shallow-linear")
		runGitCommit(t, tmp, "-c", "protocol.file.allow=always", "clone", "--depth=6", "--branch", "main", "file://"+origDir, shallowDir)
		runGitCommit(t, shallowDir, "-c", "protocol.file.allow=always", "fetch", "--depth=6", "origin", "pr:refs/heads/pr")

		if got := runGitCommit(t, shallowDir, "rev-parse", "--is-shallow-repository"); got != "true" {
			t.Fatalf("expected shallow repository, got %q", got)
		}

		cfg, err := config.DefaultConfig(shallowDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data-shallow-linear")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}

		eng := search.NewEngine(st)
		res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: headSHA})
		if err != nil {
			t.Fatalf("expected normal shallow checkout reaching mergeBase to succeed, got: %v", err)
		}
		if res.Snapshot == nil || res.Snapshot.BaseCommit != mergeBaseSHA || res.Snapshot.IndexedCommit != indexedSHA {
			t.Fatalf("unexpected snapshot in valid shallow repo: %+v", res.Snapshot)
		}
		if len(res.ChangedFiles) != 1 || res.ChangedFiles[0].Path != "core.go" {
			t.Fatalf("expected only core.go in ChangedFiles, got %+v", res.ChangedFiles)
		}

		// Also verify depth=1 shallow checkout hiding the common ancestor fails closed with shallow+base_ref guidance.
		depth1Dir := filepath.Join(tmp, "shallow-depth1")
		runGitCommit(t, tmp, "-c", "protocol.file.allow=always", "clone", "--depth=1", "--branch", "main", "file://"+origDir, depth1Dir)
		runGitCommit(t, depth1Dir, "-c", "protocol.file.allow=always", "fetch", "--depth=1", "origin", "pr:refs/heads/pr")

		d1Cfg, err := config.DefaultConfig(depth1Dir)
		if err != nil {
			t.Fatal(err)
		}
		d1Cfg.DataDir = filepath.Join(tmp, "data-shallow-depth1")
		d1Cfg.DisableGitHub = true
		d1St, err := store.Open(d1Cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer d1St.Close()
		if _, err := ingest.SyncRepo(ctx, d1St, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo depth1: %v", err)
		}
		d1Eng := search.NewEngine(d1St)
		if _, err := d1Eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: headSHA}); err == nil ||
			!strings.Contains(err.Error(), "review requires one merge base") ||
			!strings.Contains(err.Error(), "shallow history") ||
			!strings.Contains(err.Error(), "base_ref") {
			t.Fatalf("expected depth=1 shallow repo with hidden common ancestor to fail closed with shallow guidance, got: %v", err)
		}
	})

	t.Run("ConcurrentUnshallowAfterMergeBaseRetriesAndRejectsSecondBase", func(t *testing.T) {
		tmp := t.TempDir()
		origDir := filepath.Join(tmp, "origin-race")
		if err := os.MkdirAll(origDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(origDir, "root.go"), []byte("package demo\n\nfunc Root() int { return 0 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", ".")
		runGitCommit(t, origDir, "commit", "-m", "root")
		rootSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "side-a", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "a.go"), []byte("package demo\n\nfunc BaseA() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "a.go")
		runGitCommit(t, origDir, "commit", "-m", "baseA")
		baseASHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "side-b", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "b.go"), []byte("package demo\n\nfunc BaseB() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "b.go")
		runGitCommit(t, origDir, "commit", "-m", "baseB")
		baseBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(origDir, "mid_b.go"), []byte("package demo\n\nfunc MidB() int { return 3 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "mid_b.go")
		runGitCommit(t, origDir, "commit", "-m", "midB")
		midBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "main")
		runGitCommit(t, origDir, "reset", "--hard", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "indexed merge(baseA, midB)", midBSHA)
		indexedSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "pr", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "head merge(baseA, baseB)", baseBSHA)
		if err := os.WriteFile(filepath.Join(origDir, "pr_only.go"), []byte("package demo\n\nfunc PROnly() int { return 4 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "pr_only.go")
		runGitCommit(t, origDir, "commit", "--amend", "--no-edit")
		headSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")
		runGitCommit(t, origDir, "checkout", "main")

		shallowDir := filepath.Join(tmp, "shallow-race")
		runGitCommit(t, tmp, "-c", "protocol.file.allow=always", "clone", "--depth=2", "--branch", "main", "file://"+origDir, shallowDir)
		runGitCommit(t, shallowDir, "-c", "protocol.file.allow=always", "fetch", "--depth=2", "origin", "pr:refs/heads/pr")

		cfg, err := config.DefaultConfig(shallowDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data-shallow-race")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}
		eng := search.NewEngine(st)

		// On attempt 1, git merge-base --all sees only baseA in the truncated graph;
		// before shallow validation inspects .git/shallow, unshallow the checkout so
		// .git/shallow disappears and full history now exposes BOTH {baseA, baseB}.
		hookCalls := 0
		restore := search.SetAfterMergeBaseHookForTest(func() {
			hookCalls++
			if hookCalls == 1 {
				runGitCommit(t, shallowDir, "-c", "protocol.file.allow=always", "fetch", "--unshallow", "origin")
			}
		})
		t.Cleanup(restore)

		if _, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: headSHA}); err == nil ||
			!strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected concurrent unshallow to retry merge-base and reject 2 criss-cross bases, got: %v", err)
		}
		restore()
		if hookCalls != 2 {
			t.Fatalf("expected exactly 2 merge-base attempts across concurrent unshallow (1 shallow + 1 unshallowed), got %d", hookCalls)
		}

		// Explicit BaseRef continues to succeed on the unshallowed checkout.
		if explicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: baseASHA,
			Ref:     headSHA,
		}); err != nil || explicitRes.Snapshot == nil || explicitRes.Snapshot.BaseCommit != baseASHA || explicitRes.Snapshot.IndexedCommit != indexedSHA {
			t.Fatalf("expected explicit BaseRef to succeed after unshallow, res=%+v err=%v", explicitRes.Snapshot, err)
		}

		// Verify continuous concurrent shallow-file churn fails closed cleanly after bounded retries.
		shallowPath := strings.TrimSpace(runGitCommit(t, shallowDir, "rev-parse", "--git-path", "shallow"))
		if !filepath.IsAbs(shallowPath) {
			shallowPath = filepath.Join(shallowDir, shallowPath)
		}
		t.Cleanup(func() { _ = os.Remove(shallowPath) })
		churnCalls := 0
		restoreChurn := search.SetAfterMergeBaseHookForTest(func() {
			churnCalls++
			tmpPath := fmt.Sprintf("%s.tmp.%d", shallowPath, churnCalls)
			// Alternate atomically replaced .git/shallow contents on every attempt.
			sha := rootSHA
			if churnCalls%2 == 0 {
				sha = baseASHA
			}
			if wErr := os.WriteFile(tmpPath, []byte(sha+"\n"), 0o644); wErr != nil {
				t.Errorf("write temp shallow: %v", wErr)
				return
			}
			if rErr := os.Rename(tmpPath, shallowPath); rErr != nil {
				t.Errorf("rename temp shallow: %v", rErr)
			}
		})
		t.Cleanup(restoreChurn)

		if _, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: headSHA}); err == nil ||
			!strings.Contains(err.Error(), "shallow history changed concurrently") {
			t.Fatalf("expected bounded retry exhaustion on continuous shallow churn to fail closed, got: %v", err)
		}
		restoreChurn()
		if churnCalls != 4 {
			t.Fatalf("expected bounded 4 shallow-sync attempts, got %d", churnCalls)
		}
	})

	t.Run("InheritedShallowAndGraftEnvOverridesAreScrubbed", func(t *testing.T) {
		tmp := t.TempDir()
		origDir := filepath.Join(tmp, "origin-env")
		if err := os.MkdirAll(origDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(origDir, "root.go"), []byte("package demo\n\nfunc Root() int { return 0 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", ".")
		runGitCommit(t, origDir, "commit", "-m", "root")
		rootSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "side-a", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "a.go"), []byte("package demo\n\nfunc BaseA() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "a.go")
		runGitCommit(t, origDir, "commit", "-m", "baseA")
		baseASHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "side-b", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "b.go"), []byte("package demo\n\nfunc BaseB() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "b.go")
		runGitCommit(t, origDir, "commit", "-m", "baseB")
		baseBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(origDir, "mid_b.go"), []byte("package demo\n\nfunc MidB() int { return 3 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "mid_b.go")
		runGitCommit(t, origDir, "commit", "-m", "midB")
		midBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "main")
		runGitCommit(t, origDir, "reset", "--hard", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "indexed merge(baseA, midB)", midBSHA)
		indexedSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "pr", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "head merge(baseA, baseB)", baseBSHA)
		if err := os.WriteFile(filepath.Join(origDir, "pr_only.go"), []byte("package demo\n\nfunc PROnly() int { return 4 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "pr_only.go")
		runGitCommit(t, origDir, "commit", "--amend", "--no-edit")
		crissHeadSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		// Also create an orphan commit in the same repo to test GIT_GRAFT_FILE & info/grafts.
		runGitCommit(t, origDir, "checkout", "--orphan", "orphan-pr")
		runGitCommit(t, origDir, "rm", "-rf", ".")
		if err := os.WriteFile(filepath.Join(origDir, "orphan.go"), []byte("package demo\n\nfunc Orphan() int { return 9 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "orphan.go")
		runGitCommit(t, origDir, "commit", "-m", "orphan head")
		orphanSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")
		runGitCommit(t, origDir, "checkout", "main")

		cfg, err := config.DefaultConfig(origDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data-env")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}
		eng := search.NewEngine(st)

		// Resolve the real repository info/grafts path BEFORE poisoning GIT_GRAFT_FILE
		// in the test process environment (since git rev-parse --git-path info/grafts
		// honors GIT_GRAFT_FILE when unscrubbed in runGitCommit).
		graftsRel := strings.TrimSpace(runGitCommit(t, origDir, "rev-parse", "--git-path", "info/grafts"))
		graftsPath := graftsRel
		if !filepath.IsAbs(graftsPath) {
			graftsPath = filepath.Join(origDir, graftsPath)
		}

		// 1. Poison GIT_SHALLOW_FILE with midBSHA (which would hide baseB in criss-cross
		// merge-base --all while default .git/shallow is absent) and GIT_GRAFT_FILE with
		// a forged parent edge orphanSHA -> indexedSHA.
		poisonShallow := filepath.Join(tmp, "poison.shallow")
		if err := os.WriteFile(poisonShallow, []byte(midBSHA+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		poisonGraft := filepath.Join(tmp, "poison.grafts")
		if err := os.WriteFile(poisonGraft, []byte(orphanSHA+" "+indexedSHA+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_SHALLOW_FILE", poisonShallow)
		t.Setenv("GIT_GRAFT_FILE", poisonGraft)

		if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: crissHeadSHA}); err == nil ||
			!strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected scrubbed GIT_SHALLOW_FILE to preserve 2 criss-cross bases and fail closed, got: %v", err)
		}
		if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: orphanSHA}); err == nil ||
			!strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected scrubbed GIT_GRAFT_FILE to reject orphan branch without forged parent, got: %v", err)
		}

		// 2. Repository-local info/grafts forging indexedSHA as a parent of orphanSHA
		// (which would otherwise yield mergeBase == indexedSHA) MUST fail closed for
		// implicit BaseRef == "" while preserving explicit BaseRef comparisons.
		if err := os.MkdirAll(filepath.Dir(graftsPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(graftsPath, []byte(orphanSHA+" "+indexedSHA+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(graftsPath) })

		if _, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: orphanSHA}); err == nil ||
			!strings.Contains(err.Error(), "info/grafts") ||
			!strings.Contains(err.Error(), "base_ref") {
			t.Fatalf("expected repository info/grafts to fail closed for implicit BaseRef, got: %v", err)
		}
		if explicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: indexedSHA,
			Ref:     orphanSHA,
		}); err != nil || explicitRes.Snapshot == nil || explicitRes.Snapshot.BaseCommit != indexedSHA || explicitRes.Snapshot.VerifiedCommit != orphanSHA {
			t.Fatalf("expected explicit BaseRef to remain unaffected by info/grafts, res=%+v err=%v", explicitRes.Snapshot, err)
		}

		// Comment-only info/grafts has zero active grafts and does not block valid history.
		if err := os.WriteFile(graftsPath, []byte("# comment only\n\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: orphanSHA}); err == nil ||
			!strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected comment-only info/grafts to allow normal orphan merge-base rejection, got: %v", err)
		}
	})

	t.Run("TransientABAShallowAndGraftMutationUsesPinnedBoundary", func(t *testing.T) {
		tmp := t.TempDir()
		origDir := filepath.Join(tmp, "origin-aba")
		if err := os.MkdirAll(origDir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(origDir, "root.go"), []byte("package demo\n\nfunc Root() int { return 0 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", ".")
		runGitCommit(t, origDir, "commit", "-m", "root")
		rootSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "side-a", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "a.go"), []byte("package demo\n\nfunc BaseA() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "a.go")
		runGitCommit(t, origDir, "commit", "-m", "baseA")
		baseASHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "side-b", rootSHA)
		if err := os.WriteFile(filepath.Join(origDir, "b.go"), []byte("package demo\n\nfunc BaseB() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "b.go")
		runGitCommit(t, origDir, "commit", "-m", "baseB")
		baseBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(origDir, "mid_b.go"), []byte("package demo\n\nfunc MidB() int { return 3 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "mid_b.go")
		runGitCommit(t, origDir, "commit", "-m", "midB")
		midBSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "main")
		runGitCommit(t, origDir, "reset", "--hard", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "indexed merge(baseA, midB)", midBSHA)
		indexedSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "-b", "pr", baseASHA)
		runGitCommit(t, origDir, "merge", "--no-ff", "-m", "head merge(baseA, baseB)", baseBSHA)
		if err := os.WriteFile(filepath.Join(origDir, "pr_only.go"), []byte("package demo\n\nfunc PROnly() int { return 4 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "pr_only.go")
		runGitCommit(t, origDir, "commit", "--amend", "--no-edit")
		crissHeadSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")

		runGitCommit(t, origDir, "checkout", "--orphan", "orphan-pr")
		runGitCommit(t, origDir, "rm", "-rf", ".")
		if err := os.WriteFile(filepath.Join(origDir, "orphan.go"), []byte("package demo\n\nfunc Orphan() int { return 9 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, origDir, "add", "orphan.go")
		runGitCommit(t, origDir, "commit", "-m", "orphan head")
		orphanSHA := runGitCommit(t, origDir, "rev-parse", "HEAD")
		runGitCommit(t, origDir, "checkout", "main")
		runGitCommit(t, origDir, "commit-graph", "write", "--reachable")

		shallowPath := strings.TrimSpace(runGitCommit(t, origDir, "rev-parse", "--git-path", "shallow"))
		if !filepath.IsAbs(shallowPath) {
			shallowPath = filepath.Join(origDir, shallowPath)
		}
		graftsPath := strings.TrimSpace(runGitCommit(t, origDir, "rev-parse", "--git-path", "info/grafts"))
		if !filepath.IsAbs(graftsPath) {
			graftsPath = filepath.Join(origDir, graftsPath)
		}

		cfg, err := config.DefaultConfig(origDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data-aba")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}
		eng := search.NewEngine(st)

		// Simulate an A -> B -> A transient metadata mutation occurring strictly between
		// snapBefore and snapMid: live .git/shallow (hiding baseB) and live .git/info/grafts
		// (forging orphanSHA -> indexedSHA) exist while git merge-base --all executes and are
		// removed before snapMid inspects them. Because gitResolveUniqueMergeBaseScrubbed pins
		// GIT_SHALLOW_FILE and GIT_GRAFT_FILE to snapBefore's immutable boundary, both queries
		// ignore the transient live files and fail closed on the first attempt.
		beforeCalls := 0
		restoreBefore := search.SetBeforeMergeBaseHookForTest(func() {
			beforeCalls++
			if err := os.MkdirAll(filepath.Dir(graftsPath), 0o755); err != nil {
				t.Errorf("mkdir grafts dir: %v", err)
			}
			if err := os.WriteFile(shallowPath, []byte(midBSHA+"\n"), 0o644); err != nil {
				t.Errorf("write transient shallow: %v", err)
			}
			if err := os.WriteFile(graftsPath, []byte(orphanSHA+" "+indexedSHA+"\n"), 0o644); err != nil {
				t.Errorf("write transient grafts: %v", err)
			}
		})
		t.Cleanup(restoreBefore)
		restoreAfter := search.SetAfterMergeBaseHookForTest(func() {
			_ = os.Remove(shallowPath)
			_ = os.Remove(graftsPath)
		})
		t.Cleanup(restoreAfter)

		if _, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: crissHeadSHA}); err == nil ||
			!strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected pinned boundary to ignore transient .git/shallow and reject criss-cross merge bases, got: %v", err)
		}
		if _, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: orphanSHA}); err == nil ||
			!strings.Contains(err.Error(), "review requires one merge base") {
			t.Fatalf("expected pinned boundary to ignore transient info/grafts and reject orphan branch, got: %v", err)
		}
		if beforeCalls != 2 {
			t.Fatalf("expected 1 pinned attempt per call (2 total) across A-B-A transient mutation, got %d", beforeCalls)
		}
	})
}

func TestReviewContext_DefaultBaseRefRejectsStrictAncestorHead(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	if err := os.WriteFile(filepath.Join(repoDir, "core.go"), []byte("package demo\n\nfunc Compute(x int) int { return x + 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", "core.go")
	runGitCommit(t, repoDir, "commit", "-m", "older ancestor commit")
	ancestorSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "core.go"), []byte("package demo\n\nfunc Compute(x int) int { return x + 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "later.go"), []byte("package demo\n\nfunc Later() int { return 7 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "indexed tip commit")
	indexedSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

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
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	// 1. Omitted BaseRef when Ref is a strict ancestor of indexedSHA must fail closed
	// rather than silently returning an empty baseSHA == headSHA review.
	if _, err := eng.PrepareReviewContext(ctx, search.ReviewContextOptions{Ref: ancestorSHA}); err == nil ||
		!strings.Contains(err.Error(), "is an ancestor of indexed commit") ||
		!strings.Contains(err.Error(), "base_ref") {
		t.Fatalf("expected PrepareReviewContext(BaseRef=\"\", Ref=ancestor) to fail closed requiring base_ref, got: %v", err)
	}
	if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: ancestorSHA}); err == nil ||
		!strings.Contains(err.Error(), "is an ancestor of indexed commit") ||
		!strings.Contains(err.Error(), "base_ref") {
		t.Fatalf("expected ReviewContext(BaseRef=\"\", Ref=ancestor) to fail closed requiring base_ref, got: %v", err)
	}

	// 2. Omitted BaseRef when Ref already equals indexedSHA preserves clean empty diff.
	sameIndexedRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: indexedSHA})
	if err != nil {
		t.Fatalf("expected BaseRef=\"\", Ref=indexedSHA to return empty review cleanly, got: %v", err)
	}
	if len(sameIndexedRes.ChangedFiles) != 0 || sameIndexedRes.Snapshot == nil ||
		sameIndexedRes.Snapshot.BaseCommit != indexedSHA || sameIndexedRes.Snapshot.MergeBaseResolved {
		t.Fatalf("unexpected empty review for Ref==indexedSHA: %+v", sameIndexedRes)
	}

	// 3. Explicit BaseRef == Ref on the older commit preserves clean empty diff.
	sameExplicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: ancestorSHA,
		Ref:     ancestorSHA,
	})
	if err != nil {
		t.Fatalf("expected explicit BaseRef==Ref==ancestorSHA to return empty review cleanly, got: %v", err)
	}
	if len(sameExplicitRes.ChangedFiles) != 0 || sameExplicitRes.Snapshot == nil ||
		sameExplicitRes.Snapshot.BaseCommit != ancestorSHA || sameExplicitRes.Snapshot.IndexedCommit != indexedSHA {
		t.Fatalf("unexpected explicit same-commit snapshot: %+v", sameExplicitRes.Snapshot)
	}

	// 4. Explicit BaseRef=indexedSHA, Ref=ancestorSHA reverse two-commit diff remains available.
	reverseExplicitRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: indexedSHA,
		Ref:     ancestorSHA,
	})
	if err != nil {
		t.Fatalf("expected explicit reverse two-commit diff to succeed, got: %v", err)
	}
	if len(reverseExplicitRes.ChangedFiles) != 2 {
		t.Fatalf("expected 2 changed files in explicit indexedSHA..ancestorSHA diff, got: %+v", reverseExplicitRes.ChangedFiles)
	}
}

func TestResolveUniqueMergeBase_ScrubsGitTraceEnv(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, originDir, "init", "--bare")
	runGitCommit(t, tmp, "clone", originDir, workDir)
	runGitCommit(t, workDir, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, workDir, "add", "a.go")
	runGitCommit(t, workDir, "commit", "-m", "m0")
	base0 := runGitCommit(t, workDir, "rev-parse", "HEAD")

	for i := 1; i <= 3; i++ {
		if err := os.WriteFile(filepath.Join(workDir, "a.go"), []byte(fmt.Sprintf("package a\n// %d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, workDir, "add", "a.go")
		runGitCommit(t, workDir, "commit", "-m", fmt.Sprintf("m%d", i))
	}
	mainTip := runGitCommit(t, workDir, "rev-parse", "HEAD")
	runGitCommit(t, workDir, "push", "origin", "main")

	runGitCommit(t, workDir, "checkout", "-b", "feat", base0)
	for i := 1; i <= 3; i++ {
		if err := os.WriteFile(filepath.Join(workDir, "b.go"), []byte(fmt.Sprintf("package a\n// f%d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCommit(t, workDir, "add", "b.go")
		runGitCommit(t, workDir, "commit", "-m", fmt.Sprintf("f%d", i))
	}
	featTip := runGitCommit(t, workDir, "rev-parse", "HEAD")
	runGitCommit(t, workDir, "push", "origin", "feat")

	shallowDir := filepath.Join(tmp, "shallow")
	runGitCommit(t, tmp, "clone", "--depth=1", "--branch", "main", "file://"+originDir, shallowDir)
	runGitCommit(t, shallowDir, "fetch", "--no-tags", "--depth=1", "origin", "refs/heads/feat:refs/heads/feat")

	// With GIT_TRACE enabled in the parent process, scrubbedGitEnv must strip
	// GIT_TRACE* so stderr trace lines never cause empty-stdout merge-base
	// status=1 to be misclassified as an unexpected git error instead of
	// ErrShallowHistoryUncertain.
	t.Setenv("GIT_TRACE", "1")
	t.Setenv("GIT_TRACE_SETUP", "1")
	_, err := search.ResolveUniqueMergeBase(ctx, shallowDir, mainTip, featTip)
	if !errors.Is(err, search.ErrShallowHistoryUncertain) {
		t.Fatalf("expected ErrShallowHistoryUncertain with GIT_TRACE=1 set, got: %v", err)
	}
}
