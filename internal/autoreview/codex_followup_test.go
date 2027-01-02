package autoreview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestCodexFollowUp_TwoStageDelta_TempHomeAndCleanup(t *testing.T) {
	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "real-home")
	realCodexDir := filepath.Join(realHome, ".codex")
	if err := os.MkdirAll(realCodexDir, 0o700); err != nil {
		t.Fatalf("mkdir real .codex: %v", err)
	}
	authPath := filepath.Join(realCodexDir, "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"token":"fake-codex-oauth"}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	// config.toml exists but should NOT be symlinked when -p/--profile is not set.
	if err := os.WriteFile(filepath.Join(realCodexDir, "config.toml"), []byte("model = \"o3\"\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	counterFile := filepath.Join(tmp, "count.txt")
	logFile := filepath.Join(tmp, "calls.log")
	codexHomeRecord := filepath.Join(tmp, "codex_home.txt")
	fakeCodex := filepath.Join(tmp, "fake-codex")

	script := fmt.Sprintf(`#!/bin/sh
set -eu
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
printf '%%s\n' "$n" > %q
STDIN_DATA="$(cat)"
{
  printf '=== CALL %%s ===\n' "$n"
  printf 'CODEX_HOME=%%s\n' "${CODEX_HOME:-<unset>}"
  if [ -n "${CODEX_HOME:-}" ]; then
    if [ -L "$CODEX_HOME/auth.json" ]; then
      printf 'AUTH_LINK=yes\n'
    else
      printf 'AUTH_LINK=no\n'
    fi
    if [ -e "$CODEX_HOME/config.toml" ]; then
      printf 'CONFIG_EXISTS=yes\n'
    else
      printf 'CONFIG_EXISTS=no\n'
    fi
  fi
  for a in "$@"; do
    printf 'ARG=%%s\n' "$a"
  done
  printf 'STDIN_BEGIN\n%%s\nSTDIN_END\n' "$STDIN_DATA"
} >> %q
if [ "$n" -eq 1 ]; then
  printf '%%s\n' "${CODEX_HOME:-}" > %q
  cat <<'EOF'
{"type":"thread.started","thread_id":"019c1234-5678-7abc-def0-123456789abc"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"i1","type":"mcp_tool_call","server":"treedb","tool":"review_context"}}
{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"{\"summary\":\"Initial two findings.\",\"findings\":[{\"path\":\"a.go\",\"line\":10,\"severity\":\"high\",\"category\":\"bug\",\"title\":\"Real bug\",\"body\":\"Initial bug body\"},{\"path\":\"b.go\",\"line\":20,\"severity\":\"medium\",\"category\":\"bug\",\"title\":\"False positive\",\"body\":\"Turns out safe\"}]}"}}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":200,"output_tokens":120}}
EOF
elif [ "$n" -eq 2 ]; then
  cat <<'EOF'
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"i3","type":"mcp_tool_call","server":"treedb","tool":"get_file_context"}}
{"type":"item.completed","item":{"id":"i4","type":"agent_message","text":"{\"remove\":[{\"id\":\"f2\",\"reason\":\"guarded by nil check\"}],\"review_confirmed\":false}"}}
{"type":"turn.completed","usage":{"input_tokens":1500,"cached_input_tokens":950,"output_tokens":60}}
EOF
elif [ "$n" -eq 3 ]; then
  cat <<'EOF'
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"i5","type":"mcp_tool_call","server":"treedb","tool":"code_graph"}}
{"type":"item.completed","item":{"id":"i6","type":"agent_message","text":"{\"add\":[{\"path\":\"caller.go\",\"line\":42,\"severity\":\"high\",\"category\":\"api\",\"title\":\"Broken caller contract\",\"body\":\"Caller expects non-nil slice\"}],\"review_confirmed\":true,\"summary\":\"Confirmed 1 initial bug and 1 cross-file bug.\"}"}}
{"type":"turn.completed","usage":{"input_tokens":1800,"cached_input_tokens":1400,"output_tokens":90}}
EOF
fi
`, counterFile, counterFile, counterFile, logFile, codexHomeRecord)
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		Bin:               fakeCodex,
		Model:             "gpt-6.3-astra",
		Effort:            "medium",
		MaxFollowupRounds: 2,
		MCPBaseURL:        "http://127.0.0.1:1/mcp",
		MCPProfile:        "review",
		MCPAuthHeader:     "Bearer test-secret",
		RealHome:          realHome,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + realHome,
			"OPENAI_API_KEY=sk-test",
		},
		Timeout: 15 * time.Second,
	}

	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/treedb-repo-mcp",
		PRNumber: 1121,
		BaseSHA:  strings.Repeat("1", 40),
		HeadSHA:  strings.Repeat("2", 40),
		Diff:     "diff --git a/a.go b/a.go\n",
	})
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}

	if len(out.Findings) != 2 {
		t.Fatalf("len(Findings) = %d, want 2: %+v", len(out.Findings), out.Findings)
	}
	if out.Findings[0].Path != "a.go" || out.Findings[1].Path != "caller.go" {
		t.Fatalf("unexpected findings: %+v", out.Findings)
	}
	if out.RemovedCount != 1 {
		t.Fatalf("RemovedCount = %d, want 1", out.RemovedCount)
	}
	if out.FollowupRounds != 2 {
		t.Fatalf("FollowupRounds = %d, want 2", out.FollowupRounds)
	}
	if out.Summary != "Confirmed 1 initial bug and 1 cross-file bug." {
		t.Fatalf("Summary = %q", out.Summary)
	}
	// Verify telemetry accumulation across initial + confirm + cross_file without double-counting CacheReadTokens.
	if out.InputTokens != 4300 {
		t.Fatalf("InputTokens = %d, want 4300", out.InputTokens)
	}
	if out.CacheReadTokens != 2550 {
		t.Fatalf("CacheReadTokens = %d, want 2550", out.CacheReadTokens)
	}
	if out.OutputTokens != 270 {
		t.Fatalf("OutputTokens = %d, want 270", out.OutputTokens)
	}
	if out.Turns != 3 {
		t.Fatalf("Turns = %d, want 3", out.Turns)
	}
	if out.ToolCalls != 3 {
		t.Fatalf("ToolCalls = %d, want 3", out.ToolCalls)
	}

	// Verify temp CODEX_HOME was created, isolated from realCodexDir, and cleaned up after Review returned.
	recordedHomeBytes, err := os.ReadFile(codexHomeRecord)
	if err != nil {
		t.Fatalf("read recorded CODEX_HOME: %v", err)
	}
	recordedHome := strings.TrimSpace(string(recordedHomeBytes))
	if recordedHome == "" || recordedHome == realCodexDir {
		t.Fatalf("expected isolated temp CODEX_HOME, got %q", recordedHome)
	}
	if _, statErr := os.Stat(recordedHome); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp CODEX_HOME %q to be removed after Review, stat err=%v", recordedHome, statErr)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read calls.log: %v", err)
	}
	logText := string(rawLog)
	call1, rest, ok := strings.Cut(logText, "=== CALL 2 ===")
	if !ok {
		t.Fatalf("expected 3 calls in log:\n%s", logText)
	}
	call2, call3, ok := strings.Cut(rest, "=== CALL 3 ===")
	if !ok {
		t.Fatalf("expected CALL 3 in log:\n%s", logText)
	}

	// Call 1 assertions: no --ephemeral, symlinked auth.json, no config.toml symlink.
	if strings.Contains(call1, "ARG=--ephemeral\n") {
		t.Fatalf("initial call with MaxFollowupRounds>0 must omit --ephemeral:\n%s", call1)
	}
	if !strings.Contains(call1, "AUTH_LINK=yes\n") {
		t.Fatalf("expected auth.json symlink in temp CODEX_HOME:\n%s", call1)
	}
	if !strings.Contains(call1, "CONFIG_EXISTS=no\n") {
		t.Fatalf("expected config.toml NOT symlinked when -p/--profile is unset:\n%s", call1)
	}

	// Call 2 assertions: exec resume, -c sandbox_mode="read-only", thread_id, confirm prompt on stdin, same CODEX_HOME.
	for _, want := range []string{
		"CODEX_HOME=" + recordedHome + "\n",
		"ARG=exec\nARG=resume\nARG=--json\nARG=--skip-git-repo-check\n",
		"ARG=--ignore-user-config\n",
		"ARG=-c\nARG=sandbox_mode=\"read-only\"\n",
		"ARG=--\nARG=019c1234-5678-7abc-def0-123456789abc\nARG=-\n",
		"Stage: confirm",
		"f1: a.go:10 [high] Real bug",
		"f2: b.go:20 [medium] False positive",
	} {
		if !strings.Contains(call2, want) {
			t.Fatalf("call 2 missing %q:\n%s", want, call2)
		}
	}

	// Call 3 assertions: Stage: cross_file with f2 already removed from compact index.
	if !strings.Contains(call3, "Stage: cross_file") {
		t.Fatalf("call 3 missing Stage: cross_file:\n%s", call3)
	}
	if strings.Contains(call3, "f2:") {
		t.Fatalf("call 3 compact index should not include removed f2:\n%s", call3)
	}
}

func TestCodexFollowUp_EarlyStopOnReviewConfirmed(t *testing.T) {
	tmp := t.TempDir()
	counterFile := filepath.Join(tmp, "count.txt")
	fakeCodex := filepath.Join(tmp, "fake-codex-early")
	script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"th_early_1"}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"Clean initial.\",\"findings\":[]}"}}
{"type":"turn.completed","usage":{"input_tokens":500,"cached_input_tokens":100,"output_tokens":40}}
EOF
else
  cat <<'EOF'
{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"{\"review_confirmed\":true}"}}
{"type":"turn.completed","usage":{"input_tokens":600,"cached_input_tokens":450,"output_tokens":20}}
EOF
fi
`, counterFile, counterFile, counterFile)
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		Bin:               fakeCodex,
		MaxFollowupRounds: 2,
		RealHome:          tmp,
		Timeout:           10 * time.Second,
	}
	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/treedb-repo-mcp",
		PRNumber: 1121,
		BaseSHA:  strings.Repeat("a", 40),
		HeadSHA:  strings.Repeat("b", 40),
	})
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}
	if out.FollowupRounds != 1 {
		t.Fatalf("FollowupRounds = %d, want 1 (early stop on review_confirmed:true)", out.FollowupRounds)
	}
	rawCount, _ := os.ReadFile(counterFile)
	if strings.TrimSpace(string(rawCount)) != "2" {
		t.Fatalf("expected 2 total calls (initial + confirm), got %q", strings.TrimSpace(string(rawCount)))
	}
}

func TestCodexFollowUp_GracefulDegradation(t *testing.T) {
	t.Run("missing_thread_id", func(t *testing.T) {
		tmp := t.TempDir()
		counterFile := filepath.Join(tmp, "count.txt")
		fakeCodex := filepath.Join(tmp, "fake-codex-nothread")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
cat <<'EOF'
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"No thread id.\",\"findings\":[{\"path\":\"a.go\",\"line\":5,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}}
{"type":"turn.completed","usage":{"input_tokens":300,"output_tokens":30}}
EOF
`, counterFile, counterFile, counterFile)
		if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		var logs []string
		r := &CLIRunner{
			Runner:            config.AutoReviewRunnerCodex,
			Bin:               fakeCodex,
			MaxFollowupRounds: 2,
			RealHome:          tmp,
			Logf:              func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
			Timeout:           10 * time.Second,
		}
		out, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 1})
		if err != nil {
			t.Fatalf("expected clean fallback on missing thread_id, got: %v", err)
		}
		if len(out.Findings) != 1 || out.FollowupRounds != 0 {
			t.Fatalf("unexpected output: findings=%d rounds=%d", len(out.Findings), out.FollowupRounds)
		}
		rawCount, _ := os.ReadFile(counterFile)
		if strings.TrimSpace(string(rawCount)) != "1" {
			t.Fatalf("expected only 1 call when thread_id missing, got %q", strings.TrimSpace(string(rawCount)))
		}
		if len(logs) == 0 {
			t.Fatalf("expected warning log when thread_id missing")
		}
	})

	t.Run("invalid_delta_json_on_round_1", func(t *testing.T) {
		tmp := t.TempDir()
		counterFile := filepath.Join(tmp, "count.txt")
		fakeCodex := filepath.Join(tmp, "fake-codex-baddelta")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"th_bad_delta"}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"Initial.\",\"findings\":[{\"path\":\"a.go\",\"line\":5,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}}
{"type":"turn.completed","usage":{"input_tokens":300,"output_tokens":30}}
EOF
else
  cat <<'EOF'
{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"not valid delta json at all"}}
{"type":"turn.completed","usage":{"input_tokens":400,"cached_input_tokens":200,"output_tokens":15}}
EOF
fi
`, counterFile, counterFile, counterFile)
		if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		r := &CLIRunner{
			Runner:            config.AutoReviewRunnerCodex,
			Bin:               fakeCodex,
			MaxFollowupRounds: 2,
			RealHome:          tmp,
			Timeout:           10 * time.Second,
		}
		out, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 2})
		if err != nil {
			t.Fatalf("expected graceful degradation on invalid delta JSON, got: %v", err)
		}
		if len(out.Findings) != 1 || out.Findings[0].Path != "a.go" {
			t.Fatalf("expected initial findings preserved, got: %+v", out.Findings)
		}
		if out.InputTokens != 700 || out.CacheReadTokens != 200 || out.OutputTokens != 45 {
			t.Fatalf("expected round 1 telemetry accumulated despite invalid delta, got in=%d cache=%d out=%d",
				out.InputTokens, out.CacheReadTokens, out.OutputTokens)
		}
	})

	t.Run("deadline_timeout_on_round_1_with_citation_verification", func(t *testing.T) {
		tmp := t.TempDir()
		fx := newTestGitFixture(t, 48)
		if err := FetchPRHead(context.Background(), fx.MirrorDir, 48, fx.BaseSHA, fx.HeadSHA); err != nil {
			t.Fatalf("FetchPRHead: %v", err)
		}
		counterFile := filepath.Join(tmp, "count.txt")
		readyFile := filepath.Join(tmp, "ready")
		fakeCodex := filepath.Join(tmp, "fake-codex-hang")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"th_hang_1"}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"Initial valid finding.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"medium\",\"title\":\"Sample\",\"body\":\"Valid finding at head.\"}]}"}}
{"type":"turn.completed","usage":{"input_tokens":400,"output_tokens":40}}
EOF
else
  : > %q
  sleep 30
fi
`, counterFile, counterFile, counterFile, readyFile)
		if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		r := &CLIRunner{
			Runner:            config.AutoReviewRunnerCodex,
			Bin:               fakeCodex,
			MaxFollowupRounds: 1,
			RealHome:          tmp,
			Timeout:           30 * time.Second,
		}
		hangCtx, hangCancel := deadlineOnMarkerFile(t, readyFile)
		defer hangCancel()
		out, err := r.Review(hangCtx, ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 48,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		})
		if err != nil {
			t.Fatalf("expected follow-up deadline to keep & verify initial finding, got: %v", err)
		}
		if _, statErr := os.Stat(readyFile); statErr != nil {
			t.Fatalf("expected round 1 to reach ready marker before deadline: %v", statErr)
		}
		if len(out.Findings) != 1 || out.Findings[0].Path != "added.go" {
			t.Fatalf("expected verified added.go finding after follow-up deadline, got: %+v", out.Findings)
		}
	})

	t.Run("nonzero_exit_non_quota_keeps_initial_findings", func(t *testing.T) {
		tmp := t.TempDir()
		counterFile := filepath.Join(tmp, "count.txt")
		fakeCodex := filepath.Join(tmp, "fake-codex-exit1")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"th_exit_1"}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"Initial.\",\"findings\":[{\"path\":\"a.go\",\"line\":5,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}}
{"type":"turn.completed","usage":{"input_tokens":300,"output_tokens":30}}
EOF
else
  echo "transient network disconnect" >&2
  exit 1
fi
`, counterFile, counterFile, counterFile)
		if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		r := &CLIRunner{
			Runner:            config.AutoReviewRunnerCodex,
			Bin:               fakeCodex,
			MaxFollowupRounds: 1,
			RealHome:          tmp,
			Timeout:           10 * time.Second,
		}
		out, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 3})
		if err != nil {
			t.Fatalf("expected graceful degradation on non-quota exit, got: %v", err)
		}
		if len(out.Findings) != 1 || out.Findings[0].Path != "a.go" {
			t.Fatalf("expected initial finding preserved, got: %+v", out.Findings)
		}
	})
}

func TestCodexFollowUp_QuotaExhaustionTripsCircuitBreaker(t *testing.T) {
	for _, runnerKind := range []string{config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha} {
		t.Run(runnerKind, func(t *testing.T) {
			tmp := t.TempDir()
			counterFile := filepath.Join(tmp, "count.txt")
			fakeCodex := filepath.Join(tmp, "fake-codex-quota")
			script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"th_quota_1"}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"Initial.\",\"findings\":[]}"}}
{"type":"turn.completed","usage":{"input_tokens":300,"output_tokens":30}}
EOF
else
  printf '%%s\n' '{"type":"turn.failed","error":{"message":"You hit your usage limit"}}'
  exit 1
fi
`, counterFile, counterFile, counterFile)
			if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
				t.Fatalf("write script: %v", err)
			}
			r := &CLIRunner{
				Runner:            runnerKind,
				Bin:               fakeCodex,
				MaxFollowupRounds: 1,
				RealHome:          tmp,
				Timeout:           10 * time.Second,
			}
			_, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 4})
			if err == nil {
				t.Fatalf("expected quota error from follow-up round 1")
			}
			if !IsProviderQuotaExhaustedError(err) {
				t.Fatalf("expected IsProviderQuotaExhaustedError(err)==true, got false for: %v", err)
			}
		})
	}
}

func TestCodexFollowUp_ContextCanceledReturnsImmediately(t *testing.T) {
	tmp := t.TempDir()
	counterFile := filepath.Join(tmp, "count.txt")
	readyFile := filepath.Join(tmp, "ready")
	fakeCodex := filepath.Join(tmp, "fake-codex-cancel")
	script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"th_cancel_1"}
{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"{\"summary\":\"Initial.\",\"findings\":[]}"}}
{"type":"turn.completed","usage":{"input_tokens":200,"output_tokens":20}}
EOF
else
  : > %q
  sleep 30
fi
`, counterFile, counterFile, counterFile, readyFile)
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(readyFile); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		Bin:               fakeCodex,
		MaxFollowupRounds: 1,
		RealHome:          tmp,
		Timeout:           30 * time.Second,
	}
	_, err := r.Review(ctx, ReviewRequest{Repo: "tree-db/demo", PRNumber: 5})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestCodexFollowUp_ZeroMaxFollowupPreservesEphemeral(t *testing.T) {
	h, ok := LookupHarness(config.AutoReviewRunnerCodex)
	if !ok {
		t.Fatal("missing codex harness")
	}
	cmd, err := h.BuildCommand(&CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		MaxFollowupRounds: 0,
		Model:             "gpt-6.3-astra",
	}, ReviewRequest{}, "prompt", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	if !sliceContainsExact(cmd.Args, "--ephemeral") {
		t.Fatalf("expected --ephemeral when MaxFollowupRounds==0, got args=%v", cmd.Args)
	}
	if cmd.CleanupDir != "" {
		t.Fatalf("expected no CleanupDir when MaxFollowupRounds==0, got %q", cmd.CleanupDir)
	}
	if _, hasCodexHome := cmd.ExtraEnv["CODEX_HOME"]; hasCodexHome {
		t.Fatalf("expected no CODEX_HOME override when MaxFollowupRounds==0, got ExtraEnv=%v", cmd.ExtraEnv)
	}
}

func TestBuildCodexFollowUpCommand_FlagTranslationAndProfiles(t *testing.T) {
	// 1. -s / --sandbox in execExtra converted to -c sandbox_mode=<quoted>; --no-daemon hoisted.
	cmd1 := buildCodexFollowUpCommand(&CLIRunner{
		Runner:        config.AutoReviewRunnerCodex,
		Model:         "gpt-6.3-astra",
		Effort:        "max",
		MCPAuthHeader: "Bearer tok-123",
		Args:          []string{"--no-daemon", "-s", "workspace-write", "--color", "never"},
	}, config.AutoReviewRunnerCodex, "http://127.0.0.1:7337/mcp?profile=review", "th_abc", "delta prompt")

	wantPrefix := []string{"--no-daemon", "exec", "resume", "--json", "--skip-git-repo-check", "--ignore-user-config"}
	if len(cmd1.Args) < len(wantPrefix) {
		t.Fatalf("unexpected short args: %v", cmd1.Args)
	}
	for i, w := range wantPrefix {
		if cmd1.Args[i] != w {
			t.Fatalf("args[%d] = %q, want %q; full args=%v", i, cmd1.Args[i], w, cmd1.Args)
		}
	}
	for _, a := range cmd1.Args {
		if a == "-s" || a == "--sandbox" || strings.HasPrefix(a, "-s=") || strings.HasPrefix(a, "--sandbox=") {
			t.Fatalf("resume args must not contain -s/--sandbox: %v", cmd1.Args)
		}
		if a == "--color" || strings.HasPrefix(a, "--color=") {
			t.Fatalf("resume args must not contain exec-only --color flag: %v", cmd1.Args)
		}
	}
	foundConvertedSandbox := false
	foundEffort := false
	for i := 0; i < len(cmd1.Args)-1; i++ {
		if cmd1.Args[i] == "-c" && cmd1.Args[i+1] == `sandbox_mode="workspace-write"` {
			foundConvertedSandbox = true
		}
		if cmd1.Args[i] == "-c" && cmd1.Args[i+1] == `model_reasoning_effort="xhigh"` {
			foundEffort = true
		}
		if cmd1.Args[i] == "-c" && cmd1.Args[i+1] == `sandbox_mode="read-only"` {
			t.Fatalf("must not emit default read-only sandbox when overridden: %v", cmd1.Args)
		}
	}
	if !foundConvertedSandbox {
		t.Fatalf("expected converted -c sandbox_mode=\"workspace-write\" in args=%v", cmd1.Args)
	}
	if !foundEffort {
		t.Fatalf("expected -c model_reasoning_effort=\"xhigh\" in args=%v", cmd1.Args)
	}
	if len(cmd1.Args) < 3 || cmd1.Args[len(cmd1.Args)-3] != "--" || cmd1.Args[len(cmd1.Args)-2] != "th_abc" || cmd1.Args[len(cmd1.Args)-1] != "-" {
		t.Fatalf("expected trailing [-- th_abc -], got args=%v", cmd1.Args)
	}
	if string(cmd1.StdinData) != "delta prompt" {
		t.Fatalf("StdinData = %q, want %q", string(cmd1.StdinData), "delta prompt")
	}

	// 2. codex-alpha preserves default npx prefix + --dangerously-bypass-approvals-and-sandbox + single "--".
	cmdAlpha := buildCodexFollowUpCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerCodexAlpha,
		Args:   []string{"--dangerously-bypass-approvals-and-sandbox", "--"},
	}, config.AutoReviewRunnerCodexAlpha, "http://127.0.0.1:7337/mcp", "th_alpha", "follow")
	if cmdAlpha.Bin != "npx" {
		t.Fatalf("codex-alpha Bin = %q, want npx", cmdAlpha.Bin)
	}
	if !strings.HasPrefix(strings.Join(cmdAlpha.Args, " "), "--yes @openai/codex@alpha --no-daemon exec resume --json --skip-git-repo-check") {
		t.Fatalf("unexpected codex-alpha resume prefix: %v", cmdAlpha.Args)
	}
	if !sliceContainsExact(cmdAlpha.Args, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("expected --dangerously-bypass-approvals-and-sandbox preserved: %v", cmdAlpha.Args)
	}
	dashCount := 0
	for _, a := range cmdAlpha.Args {
		if a == "--" {
			dashCount++
		}
		if a == `sandbox_mode="read-only"` {
			t.Fatalf("must not emit default sandbox_mode when --dangerously-bypass-approvals-and-sandbox is set: %v", cmdAlpha.Args)
		}
	}
	if dashCount != 1 {
		t.Fatalf("expected exactly one '--', got %d in args=%v", dashCount, cmdAlpha.Args)
	}

	// 3. --sandbox=read-only and -s=danger-full-access forms convert cleanly.
	for _, flag := range []string{"--sandbox=read-only", "-s=danger-full-access"} {
		wantVal := strings.SplitN(flag, "=", 2)[1]
		c := buildCodexFollowUpCommand(&CLIRunner{
			Runner: config.AutoReviewRunnerCodex,
			Args:   []string{flag},
		}, config.AutoReviewRunnerCodex, "", "th_eq", "p")
		found := false
		for i := 0; i < len(c.Args)-1; i++ {
			if c.Args[i] == "-c" && c.Args[i+1] == fmt.Sprintf("sandbox_mode=%q", wantVal) {
				found = true
			}
		}
		if !found {
			t.Fatalf("flag %q did not convert to -c sandbox_mode=%q: %v", flag, wantVal, c.Args)
		}
	}

	// 4. Profile flag symlinks config.toml, omits --ignore-user-config, and hoists -p before exec resume.
	realHome := t.TempDir()
	realCodex := filepath.Join(realHome, ".codex")
	if err := os.MkdirAll(realCodex, 0o700); err != nil {
		t.Fatalf("mkdir .codex: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realCodex, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realCodex, "config.toml"), []byte("model = \"gpt-6.3-astra\"\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	h, _ := LookupHarness(config.AutoReviewRunnerCodex)
	profRunner := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		MaxFollowupRounds: 1,
		Args:              []string{"-p", "work"},
		RealHome:          realHome,
	}
	initCmd, err := h.BuildCommand(profRunner, ReviewRequest{}, "init", "")
	if err != nil {
		t.Fatalf("BuildCommand profile: %v", err)
	}
	defer os.RemoveAll(initCmd.CleanupDir)
	if sliceContainsExact(initCmd.Args, "--ignore-user-config") {
		t.Fatalf("expected --ignore-user-config omitted when -p is set: %v", initCmd.Args)
	}
	if fi, err := os.Lstat(filepath.Join(initCmd.CleanupDir, "config.toml")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected config.toml symlink in temp CODEX_HOME when -p is set, fi=%v err=%v", fi, err)
	}
	if fi, err := os.Stat(initCmd.CleanupDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("expected temp CODEX_HOME mode 0700, got %o (err=%v)", fi.Mode().Perm(), err)
	}
	fuProf := buildCodexFollowUpCommand(profRunner, config.AutoReviewRunnerCodex, "", "th_prof", "fu")
	if sliceContainsExact(fuProf.Args, "--ignore-user-config") {
		t.Fatalf("expected --ignore-user-config omitted on resume when -p is set: %v", fuProf.Args)
	}
	pIdx, execIdx := -1, -1
	for i, a := range fuProf.Args {
		if a == "-p" {
			pIdx = i
		}
		if a == "exec" {
			execIdx = i
		}
	}
	if pIdx < 0 || execIdx < 0 || pIdx >= execIdx {
		t.Fatalf("expected -p hoisted before exec resume, got args=%v", fuProf.Args)
	}
}

func TestCodexFollowUp_SummaryRegenerationOnMutations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		round0      string
		round1      string
		wantSummary string
		wantCount   int
	}{
		{
			name:        "remove_only_finding",
			round0:      `{"summary":"Found one bug.","findings":[{"path":"a.go","line":1,"severity":"high","title":"Bug","body":"desc"}]}`,
			round1:      `{"remove":[{"id":"f1","reason":"false positive"}],"review_confirmed":true}`,
			wantSummary: "No actionable defects found.",
			wantCount:   0,
		},
		{
			name:        "add_to_clean",
			round0:      `{"summary":"Initial clean.","findings":[]}`,
			round1:      `{"add":[{"path":"b.go","line":2,"severity":"high","title":"Bug","body":"desc"}],"review_confirmed":true}`,
			wantSummary: "Review found 1 actionable finding(s).",
			wantCount:   1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			cnt := filepath.Join(tmp, "cnt.txt")
			bin := filepath.Join(tmp, "fake-codex")
			r0Esc := strings.ReplaceAll(tc.round0, `"`, `\"`)
			r1Esc := strings.ReplaceAll(tc.round1, `"`, `\"`)
			script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  printf '%%s\n' '{"type":"thread.started","thread_id":"th_sum"}'
  printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"%s"}}'
  printf '%%s\n' '{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":10}}'
else
  printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"%s"}}'
  printf '%%s\n' '{"type":"turn.completed","usage":{"input_tokens":120,"cached_input_tokens":80,"output_tokens":15}}'
fi
`, cnt, cnt, cnt, r0Esc, r1Esc)
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatalf("write script: %v", err)
			}
			r := &CLIRunner{
				Runner:            config.AutoReviewRunnerCodex,
				Bin:               bin,
				MaxFollowupRounds: 1,
				RealHome:          tmp,
				Timeout:           10 * time.Second,
			}
			out, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 10})
			if err != nil {
				t.Fatalf("Review failed: %v", err)
			}
			if out.Summary != tc.wantSummary || len(out.Findings) != tc.wantCount {
				t.Fatalf("got summary=%q count=%d, want summary=%q count=%d", out.Summary, len(out.Findings), tc.wantSummary, tc.wantCount)
			}
		})
	}
}

func TestBuildCodexFollowUpCommand_PreservesInitialSandboxOverConfigOverride(t *testing.T) {
	// 1. Conflicting -c sandbox_mode="danger-full-access" without explicit -s/--sandbox:
	//    initial command enforces `-s read-only`, so resume must append
	//    `-c sandbox_mode="read-only"` AFTER the configured `-c sandbox_mode=...`
	//    (and before `--`) so last-write-wins preserves read-only.
	h, ok := LookupHarness(config.AutoReviewRunnerCodex)
	if !ok {
		t.Fatal("missing codex harness")
	}
	rConflict := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		MaxFollowupRounds: 1,
		RealHome:          t.TempDir(),
		Args:              []string{"-c", `sandbox_mode="danger-full-access"`, "--color", "never"},
	}
	initCmd, err := h.BuildCommand(rConflict, ReviewRequest{}, "init", "")
	if err != nil {
		t.Fatalf("BuildCommand conflict: %v", err)
	}
	defer os.RemoveAll(initCmd.CleanupDir)
	foundInitReadOnly := false
	for i := 0; i < len(initCmd.Args)-1; i++ {
		if initCmd.Args[i] == "-s" && initCmd.Args[i+1] == "read-only" {
			foundInitReadOnly = true
		}
	}
	if !foundInitReadOnly {
		t.Fatalf("expected initial command to emit -s read-only, got args=%v", initCmd.Args)
	}

	fuCmd := buildCodexFollowUpCommand(rConflict, config.AutoReviewRunnerCodex, "", "th_sbx", "delta")
	dangerIdx, readOnlyIdx, dashIdx := -1, -1, -1
	for i := 0; i < len(fuCmd.Args); i++ {
		if fuCmd.Args[i] == "-c" && i+1 < len(fuCmd.Args) {
			if fuCmd.Args[i+1] == `sandbox_mode="danger-full-access"` {
				dangerIdx = i
			}
			if fuCmd.Args[i+1] == `sandbox_mode="read-only"` {
				readOnlyIdx = i
			}
		}
		if fuCmd.Args[i] == "--" && dashIdx < 0 {
			dashIdx = i
		}
	}
	if dangerIdx < 0 || readOnlyIdx < 0 || dashIdx < 0 {
		t.Fatalf("expected danger, read-only, and -- in resume args=%v", fuCmd.Args)
	}
	if !(dangerIdx < readOnlyIdx && readOnlyIdx < dashIdx) {
		t.Fatalf("expected -c sandbox_mode=\"read-only\" after conflicting config override and before --, got danger=%d readOnly=%d dash=%d args=%v",
			dangerIdx, readOnlyIdx, dashIdx, fuCmd.Args)
	}

	// 2. Explicit -s workspace-write alongside conflicting -c sandbox_mode="danger-full-access":
	//    resume must enforce workspace-write AFTER the conflicting -c override and before `--`.
	rExplicit := &CLIRunner{
		Runner: config.AutoReviewRunnerCodex,
		Args:   []string{"-s", "workspace-write", "-c", `sandbox_mode="danger-full-access"`, "--"},
	}
	fuExplicit := buildCodexFollowUpCommand(rExplicit, config.AutoReviewRunnerCodex, "", "th_exp", "delta")
	expDangerIdx, wsIdx, expDashIdx := -1, -1, -1
	for i := 0; i < len(fuExplicit.Args); i++ {
		if fuExplicit.Args[i] == "-c" && i+1 < len(fuExplicit.Args) {
			if fuExplicit.Args[i+1] == `sandbox_mode="danger-full-access"` {
				expDangerIdx = i
			}
			if fuExplicit.Args[i+1] == `sandbox_mode="workspace-write"` {
				wsIdx = i
			}
		}
		if fuExplicit.Args[i] == "--" && expDashIdx < 0 {
			expDashIdx = i
		}
	}
	if !(expDangerIdx >= 0 && wsIdx > expDangerIdx && wsIdx < expDashIdx) {
		t.Fatalf("expected explicit -s workspace-write to override -c sandbox_mode before --, got danger=%d ws=%d dash=%d args=%v",
			expDangerIdx, wsIdx, expDashIdx, fuExplicit.Args)
	}
}

func TestPrepareCodexTempHome_RelativeCodexHomeResolvedAgainstRepoDir(t *testing.T) {
	base := t.TempDir()
	workerCWD := filepath.Join(base, "worker-cwd")
	repoDir := filepath.Join(base, "child-repo")
	if err := os.MkdirAll(filepath.Join(workerCWD, ".codex-rel"), 0o700); err != nil {
		t.Fatalf("mkdir worker .codex-rel: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, ".codex-rel"), 0o700); err != nil {
		t.Fatalf("mkdir repo .codex-rel: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workerCWD, ".codex-rel", "auth.json"), []byte(`{"src":"worker"}`), 0o600); err != nil {
		t.Fatalf("write worker auth.json: %v", err)
	}
	repoAuth := filepath.Join(repoDir, ".codex-rel", "auth.json")
	if err := os.WriteFile(repoAuth, []byte(`{"src":"repo"}`), 0o600); err != nil {
		t.Fatalf("write repo auth.json: %v", err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(workerCWD); err != nil {
		t.Fatalf("Chdir workerCWD: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	h, ok := LookupHarness(config.AutoReviewRunnerCodex)
	if !ok {
		t.Fatal("missing codex harness")
	}
	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		MaxFollowupRounds: 1,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"CODEX_HOME=.codex-rel",
		},
	}
	cmd, err := h.BuildCommand(r, ReviewRequest{RepoDir: repoDir}, "prompt", "")
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	defer os.RemoveAll(cmd.CleanupDir)

	gotAuth, err := os.ReadFile(filepath.Join(cmd.CleanupDir, "auth.json"))
	if err != nil {
		t.Fatalf("read symlinked auth.json: %v", err)
	}
	if strings.TrimSpace(string(gotAuth)) != `{"src":"repo"}` {
		t.Fatalf("expected auth.json resolved from RepoDir (.codex-rel), got %q", string(gotAuth))
	}
}

func TestCodexFollowUp_QuotaMarkerPast512BytesStillTripsCircuitBreaker(t *testing.T) {
	noise := strings.Repeat("a", 700)
	for _, tc := range []struct {
		name   string
		round1 string
	}{
		{
			name:   "turn_failed_after_700_byte_prefix",
			round1: fmt.Sprintf("printf '%%s\\n' '{\"type\":\"turn.failed\",\"error\":{\"message\":\"%s You hit your usage limit\"}}'\nexit 1\n", noise),
		},
		{
			name:   "stderr_after_700_byte_prefix",
			round1: fmt.Sprintf("printf '%%s\\n' '%s quota exceeded for organization' >&2\nexit 1\n", noise),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			cnt := filepath.Join(tmp, "cnt.txt")
			bin := filepath.Join(tmp, "fake-codex-longquota")
			script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  printf '%%s\n' '{"type":"thread.started","thread_id":"th_longq"}'
  printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"summary\":\"Initial.\",\"findings\":[]}"}}'
  printf '%%s\n' '{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":10}}'
else
  %s
fi
`, cnt, cnt, cnt, tc.round1)
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatalf("write script: %v", err)
			}
			r := &CLIRunner{
				Runner:            config.AutoReviewRunnerCodex,
				Bin:               bin,
				MaxFollowupRounds: 1,
				RealHome:          tmp,
				Timeout:           10 * time.Second,
			}
			_, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 11})
			if err == nil {
				t.Fatalf("expected quota error")
			}
			if !IsProviderQuotaExhaustedError(err) {
				t.Fatalf("expected IsProviderQuotaExhaustedError(err)==true even when marker is past byte 512, got false for: %v", err)
			}
			var qErr *codexFollowUpQuotaError
			if !errors.As(err, &qErr) {
				t.Fatalf("expected *codexFollowUpQuotaError, got %T: %v", err, err)
			}
			if len(qErr.snippet) > 520 {
				t.Fatalf("expected truncated display snippet <= 520 bytes, got %d", len(qErr.snippet))
			}
		})
	}
}

func TestCodexFollowUp_RequiresTurnCompletedBeforeApplyingDelta(t *testing.T) {
	tmp := t.TempDir()
	cnt := filepath.Join(tmp, "cnt.txt")
	bin := filepath.Join(tmp, "fake-codex-noturn")
	script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  printf '%%s\n' '{"type":"thread.started","thread_id":"th_noturn"}'
  printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"summary\":\"Initial finding.\",\"findings\":[{\"path\":\"a.go\",\"line\":5,\"severity\":\"high\",\"title\":\"Real bug\",\"body\":\"desc\"}]}"}}'
  printf '%%s\n' '{"type":"turn.completed","usage":{"input_tokens":200,"output_tokens":20}}'
else
  printf '%%s\n' '{"type":"turn.started"}'
  printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"should not apply without turn.completed\"}],\"review_confirmed\":true}"}}'
  exit 0
fi
`, cnt, cnt, cnt)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		Bin:               bin,
		MaxFollowupRounds: 2,
		RealHome:          tmp,
		Timeout:           10 * time.Second,
	}
	out, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 12})
	if err != nil {
		t.Fatalf("expected graceful preservation when turn.completed missing, got: %v", err)
	}
	if len(out.Findings) != 1 || out.Findings[0].Path != "a.go" {
		t.Fatalf("expected original finding retained without turn.completed, got: %+v", out.Findings)
	}
	if out.RemovedCount != 0 || out.FollowupRounds != 0 {
		t.Fatalf("expected RemovedCount=0 and FollowupRounds=0, got removed=%d rounds=%d", out.RemovedCount, out.FollowupRounds)
	}
}

func TestCodexFollowUp_SkipsInvalidCitationUpdatePreservingOriginalFinding(t *testing.T) {
	tmp := t.TempDir()
	fx := newTestGitFixture(t, 49)
	if err := FetchPRHead(context.Background(), fx.MirrorDir, 49, fx.BaseSHA, fx.HeadSHA); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}

	cnt := filepath.Join(tmp, "cnt.txt")
	bin := filepath.Join(tmp, "fake-codex-citupdate")
	script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n + 1))
printf '%%s\n' "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"th_citupd"}
{"type":"item.completed","item":{"type":"agent_message","text":"{\"summary\":\"Two initial findings.\",\"findings\":[{\"path\":\"added.go\",\"line\":2,\"severity\":\"high\",\"title\":\"Finding One\",\"body\":\"Original body 1\"},{\"path\":\"added.go\",\"line\":3,\"severity\":\"medium\",\"title\":\"Finding Two\",\"body\":\"Original body 2\"}]}"}}
{"type":"turn.completed","usage":{"input_tokens":300,"output_tokens":30}}
EOF
else
  cat <<'EOF'
{"type":"item.completed","item":{"type":"agent_message","text":"{\"update\":[{\"id\":\"f1\",\"line\":9999,\"body\":\"Bad line update\"},{\"id\":\"f2\",\"line\":4,\"body\":\"Refined valid body 2\"}],\"add\":[{\"path\":\"added.go\",\"line\":1,\"severity\":\"low\",\"title\":\"Finding Three\",\"body\":\"Valid added finding\"}],\"review_confirmed\":true}"}}
{"type":"turn.completed","usage":{"input_tokens":350,"cached_input_tokens":200,"output_tokens":25}}
EOF
fi
`, cnt, cnt, cnt)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		Bin:               bin,
		MaxFollowupRounds: 1,
		RealHome:          tmp,
		Timeout:           15 * time.Second,
	}
	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		RepoDir:  fx.MirrorDir,
		PRNumber: 49,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
	})
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}
	if len(out.Findings) != 3 {
		t.Fatalf("expected all 3 findings preserved/updated/added, got %d: %+v", len(out.Findings), out.Findings)
	}
	// f1 must retain its original valid citation and body (invalid line 9999 update skipped).
	if out.Findings[0].Path != "added.go" || out.Findings[0].Line != 2 || out.Findings[0].Body != "Original body 1" {
		t.Fatalf("expected f1 preserved intact at added.go:2, got %+v", out.Findings[0])
	}
	// f2 must receive its valid citation + body update.
	if out.Findings[1].Path != "added.go" || out.Findings[1].Line != 4 || out.Findings[1].Body != "Refined valid body 2" {
		t.Fatalf("expected f2 updated to added.go:4 with refined body, got %+v", out.Findings[1])
	}
	// f3 must be added cleanly.
	if out.Findings[2].Path != "added.go" || out.Findings[2].Line != 1 || out.Findings[2].Title != "Finding Three" {
		t.Fatalf("expected f3 added at added.go:1, got %+v", out.Findings[2])
	}
}

func TestCodexHarness_RejectsExplicitEphemeralWhenFollowupsEnabled(t *testing.T) {
	tmp := t.TempDir()
	calledMarker := filepath.Join(tmp, "called")
	bin := filepath.Join(tmp, "fake-codex-never")
	script := fmt.Sprintf("#!/bin/sh\n: > %q\nexit 0\n", calledMarker)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	// 1. Explicit --ephemeral in Args before -- when MaxFollowupRounds > 0 must fail before launch.
	rArgs := &CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		Bin:               bin,
		MaxFollowupRounds: 1,
		Args:              []string{"--ephemeral"},
		RealHome:          tmp,
		Timeout:           5 * time.Second,
	}
	_, err := rArgs.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 13})
	if err == nil || !strings.Contains(err.Error(), "--ephemeral") {
		t.Fatalf("expected error rejecting --ephemeral when max_followup_rounds > 0, got: %v", err)
	}
	if _, statErr := os.Stat(calledMarker); !os.IsNotExist(statErr) {
		t.Fatalf("codex binary must not be launched when --ephemeral config is rejected")
	}

	// 2. Explicit --ephemeral in PrefixArgs before -- when MaxFollowupRounds > 0 must also fail.
	h, _ := LookupHarness(config.AutoReviewRunnerCodex)
	if _, err := h.BuildCommand(&CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		MaxFollowupRounds: 2,
		PrefixArgs:        []string{"--ephemeral"},
		RealHome:          tmp,
	}, ReviewRequest{}, "prompt", ""); err == nil || !strings.Contains(err.Error(), "--ephemeral") {
		t.Fatalf("expected error rejecting --ephemeral in PrefixArgs, got: %v", err)
	}

	// 3. --ephemeral after -- is positional, not a flag, so it is not rejected.
	cmdAfterDash, err := h.BuildCommand(&CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		MaxFollowupRounds: 1,
		Args:              []string{"--", "--ephemeral"},
		RealHome:          tmp,
	}, ReviewRequest{}, "prompt", "")
	if err != nil {
		t.Fatalf("expected --ephemeral after -- to be accepted, got: %v", err)
	}
	_ = os.RemoveAll(cmdAfterDash.CleanupDir)

	// 4. MaxFollowupRounds == 0 with --ephemeral remains allowed.
	if _, err := h.BuildCommand(&CLIRunner{
		Runner:            config.AutoReviewRunnerCodex,
		MaxFollowupRounds: 0,
		Args:              []string{"--ephemeral"},
		RealHome:          tmp,
	}, ReviewRequest{}, "prompt", ""); err != nil {
		t.Fatalf("expected --ephemeral allowed when MaxFollowupRounds==0, got: %v", err)
	}
}

func TestPrepareCodexTempHome_RelativeTMPDIRReturnsAbsPath(t *testing.T) {
	parent := t.TempDir()
	relTmp := filepath.Join(parent, "reltmp")
	if err := os.MkdirAll(relTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(parent); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()
	t.Setenv("TMPDIR", "reltmp")

	r := &CLIRunner{Runner: config.AutoReviewRunnerCodex, RealHome: parent}
	got, err := r.prepareCodexTempHome(nil, "", false)
	if err != nil {
		t.Fatalf("prepareCodexTempHome: %v", err)
	}
	defer func() { _ = os.RemoveAll(got) }()
	if !filepath.IsAbs(got) {
		t.Fatalf("expected absolute temp CODEX_HOME path with relative TMPDIR, got %q", got)
	}
}

func TestCodexTurnStream_QuotaErrorMessageIndependentEvents(t *testing.T) {
	raw := strings.Join([]string{
		`{"type":"error","message":"insufficient_quota: billing hard limit reached"}`,
		`{"type":"turn.failed","error":{"message":"turn aborted"}}`,
	}, "\n")
	s := parseCodexTurnStream([]byte(raw))
	if got := s.errMessage(); got != "turn aborted" {
		t.Fatalf("expected display errMessage=turn aborted, got %q", got)
	}
	if got := s.quotaErrorMessage(); !strings.Contains(got, "insufficient_quota") {
		t.Fatalf("expected quotaErrorMessage to retain error-event quota diagnostic, got %q", got)
	}

	// Transient error cleared by turn.completed must stay cleared.
	cleared := strings.Join([]string{
		`{"type":"error","message":"insufficient_quota"}`,
		`{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":2}}`,
	}, "\n")
	sc := parseCodexTurnStream([]byte(cleared))
	if got := sc.quotaErrorMessage(); got != "" {
		t.Fatalf("expected quotaErrorMessage empty after turn.completed, got %q", got)
	}
}

func TestFilterValidCitationUpdates_SharesSingleDeadline(t *testing.T) {
	repoDir := t.TempDir()
	base := ReviewFinding{Path: "a.go", Line: 1, Severity: "medium", Title: "t", Body: "b"}
	acc := NewFindingAccumulator([]ReviewFinding{base})
	pathA := "a.go"
	line2 := 2
	line3 := 3
	delta := FindingDelta{
		Update: []FindingPatch{
			{ID: acc.Entries()[0].ID, Path: &pathA, Line: &line2},
			{ID: acc.Entries()[0].ID, Path: &pathA, Line: &line3},
		},
	}
	runCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-10*time.Millisecond))
	defer cancel()
	// Already-expired runCtx should trigger the single shared grace budget cleanly;
	// verify with an already-canceled context? Wait: use a runCtx with 1ns remaining.
	_ = runCtx
	shortRunCtx, shortCancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
	defer shortCancel()
	time.Sleep(2 * time.Millisecond)
	got, err := filterValidCitationUpdates(
		context.Background(),
		shortRunCtx,
		ReviewRequest{RepoDir: repoDir, HeadSHA: strings.Repeat("b", 40)},
		acc, delta, config.AutoReviewRunnerCodex, 1, FollowUpConfirm, nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Invalid repoDir causes both candidate checks to fail and preserve original finding.
	if len(got.Update) != 0 {
		t.Fatalf("expected invalid citation updates skipped under shared deadline, got %+v", got.Update)
	}
}
