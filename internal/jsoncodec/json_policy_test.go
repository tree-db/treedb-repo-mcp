package jsoncodec_test

import (
	"fmt"
	"go/ast"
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

// TestEnforceJSONPolicyAST enforces the repository-wide exclusive JSON policy
// across all production Go files under internal/ and cmd/ (excluding *_test.go
// and testdata/):
//  1. No non-test .go file may import stdlib "encoding/json".
//  2. No non-test .go file outside internal/jsoncodec/encode.go may import
//     "github.com/goccy/go-json" directly.
//  3. No non-test .go file (including internal/jsoncodec/encode.go) may
//     reference Unmarshal, UnmarshalContext, UnmarshalNoEscape, UnmarshalOf,
//     UnmarshalWithOption, NewDecoder, or Decoder on github.com/goccy/go-json.
func TestEnforceJSONPolicyAST(t *testing.T) {
	repoRoot := findRepoRoot(t)
	fset := token.NewFileSet()
	var violations []string

	forbiddenGoccyIdents := map[string]struct{}{
		"Unmarshal":           {},
		"UnmarshalContext":    {},
		"UnmarshalNoEscape":   {},
		"UnmarshalOf":         {},
		"UnmarshalWithOption": {},
		"NewDecoder":          {},
		"Decoder":             {},
	}

	const allowedGoccyFile = "internal/jsoncodec/encode.go"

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

			relPath, relErr := filepath.Rel(repoRoot, path)
			if relErr != nil {
				relPath = path
			}
			relSlash := filepath.ToSlash(relPath)

			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", relSlash, err)
			}

			goccyAliases := make(map[string]struct{})
			hasDotGoccy := false

			for _, imp := range f.Imports {
				unquoted, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				switch unquoted {
				case "encoding/json":
					violations = append(violations, fmt.Sprintf("%s: forbidden import \"encoding/json\"", relSlash))
				case "github.com/goccy/go-json":
					if relSlash != allowedGoccyFile {
						violations = append(violations, fmt.Sprintf("%s: forbidden direct import \"github.com/goccy/go-json\" (only %s may import it)", relSlash, allowedGoccyFile))
					}
					if imp.Name != nil {
						switch imp.Name.Name {
						case ".":
							hasDotGoccy = true
						case "_":
						default:
							goccyAliases[imp.Name.Name] = struct{}{}
						}
					} else {
						goccyAliases["json"] = struct{}{}
					}
				}
			}

			if len(goccyAliases) > 0 || hasDotGoccy {
				ast.Inspect(f, func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.SelectorExpr:
						if ident, ok := node.X.(*ast.Ident); ok {
							if _, isGoccy := goccyAliases[ident.Name]; isGoccy {
								if _, forbidden := forbiddenGoccyIdents[node.Sel.Name]; forbidden {
									pos := fset.Position(node.Pos())
									violations = append(violations, fmt.Sprintf("%s:%d: forbidden goccy/go-json decode reference %s.%s", relSlash, pos.Line, ident.Name, node.Sel.Name))
								}
							}
						}
					case *ast.Ident:
						if hasDotGoccy {
							if _, forbidden := forbiddenGoccyIdents[node.Name]; forbidden {
								pos := fset.Position(node.Pos())
								violations = append(violations, fmt.Sprintf("%s:%d: forbidden dot-imported goccy/go-json decode reference %s", relSlash, pos.Line, node.Name))
							}
						}
					}
					return true
				})
			}

			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", scanRoot, err)
		}
	}

	if len(violations) > 0 {
		t.Fatalf("JSON policy violations (%d):\n  %s", len(violations), strings.Join(violations, "\n  "))
	}
}
