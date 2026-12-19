package autoreview

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func initGoStaticFixtureRepo(t *testing.T, baseFiles, headFiles map[string]string) (repoDir, baseSHA, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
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
	for rel, content := range baseFiles {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	for rel, content := range headFiles {
		full := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA = runGit("rev-parse", "HEAD")
	return repoDir, baseSHA, headSHA
}

func countGitWorktrees(t *testing.T, repoDir string) int {
	t.Helper()
	cmd := exec.Command("git", "-C", repoDir, "worktree", "list", "--porcelain")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list failed: %v\n%s", err, string(out))
	}
	count := 0
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "worktree ") {
			count++
		}
	}
	return count
}

func TestGoStaticAnalyzer_NetNewVetAndCleanup(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}

	tmpParent := t.TempDir()
	t.Setenv("TMPDIR", tmpParent)

	baseFiles := map[string]string{
		"go.mod": "module example.com/staticfixture\n\ngo 1.24\n",
		"pkg/service.go": `package pkg

import "fmt"

// Runner executes work.
type Runner interface {
	Run(name string) string
}

type LocalRunner struct{}

func (LocalRunner) Run(name string) string {
	return fmt.Sprintf("%d", name) // pre-existing printf vet issue
}
`,
		"pkg/other.go": `package pkg

type RemoteRunner struct{}

func (*RemoteRunner) Run(name string) string {
	return name
}
`,
	}

	// Head keeps the pre-existing printf issue (shifted down by a comment line!),
	// adds a net-new printf issue in a new function, and modifies the interface.
	headFiles := map[string]string{
		"pkg/service.go": `package pkg

// shifted comment to test line-shift tolerance

import "fmt"

// Runner executes work.
type Runner interface {
	Run(name string) string
	Name() string
}

type LocalRunner struct{}

func (LocalRunner) Run(name string) string {
	return fmt.Sprintf("%d", name) // pre-existing printf vet issue
}

func (LocalRunner) Name() string {
	return "local"
}

func NetNewBug(count int) string {
	return fmt.Sprintf("%s", count) // net-new printf vet issue
}
`,
		"pkg/other.go": `package pkg

type RemoteRunner struct{}

func (*RemoteRunner) Run(name string) string {
	return name
}

func (*RemoteRunner) Name() string {
	return "remote"
}
`,
	}

	repoDir, baseSHA, headSHA := initGoStaticFixtureRepo(t, baseFiles, headFiles)
	hunks, err := GetDiffHunks(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("GetDiffHunks: %v", err)
	}

	analyzer := &GoStaticAnalyzer{
		Timeout:            60 * time.Second,
		DisableStaticcheck: true, // isolate go vet + go/types behavior deterministically
	}
	if analyzer.Name() != "go-static" {
		t.Fatalf("Name() = %q, want go-static", analyzer.Name())
	}
	if got := analyzer.Languages(); !slices.Equal(got, []string{"go"}) {
		t.Fatalf("Languages() = %v, want [go]", got)
	}

	start := time.Now()
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Repo:         "example/staticfixture",
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "go",
		ChangedFiles: []string{"pkg/service.go", "pkg/other.go"},
		DiffHunks:    hunks,
	})
	elapsed := time.Since(start)
	t.Logf("single-package warm AnalyzeDiff took %v (skipped=%v reason=%q diags=%d)", elapsed, res.Skipped, res.SkipReason, len(res.Diagnostics))
	if err != nil {
		t.Fatalf("AnalyzeDiff unexpected error: %v", err)
	}
	if res.Skipped {
		t.Fatalf("AnalyzeDiff unexpectedly skipped: %s", res.SkipReason)
	}

	var vetDiags, typesDiags []StaticDiagnostic
	for _, d := range res.Diagnostics {
		switch d.Analyzer {
		case "go-vet":
			vetDiags = append(vetDiags, d)
		case "go-types":
			typesDiags = append(typesDiags, d)
		}
	}

	// Pre-existing printf (%d for string) must be suppressed even though its line shifted.
	if len(vetDiags) != 1 {
		t.Fatalf("got %d go-vet diagnostics (%+v), want exactly 1 net-new finding", len(vetDiags), vetDiags)
	}
	gotVet := vetDiags[0]
	if gotVet.Path != "pkg/service.go" {
		t.Fatalf("vet diag path = %q, want pkg/service.go", gotVet.Path)
	}
	if !strings.Contains(gotVet.Message, "%s") {
		t.Fatalf("expected net-new %%s printf diagnostic, got %+v", gotVet)
	}
	if !gotVet.InDiffHunk {
		t.Fatalf("expected InDiffHunk=true for net-new diagnostic: %+v", gotVet)
	}

	// go/types disambiguator should resolve both concrete implementations of changed Runner interface.
	var foundImpl bool
	for _, d := range typesDiags {
		if d.Rule == "interface-impl" && strings.Contains(d.Title, "Runner") &&
			strings.Contains(d.Message, "LocalRunner") && strings.Contains(d.Message, "RemoteRunner") {
			foundImpl = true
			break
		}
	}
	if !foundImpl {
		t.Fatalf("expected go-types interface-impl diagnostic listing LocalRunner and RemoteRunner, got %+v", typesDiags)
	}

	// Zero leaked git worktrees and zero leftover temp worktree directories.
	if wtCount := countGitWorktrees(t, repoDir); wtCount != 1 {
		t.Fatalf("expected 1 git worktree after AnalyzeDiff, got %d", wtCount)
	}
	entries, err := os.ReadDir(tmpParent)
	if err != nil {
		t.Fatalf("ReadDir(tmpParent): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 leaked temp entries in %s, got %d", tmpParent, len(entries))
	}

	// Verify canceled context fails open and leaks zero worktrees.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cRes, cErr := analyzer.AnalyzeDiff(cancelCtx, StaticAnalyzeRequest{
		Repo:         "example/staticfixture",
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "go",
		ChangedFiles: []string{"pkg/service.go"},
		DiffHunks:    hunks,
	})
	if cErr != nil {
		t.Fatalf("AnalyzeDiff on canceled ctx should fail-open, got err: %v", cErr)
	}
	if !cRes.Skipped {
		t.Fatalf("AnalyzeDiff on canceled ctx should report Skipped=true, got %+v", cRes)
	}
	if wtCount := countGitWorktrees(t, repoDir); wtCount != 1 {
		t.Fatalf("expected 1 git worktree after canceled AnalyzeDiff, got %d", wtCount)
	}
	entries, err = os.ReadDir(tmpParent)
	if err != nil {
		t.Fatalf("ReadDir(tmpParent) after cancel: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 leaked temp entries after cancel in %s, got %d", tmpParent, len(entries))
	}
}

func TestGoStaticAnalyzer_FailOpenMissingGoAndNoGoMod(t *testing.T) {
	// Missing go toolchain fails open.
	repoDir, baseSHA, headSHA := initGoStaticFixtureRepo(t,
		map[string]string{"main.go": "package main\nfunc main() {}\n"},
		map[string]string{"main.go": "package main\nfunc main() { _ = 1 }\n"},
	)
	aMissingGo := &GoStaticAnalyzer{GoBin: "definitely-not-a-real-go-binary-541"}
	res, err := aMissingGo.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "go",
		ChangedFiles: []string{"main.go"},
	})
	if err != nil {
		t.Fatalf("missing go binary should fail-open, got err: %v", err)
	}
	if !res.Skipped || !strings.Contains(strings.ToLower(res.SkipReason), "go") {
		t.Fatalf("expected Skipped=true mentioning go, got %+v", res)
	}

	// No go.mod fails open and cleans up temp worktree.
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	tmpParent := t.TempDir()
	t.Setenv("TMPDIR", tmpParent)
	aNoMod := &GoStaticAnalyzer{DisableStaticcheck: true}
	resNoMod, err := aNoMod.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "go",
		ChangedFiles: []string{"main.go"},
	})
	if err != nil {
		t.Fatalf("missing go.mod should fail-open, got err: %v", err)
	}
	if !resNoMod.Skipped || !strings.Contains(resNoMod.SkipReason, "go.mod") {
		t.Fatalf("expected Skipped=true mentioning go.mod, got %+v", resNoMod)
	}
	if wtCount := countGitWorktrees(t, repoDir); wtCount != 1 {
		t.Fatalf("expected 1 git worktree after no-go.mod skip, got %d", wtCount)
	}
	entries, err := os.ReadDir(tmpParent)
	if err != nil {
		t.Fatalf("ReadDir(tmpParent): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected 0 leaked temp entries after no-go.mod skip, got %d", len(entries))
	}
}

func TestGoStaticAnalyzer_NeverInvokesGoTestAndScrubsEnv(t *testing.T) {
	if err := validateGoSubcommand("test"); err == nil {
		t.Fatalf("expected validateGoSubcommand(\"test\") to fail")
	}
	if err := validateGoSubcommand("vet"); err != nil {
		t.Fatalf("validateGoSubcommand(\"vet\") unexpected err: %v", err)
	}

	env := buildGoToolEnv([]string{
		"PATH=/usr/bin",
		"HOME=/tmp/home",
		"GOCACHE=/tmp/gocache",
		"GOMODCACHE=/tmp/gomodcache",
		"GITHUB_TOKEN=secret-gh",
		"GH_TOKEN=secret-gh2",
		"AWS_SECRET_ACCESS_KEY=secret-aws",
		"SSH_AUTH_SOCK=/tmp/ssh.sock",
		"OPENAI_API_KEY=secret-openai",
		"GOWORK=/some/workspace/go.work",
	})
	envMap := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok {
			envMap[k] = v
		}
	}
	for _, blocked := range []string{"GITHUB_TOKEN", "GH_TOKEN", "AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK", "OPENAI_API_KEY"} {
		if _, exists := envMap[blocked]; exists {
			t.Fatalf("secret env var %s leaked into go tool env: %v", blocked, env)
		}
	}
	if envMap["GOWORK"] != "off" {
		t.Fatalf("GOWORK = %q, want off", envMap["GOWORK"])
	}
	if envMap["GIT_TERMINAL_PROMPT"] != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT = %q, want 0", envMap["GIT_TERMINAL_PROMPT"])
	}
	if envMap["GOCACHE"] != "/tmp/gocache" || envMap["GOMODCACHE"] != "/tmp/gomodcache" {
		t.Fatalf("expected GOCACHE/GOMODCACHE preserved, got %v", envMap)
	}
}

func TestGoStaticAnalyzer_HighFanoutTypesDisambiguator(t *testing.T) {
	var b strings.Builder
	b.WriteString("package fanout\n\n")
	b.WriteString("type Worker interface { Do() }\n")
	b.WriteString("type Impl struct{}\n")
	b.WriteString("func (Impl) Do() {}\n")
	b.WriteString("func Target(w Worker) { w.Do() }\n")
	b.WriteString("func CallAll(w Worker) {\n")
	for i := 0; i < 22; i++ {
		fmt.Fprintf(&b, "\tTarget(w)\n")
	}
	b.WriteString("}\n")

	repoDir, baseSHA, headSHA := initGoStaticFixtureRepo(t,
		map[string]string{
			"go.mod":         "module example.com/fanout\n\ngo 1.24\n",
			"fanout/main.go": "package fanout\n",
		},
		map[string]string{
			"fanout/main.go": b.String(),
		},
	)
	hunks, err := GetDiffHunks(context.Background(), repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("GetDiffHunks: %v", err)
	}
	analyzer := &GoStaticAnalyzer{DisableStaticcheck: true}
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "go",
		ChangedFiles: []string{"fanout/main.go"},
		DiffHunks:    hunks,
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff: %v", err)
	}
	var foundFanout bool
	for _, d := range res.Diagnostics {
		if d.Analyzer == "go-types" && d.Rule == "high-fanout-symbol" && strings.Contains(d.Title, "Target") {
			foundFanout = true
			break
		}
	}
	if !foundFanout {
		t.Fatalf("expected high-fanout-symbol diagnostic for Target (>20 callers), got %+v", res.Diagnostics)
	}
}

type goStaticNoopPoster struct{}

func (goStaticNoopPoster) HasPostedReview(context.Context, string, int, string) (bool, error) {
	return false, nil
}

func (goStaticNoopPoster) PostReview(context.Context, PostRequest) (PostResult, error) {
	return PostResult{}, nil
}

func TestManager_StaticAnalysisDisabledByDefaultAndWiredWhenEnabled(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	// Disabled by default: custom registry must not be called.
	called := 0
	reg := NewAnalyzerRegistry()
	if err := reg.Register(&stubStaticAnalyzer{
		name:  "fake-go",
		langs: []string{"go"},
		fn: func(_ context.Context, _ StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
			called++
			return StaticAnalyzeResult{
				Analyzer: "fake-go",
				Language: "go",
				Diagnostics: []StaticDiagnostic{
					{Analyzer: "fake-go", Path: "added.go", Line: 1, Severity: "warning", Rule: "test", Message: "boom"},
				},
			}, nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	fix1 := newTestGitFixture(t, 1)
	var gotReq ReviewRequest
	mgrDisabled, err := NewManager(ManagerConfig{
		Store:           store,
		Config:          config.AutoReviewConfig{Enabled: true, Mode: config.AutoReviewModeShadow, Allowlist: []string{"org/repo"}},
		RepoDirResolver: func(context.Context, string) (string, error) { return fix1.MirrorDir, nil },
		StaticAnalyzers: reg,
		Runner: fakeRunnerFunc(func(_ context.Context, req ReviewRequest) (ReviewOutput, error) {
			gotReq = req
			return ReviewOutput{Summary: "ok"}, nil
		}),
		Poster: goStaticNoopPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager disabled: %v", err)
	}
	if _, err := mgrDisabled.RunOnce(context.Background(), PRCandidate{
		Repo: "org/repo", PRNumber: 1, BaseSHA: fix1.BaseSHA, HeadSHA: fix1.HeadSHA,
	}); err != nil {
		t.Fatalf("RunOnce disabled: %v", err)
	}
	if called != 0 || len(gotReq.StaticAnalysis) != 0 {
		t.Fatalf("disabled static analysis should not run: called=%d got=%+v", called, gotReq.StaticAnalysis)
	}

	// Enabled with default Go registration.
	mgrDefault, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:               true,
			Mode:                  config.AutoReviewModeShadow,
			Allowlist:             []string{"org/repo"},
			StaticAnalysisEnabled: true,
			StaticAnalysisTimeout: "30s",
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fix1.MirrorDir, nil },
		Runner: fakeRunnerFunc(func(_ context.Context, _ ReviewRequest) (ReviewOutput, error) {
			return ReviewOutput{Summary: "ok"}, nil
		}),
		Poster: goStaticNoopPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager enabled default: %v", err)
	}
	if got := mgrDefault.staticAnalyzers.LookupByLanguage("go"); len(got) != 1 || got[0].Name() != "go-static" {
		t.Fatalf("expected default go-static registration, got %v", got)
	}

	// Enabled with custom registry passes diagnostics into ReviewRequest and BuildReviewPrompt.
	fix2 := newTestGitFixture(t, 2)
	mgrEnabled, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:               true,
			Mode:                  config.AutoReviewModeShadow,
			Allowlist:             []string{"org/repo"},
			StaticAnalysisEnabled: true,
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fix2.MirrorDir, nil },
		StaticAnalyzers: reg,
		Runner: fakeRunnerFunc(func(_ context.Context, req ReviewRequest) (ReviewOutput, error) {
			gotReq = req
			return ReviewOutput{Summary: "ok"}, nil
		}),
		Poster: goStaticNoopPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager enabled: %v", err)
	}
	if _, err := mgrEnabled.RunOnce(context.Background(), PRCandidate{
		Repo: "org/repo", PRNumber: 2, BaseSHA: fix2.BaseSHA, HeadSHA: fix2.HeadSHA,
	}); err != nil {
		t.Fatalf("RunOnce enabled: %v", err)
	}
	if called != 1 || len(gotReq.StaticAnalysis) != 1 || len(gotReq.StaticAnalysis[0].Diagnostics) != 1 {
		t.Fatalf("expected static analysis result in ReviewRequest: called=%d got=%+v", called, gotReq.StaticAnalysis)
	}
	prompt := BuildReviewPrompt("", gotReq)
	if !strings.Contains(prompt, "Static Analysis Pre-Pass") || !strings.Contains(prompt, "boom") {
		t.Fatalf("expected prompt to include trusted Static Analysis Pre-Pass section, got:\n%s", prompt)
	}
	if strings.Index(prompt, "Static Analysis Pre-Pass") > strings.Index(prompt, "## Pull Request Content") {
		t.Fatalf("Static Analysis Pre-Pass must appear outside/before untrusted Pull Request Content section")
	}

	// Fail-open when analyzer returns an error.
	errReg := NewAnalyzerRegistry()
	if err := errReg.Register(&stubStaticAnalyzer{
		name:  "failing-go",
		langs: []string{"go"},
		fn: func(_ context.Context, _ StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
			return StaticAnalyzeResult{}, fmt.Errorf("simulated analyzer boom")
		},
	}); err != nil {
		t.Fatalf("Register errReg: %v", err)
	}
	fix3 := newTestGitFixture(t, 3)
	var failOpenReq ReviewRequest
	mgrFailOpen, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:               true,
			Mode:                  config.AutoReviewModeShadow,
			Allowlist:             []string{"org/repo"},
			StaticAnalysisEnabled: true,
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fix3.MirrorDir, nil },
		StaticAnalyzers: errReg,
		Runner: fakeRunnerFunc(func(_ context.Context, req ReviewRequest) (ReviewOutput, error) {
			failOpenReq = req
			return ReviewOutput{Summary: "ok"}, nil
		}),
		Poster: goStaticNoopPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager fail-open: %v", err)
	}
	if _, err := mgrFailOpen.RunOnce(context.Background(), PRCandidate{
		Repo: "org/repo", PRNumber: 3, BaseSHA: fix3.BaseSHA, HeadSHA: fix3.HeadSHA,
	}); err != nil {
		t.Fatalf("RunOnce should fail-open on analyzer error, got: %v", err)
	}
	if len(failOpenReq.StaticAnalysis) != 1 || !failOpenReq.StaticAnalysis[0].Skipped || !strings.Contains(failOpenReq.StaticAnalysis[0].SkipReason, "simulated analyzer boom") {
		t.Fatalf("expected skipped warning result on analyzer error, got %+v", failOpenReq.StaticAnalysis)
	}
}

func TestGoStaticAnalyzer_StaticcheckNDJSONAndLiveOptionalPath(t *testing.T) {
	wtRoot := "/tmp/example-wt"
	raw := strings.Join([]string{
		`{"code":"SA1000","severity":"error","location":{"file":"/tmp/example-wt/pkg/a.go","line":12,"column":3},"end":{"file":"/tmp/example-wt/pkg/a.go","line":12,"column":10},"message":"invalid regexp"}`,
		`{"code":"ST1000","severity":"ignored","location":{"file":"/tmp/example-wt/pkg/b.go","line":1,"column":1},"end":{"file":"/tmp/example-wt/pkg/b.go","line":1,"column":1},"message":"missing package comment"}`,
	}, "\n")
	diags, parsed := parseStaticcheckNDJSON(raw, wtRoot)
	if parsed != 2 || len(diags) != 2 {
		t.Fatalf("parseStaticcheckNDJSON parsed=%d len=%d diags=%+v, want 2", parsed, len(diags), diags)
	}
	if diags[0].Analyzer != "staticcheck" || diags[0].Rule != "SA1000" || diags[0].Severity != "high" ||
		diags[0].Path != "pkg/a.go" || diags[0].Line != 12 || diags[0].Message != "invalid regexp" {
		t.Fatalf("unexpected staticcheck diag[0]: %+v", diags[0])
	}
	if diags[1].Severity != "medium" || diags[1].Path != "pkg/b.go" {
		t.Fatalf("unexpected staticcheck diag[1]: %+v", diags[1])
	}

	// Verify nested multi-module package pattern helper avoids duplicating modRel.
	gotPats := sortedExistingPkgPatterns(func() string {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "submod", "pkg"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		return root
	}(), "submod", map[string]struct{}{"submod/pkg": {}})
	if !slices.Equal(gotPats, []string{"./pkg"}) {
		t.Fatalf("sortedExistingPkgPatterns nested mod = %v, want [./pkg]", gotPats)
	}

	// Verify go vet JSON stream parsing skips `# pkg` header lines.
	vetRaw := "# example.com/p\n{\n\t\"example.com/p\": {\n\t\t\"printf\": [\n\t\t\t{\n\t\t\t\t\"posn\": \"/tmp/example-wt/pkg/a.go:9:2\",\n\t\t\t\t\"message\": \"fmt.Sprintf format %d has arg x of wrong type string\"\n\t\t\t}\n\t\t]\n\t}\n}\n"
	vetDiags, vetObjs := parseGoVetJSONStream(vetRaw, wtRoot)
	if vetObjs != 1 || len(vetDiags) != 1 || vetDiags[0].Rule != "printf" || vetDiags[0].Path != "pkg/a.go" || vetDiags[0].Line != 9 {
		t.Fatalf("parseGoVetJSONStream objs=%d diags=%+v", vetObjs, vetDiags)
	}
}
