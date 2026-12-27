package autoreview

import (
	"context"
	"strings"
	"testing"
)

func TestCCppStaticAnalyzer_MissingBinarySkips(t *testing.T) {
	a := &CCppStaticAnalyzer{CppcheckBin: "/nonexistent/treedb-cppcheck-missing"}
	res, err := a.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Language: "cpp",
		HeadSHA:  "0123456789abcdef0123456789abcdef01234567",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Skipped || !strings.Contains(res.SkipReason, "cppcheck not found") {
		t.Fatalf("expected graceful skip, got %+v", res)
	}
}

func TestCCppStaticAnalyzer_ValidateArgs(t *testing.T) {
	if err := validateCppcheckArgs([]string{"--xml", "--xml-version=2", "--enable=warning", "-j", "1"}); err != nil {
		t.Fatalf("expected valid args, got %v", err)
	}
	for _, bad := range [][]string{
		{"--addon=misra.py"},
		{"--project=compile_commands.json"},
		{"--library=evil.cfg"},
		{"--rule-file=evil.xml"},
		{"--inline-suppr"},
	} {
		if err := validateCppcheckArgs(bad); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}
}

func TestCCppStaticAnalyzer_XMLStderrNetNewAndAllowlist(t *testing.T) {
	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"src/buf.cpp": "int f() { return 0; }\n"},
		map[string]string{
			"src/buf.cpp":   "int f() { char b[4]; b[5] = 1; return 0; }\n",
			"src/other.cpp": "int g() { return 1; }\n",
		},
	)
	fakeCppcheck := writeFakeTool(t, `
cwd=$(pwd)
case "$cwd" in
  *head*)
    cat >&2 <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<results version="2"><errors>
  <error id="arrayIndexOutOfBounds" severity="error" msg="Buffer out of bounds" cwe="787">
    <location file="$cwd/src/buf.cpp" line="1"/>
  </error>
  <error id="missingIncludeSystem" severity="information" msg="ignore me">
    <location file="$cwd/src/buf.cpp" line="1"/>
  </error>
  <error id="unusedFunction" severity="style" msg="out of scope">
    <location file="$cwd/src/other.cpp" line="1"/>
  </error>
  <error id="nullPointer" severity="error" msg="preexisting">
    <location file="$cwd/src/buf.cpp" line="2"/>
  </error>
</errors></results>
EOF
    ;;
  *base*)
    cat >&2 <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<results version="2"><errors>
  <error id="nullPointer" severity="error" msg="preexisting">
    <location file="$cwd/src/buf.cpp" line="2"/>
  </error>
</errors></results>
EOF
    ;;
esac
`)

	a := &CCppStaticAnalyzer{CppcheckBin: fakeCppcheck}
	res, err := a.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "cpp",
		ChangedFiles: []string{"src/buf.cpp"},
		DiffHunks:    map[string][]DiffHunk{"src/buf.cpp": {{NewStart: 1, NewCount: 1}}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Skipped {
		t.Fatalf("unexpected skip: %s", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 {
		t.Fatalf("expected 1 net-new diagnostic, got %+v", res.Diagnostics)
	}
	d := res.Diagnostics[0]
	if d.Path != "src/buf.cpp" || d.Rule != "cppcheck/arrayIndexOutOfBounds" || d.Severity != "high" || d.Category != "security" || !d.InDiffHunk {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}
}
