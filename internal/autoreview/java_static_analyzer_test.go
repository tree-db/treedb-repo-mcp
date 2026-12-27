package autoreview

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initAnalyzerTestGitRepo(t *testing.T, baseFiles, headFiles map[string]string) (repoDir, baseSHA, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	for rel, body := range baseFiles {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	// Clear tracked files before writing head snapshot so renames/deletes are exact.
	runGit("rm", "-rf", ".")
	for rel, body := range headFiles {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "--allow-empty", "-m", "head")
	headSHA = runGit("rev-parse", "HEAD")
	return repoDir, baseSHA, headSHA
}

func writeFakeTool(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestJavaStaticAnalyzer_MissingBinarySkips(t *testing.T) {
	a := &JavaStaticAnalyzer{PMDBin: "/nonexistent/treedb-pmd-missing"}
	res, err := a.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Language: "java",
		HeadSHA:  "0123456789abcdef0123456789abcdef01234567",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Skipped || !strings.Contains(res.SkipReason, "pmd not found") {
		t.Fatalf("expected graceful skip, got %+v", res)
	}
}

func TestJavaStaticAnalyzer_ValidatePMDArgs(t *testing.T) {
	trusted := "/tmp/treedb-pmd-ruleset-123.xml"
	if err := validatePMDArgs([]string{"check", "--format", "json", "--no-cache", "--rulesets", trusted}, trusted); err != nil {
		t.Fatalf("expected valid args, got %v", err)
	}
	for _, bad := range [][]string{
		{"check", "--rulesets", "repo-controlled.xml"},
		{"check", "--rulesets=repo-controlled.xml"},
		{"check", "-R", "evil.xml"},
		{"check", "-R=evil.xml"},
		{"check", "-Revil.xml"},
		{"check", "--report-file", "/tmp/out.json"},
		{"check", "-r", "/tmp/out.json"},
		{"check", "--aux-classpath", "lib/evil.jar"},
		{"check", "--cache", ".pmdcache"},
		{"check", "--fix"},
	} {
		if err := validatePMDArgs(bad, trusted); err == nil {
			t.Fatalf("expected error for args %v", bad)
		}
	}
}

func TestJavaStaticAnalyzer_NetNewRenameAndAllowlist(t *testing.T) {
	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{
			"src/OldAuth.java": "class Auth {\n    void a() {}\n    void c() {}\n    void d() {}\n    void e() {}\n}\n",
		},
		map[string]string{
			"src/NewAuth.java": "class Auth {\n    void a() {}\n    void b() {}\n    void c() {}\n    void d() {}\n    void e() {}\n}\n",
			"src/Other.java":   "class Other {}\n",
		},
	)
	fakePMD := writeFakeTool(t, `
cwd=$(pwd)
case "$cwd" in
  *head*)
    cat <<EOF
{"files":[
  {"filename":"$cwd/src/NewAuth.java","violations":[
    {"beginline":1,"endline":1,"rule":"AvoidCatchingThrowable","ruleset":"Error Prone","description":"preexisting","priority":2},
    {"beginline":2,"endline":2,"rule":"HardCodedCryptoKey","ruleset":"Security","description":"new secret key","priority":1}
  ]},
  {"filename":"$cwd/src/Other.java","violations":[
    {"beginline":1,"endline":1,"rule":"UnusedLocalVariable","ruleset":"Best Practices","description":"out of scope","priority":3}
  ]}
]}
EOF
    exit 4
    ;;
  *base*)
    cat <<EOF
{"files":[
  {"filename":"$cwd/src/OldAuth.java","violations":[
    {"beginline":1,"endline":1,"rule":"AvoidCatchingThrowable","ruleset":"Error Prone","description":"preexisting","priority":2}
  ]}
]}
EOF
    exit 4
    ;;
esac
echo '{"files":[]}'
`)

	a := &JavaStaticAnalyzer{PMDBin: fakePMD}
	res, err := a.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "java",
		ChangedFiles: []string{"src/NewAuth.java"},
		DiffHunks:    map[string][]DiffHunk{"src/NewAuth.java": {{NewStart: 2, NewCount: 1}}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Skipped {
		t.Fatalf("unexpected skip: %s", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 {
		t.Fatalf("expected 1 net-new in-scope diagnostic, got %+v", res.Diagnostics)
	}
	d := res.Diagnostics[0]
	if d.Path != "src/NewAuth.java" || d.Rule != "pmd/HardCodedCryptoKey" || d.Severity != "high" || d.Category != "security" || !d.InDiffHunk {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}
}

func TestJavaStaticAnalyzer_NonZeroEmptyFailClosed(t *testing.T) {
	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"src/A.java": "class A {}\n"},
		map[string]string{"src/A.java": "class A { int x; }\n"},
	)
	fakePMD := writeFakeTool(t, `echo "config error" >&2; exit 2`)
	a := &JavaStaticAnalyzer{PMDBin: fakePMD}
	res, err := a.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "java",
		ChangedFiles: []string{"src/A.java"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.Skipped || !strings.Contains(res.SkipReason, "config error") {
		t.Fatalf("expected fail-closed skip on exit 2, got %+v", res)
	}
}

func TestCollectGitRenameCopyMapStrict_UnchangedSourceMultiDest(t *testing.T) {
	body := "class Base {\n    void a() {}\n    void b() {}\n    void c() {}\n    void d() {}\n}\n"
	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{"src/Base.java": body},
		map[string]string{
			"src/Base.java":  body,
			"src/Copy1.java": body,
			"src/Copy2.java": body,
		},
	)
	m, err := collectGitRenameCopyMapStrict(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	dests := m["src/Base.java"]
	if len(dests) != 2 {
		t.Fatalf("expected 2 copy destinations for src/Base.java, got %v", m)
	}
}
