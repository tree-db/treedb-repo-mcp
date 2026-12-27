package autoreview

import (
	"context"
	"strings"
	"testing"
)

func TestKotlinStaticAnalyzer_ValidateArgsAndReport(t *testing.T) {
	trusted := "/tmp/treedb-detekt-cfg.yml"
	if err := validateDetektArgs([]string{"--config", trusted, "--build-upon-default-config"}, trusted); err != nil {
		t.Fatalf("expected valid args, got %v", err)
	}
	for _, bad := range [][]string{
		{"--config", "evil.yml"},
		{"-cevil.yml"},
		{"--plugins", "evil.jar"},
		{"-pevil.jar"},
		{"--auto-correct"},
		{"--baseline", "b.xml"},
		{"--generate-config"},
		{},
	} {
		if err := validateDetektArgs(bad, trusted); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"src/Auth.kt": "class Auth {}\n"},
		map[string]string{"src/Auth.kt": "class Auth { val x = 1 }\n", "src/Other.kt": "class Other {}\n"},
	)
	fakeDetekt := writeFakeTool(t, `
cwd=$(pwd)
report=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--report" ]; then
    report="${2#xml:}"
    shift 2
  else
    shift
  fi
done
case "$cwd" in
  *head*)
    cat >"$report" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<checkstyle version="4.3">
  <file name="$cwd/src/Auth.kt">
    <error line="1" severity="warning" message="Weak cipher" source="detekt.security.WeakCipher"/>
  </file>
  <file name="$cwd/src/Other.kt">
    <error line="1" severity="error" message="Out of scope" source="detekt.bugs.Other"/>
  </file>
</checkstyle>
EOF
    exit 2
    ;;
  *base*)
    echo '<?xml version="1.0"?><checkstyle version="4.3"></checkstyle>' >"$report"
    exit 0
    ;;
esac
`)
	res, err := (&KotlinStaticAnalyzer{DetektBin: fakeDetekt}).AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "kotlin",
		ChangedFiles: []string{"src/Auth.kt"},
		DiffHunks:    map[string][]DiffHunk{"src/Auth.kt": {{NewStart: 1, NewCount: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped {
		t.Fatalf("unexpected skip: %s", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 || res.Diagnostics[0].Rule != "detekt/WeakCipher" || res.Diagnostics[0].Category != "security" || !res.Diagnostics[0].InDiffHunk {
		t.Fatalf("unexpected diagnostics: %+v", res.Diagnostics)
	}
	if strings.Contains(res.Diagnostics[0].Path, "Other") {
		t.Fatalf("out-of-scope file leaked: %+v", res.Diagnostics)
	}
}
