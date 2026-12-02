package snapshot_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func findRepoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod walking up from %q", dir)
		}
		dir = parent
	}
}

// TestNoStdlibGzipInProduction enforces that all production Go files under
// internal/ and cmd/ use github.com/snissn/compress/gzip rather than stdlib
// compress/gzip.
func TestNoStdlibGzipInProduction(t *testing.T) {
	repoRoot := findRepoRoot(t)
	fset := token.NewFileSet()
	var violations []string

	for _, root := range []string{"internal", "cmd"} {
		scanRoot := filepath.Join(repoRoot, root)
		if _, err := os.Stat(scanRoot); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(scanRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse imports %s: %v", path, err)
			}
			for _, imp := range f.Imports {
				unquoted, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				if unquoted == "compress/gzip" {
					rel, relErr := filepath.Rel(repoRoot, path)
					if relErr != nil {
						rel = path
					}
					violations = append(violations, filepath.ToSlash(rel))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", scanRoot, err)
		}
	}

	if len(violations) > 0 {
		t.Fatalf("production files must import github.com/snissn/compress/gzip instead of stdlib compress/gzip; found violations: %v", violations)
	}
}
