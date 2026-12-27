package autoreview

import (
	"context"
	"testing"
)

func TestSwiftStaticAnalyzer_ValidateArgsAndJSON(t *testing.T) {
	trusted := "/tmp/treedb-swiftlint-cfg.yml"
	if err := validateSwiftLintArgs([]string{"lint", "--config", trusted, "--reporter", "json"}, trusted); err != nil {
		t.Fatalf("expected valid args, got %v", err)
	}
	for _, bad := range [][]string{
		{"lint", "--config", ".swiftlint.yml"},
		{"lint", "--fix"},
		{"lint", "--autocorrect"},
	} {
		if err := validateSwiftLintArgs(bad, trusted); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"Sources/Auth.swift": "class Auth {}\n"},
		map[string]string{"Sources/Auth.swift": "class Auth { let x = a! }\n", "Sources/Other.swift": "class Other {}\n"},
	)
	fakeSwiftLint := writeFakeTool(t, `
cwd=$(pwd)
case "$cwd" in
  *head*)
    cat <<EOF
[
  {"file":"$cwd/Sources/Auth.swift","line":1,"severity":"Error","rule_id":"force_unwrapping","reason":"Force unwrapping should be avoided."},
  {"file":"$cwd/Sources/Other.swift","line":1,"severity":"Warning","rule_id":"line_length","reason":"Out of scope"}
]
EOF
    exit 2
    ;;
  *base*)
    echo '[]'
    exit 0
    ;;
esac
`)
	res, err := (&SwiftStaticAnalyzer{SwiftLintBin: fakeSwiftLint}).AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "swift",
		ChangedFiles: []string{"Sources/Auth.swift"},
		DiffHunks:    map[string][]DiffHunk{"Sources/Auth.swift": {{NewStart: 1, NewCount: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped {
		t.Fatalf("unexpected skip: %s", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 || res.Diagnostics[0].Rule != "swiftlint/force_unwrapping" || res.Diagnostics[0].Severity != "high" || !res.Diagnostics[0].InDiffHunk {
		t.Fatalf("unexpected diagnostics: %+v", res.Diagnostics)
	}
}
