package autoreview

import (
	"context"
	"testing"
)

func TestScalaStaticAnalyzer_ValidateArgsAndReport(t *testing.T) {
	trusted := "/tmp/treedb-scalastyle.xml"
	if err := validateScalastyleArgs([]string{"--config", trusted, "--quiet", "true"}, trusted); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{
		{"--config", "repo-scalastyle.xml"},
		{"-crepo.xml"},
		{"--externalJar", "evil.jar"},
		{"-e", "evil.jar"},
		{"--xmlFile", "/tmp/out.xml"},
		{"-w", "/tmp/out.xml"},
	} {
		if err := validateScalastyleArgs(bad, trusted); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"src/Auth.scala": "class Auth {}\n"},
		map[string]string{"src/Auth.scala": "class Auth { def f() = null }\n", "src/Other.scala": "class Other {}\n"},
	)
	fake := writeFakeTool(t, `
cwd=$(pwd)
report=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--xmlOutput" ]; then
    report="$2"
    shift 2
  else
    shift
  fi
done
case "$cwd" in
  *head*)
    cat >"$report" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<checkstyle version="5.0">
  <file name="$cwd/src/Auth.scala">
    <error line="1" severity="warning" message="Avoid using null" source="org.scalastyle.scalariform.NullChecker"/>
  </file>
  <file name="$cwd/src/Other.scala">
    <error line="1" severity="error" message="Out of scope" source="org.scalastyle.scalariform.EmptyClassChecker"/>
  </file>
</checkstyle>
EOF
    exit 1
    ;;
  *base*)
    echo '<?xml version="1.0"?><checkstyle version="5.0"></checkstyle>' >"$report"
    exit 0
    ;;
esac
`)
	res, err := (&ScalaStaticAnalyzer{ScalastyleBin: fake}).AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "scala",
		ChangedFiles: []string{"src/Auth.scala"},
		DiffHunks:    map[string][]DiffHunk{"src/Auth.scala": {{NewStart: 1, NewCount: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped || len(res.Diagnostics) != 1 || res.Diagnostics[0].Rule != "scalastyle/NullChecker" || !res.Diagnostics[0].InDiffHunk {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Filenames starting with '-' must be refused since scalastyle 1.0.0 does not accept '--'.
	if _, err := runScalastyleXML(context.Background(), fake, trusted, nil, repoDir, []string{"-evil.scala"}, nil); err == nil {
		t.Fatal("expected error for filename starting with '-'")
	}
}
