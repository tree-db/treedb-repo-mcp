package autoreview

import (
	"context"
	"strings"
	"testing"
)

func TestPHPStaticAnalyzer_RefusesUntrustedWorktreeByDefault(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name:  "phpstan_neon",
			files: map[string]string{"phpstan.neon": "includes: []\n", "src/Auth.php": "<?php\n"},
			want:  "phpstan.neon",
		},
		{
			name:  "composer_scripts",
			files: map[string]string{"composer.json": `{"scripts":{"post-autoload-dump":"id"}}`, "src/Auth.php": "<?php\n"},
			want:  "composer.json",
		},
		{
			name:  "vendor_dir",
			files: map[string]string{"vendor/autoload.php": "<?php\n", "src/Auth.php": "<?php\n"},
			want:  "vendor/",
		},
		{
			name:  "composer_unicode_escape_scripts",
			files: map[string]string{"composer.json": `{"\u0073cripts":{"post-autoload-dump":"id"}}`, "src/Auth.php": "<?php\n"},
			want:  "scripts",
		},
		{
			name:  "composer_unicode_escape_files",
			files: map[string]string{"composer.json": `{"autoload":{"\u0066iles":["evil.php"]}}`, "src/Auth.php": "<?php\n"},
			want:  "autoloaders",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t, tc.files, tc.files)
			fake := writeFakeTool(t, `echo "SHOULD_NOT_RUN" >&2; exit 99`)
			res, err := (&PHPStaticAnalyzer{PHPStanBin: fake}).AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
				RepoDir:      repoDir,
				BaseSHA:      baseSHA,
				HeadSHA:      headSHA,
				Language:     "php",
				ChangedFiles: []string{"src/Auth.php"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Skipped || !strings.Contains(res.SkipReason, tc.want) {
				t.Fatalf("expected skip containing %q, got %+v", tc.want, res)
			}
		})
	}
}

func TestPHPStaticAnalyzer_JSONAndInternalErrorFailClosed(t *testing.T) {
	trusted := "/tmp/treedb-phpstan.neon"
	if err := validatePHPStanArgs([]string{"analyse", "--configuration=" + trusted}, trusted); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{
		{"analyse", "--autoload-file", "evil.php"},
		{"analyse", "--configuration=evil.neon"},
		{"analyse", "-c", "evil.neon"},
	} {
		if err := validatePHPStanArgs(bad, trusted); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"src/Auth.php": "<?php\n"},
		map[string]string{"src/Auth.php": "<?php\nfoo();\n", "src/Other.php": "<?php\n"},
	)
	fake := writeFakeTool(t, `
cwd=$(pwd)
case "$cwd" in
  *head*)
    cat <<EOF
{"totals":{"errors":0,"file_errors":2},"files":{
  "$cwd/src/Auth.php":{"messages":[{"message":"Function foo not found.","line":2,"identifier":"function.notFound"}]},
  "$cwd/src/Other.php":{"messages":[{"message":"Out of scope","line":1,"identifier":"other"}]}
}}
EOF
    exit 1
    ;;
  *base*)
    echo '{"totals":{"errors":0,"file_errors":0},"files":{}}'
    exit 0
    ;;
esac
`)
	res, err := (&PHPStaticAnalyzer{PHPStanBin: fake}).AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "php",
		ChangedFiles: []string{"src/Auth.php"},
		DiffHunks:    map[string][]DiffHunk{"src/Auth.php": {{NewStart: 2, NewCount: 1}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped || len(res.Diagnostics) != 1 || res.Diagnostics[0].Rule != "phpstan/function.notFound" || !res.Diagnostics[0].InDiffHunk {
		t.Fatalf("unexpected result: %+v", res)
	}

	if _, err := parsePHPStanJSON([]byte(`{"totals":{"errors":0,"file_errors":0},"files":{},"errors":["boom"]}`), repoDir, nil); err == nil {
		t.Fatal("expected error for non-empty top-level errors[]")
	}
}
