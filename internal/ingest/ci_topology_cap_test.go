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
