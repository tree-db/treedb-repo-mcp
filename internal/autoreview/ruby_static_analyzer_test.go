package autoreview

import (
	"context"
	"testing"
)

func TestRubyStaticAnalyzer_ValidateArgsAndJSON(t *testing.T) {
	trusted := "/tmp/treedb-rubocop-cfg.yml"
	if err := validateRubocopArgs([]string{"--config", trusted, "--format", "json"}, trusted); err != nil {
		t.Fatalf("expected valid args, got %v", err)
	}
	for _, bad := range [][]string{
		{"--config", ".rubocop.yml"},
		{"-c.rubocop.yml"},
		{"--require", "evil.rb"},
		{"-r", "evil.rb"},
		{"-revil.rb"},
		{"-nA"},
		{"--plugin", "evil"},
		{"--server"},
		{"-A"},
		{"--autocorrect"},
		{"--out", "/tmp/out.json"},
	} {
		if err := validateRubocopArgs(bad, trusted); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"lib/auth.rb": "class Auth\nend\n"},
		map[string]string{"lib/auth.rb": "class Auth\n  eval(x)\nend\n", "lib/other.rb": "x = 1\n"},
	)
	fakeRubocop := writeFakeTool(t, `
cwd=$(pwd)
case "$cwd" in
  *head*)
    cat <<EOF
{"files":[
  {"path":"lib/auth.rb","offenses":[{"severity":"error","message":"Do not use eval","cop_name":"Security/Eval","location":{"start_line":2,"last_line":2}}]},
  {"path":"lib/other.rb","offenses":[{"severity":"warning","message":"Out of scope","cop_name":"Lint/UselessAssignment","location":{"start_line":1,"last_line":1}}]}
]}
EOF
    exit 1
    ;;
  *base*)
    echo '{"files":[]}'
    exit 0
    ;;
esac
`)
	res, err := (&RubyStaticAnalyzer{RubocopBin: fakeRubocop}).AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "ruby",
		ChangedFiles: []string{"lib/auth.rb"},
		DiffHunks:    map[string][]DiffHunk{"lib/auth.rb": {{NewStart: 2, NewCount: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped {
		t.Fatalf("unexpected skip: %s", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 || res.Diagnostics[0].Rule != "rubocop/Security/Eval" || res.Diagnostics[0].Category != "security" || !res.Diagnostics[0].InDiffHunk {
		t.Fatalf("unexpected diagnostics: %+v", res.Diagnostics)
	}
}
