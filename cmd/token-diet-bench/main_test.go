package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Bench Test",
		"GIT_AUTHOR_EMAIL=bench@example.com",
		"GIT_COMMITTER_NAME=Bench Test",
		"GIT_COMMITTER_EMAIL=bench@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestRunBenchmark_EndToEndDeepSymbolCodeAndOverlay(t *testing.T) {
	repo := t.TempDir()
	gitRun(t, repo, "init", "-b", "main")

	// Put 250 padding lines BEFORE the target symbol so it lands deep past chunk ordinal 1,
	// exercising ordinal=-1 line-range context fetching in GetFileContextAtRef.
	var sb strings.Builder
	sb.WriteString("package demo\n\n")
	for i := 0; i < 250; i++ {
		sb.WriteString("// padding documentation line explaining unrelated architecture details for context budget measurement\n")
	}
	sb.WriteString("\n// TargetEngine handles commit-pinned execution with deterministic overlay verification.\n")
	sb.WriteString("func ComputeCommitExactDelta(base, target string) error {\n")
	sb.WriteString("\tif base == \"\" {\n")
	sb.WriteString("\t\treturn errSentinel(\"exact commit delta invariant violated\")\n")
	sb.WriteString("\t}\n")
	sb.WriteString("\treturn nil\n")
	sb.WriteString("}\n")
	for i := 0; i < 150; i++ {
		sb.WriteString("// trailing notes to ensure full-file reads remain much larger than targeted chunk context\n")
	}

	if err := os.WriteFile(filepath.Join(repo, "engine.go"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "caller.go"), []byte("package demo\nfunc Run() { _ = ComputeCommitExactDelta(\"a\", \"b\") }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-m", "v1 commit")
	v1SHA := gitRun(t, repo, "rev-parse", "HEAD")

	// Commit v2 modifies engine.go so querying v1SHA exercises the git-diff overlay.
	if err := os.WriteFile(filepath.Join(repo, "engine.go"), []byte(sb.String()+"\nfunc NewerV2Helper() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "engine.go")
	gitRun(t, repo, "commit", "-m", "v2 commit")

	tasks := []TaskSpec{
		{
			ID:           "sym-deep-delta",
			Category:     "symbol",
			Description:  "Find ComputeCommitExactDelta deep in engine.go",
			Query:        "ComputeCommitExactDelta",
			GrepPattern:  "ComputeCommitExactDelta",
			ExpectedPath: "engine.go",
			FetchContext: true,
		},
		{
			ID:           "code-overlay-verification",
			Category:     "code",
			Description:  "Find deterministic overlay verification code",
			Query:        "TargetEngine deterministic overlay verification",
			GrepPattern:  "TargetEngine|overlay verification",
			ExpectedPath: "engine.go",
		},
		{
			ID:           "phrase-invariant",
			Category:     "phrase",
			Description:  "Find exact invariant message",
			Query:        "exact commit delta invariant violated",
			GrepPattern:  "exact commit delta invariant violated",
			ExpectedPath: "engine.go",
		},
		{
			ID:           "overlay-v1",
			Category:     "overlay",
			Description:  "Find ComputeCommitExactDelta at v1",
			Query:        "ComputeCommitExactDelta",
			GrepPattern:  "ComputeCommitExactDelta",
			ExpectedPath: "engine.go",
			Ref:          v1SHA,
			FetchContext: true,
		},
	}

	rep, err := runBenchmark(context.Background(), repo, tasks, "HEAD", 3, 30)
	if err != nil {
		t.Fatalf("runBenchmark: %v", err)
	}
	if rep.Summary.Tasks != 4 {
		t.Fatalf("expected 4 tasks, got %d", rep.Summary.Tasks)
	}
	if rep.Summary.DriftVerifiedCount != 4 {
		t.Fatalf("expected 4/4 drift verified, got %d/4", rep.Summary.DriftVerifiedCount)
	}
	if rep.Summary.TreatmentHitAt1Count != 4 {
		t.Fatalf("expected 4/4 treatment hit@1, got %d/4", rep.Summary.TreatmentHitAt1Count)
	}
	// Deep symbol fetch_context must have returned real non-empty source context (>1000 bytes).
	if rep.Results[0].TreatmentTreeDB.Bytes < 1000 {
		t.Fatalf("expected deep fetch_context payload to include real source chunk bytes, got %d", rep.Results[0].TreatmentTreeDB.Bytes)
	}
	if rep.Summary.TreatmentTotalTokens >= rep.Summary.BaselineTopNTotalTokens {
		t.Fatalf("expected TreeDB tokens (%d) < baseline top-N tokens (%d)",
			rep.Summary.TreatmentTotalTokens, rep.Summary.BaselineTopNTotalTokens)
	}
	if rep.Results[3].TreatmentTreeDB.OverlayFiles < 1 {
		t.Fatalf("expected overlay task to exercise overlay_files >= 1, got %+v", rep.Results[3].TreatmentTreeDB)
	}
	rep.RepoArg = "/tmp/other repo"
	rep.TasksPath = "custom/suite.json"
	rep.OutJSONPath = "out/res.json"
	rep.OutMDPath = "out/README.md"
	md := renderMarkdown(rep)
	if !strings.Contains(md, "--repo '/tmp/other repo'") ||
		!strings.Contains(md, "--ref "+rep.RepoCommit) ||
		!strings.Contains(md, "--read-top-files 3") ||
		!strings.Contains(md, "--context-window-lines 30") ||
		!strings.Contains(md, "--tasks custom/suite.json") ||
		!strings.Contains(md, "--out-json out/res.json") ||
		!strings.Contains(md, "--out-md out/README.md") {
		t.Fatalf("expected Reproduce command to preserve all flags:\n%s", md)
	}

	// Regression: invalid flags rejected.
	if _, err := runBenchmark(context.Background(), repo, tasks, "HEAD", 0, 30); err == nil {
		t.Fatal("expected error for readTopFiles=0")
	}
	if _, err := runBenchmark(context.Background(), repo, tasks, "HEAD", 3, 0); err == nil {
		t.Fatal("expected error for ctxWindowLines=0")
	}

	// Regression: 0-match baseline must not produce NaN/-Inf or fail JSON marshaling.
	zeroTasks := []TaskSpec{{
		ID:           "zero-match",
		Category:     "phrase",
		Description:  "Unmatched phrase",
		Query:        "definitely_nonexistent_sentinel_phrase_xyz",
		GrepPattern:  "definitely_nonexistent_sentinel_phrase_xyz",
		ExpectedPath: "engine.go",
	}}
	zeroRep, err := runBenchmark(context.Background(), repo, zeroTasks, "HEAD", 3, 30)
	if err != nil {
		t.Fatalf("zero-match runBenchmark: %v", err)
	}
	if _, err := json.MarshalIndent(zeroRep, "", "  "); err != nil {
		t.Fatalf("json.MarshalIndent failed on zero-match report: %v", err)
	}
}
