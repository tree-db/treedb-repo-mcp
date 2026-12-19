package ingest

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestLoadCappedWorkflowFiles_ReadsAtMostCap(t *testing.T) {
	rawPaths := make([]string, 0, maxWorkflows+8)
	for i := maxWorkflows + 5; i >= 0; i-- {
		rawPaths = append(rawPaths, fmt.Sprintf(".github/workflows/wf-%03d.yml", i))
	}
	// Duplicate and ./ prefix must be normalized/deduped before applying the cap.
	rawPaths = append(rawPaths, "./.github/workflows/wf-000.yml", ".github/workflows/nested/skip.yml", "README.md")

	paths := collectWorkflowPaths(rawPaths)
	totalWant := maxWorkflows + 6
	if len(paths) != totalWant {
		t.Fatalf("collectWorkflowPaths len=%d want %d", len(paths), totalWant)
	}

	var readPaths []string
	files, warn := loadCappedWorkflowFiles(paths, func(p string) WorkflowFile {
		readPaths = append(readPaths, p)
		return WorkflowFile{Path: p, Content: []byte("name: test\non: push\n")}
	})

	if len(readPaths) != maxWorkflows {
		t.Fatalf("readFn called %d times, want %d (must cap before reading)", len(readPaths), maxWorkflows)
	}
	if len(files) != maxWorkflows {
		t.Fatalf("files len=%d want %d", len(files), maxWorkflows)
	}
	if !slices.Equal(readPaths, paths[:maxWorkflows]) {
		t.Fatalf("readPaths did not match first %d sorted workflow paths", maxWorkflows)
	}
	wantWarn := fmt.Sprintf("workflow count %d exceeds cap %d; truncated", totalWant, maxWorkflows)
	if warn != wantWarn {
		t.Fatalf("truncation warning=%q want %q", warn, wantWarn)
	}
}

func TestSyncCITopology_PreservesTruncationWarningFirstAndSkipsExtraFiles(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "db")
	wfDir := filepath.Join(repoDir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	total := maxWorkflows + 4
	allFiles := make([]string, 0, total)
	for i := 0; i < total; i++ {
		rel := fmt.Sprintf(".github/workflows/wf-%03d.yml", i)
		allFiles = append(allFiles, rel)
		content := "name: OK\non: pull_request\njobs:\n  t:\n    steps:\n      - run: go test ./...\n"
		if i == 0 {
			// Put a malformed file in the retained set to verify truncation warning stays first.
			content = "name: Bad\non: [unclosed\n"
		} else if i >= maxWorkflows {
			// Beyond cap: must never be read or emit a parse warning.
			content = "name: ShouldNeverBeRead\non: [unclosed\n"
		}
		if err := os.WriteFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	root, err := os.OpenRoot(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	st, err := store.Open(config.Config{RepoDir: repoDir, DataDir: dataDir, DisableGitHub: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := syncCITopology(st, root, allFiles, nil, nil, false); err != nil {
		t.Fatalf("syncCITopology: %v", err)
	}

	topo, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology: ok=%v err=%v", ok, err)
	}
	if len(topo.Workflows) != maxWorkflows {
		t.Fatalf("workflows len=%d want %d", len(topo.Workflows), maxWorkflows)
	}
	wantWarn := fmt.Sprintf("workflow count %d exceeds cap %d; truncated", total, maxWorkflows)
	if len(topo.Warnings) < 2 {
		t.Fatalf("expected truncation warning plus wf-000 warning, got %v", topo.Warnings)
	}
	if topo.Warnings[0] != wantWarn {
		t.Fatalf("Warnings[0]=%q want %q (all=%v)", topo.Warnings[0], wantWarn, topo.Warnings)
	}
	for _, w := range topo.Warnings {
		for i := maxWorkflows; i < total; i++ {
			if strings.Contains(w, fmt.Sprintf("wf-%03d.yml", i)) {
				t.Fatalf("unexpected warning from workflow past cap: %q", w)
			}
		}
	}
	for _, wf := range topo.Workflows {
		if wf.WorkflowPath >= fmt.Sprintf(".github/workflows/wf-%03d.yml", maxWorkflows) {
			t.Fatalf("workflow past cap included: %s", wf.WorkflowPath)
		}
	}
}

func TestSyncCITopology_CappedUnchangedSyncIsNoOpAndDetectsCountChanges(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "db")
	wfDir := filepath.Join(repoDir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	total := maxWorkflows + 4
	allFiles := make([]string, 0, total)
	meta := make(map[string]RepoFileMeta, total)
	for i := 0; i < total; i++ {
		rel := fmt.Sprintf(".github/workflows/wf-%03d.yml", i)
		allFiles = append(allFiles, rel)
		content := fmt.Sprintf("name: WF-%03d\non: pull_request\njobs:\n  t:\n    steps:\n      - run: go test ./...\n", i)
		if err := os.WriteFile(filepath.Join(repoDir, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		meta[rel] = RepoFileMeta{SHA256: fmt.Sprintf("sha-%03d", i)}
	}
	prevSHAs := collectWorkflowSHAs(meta)

	root, err := os.OpenRoot(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	st, err := store.Open(config.Config{RepoDir: repoDir, DataDir: dataDir, DisableGitHub: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Initial sync writes capped topology with truncation warning.
	if err := syncCITopology(st, root, allFiles, nil, meta, false); err != nil {
		t.Fatalf("initial syncCITopology: %v", err)
	}
	topo1, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology 1: ok=%v err=%v", ok, err)
	}
	if len(topo1.Workflows) != maxWorkflows {
		t.Fatalf("workflows len=%d want %d", len(topo1.Workflows), maxWorkflows)
	}
	wantWarn := formatWorkflowTruncationWarning(total)
	if len(topo1.Warnings) == 0 || topo1.Warnings[0] != wantWarn {
		t.Fatalf("Warnings=%v want Warnings[0]=%q", topo1.Warnings, wantWarn)
	}

	// Stamp a sentinel timestamp; an unchanged second sync must return early without rewriting.
	const sentinelUnix int64 = 1
	topo1.UpdatedAtUnix = sentinelUnix
	if err := st.PutCITopology(*topo1); err != nil {
		t.Fatalf("PutCITopology sentinel: %v", err)
	}
	if err := syncCITopology(st, root, allFiles, prevSHAs, meta, false); err != nil {
		t.Fatalf("unchanged syncCITopology: %v", err)
	}
	topo2, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology 2: ok=%v err=%v", ok, err)
	}
	if topo2.UpdatedAtUnix != sentinelUnix {
		t.Fatalf("expected unchanged capped sync to be a no-op (UpdatedAtUnix=%d, want %d)", topo2.UpdatedAtUnix, sentinelUnix)
	}

	// If cached truncation count disagrees with total count, sync must refresh it.
	topo2.Warnings = []string{formatWorkflowTruncationWarning(total - 1)}
	topo2.UpdatedAtUnix = sentinelUnix
	if err := st.PutCITopology(*topo2); err != nil {
		t.Fatalf("PutCITopology stale count: %v", err)
	}
	if err := syncCITopology(st, root, allFiles, prevSHAs, meta, false); err != nil {
		t.Fatalf("stale-count syncCITopology: %v", err)
	}
	topo3, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology 3: ok=%v err=%v", ok, err)
	}
	if topo3.UpdatedAtUnix == sentinelUnix {
		t.Fatalf("expected truncation count mismatch to trigger refresh")
	}
	if len(topo3.Warnings) == 0 || topo3.Warnings[0] != wantWarn {
		t.Fatalf("after stale count refresh: Warnings=%v want Warnings[0]=%q", topo3.Warnings, wantWarn)
	}

	// Adding an untracked .yaml workflow beyond cap must update the truncation warning count.
	extraRel := ".github/workflows/wf-extra.yaml"
	if err := os.WriteFile(filepath.Join(repoDir, filepath.FromSlash(extraRel)), []byte("name: Extra\non: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	allFilesMore := append(append([]string(nil), allFiles...), extraRel)
	if err := syncCITopology(st, root, allFilesMore, prevSHAs, meta, false); err != nil {
		t.Fatalf("expanded syncCITopology: %v", err)
	}
	topo4, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology 4: ok=%v err=%v", ok, err)
	}
	wantWarnMore := formatWorkflowTruncationWarning(total + 1)
	if len(topo4.Warnings) == 0 || topo4.Warnings[0] != wantWarnMore {
		t.Fatalf("after adding extra workflow: Warnings=%v want Warnings[0]=%q", topo4.Warnings, wantWarnMore)
	}
}

func TestSyncCITopology_InterruptedSyncRebuildsOnFingerprintMismatch(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	dataDir := filepath.Join(tmp, "db")
	wfDir := filepath.Join(repoDir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rel := ".github/workflows/ci.yml"
	wfPath := filepath.Join(repoDir, filepath.FromSlash(rel))
	if err := os.WriteFile(wfPath, []byte("name: CI\non: pull_request\njobs:\n  test:\n    steps:\n      - run: go test -short ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	st, err := store.Open(config.Config{RepoDir: repoDir, DataDir: dataDir, DisableGitHub: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	allFiles := []string{rel}
	metaV1 := map[string]RepoFileMeta{rel: {SHA256: "sha-v1"}}
	if err := syncCITopology(st, root, allFiles, nil, metaV1, false); err != nil {
		t.Fatalf("initial syncCITopology: %v", err)
	}
	topoV1, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology v1: ok=%v err=%v", ok, err)
	}
	if topoV1.WorkflowFingerprint == "" {
		t.Fatalf("expected non-empty WorkflowFingerprint after initial sync")
	}

	// Simulate an interrupted sync: ci.yml on disk and repo_files_meta were updated
	// to v2, but the prior sync aborted before updating ci_topology. On the next
	// sync, prevWorkflowSHAs matches currWorkflowSHAs (both sha-v2).
	if err := os.WriteFile(wfPath, []byte("name: CI\non: pull_request\njobs:\n  test:\n    steps:\n      - run: go test -race ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	metaV2 := map[string]RepoFileMeta{rel: {SHA256: "sha-v2"}}
	prevV2 := collectWorkflowSHAs(metaV2)
	if err := syncCITopology(st, root, allFiles, prevV2, metaV2, false); err != nil {
		t.Fatalf("recovery syncCITopology (stale fingerprint): %v", err)
	}
	topoV2, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology v2: ok=%v err=%v", ok, err)
	}
	if topoV2.WorkflowFingerprint == topoV1.WorkflowFingerprint || topoV2.WorkflowFingerprint == "" {
		t.Fatalf("expected WorkflowFingerprint updated from %q, got %q", topoV1.WorkflowFingerprint, topoV2.WorkflowFingerprint)
	}
	if len(topoV2.Workflows) != 1 || !slices.Contains(topoV2.Workflows[0].Commands, "go test -race ./...") {
		t.Fatalf("expected refreshed ci.yml commands after interrupted sync, got %+v", topoV2.Workflows)
	}

	// Unchanged sync with matching fingerprint stays a no-op.
	const sentinelUnix int64 = 42
	topoV2.UpdatedAtUnix = sentinelUnix
	if err := st.PutCITopology(*topoV2); err != nil {
		t.Fatalf("PutCITopology sentinel: %v", err)
	}
	if err := syncCITopology(st, root, allFiles, prevV2, metaV2, false); err != nil {
		t.Fatalf("noop syncCITopology: %v", err)
	}
	topoNoop, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology noop: ok=%v err=%v", ok, err)
	}
	if topoNoop.UpdatedAtUnix != sentinelUnix {
		t.Fatalf("expected unchanged sync to be no-op (UpdatedAtUnix=%d, want %d)", topoNoop.UpdatedAtUnix, sentinelUnix)
	}

	// Missing fingerprint (legacy cached topology) must also trigger a rebuild.
	if err := os.WriteFile(wfPath, []byte("name: CI\non: pull_request\njobs:\n  test:\n    steps:\n      - run: go vet ./...\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	topoNoop.WorkflowFingerprint = ""
	if err := st.PutCITopology(*topoNoop); err != nil {
		t.Fatalf("PutCITopology empty fingerprint: %v", err)
	}
	if err := syncCITopology(st, root, allFiles, prevV2, metaV2, false); err != nil {
		t.Fatalf("recovery syncCITopology (missing fingerprint): %v", err)
	}
	topoV3, ok, err := st.GetCITopology()
	if err != nil || !ok {
		t.Fatalf("GetCITopology v3: ok=%v err=%v", ok, err)
	}
	if topoV3.WorkflowFingerprint == "" {
		t.Fatalf("expected missing WorkflowFingerprint to be populated on rebuild")
	}
	if len(topoV3.Workflows) != 1 || !slices.Contains(topoV3.Workflows[0].Commands, "go vet ./...") {
		t.Fatalf("expected refreshed ci.yml commands when fingerprint missing, got %+v", topoV3.Workflows)
	}
}
