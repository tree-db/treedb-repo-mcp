package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// writeFakePiScript writes an executable test script via a short-lived /bin/sh
// child so the Go test process never opens the script's inode for writing.
// This eliminates Linux ETXTBSY ("text file busy", golang/go#22315) when
// sibling t.Parallel() tests concurrently fork/exec while this test creates
// fake-pi scripts.
func writeFakePiScript(t *testing.T, path, script string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", `umask 077 && cat > "$1" && chmod 0755 "$1"`, "_", path)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("write fake script %s: %v (%s)", path, err, bytes.TrimSpace(out))
	}
}

func TestPiHarness_IsolatedAgentDir_AuthSymlink_AndFlags(t *testing.T) {
	realHome := t.TempDir()
	realAgentDir := filepath.Join(realHome, ".pi", "agent")
	if err := os.MkdirAll(realAgentDir, 0o700); err != nil {
		t.Fatalf("mkdir realAgentDir: %v", err)
	}
	authPath := filepath.Join(realAgentDir, "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"openai-codex":{"access":"tok"}}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	h, ok := LookupHarness(config.AutoReviewRunnerPi)
	if !ok {
		t.Fatal("missing pi harness in registry")
	}

	cmd, err := h.BuildCommand(&CLIRunner{
		Runner:        config.AutoReviewRunnerPi,
		Provider:      "openai-codex",
		Model:         "gpt-5.4",
		Effort:        "high",
		Extension:     "/opt/pi-treedb/dist/index.js",
		MCPAuthHeader: "Bearer test-tok",
		RealHome:      realHome,
		Env:           []string{"PATH=/usr/bin:/bin", "HOME=" + realHome},
	}, ReviewRequest{}, "review this prompt", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	defer func() {
		_ = os.RemoveAll(cmd.CleanupDir)
		// CleanupDir removal must NOT delete the symlinked auth.json target.
		if _, statErr := os.Stat(authPath); statErr != nil {
			t.Fatalf("real auth.json missing after cleanup: %v", statErr)
		}
	}()

	if cmd.Bin != "pi" {
		t.Fatalf("expected default bin 'pi', got %q", cmd.Bin)
	}
	if string(cmd.StdinData) != "review this prompt" {
		t.Fatalf("expected prompt via stdin, got %q", string(cmd.StdinData))
	}
	if cmd.ExtraEnv["PI_CODING_AGENT_DIR"] != cmd.CleanupDir {
		t.Fatalf("expected PI_CODING_AGENT_DIR=%q, got %q", cmd.CleanupDir, cmd.ExtraEnv["PI_CODING_AGENT_DIR"])
	}
	for _, k := range []string{"TREEDB_PI_AUTO_MEMORY", "TREEDB_PI_AUTO_PRESENCE", "TREEDB_PI_PUSH"} {
		if cmd.ExtraEnv[k] != "0" {
			t.Fatalf("expected %s=0, got %q", k, cmd.ExtraEnv[k])
		}
	}

	joinedArgs := strings.Join(cmd.Args, "\n")
	for _, want := range []string{
		"--provider\nopenai-codex",
		"--model\ngpt-5.4",
		"--thinking\nhigh",
		"--agent-dir\n" + cmd.CleanupDir,
		"--print",
		"--no-builtin-tools",
		"--no-skills",
		"--no-context-files",
		"--no-prompt-templates",
		"--no-themes",
		"--no-extensions",
		"-e\nbuiltin:mcp",
		"-e\n/opt/pi-treedb/dist/index.js",
		"--mode\njson",
		"--no-session",
	} {
		if !strings.Contains(joinedArgs, want) {
			t.Fatalf("pi args missing %q;\nfull:\n%s", want, joinedArgs)
		}
	}

	// Verify auth.json is a symlink to the real target (never a copy).
	linkPath := filepath.Join(cmd.CleanupDir, "auth.json")
	fi, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatalf("lstat auth.json: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected auth.json to be a symlink, got mode %v", fi.Mode())
	}
	resolvedTarget, err := filepath.EvalSymlinks(linkPath)
	if err != nil {
		t.Fatalf("EvalSymlinks(linkPath): %v", err)
	}
	expectedTarget, _ := filepath.EvalSymlinks(authPath)
	if resolvedTarget != expectedTarget {
		t.Fatalf("auth.json symlink target = %q, want %q", resolvedTarget, expectedTarget)
	}

	// Verify settings.json is empty JSON object.
	settingsRaw, err := os.ReadFile(filepath.Join(cmd.CleanupDir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if strings.TrimSpace(string(settingsRaw)) != "{}" {
		t.Fatalf("expected empty settings.json, got %q", string(settingsRaw))
	}

	// Verify mcp.json configures direct exposure and Authorization header.
	mcpRaw, err := os.ReadFile(filepath.Join(cmd.CleanupDir, "mcp.json"))
	if err != nil {
		t.Fatalf("read mcp.json: %v", err)
	}
	mcpStr := string(mcpRaw)
	for _, want := range []string{
		`"url":"http://127.0.0.1:7337/mcp?profile=review"`,
		`"exposure":"direct"`,
		`"Authorization":"Bearer test-tok"`,
	} {
		if !strings.Contains(mcpStr, want) {
			t.Fatalf("mcp.json missing %q; got:\n%s", want, mcpStr)
		}
	}

	// Verify followup rounds use a temp session file inside CleanupDir.
	sessionCmd, err := h.BuildCommand(&CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Provider:          "openai-codex",
		MaxFollowupRounds: 2,
		RealHome:          realHome,
		Env:               []string{"PATH=/usr/bin:/bin"},
	}, ReviewRequest{}, "followup prompt", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("BuildCommand session: %v", err)
	}
	defer os.RemoveAll(sessionCmd.CleanupDir)
	wantSession := filepath.Join(sessionCmd.CleanupDir, "review.jsonl")
	if !strings.Contains(strings.Join(sessionCmd.Args, "\n"), "--session\n"+wantSession) {
		t.Fatalf("expected --session %s, got args=%v", wantSession, sessionCmd.Args)
	}
	if sliceContainsExact(sessionCmd.Args, "--no-session") {
		t.Fatalf("did not expect --no-session when MaxFollowupRounds > 0, got args=%v", sessionCmd.Args)
	}

	// Verify relative PI_CODING_AGENT_DIR resolves auth.json symlink to an absolute path.
	cwdParent := t.TempDir()
	relAgentDir := "rel-pi-agent"
	absRelAgentDir := filepath.Join(cwdParent, relAgentDir)
	if err := os.MkdirAll(absRelAgentDir, 0o700); err != nil {
		t.Fatalf("mkdir relAgentDir: %v", err)
	}
	const wantAuth = `{"openai-codex":{"access":"rel-tok"}}`
	if err := os.WriteFile(filepath.Join(absRelAgentDir, "auth.json"), []byte(wantAuth), 0o600); err != nil {
		t.Fatalf("write rel auth.json: %v", err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(cwdParent); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	relCmd, err := h.BuildCommand(&CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Provider: "openai-codex",
		Env:      []string{"PI_CODING_AGENT_DIR=" + relAgentDir},
	}, ReviewRequest{}, "rel prompt", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("BuildCommand relative PI_CODING_AGENT_DIR: %v", err)
	}
	defer os.RemoveAll(relCmd.CleanupDir)
	gotRelAuth, err := os.ReadFile(filepath.Join(relCmd.CleanupDir, "auth.json"))
	if err != nil || string(gotRelAuth) != wantAuth {
		t.Fatalf("expected symlinked relative auth.json content %q, got %q err=%v", wantAuth, string(gotRelAuth), err)
	}
}

func TestPiHarness_AuthValidation(t *testing.T) {
	h, _ := LookupHarness(config.AutoReviewRunnerPi)
	emptyHome := t.TempDir()

	// OAuth provider (openai-codex) must fail clearly when auth.json is absent,
	// even if OPENAI_API_KEY is set.
	_, err := h.BuildCommand(&CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Provider: "openai-codex",
		RealHome: emptyHome,
		Env:      []string{"OPENAI_API_KEY=sk-test"},
	}, ReviewRequest{}, "p", "http://127.0.0.1:7337/mcp")
	if err == nil || !strings.Contains(err.Error(), "auth.json") {
		t.Fatalf("expected auth.json error for openai-codex without auth.json, got: %v", err)
	}

	// API-key provider (openrouter) works without auth.json when OPENROUTER_API_KEY is set.
	cmd, err := h.BuildCommand(&CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Provider: "openrouter",
		RealHome: emptyHome,
		Env:      []string{"OPENROUTER_API_KEY=or-test"},
	}, ReviewRequest{}, "p", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("expected openrouter with OPENROUTER_API_KEY to succeed, got: %v", err)
	}
	_ = os.RemoveAll(cmd.CleanupDir)

	// Missing both auth.json and provider API key fails clearly.
	_, err = h.BuildCommand(&CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Provider: "mistral",
		RealHome: emptyHome,
		Env:      []string{"OPENAI_API_KEY=sk-wrong-provider"},
	}, ReviewRequest{}, "p", "http://127.0.0.1:7337/mcp")
	if err == nil || !strings.Contains(err.Error(), "auth.json") {
		t.Fatalf("expected auth.json error for mistral without key or auth.json, got: %v", err)
	}
}

func TestPiHarness_EndToEnd_EnvScrub_AndStdinDelivery(t *testing.T) {
	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatalf("mkdir .pi/agent: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	inspectPath := filepath.Join(tmp, "inspect.txt")
	stdinPath := filepath.Join(tmp, "stdin.txt")
	fakePi := filepath.Join(tmp, "fake-pi")
	script := fmt.Sprintf(`#!/bin/sh
cat > %q
{
  echo "PI_CODING_AGENT_DIR=${PI_CODING_AGENT_DIR:-<unset>}"
  echo "TREEDB_PI_AUTO_MEMORY=${TREEDB_PI_AUTO_MEMORY:-<unset>}"
  echo "TREEDB_PI_AUTO_PRESENCE=${TREEDB_PI_AUTO_PRESENCE:-<unset>}"
  echo "TREEDB_PI_PUSH=${TREEDB_PI_PUSH:-<unset>}"
  echo "OPENAI_API_KEY=${OPENAI_API_KEY:-<unset>}"
  echo "OPENROUTER_API_KEY=${OPENROUTER_API_KEY:-<unset>}"
  echo "ANTHROPIC_API_KEY=${ANTHROPIC_API_KEY:-<unset>}"
  echo "MISTRAL_API_KEY=${MISTRAL_API_KEY:-<unset>}"
  echo "GEMINI_API_KEY=${GEMINI_API_KEY:-<unset>}"
  echo "XAI_API_KEY=${XAI_API_KEY:-<unset>}"
  echo "GITHUB_TOKEN=${GITHUB_TOKEN:-<unset>}"
  echo "SSH_AUTH_SOCK=${SSH_AUTH_SOCK:-<unset>}"
  for a in "$@"; do
    printf 'ARG=%%s\n' "$a"
  done
} > %q
cat <<'EOF'
{"type":"session","id":"s1"}
{"type":"tool_execution_start","toolCallId":"tc_1","toolName":"mcp__treedb__review_context"}
{"type":"tool_execution_end","toolCallId":"tc_1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}
{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","durationMs":1250,"content":[{"type":"text","text":"{\"summary\":\"Pi review clean.\",\"findings\":[]}"}],"usage":{"input":1000,"output":50,"cacheRead":200,"cacheWrite":100,"reasoning":25},"stopReason":"stop"}}
EOF
`, stdinPath, inspectPath)
	writeFakePiScript(t, fakePi, script)

	r := &CLIRunner{
		Runner:     config.AutoReviewRunnerPi,
		Bin:        fakePi,
		Provider:   "openai-codex",
		Model:      "gpt-5.4",
		Effort:     "medium",
		MCPBaseURL: "http://127.0.0.1:7337/mcp",
		MCPProfile: "review",
		RealHome:   realHome,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + realHome,
			"OPENAI_API_KEY=ok-openai",
			"OPENROUTER_API_KEY=ok-or",
			"ANTHROPIC_API_KEY=ok-ant",
			"MISTRAL_API_KEY=ok-mis",
			"GEMINI_API_KEY=ok-gem",
			"XAI_API_KEY=ok-xai",
			"GITHUB_TOKEN=ghp_never",
			"SSH_AUTH_SOCK=/tmp/never.sock",
		},
		Timeout: 15 * time.Second,
	}

	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/treedb-repo-mcp",
		PRNumber: 693,
		BaseSHA:  "1111111111111111111111111111111111111111",
		HeadSHA:  "2222222222222222222222222222222222222222",
		Diff:     "diff --git a/a.go b/a.go\n",
	})
	if err != nil {
		t.Fatalf("pi Review failed: %v", err)
	}
	if out.Summary != "Pi review clean." || len(out.Findings) != 0 {
		t.Fatalf("unexpected output: %+v", out)
	}
	if out.Runner != config.AutoReviewRunnerPi || out.Model != "gpt-5.4" {
		t.Fatalf("unexpected runner/model: %+v", out)
	}
	if out.InputTokens != 1300 || out.OutputTokens != 75 || out.DurationMs != 1250 {
		t.Fatalf("unexpected telemetry: in=%d out=%d dur=%d", out.InputTokens, out.OutputTokens, out.DurationMs)
	}

	stdinData, err := os.ReadFile(stdinPath)
	if err != nil {
		t.Fatalf("read stdin: %v", err)
	}
	if !strings.Contains(string(stdinData), "diff --git a/a.go b/a.go") {
		t.Fatalf("expected diff delivered via stdin, got:\n%s", stdinData)
	}

	inspectRaw, err := os.ReadFile(inspectPath)
	if err != nil {
		t.Fatalf("read inspect: %v", err)
	}
	inspect := string(inspectRaw)
	for _, want := range []string{
		"TREEDB_PI_AUTO_MEMORY=0",
		"TREEDB_PI_AUTO_PRESENCE=0",
		"TREEDB_PI_PUSH=0",
		"OPENAI_API_KEY=ok-openai",
		"OPENROUTER_API_KEY=ok-or",
		"ANTHROPIC_API_KEY=ok-ant",
		"MISTRAL_API_KEY=ok-mis",
		"GEMINI_API_KEY=ok-gem",
		"XAI_API_KEY=ok-xai",
		"GITHUB_TOKEN=<unset>",
		"SSH_AUTH_SOCK=<unset>",
	} {
		if !strings.Contains(inspect, want) {
			t.Fatalf("inspect missing %q;\nfull:\n%s", want, inspect)
		}
	}
}

func TestParseRunnerOutput_PiJSON_TokensAndMCPFailures(t *testing.T) {
	// Multi-turn usage accumulation across assistant message_end events.
	okStream := strings.Join([]string{
		`{"type":"session","id":"s1"}`,
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"outline"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4","durationMs":400,"content":[{"type":"toolCall","name":"mcp__treedb__review_context"}],"usage":{"input":300,"output":20,"cacheRead":100,"cacheWrite":50,"reasoning":10},"stopReason":"toolUse"}}`,
		`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__get_file_context","isError":false,"result":{"content":[{"type":"text","text":"code"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","model":"claude-sonnet-4","durationMs":600,"content":[{"type":"text","text":"{\"summary\":\"Looks good.\",\"findings\":[]}"}],"usage":{"input":500,"output":40,"cacheRead":200,"cacheWrite":0,"reasoning":15},"stopReason":"stop"}}`,
	}, "\n")
	out, tel, isPi, err := parsePiJSONOutput([]byte(okStream))
	if err != nil || !isPi {
		t.Fatalf("parsePiJSONOutput failed: isPi=%v err=%v", isPi, err)
	}
	if tel.ToolCallCount != 2 || tel.TreeDBToolCallCount != 2 {
		t.Fatalf("expected 2 treedb tool calls, got total=%d treedb=%d", tel.ToolCallCount, tel.TreeDBToolCallCount)
	}
	if out.InputTokens != 1150 || out.OutputTokens != 85 || out.DurationMs != 1000 || out.Model != "claude-sonnet-4" {
		t.Fatalf("unexpected accumulated telemetry: %+v", out)
	}

	// Caller-requested nonexistent git ref error alongside a successful TreeDB call
	// must NOT abort the review as ErrRetryableRunner.
	badRefStream := strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"commit-pinned ref failed closed: resolve git ref \"v0.1.24\": exit status 128: fatal: Needed a single revision"}]}}`,
		`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__get_file_context","isError":false,"result":{"content":[{"type":"text","text":"verified head code"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Verified cleanly.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n")
	if out, err := ParseRunnerOutput([]byte(badRefStream)); err != nil || out.Summary != "Verified cleanly." {
		t.Fatalf("expected bad requested ref alongside successful call to complete cleanly, got out=%+v err=%v", out, err)
	}

	// MCP tool failure texts must fail loudly with ErrRetryableRunner.
	for _, errMsg := range []string{
		"commit-pinned read failed closed",
		"repository requires a clean git working tree",
		"index invalidated by an in-progress sync",
	} {
		failStream := strings.Join([]string{
			`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}`,
			fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":%q}]}}`, errMsg),
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
		}, "\n")
		_, err := ParseRunnerOutput([]byte(failStream))
		if !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ErrRetryableRunner for %q, got: %v", errMsg, err)
		}
	}

	// 0 treedb tool calls + summary claiming MCP unavailable (including intervening words) must fail loudly.
	for _, outageSummary := range []string{
		"MCP tools were unavailable so no defects could be verified.",
		"No TreeDB MCP tools were available, so I could not verify the changes.",
		"The MCP server was unavailable.",
		"I cannot access TreeDB MCP.",
		"I could not reach the MCP server.",
		"I could not connect to the TreeDB MCP server.",
		"MCP was unavailable, so I could not verify the changes.",
		"MCP is unreachable.",
		"I couldn't access TreeDB MCP.",
		"The MCP tools aren\u2019t available.",
		"I don't have access to TreeDB MCP tools, so I could not verify the changes.",
		"I had no access to the MCP server.",
	} {
		unavailStream := fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}],"stopReason":"stop"}}`,
			fmt.Sprintf(`{"summary":%q,"findings":[]}`, outageSummary))
		if _, err := ParseRunnerOutput([]byte(unavailStream)); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for %q, got: %v", outageSummary, err)
		}
		if _, ok := extractGracefulPiPartialOutput([]byte(unavailStream), context.DeadlineExceeded); ok {
			t.Fatalf("expected deadline recovery to reject outage summary %q", outageSummary)
		}
	}

	// Transient HTTP 503 TreeDB tool error followed by an empty review must fail loudly.
	http503Stream := strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"HTTP 503 Service Unavailable"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n")
	if _, err := ParseRunnerOutput([]byte(http503Stream)); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner on TreeDB HTTP 503 tool error, got: %v", err)
	}

	// Non-retryable TreeDB error with assistant claiming MCP unavailable still fails (0 successful calls).
	failedOnlyStream := strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n")
	if _, err := ParseRunnerOutput([]byte(failedOnlyStream)); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner when only attempted treedb tool call errored and summary claims unavailable, got: %v", err)
	}

	// Common MCP transport failures (e.g. ECONNREFUSED, connection reset) must fail loudly
	// even when the assistant emits an otherwise clean summary and empty findings.
	for _, transportErr := range []string{
		"dial tcp 127.0.0.1:7337: connect: connection refused",
		"read tcp 127.0.0.1:51234->127.0.0.1:7337: read: connection reset by peer",
	} {
		trStream := strings.Join([]string{
			`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
			fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":%q}]}}`, transportErr),
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
		}, "\n")
		if _, err := ParseRunnerOutput([]byte(trStream)); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for %q, got: %v", transportErr, err)
		}
	}
}

func TestPiHarness_NonZeroExitPreservesStructuredFailure(t *testing.T) {
	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	fakePi := filepath.Join(tmp, "fake-pi-err")
	script := `#!/bin/sh
cat >/dev/null
cat <<'EOF'
{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"upstream socket reset"}}
EOF
exit 1
`
	writeFakePiScript(t, fakePi, script)

	r := &CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Bin:      fakePi,
		RealHome: realHome,
		Timeout:  5 * time.Second,
	}
	if _, err := r.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 2}); !errors.Is(err, ErrRetryableRunner) || !strings.Contains(err.Error(), "upstream socket reset") {
		t.Fatalf("expected Review ErrRetryableRunner with upstream socket reset, got: %v", err)
	}
}

type manualDeadlineContext struct {
	context.Context
	done chan struct{}
	once sync.Once
	err  atomic.Pointer[error]
}

func newManualDeadlineContext(parent context.Context) (*manualDeadlineContext, func(error)) {
	c := &manualDeadlineContext{
		Context: parent,
		done:    make(chan struct{}),
	}
	return c, func(cause error) {
		c.once.Do(func() {
			c.err.Store(&cause)
			close(c.done)
		})
	}
}

func (c *manualDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *manualDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *manualDeadlineContext) Err() error {
	if p := c.err.Load(); p != nil {
		return *p
	}
	return c.Context.Err()
}

// deadlineOnMarkerFile returns a context that transitions to
// context.DeadlineExceeded once markerPath appears, removing wall-clock races
// between subprocess startup/output emission and timeout cancellation.
func deadlineOnMarkerFile(t *testing.T, markerPath string) (context.Context, func()) {
	t.Helper()
	ctx, trigger := newManualDeadlineContext(context.Background())
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(markerPath); err == nil {
				trigger(context.DeadlineExceeded)
				return
			}
			select {
			case <-stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return ctx, func() {
		close(stop)
		trigger(context.Canceled)
		wg.Wait()
	}
}

func TestPiHarness_TwoStageDeltaFollowUp(t *testing.T) {
	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	counterFile := filepath.Join(tmp, "calls.txt")
	logFile := filepath.Join(tmp, "log.txt")
	fakePi := filepath.Join(tmp, "fake-pi-followup")
	script := fmt.Sprintf(`#!/bin/sh
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
prompt=$(cat)
{
  echo "=== CALL $n ==="
  echo "ARGS=$*"
  echo "$prompt"
} >> %q
case "$n" in
  1)
    cat <<'EOF'
{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}
{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}
{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","durationMs":100,"content":[{"type":"text","text":"{\"summary\":\"Initial review.\",\"findings\":[{\"path\":\"bad.go\",\"line\":1,\"severity\":\"low\",\"title\":\"False pos\",\"body\":\"bogus\"},{\"path\":\"real.go\",\"line\":10,\"severity\":\"medium\",\"title\":\"Real bug\",\"body\":\"needs fix\"}]}"}],"usage":{"input":100,"output":20},"stopReason":"stop"}}
EOF
    ;;
  2)
    cat <<'EOF'
{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}
{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__get_file_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}
{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","durationMs":150,"content":[{"type":"text","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"disproved\"}],\"update\":[{\"id\":\"f2\",\"severity\":\"high\"}],\"review_confirmed\":false}"}],"usage":{"input":200,"output":30},"stopReason":"stop"}}
EOF
    ;;
  3)
    cat <<'EOF'
{"type":"tool_execution_start","toolCallId":"t3","toolName":"mcp__treedb__code_graph"}
{"type":"tool_execution_end","toolCallId":"t3","toolName":"mcp__treedb__code_graph","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}
{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","durationMs":200,"content":[{"type":"text","text":"{\"add\":[{\"path\":\"caller.go\",\"line\":42,\"severity\":\"high\",\"title\":\"Caller mismatch\",\"body\":\"breaks contract\"}],\"review_confirmed\":true,\"summary\":\"Confirmed and cross-checked.\"}"}],"usage":{"input":300,"output":40},"stopReason":"stop"}}
EOF
    ;;
esac
`, counterFile, counterFile, counterFile, logFile)
	writeFakePiScript(t, fakePi, script)

	// Pass MaxFollowupRounds=3 to prove Stage 3 NEVER runs (capped to confirm + cross_file).
	r := &CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Bin:               fakePi,
		Model:             "gpt-5.4",
		MaxFollowupRounds: 3,
		RealHome:          realHome,
		Timeout:           10 * time.Second,
	}
	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 693,
		BaseSHA:  strings.Repeat("1", 40),
		HeadSHA:  strings.Repeat("2", 40),
		Diff:     "diff --git a/real.go b/real.go\n",
	})
	if err != nil {
		t.Fatalf("two-stage pi Review failed: %v", err)
	}
	if out.Summary != "Confirmed and cross-checked." {
		t.Fatalf("unexpected summary: %q", out.Summary)
	}
	if len(out.Findings) != 2 {
		t.Fatalf("expected 2 findings [f2(high), f3], got %+v", out.Findings)
	}
	if out.Findings[0].Path != "real.go" || out.Findings[0].Severity != "high" {
		t.Fatalf("expected updated real.go high finding, got %+v", out.Findings[0])
	}
	if out.Findings[1].Path != "caller.go" || out.Findings[1].Line != 42 {
		t.Fatalf("expected added caller.go:42 finding, got %+v", out.Findings[1])
	}
	if out.InputTokens != 600 || out.OutputTokens != 90 || out.DurationMs != 450 {
		t.Fatalf("expected summed telemetry (600, 90, 450), got (%d, %d, %d)", out.InputTokens, out.OutputTokens, out.DurationMs)
	}
	rawCalls, _ := os.ReadFile(counterFile)
	if strings.TrimSpace(string(rawCalls)) != "3" {
		t.Fatalf("expected exactly 3 calls (initial + confirm + cross_file, no Stage 3), got %q", strings.TrimSpace(string(rawCalls)))
	}
	rawLog, _ := os.ReadFile(logFile)
	for _, want := range []string{"Stage: confirm", "Stage: cross_file", "review.jsonl", "bad.go", "real.go"} {
		if !strings.Contains(string(rawLog), want) {
			t.Fatalf("follow-up log missing %q", want)
		}
	}

	// Verify early stop when Stage 1 returns review_confirmed=true (skips Stage 2).
	counter2 := filepath.Join(tmp, "calls2.txt")
	fakePiEarly := filepath.Join(tmp, "fake-pi-early")
	earlyScript := fmt.Sprintf(`#!/bin/sh
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean initial.\",\"findings\":[]}"}],"stopReason":"stop"}}'
    ;;
  2)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"review_confirmed\":true,\"summary\":\"Confirmed clean.\"}"}],"stopReason":"stop"}}'
    ;;
esac
`, counter2, counter2, counter2)
	writeFakePiScript(t, fakePiEarly, earlyScript)
	rEarly := &CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Bin:               fakePiEarly,
		MaxFollowupRounds: 2,
		RealHome:          realHome,
		Timeout:           10 * time.Second,
	}
	earlyOut, err := rEarly.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 694})
	if err != nil {
		t.Fatalf("early-stop pi Review failed: %v", err)
	}
	if earlyOut.Summary != "Confirmed clean." {
		t.Fatalf("unexpected early-stop summary: %q", earlyOut.Summary)
	}
	rawCalls2, _ := os.ReadFile(counter2)
	if strings.TrimSpace(string(rawCalls2)) != "2" {
		t.Fatalf("expected early stop after 2 calls (initial + confirm), got %q", strings.TrimSpace(string(rawCalls2)))
	}

	// Verify an empty unconfirmed confirm delta (all existing findings verified
	// unchanged, review_confirmed=false) still advances to Stage 2 (cross_file).
	counterEmpty := filepath.Join(tmp, "calls_empty_confirm.txt")
	logEmpty := filepath.Join(tmp, "log_empty_confirm.txt")
	fakePiEmptyConfirm := filepath.Join(tmp, "fake-pi-empty-confirm")
	emptyConfirmScript := fmt.Sprintf(`#!/bin/sh
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
cat >> %q
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Initial.\",\"findings\":[{\"path\":\"real.go\",\"line\":10,\"severity\":\"medium\",\"title\":\"Real bug\",\"body\":\"needs fix\"}]}"}],"stopReason":"stop"}}'
    ;;
  2)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"review_confirmed\":false}"}],"stopReason":"stop"}}'
    ;;
  3)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"add\":[{\"path\":\"caller.go\",\"line\":22,\"severity\":\"high\",\"title\":\"Cross-file bug\",\"body\":\"caller broke\"}],\"review_confirmed\":true,\"summary\":\"Cross-file checked.\"}"}],"stopReason":"stop"}}'
    ;;
esac
`, counterEmpty, counterEmpty, counterEmpty, logEmpty)
	writeFakePiScript(t, fakePiEmptyConfirm, emptyConfirmScript)
	rEmptyConfirm := &CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Bin:               fakePiEmptyConfirm,
		MaxFollowupRounds: 2,
		RealHome:          realHome,
		Timeout:           10 * time.Second,
	}
	emptyConfirmOut, err := rEmptyConfirm.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 695})
	if err != nil {
		t.Fatalf("empty-confirm pi Review failed: %v", err)
	}
	if emptyConfirmOut.FollowupRounds != 2 || len(emptyConfirmOut.Findings) != 2 {
		t.Fatalf("expected confirm(empty, unconfirmed) -> cross_file to run 2 followup rounds and yield 2 findings, got rounds=%d findings=%+v", emptyConfirmOut.FollowupRounds, emptyConfirmOut.Findings)
	}
	rawCallsEmpty, _ := os.ReadFile(counterEmpty)
	if strings.TrimSpace(string(rawCallsEmpty)) != "3" {
		t.Fatalf("expected 3 calls (initial + confirm + cross_file), got %q", strings.TrimSpace(string(rawCallsEmpty)))
	}
	rawLogEmpty, _ := os.ReadFile(logEmpty)
	if !strings.Contains(string(rawLogEmpty), "Stage: cross_file") {
		t.Fatalf("expected Stage: cross_file prompt after empty unconfirmed confirm delta")
	}

	// Verify follow-up deadline preserves and verifies accumulated findings using a live bounded context.
	fx := newTestGitFixture(t, 46)
	if err := FetchPRHead(context.Background(), fx.MirrorDir, 46, fx.BaseSHA, fx.HeadSHA); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}
	counter3 := filepath.Join(tmp, "calls3.txt")
	ready3 := filepath.Join(tmp, "ready3")
	fakePiHangFU := filepath.Join(tmp, "fake-pi-hang-fu")
	hangScript := fmt.Sprintf(`#!/bin/sh
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Initial valid finding.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"medium\",\"title\":\"Sample\",\"body\":\"Valid finding at head.\"}]}"}],"stopReason":"stop"}}'
    ;;
  2)
    : > %q
    sleep 30
    ;;
esac
`, counter3, counter3, counter3, ready3)
	writeFakePiScript(t, fakePiHangFU, hangScript)
	rHang := &CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Bin:               fakePiHangFU,
		MaxFollowupRounds: 1,
		RealHome:          realHome,
		Timeout:           30 * time.Second,
	}
	hangCtx, hangCancel := deadlineOnMarkerFile(t, ready3)
	defer hangCancel()
	hangOut, err := rHang.Review(hangCtx, ReviewRequest{
		Repo:     "tree-db/demo",
		RepoDir:  fx.MirrorDir,
		PRNumber: 46,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
	})
	if err != nil {
		t.Fatalf("expected follow-up deadline to keep & verify initial finding, got: %v", err)
	}
	if _, statErr := os.Stat(ready3); statErr != nil {
		t.Fatalf("expected follow-up round 2 to reach ready marker before deadline: %v", statErr)
	}
	if len(hangOut.Findings) != 1 || hangOut.Findings[0].Path != "added.go" {
		t.Fatalf("expected verified added.go finding after follow-up deadline, got: %+v", hangOut.Findings)
	}

	// Follow-up that emits a failed TreeDB MCP tool event and then hangs past deadline MUST fail loudly.
	counter4 := filepath.Join(tmp, "calls4.txt")
	ready4 := filepath.Join(tmp, "ready4")
	fakePiFUMCPFail := filepath.Join(tmp, "fake-pi-fu-mcp-fail")
	fuFailScript := fmt.Sprintf(`#!/bin/sh
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Initial.\",\"findings\":[]}"}],"stopReason":"stop"}}'
    ;;
  2)
    echo '{"type":"tool_execution_start","toolCallId":"tf","toolName":"mcp__treedb__get_file_context"}'
    echo '{"type":"tool_execution_end","toolCallId":"tf","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"HTTP 503 Service Unavailable"}]}}'
    : > %q
    sleep 30
    ;;
esac
`, counter4, counter4, counter4, ready4)
	writeFakePiScript(t, fakePiFUMCPFail, fuFailScript)
	rFUFail := &CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Bin:               fakePiFUMCPFail,
		MaxFollowupRounds: 1,
		RealHome:          realHome,
		Timeout:           30 * time.Second,
	}
	fuFailCtx, fuFailCancel := deadlineOnMarkerFile(t, ready4)
	defer fuFailCancel()
	if _, err := rFUFail.Review(fuFailCtx, ReviewRequest{Repo: "tree-db/demo", PRNumber: 47}); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner when follow-up emits MCP failure then times out, got: %v", err)
	}
	if _, statErr := os.Stat(ready4); statErr != nil {
		t.Fatalf("expected follow-up round 2 to emit failure and reach ready marker before deadline: %v", statErr)
	}

	// Verify follow-up summary regeneration when findings change without a replacement summary
	// (removing the only finding, and adding a finding to an initially clean review).
	for _, tc := range []struct {
		name        string
		round1      string
		round2      string
		wantSummary string
		wantCount   int
	}{
		{
			name:        "remove-only-finding",
			round1:      `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Found one bug.\",\"findings\":[{\"path\":\"a.go\",\"line\":1,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}],"stopReason":"stop"}}`,
			round2:      `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"disproved\"}],\"review_confirmed\":true}"}],"stopReason":"stop"}}`,
			wantSummary: "No actionable defects found.",
			wantCount:   0,
		},
		{
			name:        "add-to-clean",
			round1:      `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Initial clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
			round2:      `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"add\":[{\"path\":\"b.go\",\"line\":2,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}],\"review_confirmed\":true}"}],"stopReason":"stop"}}`,
			wantSummary: "Review found 1 actionable finding(s).",
			wantCount:   1,
		},
	} {
		cnt := filepath.Join(tmp, "cnt-"+tc.name+".txt")
		bin := filepath.Join(tmp, "fake-pi-"+tc.name)
		sc := fmt.Sprintf("#!/bin/sh\nn=0\n[ -f %q ] && n=$(cat %q)\nn=$((n+1))\necho $n > %q\ncat >/dev/null\nif [ $n -eq 1 ]; then\ncat <<'EOF'\n%s\nEOF\nelse\ncat <<'EOF'\n%s\nEOF\nfi\n",
			cnt, cnt, cnt, tc.round1, tc.round2)
		writeFakePiScript(t, bin, sc)
		rr := &CLIRunner{Runner: config.AutoReviewRunnerPi, Bin: bin, MaxFollowupRounds: 1, RealHome: realHome, Timeout: 5 * time.Second}
		gotOut, err := rr.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 49})
		if err != nil {
			t.Fatalf("%s: Review failed: %v", tc.name, err)
		}
		if gotOut.Summary != tc.wantSummary || len(gotOut.Findings) != tc.wantCount {
			t.Fatalf("%s: got summary=%q count=%d, want summary=%q count=%d", tc.name, gotOut.Summary, len(gotOut.Findings), tc.wantSummary, tc.wantCount)
		}
	}

	// Follow-up that emits an unclassified TreeDB tool error ("internal error") with 0 successes
	// and then hangs past deadline MUST also fail loudly.
	counter5 := filepath.Join(tmp, "calls5.txt")
	ready5 := filepath.Join(tmp, "ready5")
	fakePiFUUnclassified := filepath.Join(tmp, "fake-pi-fu-unclassified")
	fuUnclassScript := fmt.Sprintf(`#!/bin/sh
n=0
if [ -f %q ]; then
  n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Initial.\",\"findings\":[]}"}],"stopReason":"stop"}}'
    ;;
  2)
    echo '{"type":"tool_execution_start","toolCallId":"tu","toolName":"mcp__treedb__get_file_context"}'
    echo '{"type":"tool_execution_end","toolCallId":"tu","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}'
    : > %q
    sleep 30
    ;;
esac
`, counter5, counter5, counter5, ready5)
	writeFakePiScript(t, fakePiFUUnclassified, fuUnclassScript)
	rFUUnclass := &CLIRunner{
		Runner:            config.AutoReviewRunnerPi,
		Bin:               fakePiFUUnclassified,
		MaxFollowupRounds: 1,
		RealHome:          realHome,
		Timeout:           30 * time.Second,
	}
	fuUnclassCtx, fuUnclassCancel := deadlineOnMarkerFile(t, ready5)
	defer fuUnclassCancel()
	if _, err := rFUUnclass.Review(fuUnclassCtx, ReviewRequest{Repo: "tree-db/demo", PRNumber: 48}); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner when follow-up emits unclassified TreeDB error then times out, got: %v", err)
	}
	if _, statErr := os.Stat(ready5); statErr != nil {
		t.Fatalf("expected follow-up round 2 to emit unclassified error and reach ready marker before deadline: %v", statErr)
	}
}

func TestPiHarness_GracefulPartialRecoveryOnTimeout(t *testing.T) {
	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	fx := newTestGitFixture(t, 44)
	if err := FetchPRHead(context.Background(), fx.MirrorDir, 44, fx.BaseSHA, fx.HeadSHA); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}

	fakePi := filepath.Join(tmp, "fake-pi-slow")
	script := `#!/bin/sh
cat >/dev/null
cat <<'EOF'
{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}
{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}
{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","content":[{"type":"text","text":"{\"summary\":\"Partial review complete.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"medium\",\"title\":\"Sample\",\"body\":\"Valid finding at head.\"}]}"}],"usage":{"input":100,"output":20},"stopReason":"stop"}}
EOF
sleep 5
`
	writeFakePiScript(t, fakePi, script)
	r := &CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Bin:      fakePi,
		RealHome: realHome,
		Timeout:  300 * time.Millisecond,
	}
	// Match Manager.RunOnce: parent context shares the same deadline as r.Timeout.
	runCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	out, err := r.Review(runCtx, ReviewRequest{
		Repo:     "tree-db/demo",
		RepoDir:  fx.MirrorDir,
		PRNumber: 44,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
	})
	if err != nil {
		t.Fatalf("expected graceful partial recovery on timeout with real repo & finding, got: %v", err)
	}
	if out.Summary != "Partial review complete." || out.InputTokens != 100 || len(out.Findings) != 1 || out.Findings[0].Path != "added.go" {
		t.Fatalf("unexpected recovered output: %+v", out)
	}

	// Timeout test with a valid review followed by >16 MiB output overflow MUST reject recovery.
	overflowDataPath := filepath.Join(tmp, "overflow.bin")
	if err := os.WriteFile(overflowDataPath, bytes.Repeat([]byte("x"), 17*1024*1024), 0o600); err != nil {
		t.Fatalf("write overflow.bin: %v", err)
	}
	fakePiOverflow := filepath.Join(tmp, "fake-pi-overflow")
	overflowScript := fmt.Sprintf(`#!/bin/sh
cat >/dev/null
cat <<'EOF'
{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}
{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}
{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","content":[{"type":"text","text":"{\"summary\":\"Partial review complete.\",\"findings\":[]}"}],"usage":{"input":100,"output":20},"stopReason":"stop"}}
EOF
cat %q
sleep 5
`, overflowDataPath)
	writeFakePiScript(t, fakePiOverflow, overflowScript)
	rOverflow := &CLIRunner{
		Runner:   config.AutoReviewRunnerPi,
		Bin:      fakePiOverflow,
		RealHome: realHome,
		Timeout:  2 * time.Second,
	}
	if _, err := rOverflow.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 44}); !errors.Is(err, ErrRetryableRunner) || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected overflow ErrRetryableRunner before timeout recovery, got: %v", err)
	}

	// Mixed successful + unclassified failed TreeDB tool call with neutral clean summary
	// MUST NOT be recovered on deadline.
	mixedTimeoutRaw := []byte(strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, ok := extractGracefulPiPartialOutput(mixedTimeoutRaw, context.DeadlineExceeded); ok {
		t.Fatal("must not recover partial output on deadline when any TreeDB tool call errored")
	}

	// MCP failure MUST NOT be masked by timeout recovery.
	mcpFailRaw := []byte(strings.Join([]string{
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"failed closed"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Partial\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, ok := extractGracefulPiPartialOutput(mcpFailRaw, context.DeadlineExceeded); ok {
		t.Fatal("must not recover partial output when an MCP failure occurred")
	}

	// Provisional JSON emitted with stopReason="toolUse" followed by an unfinished tool call MUST NOT recover
	// or be accepted as a completed review by ParseRunnerOutput.
	provisionalRaw := []byte(strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Provisional clean\",\"findings\":[]}"}],"stopReason":"toolUse"}}`,
		`{"type":"tool_execution_start","toolCallId":"t_hang","toolName":"mcp__treedb__get_file_context"}`,
	}, "\n"))
	if _, ok := extractGracefulPiPartialOutput(provisionalRaw, context.DeadlineExceeded); ok {
		t.Fatal("must not recover provisional output when stopReason=toolUse or a tool call is still pending")
	}
	if _, err := ParseRunnerOutput(provisionalRaw); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput to reject provisional toolUse/pending stream, got: %v", err)
	}

	// Verify limitedBuffer flags stdout overflow explicitly and extractPiStdoutOverflowError
	// rejects truncated Pi streams before partial-output recovery.
	lb := &limitedBuffer{limit: 4}
	_, _ = lb.Write([]byte("123456"))
	if !lb.truncated || lb.buf.String() != "1234" {
		t.Fatalf("expected limitedBuffer truncated=true and buf=%q, got truncated=%v buf=%q", "1234", lb.truncated, lb.buf.String())
	}
	if ovErr := extractPiStdoutOverflowError(lb.truncated); !errors.Is(ovErr, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner for truncated Pi stdout, got: %v", ovErr)
	}

	// Generic type="session" metadata followed by a conventional type="result" envelope
	// must NOT be claimed as a Pi stream.
	genericSessionResult := []byte(strings.Join([]string{
		`{"type":"session","id":"s1"}`,
		`{"type":"result","result":"{\"summary\":\"Generic ok.\",\"findings\":[]}"}`,
	}, "\n"))
	genOut, err := ParseRunnerOutput(genericSessionResult)
	if err != nil || genOut.Summary != "Generic ok." {
		t.Fatalf("expected generic session+result stream to parse via generic envelope, got out=%+v err=%v", genOut, err)
	}

	// Assistant toolCall block with NO tool_execution_end result and an outage summary
	// must NOT count as a successful TreeDB call.
	unexecutedToolCall := []byte(strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","name":"mcp__treedb__review_context"}],"stopReason":"toolUse"}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(unexecutedToolCall); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for unexecuted toolCall + outage summary, got: %v", err)
	}

	// Generic lifecycle events (e.g. turn_start) followed by a conventional type="result"
	// envelope must NOT be claimed as a Pi stream.
	genericLifecycleResult := []byte(strings.Join([]string{
		`{"type":"turn_start"}`,
		`{"type":"result","result":"{\"summary\":\"Generic lifecycle ok.\",\"findings\":[]}"}`,
	}, "\n"))
	lifeOut, err := ParseRunnerOutput(genericLifecycleResult)
	if err != nil || lifeOut.Summary != "Generic lifecycle ok." {
		t.Fatalf("expected generic turn_start+result stream to parse via generic envelope, got out=%+v err=%v", lifeOut, err)
	}

	// Generic bare message_end/tool_execution_end records followed by a conventional
	// type="result" envelope must NOT be hijacked as Pi streams.
	for _, genericLine := range []string{`{"type":"message_end"}`, `{"type":"tool_execution_end"}`} {
		genericStream := []byte(genericLine + "\n" + `{"type":"result","result":"{\"summary\":\"Generic overlap ok.\",\"findings\":[]}"}`)
		gOut, err := ParseRunnerOutput(genericStream)
		if err != nil || gOut.Summary != "Generic overlap ok." {
			t.Fatalf("expected generic %s+result to parse via generic envelope, got out=%+v err=%v", genericLine, gOut, err)
		}
	}

	// Failed TreeDB tool result with unrecognized error wording (e.g. HTTP 500, fetch failed)
	// and 0 successful calls must fail loudly instead of accepting an empty review.
	for _, unknownErr := range []string{"HTTP 500 Internal Server Error", "fetch failed"} {
		stream := []byte(strings.Join([]string{
			`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
			fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":%q}]}}`, unknownErr),
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
		}, "\n"))
		if _, err := ParseRunnerOutput(stream); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for %q with 0 successes, got: %v", unknownErr, err)
		}
	}

	// Mixed result order: get_file_context failing with an unclassified error MUST NOT be
	// cleared by an unrelated review_context succeeding (in either completion order).
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{
			name: "fail-then-unrelated-success",
			lines: []string{
				`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}`,
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}`,
				`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__review_context"}`,
				`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
			},
		},
		{
			name: "unrelated-success-then-fail",
			lines: []string{
				`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__review_context"}`,
				`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
				`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}`,
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}`,
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
			},
		},
	} {
		raw := []byte(strings.Join(tc.lines, "\n"))
		if _, err := ParseRunnerOutput(raw); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("%s: expected ParseRunnerOutput ErrRetryableRunner, got: %v", tc.name, err)
		}
	}

	// Affirmative availability prose surrounding valid review JSON must NOT trigger outage detection.
	affirmativeStream := []byte(strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Verified with MCP tools available and with TreeDB MCP tools enabled.\n{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if aOut, err := ParseRunnerOutput(affirmativeStream); err != nil || aOut.Summary != "Clean." {
		t.Fatalf("expected affirmative MCP availability prose to pass, got out=%+v err=%v", aOut, err)
	}

	// Parallel invocations of the SAME tool (get_file_context): one fails with an
	// unclassified internal error and the other succeeds afterward -> order-independent failure.
	sameToolMixed := []byte(strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}`,
		`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__get_file_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(sameToolMixed); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for same-tool mixed result, got: %v", err)
	}

	// Earlier successful TreeDB call (no tool error) followed by an explicit outage summary
	// must fail loudly unless a subsequent TreeDB call establishes recovery.
	outageAfterSuccess := []byte(strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"I could not access TreeDB MCP, so I could not verify the changes.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(outageAfterSuccess); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for outage summary after earlier success, got: %v", err)
	}

	// Legitimate zero-tool review summaries describing code or stating tools weren't needed must pass.
	for _, benign := range []string{
		"The fallback registers no MCP tools when configuration is empty.",
		"No MCP tools were needed because the complete diff was supplied.",
		"No MCP tools were missing.",
	} {
		raw := []byte(fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}],"stopReason":"stop"}}`,
			fmt.Sprintf(`{"summary":%q,"findings":[]}`, benign)))
		if lOut, err := ParseRunnerOutput(raw); err != nil || lOut.Summary != benign {
			t.Fatalf("expected benign summary %q to pass, got out=%+v err=%v", benign, lOut, err)
		}
	}

	// Earlier successful TreeDB call followed by HTTP 500 / fetch failed and an
	// outage summary with empty findings must fail loudly in both parsers.
	for _, laterErr := range []string{"HTTP 500 Internal Server Error", "fetch failed"} {
		mixedStream := []byte(strings.Join([]string{
			`{"type":"tool_execution_start","toolCallId":"t_ok","toolName":"mcp__treedb__review_context"}`,
			`{"type":"tool_execution_end","toolCallId":"t_ok","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
			`{"type":"tool_execution_start","toolCallId":"t_fail","toolName":"mcp__treedb__get_file_context"}`,
			fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"t_fail","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":%q}]}}`, laterErr),
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
		}, "\n"))
		if _, err := ParseRunnerOutput(mixedStream); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for mixed success + %q, got: %v", laterErr, err)
		}
	}

	// Failed TreeDB tool result with explicit "MCP server is unavailable" followed by
	// a clean JSON review must fail loudly with ErrRetryableRunner.
	mcpServerUnavailTool := []byte(strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"MCP server is unavailable"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(mcpServerUnavailTool); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for explicit MCP server outage tool result, got: %v", err)
	}

	// Valid summary mentioning "no MCP tools" AFTER a successful TreeDB tool call must succeed.
	validSummaryAfterSuccess := []byte(strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"The fallback registers no MCP tools when configuration is empty.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if sOut, err := ParseRunnerOutput(validSummaryAfterSuccess); err != nil || !strings.Contains(sOut.Summary, "no MCP tools") {
		t.Fatalf("expected valid summary after successful tool call to pass, got out=%+v err=%v", sOut, err)
	}

	// Mixed stream containing a message_end followed by an authoritative generic
	// type="result" envelope MUST honor the generic result envelope.
	mixedResultStream := []byte(strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Provisional clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
		`{"type":"result","is_error":true,"result":"authoritative failure"}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(mixedResultStream); err == nil || !strings.Contains(err.Error(), "authoritative failure") {
		t.Fatalf("expected ParseRunnerOutput to honor authoritative result envelope, got: %v", err)
	}

	// Two structured assistant messages where the first reports MCP outage and the
	// second returns a clean review with 0 successful TreeDB calls must fail loudly.
	twoStructuredOutage := []byte(strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(twoStructuredOutage); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for earlier structured outage summary, got: %v", err)
	}

	// Outage reported in an earlier assistant message followed by a clean JSON review
	// with no subsequent successful TreeDB tool call must still fail loudly.
	earlierOutage := []byte(strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"MCP tools were unavailable."}],"stopReason":"stop"}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Clean.\",\"findings\":[]}"}],"stopReason":"stop"}}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(earlierOutage); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for earlier outage report, got: %v", err)
	}

	// Outage warning in prose surrounding raw or fenced review JSON must fail loudly.
	for _, assistantText := range []string{
		"MCP tools were unavailable.\n{\"summary\":\"No findings.\",\"findings\":[]}",
		"MCP tools were unavailable.\n```json\n{\"summary\":\"No findings.\",\"findings\":[]}\n```",
	} {
		rawStream := []byte(fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":%q}],"stopReason":"stop"}}`, assistantText))
		if _, err := ParseRunnerOutput(rawStream); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ParseRunnerOutput ErrRetryableRunner for surrounding outage prose %q, got: %v", assistantText, err)
		}
	}

	// Valid zero-tool review whose finding body literally says "no MCP tools" must NOT
	// be rejected as an MCP outage.
	noMCPToolsFinding := []byte(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"One issue found.\",\"findings\":[{\"path\":\"a.go\",\"line\":1,\"severity\":\"medium\",\"title\":\"Fallback\",\"body\":\"The fallback registers no MCP tools when configuration is empty.\"}]}"}],"stopReason":"stop"}}`)
	noMCPOut, err := ParseRunnerOutput(noMCPToolsFinding)
	if err != nil || len(noMCPOut.Findings) != 1 {
		t.Fatalf("expected finding mentioning 'no MCP tools' to pass ParseRunnerOutput, got out=%+v err=%v", noMCPOut, err)
	}

	// Provisional JSON from a toolUse turn followed by a completed tool call and an
	// empty terminal stop turn MUST be rejected (text and stopReason must come from same turn).
	mismatchedTurnRaw := []byte(strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"Provisional clean\",\"findings\":[]}"}],"stopReason":"toolUse"}}`,
		`{"type":"tool_execution_start","toolCallId":"t_done","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t_done","toolName":"mcp__treedb__get_file_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"stop"}}`,
	}, "\n"))
	if _, err := ParseRunnerOutput(mismatchedTurnRaw); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ParseRunnerOutput to reject mismatched text/stopReason turns, got: %v", err)
	}
	if _, ok := extractGracefulPiPartialOutput(mismatchedTurnRaw, context.DeadlineExceeded); ok {
		t.Fatal("must not recover provisional output followed by empty terminal stop turn")
	}

	// Valid zero-tool review mentioning "TreeDB MCP validation is missing" must NOT be flagged as MCP outage.
	validMissingFinding := []byte(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"summary\":\"One issue found.\",\"findings\":[{\"path\":\"a.go\",\"line\":1,\"severity\":\"medium\",\"title\":\"Validation\",\"body\":\"TreeDB MCP validation is missing on this input.\"}]}"}],"stopReason":"stop"}}`)
	missingOut, err := ParseRunnerOutput(validMissingFinding)
	if err != nil || len(missingOut.Findings) != 1 {
		t.Fatalf("expected valid missing-validation finding to pass, got out=%+v err=%v", missingOut, err)
	}
}

func TestIsRetryableInfraError(t *testing.T) {
	retryable := []error{
		fmt.Errorf("wrap: %w", ErrRetryableRunner),
		context.DeadlineExceeded,
		exec.ErrNotFound,
		errors.New("tree read failed closed"),
		errors.New("requires a clean git working tree"),
		errors.New("index invalidated by an in-progress sync"),
		errors.New("HTTP 503 Service Unavailable"),
		errors.New("request timed out after 8m"),
	}
	for _, err := range retryable {
		if !IsRetryableInfraError(err) {
			t.Errorf("expected retryable: %v", err)
		}
	}
	if !IsRetryableInfraError(errors.New("fork/exec /opt/pi/bin/pi: no such file or directory")) {
		t.Error("expected missing absolute runner_bin fork/exec ENOENT to be retryable")
	}
	if !IsRetryableInfraError(&os.PathError{Op: "fork/exec", Path: "/opt/pi/bin/pi", Err: os.ErrNotExist}) {
		t.Error("expected *os.PathError fork/exec ErrNotExist to be retryable")
	}
	if IsRetryableInfraError(&os.PathError{Op: "open", Path: "/tmp/other.txt", Err: os.ErrNotExist}) {
		t.Error("expected non-exec *os.PathError ErrNotExist to stay non-retryable")
	}
	if !IsRetryableInfraError(errors.New("fetch PR #1: The requested URL returned error: 503")) {
		t.Error("expected git HTTP 503 error to be retryable")
	}
	// Wrapped FetchPRHead base-fetch error must remain retryable.
	wrappedBaseErr := fmt.Errorf("autoreview: base commit %s not available locally: %w (fetch failed: %w)",
		strings.Repeat("a", 40), errors.New("exit status 128"), errors.New("The requested URL returned error: 503"))
	if !IsRetryableInfraError(wrappedBaseErr) {
		t.Error("expected wrapped FetchPRHead transient base-fetch error to be retryable")
	}
	if IsRetryableInfraError(errors.New("fetch PR #1: The requested URL returned error: 404")) {
		t.Error("expected git HTTP 404 error to stay non-retryable")
	}
	if !IsRetryableInfraError(&GitHubAPIError{StatusCode: 403, IsRateLimited: true, Message: "forbidden"}) {
		t.Error("expected header-classified HTTP 403 GitHubAPIError with IsRateLimited=true to be retryable")
	}
	if IsRetryableInfraError(&GitHubAPIError{StatusCode: 403, IsRateLimited: false, Message: "forbidden"}) {
		t.Error("expected non-rate-limited HTTP 403 GitHubAPIError to stay non-retryable")
	}
	nonRetryable := []error{
		nil,
		errors.New("invalid JSON schema in model output"),
		errors.New("permission denied: repository not in allowlist"),
		errors.New(`commit-pinned ref failed closed: resolve git ref "v0.1.24": exit status 128: fatal: Needed a single revision`),
		errors.New(`commit-pinned ref failed closed: resolve git ref "refs/heads/nope": exit status 128: fatal: unknown revision or path not in the working tree.`),
		errors.New(`commit-pinned ref failed closed: resolve git ref "bad": exit status 128: fatal: bad revision`),
		errors.New(`commit-pinned ref failed closed: resolve git ref "bad": exit status 128: fatal: Not a valid object name bad`),
		errors.New(`commit-pinned ref failed closed: resolve git ref "ambig": exit status 128: fatal: ambiguous argument`),
	}
	for _, err := range nonRetryable {
		if IsRetryableInfraError(err) {
			t.Errorf("expected non-retryable: %v", err)
		}
	}
	// A bad-ref string combined with a real transient error MUST stay retryable.
	combinedBadRefAnd503 := errors.New(`commit-pinned ref failed closed: resolve git ref "v0.1.24": exit status 128: fatal: Needed a single revision (HTTP 503 Service Unavailable)`)
	if !IsRetryableInfraError(combinedBadRefAnd503) {
		t.Errorf("expected combined bad-ref + HTTP 503 error to stay retryable")
	}
	combinedBadRefAndSync := errors.New(`commit-pinned ref failed closed: resolve git ref "v0.1.24": Needed a single revision; base index invalidated by an in-progress sync`)
	if !IsRetryableInfraError(combinedBadRefAndSync) {
		t.Errorf("expected combined bad-ref + sync invalidation error to stay retryable")
	}
}

func TestManager_BoundedInfraFailureRetryability(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 42)
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	baseTime := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	curTime := baseTime
	store.nowFn = func() time.Time { return curTime }

	var calls int32
	mgr, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeShadow,
			Allowlist: []string{"tree-db/*"},
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fx.MirrorDir, nil },
		Runner: fakeRunnerFunc(func(context.Context, ReviewRequest) (ReviewOutput, error) {
			n := atomic.AddInt32(&calls, 1)
			if n == 1 {
				return ReviewOutput{}, fmt.Errorf("%w: opaque transient provider disconnect", ErrRetryableRunner)
			}
			return ReviewOutput{Summary: "Recovered on retry."}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	cand := PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 42,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
	}

	// 1. First failure records StatusFailed with RetryCount=1 and future RetryAfter.
	rec1, err := mgr.RunOnce(ctx, cand)
	if !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected ErrRetryableRunner on attempt 1, got: %v", err)
	}
	if rec1.Status != StatusFailed || rec1.RetryCount != 1 || rec1.RetryAfter <= baseTime.Unix() {
		t.Fatalf("unexpected retryable failure record: %+v", rec1)
	}

	// 1b. Persisted RetryAfter > 0 governs retryability even without substring keywords.
	if !IsRetryableFailedRecord(ReviewRecord{Status: StatusFailed, RetryCount: 1, RetryAfter: baseTime.Unix(), Error: "opaque error with no keywords"}, baseTime) {
		t.Fatal("expected persisted RetryAfter > 0 record to remain retryable regardless of error text")
	}

	// 2. Immediate re-call before backoff expires must NOT re-run runner.
	rec2, err := mgr.RunOnce(ctx, cand)
	if err != nil || rec2.Status != StatusFailed || atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("expected backoff hold (calls=1), got calls=%d rec=%+v err=%v", calls, rec2, err)
	}

	// 3. After backoff expires, re-claim succeeds and completes cleanly.
	curTime = time.Unix(rec1.RetryAfter+1, 0).UTC()
	rec3, err := mgr.RunOnce(ctx, cand)
	if err != nil {
		t.Fatalf("expected retry success, got: %v", err)
	}
	if rec3.Status != StatusShadow || rec3.Summary != "Recovered on retry." || rec3.RetryAfter != 0 {
		t.Fatalf("unexpected recovered record: %+v", rec3)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("expected 2 total runner calls, got %d", calls)
	}

	// 4. Exhausting maxInfraRetries keeps the record permanently terminal.
	fx2 := newTestGitFixture(t, 43)
	var exhaustCalls int32
	mgrExhaust, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeShadow,
			Allowlist: []string{"tree-db/*"},
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fx2.MirrorDir, nil },
		Runner: fakeRunnerFunc(func(context.Context, ReviewRequest) (ReviewOutput, error) {
			atomic.AddInt32(&exhaustCalls, 1)
			return ReviewOutput{}, errors.New("HTTP 503 Service Unavailable")
		}),
	})
	if err != nil {
		t.Fatalf("NewManager exhaust: %v", err)
	}
	cand2 := PRCandidate{Repo: "tree-db/demo", PRNumber: 43, BaseSHA: fx2.BaseSHA, HeadSHA: fx2.HeadSHA}
	var lastRec ReviewRecord
	for i := 0; i <= maxInfraRetries; i++ {
		lastRec, _ = mgrExhaust.RunOnce(ctx, cand2)
		if lastRec.RetryAfter > 0 {
			curTime = time.Unix(lastRec.RetryAfter+1, 0).UTC()
		}
	}
	if lastRec.Status != StatusFailed || lastRec.RetryCount != maxInfraRetries || lastRec.RetryAfter != 0 {
		t.Fatalf("expected exhausted terminal record, got: %+v", lastRec)
	}
	curTime = curTime.Add(24 * time.Hour)
	_, _ = mgrExhaust.RunOnce(ctx, cand2)
	if atomic.LoadInt32(&exhaustCalls) != maxInfraRetries+1 {
		t.Fatalf("expected %d attempts total (initial + %d retries), got %d", maxInfraRetries+1, maxInfraRetries, exhaustCalls)
	}
}

func TestManager_RetryPreservesModeAndCancellationRestoresRetryHistory(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 45)
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	baseTime := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	curTime := baseTime
	store.nowFn = func() time.Time { return curTime }

	var postCalls int32
	fakePost := &piCapturePoster{onPost: func(req PostRequest) {
		if req.Mode == config.AutoReviewModeComment {
			atomic.AddInt32(&postCalls, 1)
		}
	}}

	mgr, err := NewManager(ManagerConfig{
		Store: store,
		Config: config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeComment,
			Allowlist: []string{"tree-db/*"},
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return fx.MirrorDir, nil },
		Poster:          fakePost,
		Runner: fakeRunnerFunc(func(context.Context, ReviewRequest) (ReviewOutput, error) {
			return ReviewOutput{}, fmt.Errorf("%w: transient drop", ErrRetryableRunner)
		}),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// 1. Manual dry_run attempt fails transiently -> RetryCount=1, Mode=dry_run.
	rec1, err := mgr.RunOnce(ctx, PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 45,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
		Mode:     config.AutoReviewModeDryRun,
	})
	if !errors.Is(err, ErrRetryableRunner) || rec1.Mode != config.AutoReviewModeDryRun || rec1.RetryCount != 1 {
		t.Fatalf("expected dry_run retryable failure (count=1), got rec=%+v err=%v", rec1, err)
	}

	// 2. Background retry (empty Mode) gets canceled -> must RESTORE previous failed record with RetryCount=1 & Mode=dry_run.
	curTime = time.Unix(rec1.RetryAfter+1, 0).UTC()
	cancelCtx, cancel := context.WithCancel(ctx)
	mgr.runner = fakeRunnerFunc(func(context.Context, ReviewRequest) (ReviewOutput, error) {
		cancel()
		return ReviewOutput{}, context.Canceled
	})
	if _, err := mgr.RunOnce(cancelCtx, PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 45,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	restored, found, err := store.Get(rec1.ID)
	if err != nil || !found {
		t.Fatalf("expected restored record in store, found=%v err=%v", found, err)
	}
	if restored.Status != StatusFailed || restored.RetryCount != 1 || restored.RetryAfter != rec1.RetryAfter || restored.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected restored failed dry_run record with RetryCount=1, got: %+v", restored)
	}

	// 3. Subsequent background retry (empty Mode on comment-mode manager) must stay dry_run and never post to GitHub.
	mgr.runner = fakeRunnerFunc(func(context.Context, ReviewRequest) (ReviewOutput, error) {
		return ReviewOutput{Summary: "Completed in dry_run."}, nil
	})
	rec3, err := mgr.RunOnce(ctx, PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 45,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
	})
	if err != nil {
		t.Fatalf("expected retry completion, got: %v", err)
	}
	if rec3.Status != StatusDryRun || rec3.Mode != config.AutoReviewModeDryRun {
		t.Fatalf("expected automatic retry to preserve dry_run mode, got: %+v", rec3)
	}
	if atomic.LoadInt32(&postCalls) != 0 {
		t.Fatalf("expected 0 comment-mode posts for retried dry_run review, got %d", postCalls)
	}

	// 4. Persisted comment-mode failure retried under downgraded shadow or dry_run config
	// must adopt the more restrictive current mode and never publish to GitHub.
	for idx, tc := range []struct {
		cfgMode    string
		wantStatus string
	}{
		{cfgMode: config.AutoReviewModeShadow, wantStatus: StatusShadow},
		{cfgMode: config.AutoReviewModeDryRun, wantStatus: StatusDryRun},
	} {
		fxDowngrade := newTestGitFixture(t, 50+idx)
		var dgPosts int32
		dgPoster := &piCapturePoster{onPost: func(req PostRequest) {
			if req.Mode == config.AutoReviewModeComment {
				atomic.AddInt32(&dgPosts, 1)
			}
		}}
		dgMgr, err := NewManager(ManagerConfig{
			Store: store,
			Config: config.AutoReviewConfig{
				Enabled:   true,
				Mode:      config.AutoReviewModeComment,
				Allowlist: []string{"tree-db/*"},
			},
			RepoDirResolver: func(context.Context, string) (string, error) { return fxDowngrade.MirrorDir, nil },
			Poster:          dgPoster,
			Runner: fakeRunnerFunc(func(context.Context, ReviewRequest) (ReviewOutput, error) {
				return ReviewOutput{}, fmt.Errorf("%w: transient drop", ErrRetryableRunner)
			}),
		})
		if err != nil {
			t.Fatalf("NewManager downgrade %s: %v", tc.cfgMode, err)
		}
		cand := PRCandidate{Repo: "tree-db/demo", PRNumber: 50 + idx, BaseSHA: fxDowngrade.BaseSHA, HeadSHA: fxDowngrade.HeadSHA}
		failRec, err := dgMgr.RunOnce(ctx, cand)
		if !errors.Is(err, ErrRetryableRunner) || failRec.Mode != config.AutoReviewModeComment {
			t.Fatalf("expected initial comment failure for %s case, got rec=%+v err=%v", tc.cfgMode, failRec, err)
		}

		curTime = time.Unix(failRec.RetryAfter+1, 0).UTC()
		dgMgr.cfg.Mode = tc.cfgMode
		dgMgr.runner = fakeRunnerFunc(func(context.Context, ReviewRequest) (ReviewOutput, error) {
			return ReviewOutput{Summary: "Completed after downgrade."}, nil
		})
		resRec, err := dgMgr.RunOnce(ctx, cand)
		if err != nil {
			t.Fatalf("retry under %s failed: %v", tc.cfgMode, err)
		}
		if resRec.Mode != tc.cfgMode || resRec.Status != tc.wantStatus {
			t.Fatalf("expected downgraded mode=%q status=%q, got mode=%q status=%q", tc.cfgMode, tc.wantStatus, resRec.Mode, resRec.Status)
		}
		if atomic.LoadInt32(&dgPosts) != 0 {
			t.Fatalf("expected 0 comment-mode posts after downgrade to %s, got %d", tc.cfgMode, dgPosts)
		}
	}
}

type piCapturePoster struct {
	onPost func(PostRequest)
}

func (p *piCapturePoster) HasPostedReview(context.Context, string, int, string) (bool, error) {
	return false, nil
}

func (p *piCapturePoster) PostReview(_ context.Context, req PostRequest) (PostResult, error) {
	if p.onPost != nil {
		p.onPost(req)
	}
	return PostResult{ReportMarkdown: "ok"}, nil
}

func TestPiHarness_MidSyncInvalidationRecoveryAndFailClosed(t *testing.T) {
	t.Parallel()

	const syncErrMsg = "commit-pinned ref failed closed: base index at 4042a3b7d865 is invalidated by an in-progress or interrupted sync (wait for sync to finish or run sync again)"
	const repoA = "tree-db/repo-a"
	const repoB = "tree-db/repo-b"
	const verifiedSnapA = `{\"snapshot\":{\"repo\":\"tree-db/repo-a\",\"verified_commit\":\"605b2184e13c62a65dc7353bc854d5d45dd76100\",\"drift\":false},\"content\":\"ok\"}`
	const verifiedSnapB = `{\"snapshot\":{\"repo\":\"tree-db/repo-b\",\"verified_commit\":\"605b2184e13c62a65dc7353bc854d5d45dd76100\",\"drift\":false},\"content\":\"ok\"}`
	const driftedSnapA = `{\"snapshot\":{\"repo\":\"tree-db/repo-a\",\"verified_commit\":\"605b2184e13c62a65dc7353bc854d5d45dd76100\",\"drift\":true},\"content\":\"ok\"}`
	const cleanReview = `{\"summary\":\"Clean after post-sync verification.\",\"findings\":[]}`

	buildStream := func(lines ...string) []byte {
		return []byte(strings.Join(lines, "\n"))
	}
	startEvent := func(id, tool, repo string) string {
		if repo == "" {
			return fmt.Sprintf(`{"type":"tool_execution_start","toolCallId":%q,"toolName":%q}`, id, tool)
		}
		return fmt.Sprintf(`{"type":"tool_execution_start","toolCallId":%q,"toolName":%q,"args":{"repo":%q}}`, id, tool, repo)
	}
	syncFailEvent := func(id, tool string) string {
		return fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":%q,"toolName":%q,"isError":true,"result":{"content":[{"type":"text","text":%q}]}}`, id, tool, syncErrMsg)
	}
	okEvent := func(id, tool, text string) string {
		return fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":%q,"toolName":%q,"isError":false,"result":{"content":[{"type":"text","text":"%s"}]}}`, id, tool, text)
	}
	endMsg := func(text string) string {
		return fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"%s"}],"stopReason":"stop"}}`, text)
	}

	// 1. Mid-sync failure on repo A followed by verified commit-pinned read on repo A succeeds in both parsers.
	recovered := buildStream(
		startEvent("t1", "mcp__treedb__search_code", repoA),
		syncFailEvent("t1", "mcp__treedb__search_code"),
		startEvent("t2", "mcp__treedb__get_file_context", repoA),
		okEvent("t2", "mcp__treedb__get_file_context", verifiedSnapA),
		endMsg(cleanReview),
	)
	if out, err := ParseRunnerOutput(recovered); err != nil || out.Summary != "Clean after post-sync verification." {
		t.Fatalf("expected recovered ParseRunnerOutput success, got out=%+v err=%v", out, err)
	}

	// 2. tool_execution_end omitting toolName inherits toolName & repo from message_end / tool_execution_start.
	inheritedName := buildStream(
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"t1","name":"mcp__treedb__review_context","arguments":{"repo":"tree-db/repo-a"}},{"type":"toolCall","id":"t2","name":"mcp__treedb__get_file_context","arguments":{"repo":"tree-db/repo-a"}}],"stopReason":"stop"}}`,
		fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"t1","isError":true,"result":{"content":[{"type":"text","text":%q}]}}`, syncErrMsg),
		fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"t2","isError":false,"result":{"content":[{"type":"text","text":"%s"}]}}`, verifiedSnapA),
		endMsg(cleanReview),
	)
	if _, err := ParseRunnerOutput(inheritedName); err != nil {
		t.Fatalf("expected recovery when tool_execution_end omits toolName/args, got: %v", err)
	}

	// 3. batch_query with all sub-results ok and verified snapshot for repo A recovers;
	//    batch_query with nested mid-sync error (even as the FIRST failure with outer isError=false) records it.
	batchOKA := `{\"results\":[{\"ok\":true,\"result\":{\"snapshot\":{\"repo\":\"tree-db/repo-a\",\"verified_commit\":\"605b2184e13c62a65dc7353bc854d5d45dd76100\",\"drift\":false}}}]}`
	batchOKStream := buildStream(
		startEvent("t1", "mcp__treedb__search_code", repoA),
		syncFailEvent("t1", "mcp__treedb__search_code"),
		startEvent("t2", "mcp__treedb__batch_query", repoA),
		okEvent("t2", "mcp__treedb__batch_query", batchOKA),
		endMsg(cleanReview),
	)
	if _, err := ParseRunnerOutput(batchOKStream); err != nil {
		t.Fatalf("expected batch_query verified snapshot recovery, got: %v", err)
	}
	batchNestedFailOnly := `{\"results\":[{\"ok\":false,\"repo\":\"tree-db/repo-a\",\"error\":\"commit-pinned ref failed closed: base index at 4042a3b7d865 is invalidated by an in-progress or interrupted sync\"}]}`
	batchNestedOnlyStream := buildStream(
		startEvent("t1", "mcp__treedb__batch_query", repoA),
		okEvent("t1", "mcp__treedb__batch_query", batchNestedFailOnly),
		endMsg(cleanReview),
	)
	if _, err := ParseRunnerOutput(batchNestedOnlyStream); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected outer-ok batch_query with nested mid-sync error to be recorded and fail closed, got: %v", err)
	}
	// Nested mid-sync error in batch_query followed by verified repo-A read recovers cleanly.
	batchNestedThenRecovered := buildStream(
		startEvent("t1", "mcp__treedb__batch_query", repoA),
		okEvent("t1", "mcp__treedb__batch_query", batchNestedFailOnly),
		startEvent("t2", "mcp__treedb__get_file_context", repoA),
		okEvent("t2", "mcp__treedb__get_file_context", verifiedSnapA),
		endMsg(cleanReview),
	)
	if _, err := ParseRunnerOutput(batchNestedThenRecovered); err != nil {
		t.Fatalf("expected nested batch mid-sync error to recover on subsequent verified repo-A read, got: %v", err)
	}
	// Mixed batch_query (subquery ok for repo A + subquery mid-sync fail for repo A) stays failed closed.
	batchMixedSameRepo := `{\"results\":[{\"ok\":true,\"result\":{\"snapshot\":{\"repo\":\"tree-db/repo-a\",\"verified_commit\":\"605b2184e13c62a65dc7353bc854d5d45dd76100\",\"drift\":false}}},{\"ok\":false,\"repo\":\"tree-db/repo-a\",\"error\":\"commit-pinned ref failed closed: base index at 4042a3b7d865 is invalidated by an in-progress or interrupted sync\"}]}`
	batchMixedStream := buildStream(
		startEvent("t1", "mcp__treedb__search_code", repoA),
		syncFailEvent("t1", "mcp__treedb__search_code"),
		startEvent("t2", "mcp__treedb__batch_query", repoA),
		okEvent("t2", "mcp__treedb__batch_query", batchMixedSameRepo),
		endMsg(cleanReview),
	)
	if _, err := ParseRunnerOutput(batchMixedStream); !errors.Is(err, ErrRetryableRunner) {
		t.Fatalf("expected mixed batch_query with nested mid-sync error to fail closed, got: %v", err)
	}

	// 4. All unrecovered / cross-repo / unknown-repo / unsafe cases MUST fail closed with ErrRetryableRunner.
	failCases := []struct {
		name string
		raw  []byte
	}{
		{
			name: "no-subsequent-success",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				endMsg(cleanReview),
			),
		},
		{
			name: "different-repo-does-not-clear",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				startEvent("t2", "mcp__treedb__get_file_context", repoB),
				okEvent("t2", "mcp__treedb__get_file_context", verifiedSnapB),
				endMsg(cleanReview),
			),
		},
		{
			name: "unknown-failed-repo-never-cleared",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", ""),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				startEvent("t2", "mcp__treedb__get_file_context", repoA),
				okEvent("t2", "mcp__treedb__get_file_context", verifiedSnapA),
				endMsg(cleanReview),
			),
		},
		{
			name: "batch-other-repo-does-not-clear",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				startEvent("t2", "mcp__treedb__batch_query", repoB),
				okEvent("t2", "mcp__treedb__batch_query", `{\"results\":[{\"ok\":true,\"result\":{\"snapshot\":{\"repo\":\"tree-db/repo-b\",\"verified_commit\":\"605b2184e13c62a65dc7353bc854d5d45dd76100\",\"drift\":false}}}]}`),
				endMsg(cleanReview),
			),
		},
		{
			name: "unrelated-tool-success",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				startEvent("t2", "mcp__treedb__list_repos", repoA),
				okEvent("t2", "mcp__treedb__list_repos", verifiedSnapA),
				endMsg(cleanReview),
			),
		},
		{
			name: "unpinned-success-without-snapshot",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				startEvent("t2", "mcp__treedb__get_file_context", repoA),
				okEvent("t2", "mcp__treedb__get_file_context", `{\"status\":\"indexed\"}`),
				endMsg(cleanReview),
			),
		},
		{
			name: "drifted-snapshot",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				startEvent("t2", "mcp__treedb__get_file_context", repoA),
				okEvent("t2", "mcp__treedb__get_file_context", driftedSnapA),
				endMsg(cleanReview),
			),
		},
		{
			name: "later-mid-sync-failure-after-recovery",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				syncFailEvent("t1", "mcp__treedb__review_context"),
				startEvent("t2", "mcp__treedb__get_file_context", repoA),
				okEvent("t2", "mcp__treedb__get_file_context", verifiedSnapA),
				startEvent("t3", "mcp__treedb__search_code", repoA),
				syncFailEvent("t3", "mcp__treedb__search_code"),
				endMsg(cleanReview),
			),
		},
		{
			name: "combined-permanent-dirty-tree-error",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__review_context", repoA),
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"was not synced from a clean git working tree; invalidated by an in-progress sync"}]}}`,
				startEvent("t2", "mcp__treedb__get_file_context", repoA),
				okEvent("t2", "mcp__treedb__get_file_context", verifiedSnapA),
				endMsg(cleanReview),
			),
		},
		{
			name: "separate-permanent-mcp-error",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__search_code", repoA),
				syncFailEvent("t1", "mcp__treedb__search_code"),
				startEvent("t2", "mcp__treedb__review_context", repoA),
				`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"HTTP 500 Internal Server Error"}]}}`,
				startEvent("t3", "mcp__treedb__get_file_context", repoA),
				okEvent("t3", "mcp__treedb__get_file_context", verifiedSnapA),
				endMsg(cleanReview),
			),
		},
		{
			name: "outage-summary-after-recovery",
			raw: buildStream(
				startEvent("t1", "mcp__treedb__search_code", repoA),
				syncFailEvent("t1", "mcp__treedb__search_code"),
				startEvent("t2", "mcp__treedb__get_file_context", repoA),
				okEvent("t2", "mcp__treedb__get_file_context", verifiedSnapA),
				endMsg(`{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}`),
			),
		},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseRunnerOutput(tc.raw); !errors.Is(err, ErrRetryableRunner) {
				t.Fatalf("%s: expected ParseRunnerOutput ErrRetryableRunner, got: %v", tc.name, err)
			}
		})
	}

	// 5. Recovered stream on deadline timeout MUST still refuse partial recovery (treeDBToolErrorCount > 0).
	if _, ok := extractGracefulPiPartialOutput(recovered, context.DeadlineExceeded); ok {
		t.Fatal("expected deadline partial recovery to stay blocked when any tool errored")
	}
}

func TestInfraRetryBackoffForError(t *testing.T) {
	t.Parallel()

	syncErr := fmt.Errorf("%w: commit-pinned ref failed closed: base index at 509155d62e6b is invalidated by an in-progress or interrupted sync", ErrRetryableRunner)
	for attempt, want := range map[int]time.Duration{
		1: 15 * time.Second,
		2: 30 * time.Second,
		3: 60 * time.Second,
	} {
		if got := infraRetryBackoffForError(attempt, syncErr); got != want {
			t.Fatalf("sync backoff attempt %d = %v, want %v", attempt, got, want)
		}
	}

	otherErr := fmt.Errorf("%w: HTTP 503", ErrRetryableRunner)
	for attempt, want := range map[int]time.Duration{
		1: 30 * time.Second,
		2: 2 * time.Minute,
		3: 10 * time.Minute,
	} {
		if got := infraRetryBackoffForError(attempt, otherErr); got != want {
			t.Fatalf("default backoff attempt %d = %v, want %v", attempt, got, want)
		}
	}
}

func TestIsContentPolicyRefusalError(t *testing.T) {
	t.Parallel()

	refusals := []error{
		fmt.Errorf("%w: Codex error: This content was flagged for possible cybersecurity risk.", ErrRetryableRunner),
		errors.New("request blocked due to cybersecurity risk"),
		errors.New("pi stream ended with non-terminal stop reason \"content_filter\""),
		errors.New("error code: content_policy_violation"),
		errors.New("Your prompt was flagged as potentially violating our usage policy."),
		errors.New("blocked by content policy"),
		errors.New("Request rejected as a result of our safety system."),
	}
	for _, err := range refusals {
		if !isContentPolicyRefusalError(err) {
			t.Fatalf("expected content policy refusal match for %v", err)
		}
	}

	nonRefusals := []error{
		nil,
		errors.New("HTTP 503 Service Unavailable"),
		fmt.Errorf("%w: pi MCP tool failed: commit-pinned read failed closed", ErrRetryableRunner),
		context.DeadlineExceeded,
		errors.New("rate limit exceeded"),
	}
	for _, err := range nonRefusals {
		if isContentPolicyRefusalError(err) {
			t.Fatalf("did not expect content policy refusal match for %v", err)
		}
	}
}

func TestContentFilterRefusal_ClassificationAndNonRetryable(t *testing.T) {
	t.Parallel()

	wrapped := fmt.Errorf("autoreview: pi runner failed: %w: blocked by provider", ErrContentFilterRefusal)
	if !IsContentFilterRefusalError(wrapped) {
		t.Fatalf("expected IsContentFilterRefusalError(wrapped) == true")
	}
	if got := ClassifyReviewError(wrapped); got != ContentFilterRefusalCode {
		t.Fatalf("expected ClassifyReviewError == %q, got %q", ContentFilterRefusalCode, got)
	}
	if IsRetryableInfraError(wrapped) {
		t.Fatalf("expected ErrContentFilterRefusal NOT to be retryable via IsRetryableInfraError")
	}
	bothWrapped := fmt.Errorf("%w: %w: refusal", ErrRetryableRunner, ErrContentFilterRefusal)
	if IsRetryableInfraError(bothWrapped) {
		t.Fatalf("expected ErrContentFilterRefusal to take precedence over ErrRetryableRunner in IsRetryableInfraError")
	}

	falsePositives := []error{
		errors.New("treedb MCP tool call(s) failed: content_filter symbol lookup failed"),
		errors.New("pi MCP tool failed: cybersecurity_policy_violation file missing"),
		errors.New("finding in <untrusted_pr_content>content_filter flagged as potentially</untrusted_pr_content>"),
		&GitHubAPIError{StatusCode: 403, Message: "content_policy_violation"},
		errors.New("reviewing security helper and content filter cache"),
	}
	for _, err := range falsePositives {
		if IsContentFilterRefusalError(err) {
			t.Fatalf("did not expect false positive content_filter_refusal for %v", err)
		}
		if got := ClassifyReviewError(err); got != "" {
			t.Fatalf("expected empty ClassifyReviewError for %v, got %q", err, got)
		}
	}
}

func TestPiHarness_ParsePiJSONStream_ContentFilterRefusal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "stop_reason_error_cybersecurity",
			raw:  `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"This content was flagged for possible cybersecurity risk."}}`,
		},
		{
			name: "stop_reason_content_filter_empty_err",
			raw:  `{"type":"message_end","message":{"role":"assistant","stopReason":"content_filter"}}`,
		},
		{
			name: "assistant_refusal_field",
			raw:  `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","refusal":"I cannot assist with this cybersecurity request."}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, isPi, err := parsePiJSONStream([]byte(tc.raw))
			if !isPi {
				t.Fatalf("expected isPi=true")
			}
			if !errors.Is(err, ErrContentFilterRefusal) {
				t.Fatalf("expected ErrContentFilterRefusal, got: %v", err)
			}
			if IsRetryableInfraError(err) {
				t.Fatalf("expected refusal error NOT to be retryable: %v", err)
			}
			if got := ClassifyReviewError(err); got != ContentFilterRefusalCode {
				t.Fatalf("expected ClassifyReviewError=%q, got %q", ContentFilterRefusalCode, got)
			}
		})
	}

	// Normal PR review discussing "security" and "content_filter" must succeed cleanly.
	normalStream := `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Checked security and content_filter code path.\",\"findings\":[{\"path\":\"filter.go\",\"line\":10,\"severity\":\"medium\",\"title\":\"Review security check\",\"body\":\"Handles content_filter header safely.\"}]}"}]}}`
	out, _, isPi, err := parsePiJSONOutput([]byte(normalStream))
	if !isPi || err != nil {
		t.Fatalf("expected normal review mentioning security/content_filter to succeed, got isPi=%v err=%v", isPi, err)
	}
	if len(out.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(out.Findings))
	}
}

func TestPiHarness_FollowUpRetryAndContentPolicyFallback(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(realHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".pi", "agent", "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	fx := newTestGitFixture(t, 1093)
	if err := FetchPRHead(context.Background(), fx.MirrorDir, 1093, fx.BaseSHA, fx.HeadSHA); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}

	// (a) Transient retryable follow-up failure retries once with restored review.jsonl
	// session state and persists distinct trace spans for both attempts.
	t.Run("transient_followup_retries_once_and_restores_session", func(t *testing.T) {
		sub := t.TempDir()
		ts, err := traces.OpenTraceStore(filepath.Join(sub, "traces-db"), traces.TraceStoreOptions{})
		if err != nil {
			t.Fatalf("OpenTraceStore: %v", err)
		}
		t.Cleanup(func() { _ = ts.Close() })

		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-retry-ok")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
session_file=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--session" ]; then
    session_file="$a"
  fi
  prev="$a"
done
cat >/dev/null
case "$n" in
  1)
    printf '{"stage":0}\n' > "$session_file"
    echo '{"type":"message_end","timestamp":"2026-12-22T19:00:01Z","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","usage":{"input":100,"output":20},"content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":1,\"severity\":\"low\",\"title\":\"False pos\",\"body\":\"bogus\"},{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Real bug\",\"body\":\"grounded\"}]}"}]}}'
    ;;
  2)
    printf 'CORRUPTED_PARTIAL_TURN\n' >> "$session_file"
    echo '{"type":"message_end","timestamp":"2026-12-22T19:00:02Z","message":{"role":"assistant","model":"gpt-5.4","stopReason":"error","errorMessage":"HTTP 503 Service Unavailable","usage":{"input":30,"output":5},"content":[]}}'
    exit 1
    ;;
  3)
    if grep -q "CORRUPTED_PARTIAL_TURN" "$session_file"; then
      echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"error","errorMessage":"session was not restored before retry"}}'
      exit 1
    fi
    echo '{"type":"message_end","timestamp":"2026-12-22T19:00:03Z","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","usage":{"input":50,"output":15},"content":[{"type":"text","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"disproved\"}],\"review_confirmed\":true,\"summary\":\"Confirmed after retry.\"}"}]}}'
    ;;
esac
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)

		traceID := traces.DeriveTraceID("autoreview:tree-db/demo#1093@retry-ok")
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			Model:              "gpt-5.4",
			MaxFollowupRounds:  2,
			TraceStore:         ts,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: time.Millisecond,
		}
		out, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 1093,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
			TraceID:  traceID,
		})
		if err != nil {
			t.Fatalf("expected follow-up 1-retry recovery, got: %v", err)
		}
		if out.Summary != "Confirmed after retry." || out.FollowupRounds != 1 || out.RemovedCount != 1 {
			t.Fatalf("unexpected output after retry: %+v", out)
		}
		if len(out.Findings) != 1 || out.Findings[0].Line != 3 || out.Findings[0].Title != "Real bug" {
			t.Fatalf("expected surviving finding at added.go:3, got %+v", out.Findings)
		}
		rawCalls, _ := os.ReadFile(cntFile)
		if strings.TrimSpace(string(rawCalls)) != "3" {
			t.Fatalf("expected 3 subprocess calls (stage0 + failed round1 + retried round1), got %q", strings.TrimSpace(string(rawCalls)))
		}
		spans, err := ts.ListByTraceID(context.Background(), traceID)
		if err != nil {
			t.Fatalf("ListByTraceID: %v", err)
		}
		if len(spans) != 4 {
			t.Fatalf("expected 4 spans (root + stage0 + failed attempt + retry attempt) without SpanID collision, got %d", len(spans))
		}
	})

	// (b) Persistent OpenAI/Codex cybersecurity content refusal in follow-up round 1
	// retries once, logs a clear warning, and preserves verified Stage-0 findings.
	t.Run("content_policy_refusal_in_round1_preserves_stage0_findings", func(t *testing.T) {
		sub := t.TempDir()
		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-cyber-r1")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","usage":{"input":120,"output":25},"content":[{"type":"text","text":"{\"summary\":\"Stage 0 found 1 defect.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Missing nil guard\",\"body\":\"Verified at head.\"}]}"}]}}'
else
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"error","errorMessage":"Codex error: This content was flagged for possible cybersecurity risk.","usage":{"input":40,"output":0},"content":[]}}'
  exit 1
fi
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)

		var logMu sync.Mutex
		var logs []string
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			Model:              "gpt-5.4",
			MaxFollowupRounds:  2,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: time.Millisecond,
			Logf: func(format string, args ...any) {
				logMu.Lock()
				logs = append(logs, fmt.Sprintf(format, args...))
				logMu.Unlock()
			},
		}
		out, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 1093,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		})
		if err != nil {
			t.Fatalf("expected content refusal in follow-up round 1 to preserve Stage-0 findings, got err: %v", err)
		}
		rawCalls, _ := os.ReadFile(cntFile)
		if strings.TrimSpace(string(rawCalls)) != "3" {
			t.Fatalf("expected 3 calls (stage0 + round1 attempt + 1 retry, skipping round2), got %q", strings.TrimSpace(string(rawCalls)))
		}
		if out.Summary != "Stage 0 found 1 defect." || out.FollowupRounds != 0 {
			t.Fatalf("unexpected summary/rounds: %+v", out)
		}
		if len(out.Findings) != 1 || out.Findings[0].Path != "added.go" || out.Findings[0].Line != 3 {
			t.Fatalf("expected preserved & grounded Stage-0 finding at added.go:3, got %+v", out.Findings)
		}
		joinedLogs := strings.Join(logs, "\n")
		if !strings.Contains(joinedLogs, "hit content/safety policy refusal after 2 attempt(s); keeping 1 accumulated finding(s)") {
			t.Fatalf("expected content-policy preservation warning in logs, got:\n%s", joinedLogs)
		}
	})

	// (c) Content policy refusal in Round 2 (cross_file) preserves Stage 0 + Round 1 (confirm) findings.
	t.Run("content_policy_refusal_in_round2_preserves_round1_delta", func(t *testing.T) {
		sub := t.TempDir()
		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-cyber-r2")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":1,\"severity\":\"low\",\"title\":\"Drop me\",\"body\":\"fp\"},{\"path\":\"added.go\",\"line\":3,\"severity\":\"medium\",\"title\":\"Keep me\",\"body\":\"real\"}]}"}]}}'
    ;;
  2)
    echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"fp\"}],\"update\":[{\"id\":\"f2\",\"severity\":\"high\"}],\"review_confirmed\":false,\"summary\":\"Round 1 refined.\"}"}]}}'
    ;;
  *)
    echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"content_filter","content":[]}}'
    ;;
esac
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)

		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			Model:              "gpt-5.4",
			MaxFollowupRounds:  2,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: time.Millisecond,
		}
		out, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 1093,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		})
		if err != nil {
			t.Fatalf("expected round-2 content_filter refusal to preserve round-1 findings, got: %v", err)
		}
		if out.FollowupRounds != 1 || out.RemovedCount != 1 || out.Summary != "Round 1 refined." {
			t.Fatalf("unexpected preserved state from round 1: %+v", out)
		}
		if len(out.Findings) != 1 || out.Findings[0].Severity != "high" || out.Findings[0].Line != 3 {
			t.Fatalf("expected refined high finding at added.go:3, got %+v", out.Findings)
		}
	})

	// (d) Stage-0 content policy refusal still fails normally (no findings exist yet),
	// and MCP tool failures in follow-up rounds still fail after 1 retry.
	t.Run("stage0_content_refusal_and_followup_mcp_failure_still_fail", func(t *testing.T) {
		sub := t.TempDir()
		fakeStage0 := filepath.Join(sub, "fake-pi-cyber-s0")
		s0Script := `#!/bin/sh
cat >/dev/null
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"Codex error: This content was flagged for possible cybersecurity risk."}}'
exit 1
`
		writeFakePiScript(t, fakeStage0, s0Script)
		rS0 := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakeStage0,
			MaxFollowupRounds:  2,
			RealHome:           realHome,
			Timeout:            5 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := rS0.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 1094}); !errors.Is(err, ErrContentFilterRefusal) || errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected Stage-0 content refusal to return non-retryable ErrContentFilterRefusal, got: %v", err)
		}

		cntMCP := filepath.Join(sub, "calls-mcp.txt")
		fakeMCP := filepath.Join(sub, "fake-pi-mcp-cyber-text")
		mcpScript := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[]}"}]}}'
else
  echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"commit-pinned read failed closed: content_filter"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}'
fi
`, cntMCP, cntMCP, cntMCP)
		writeFakePiScript(t, fakeMCP, mcpScript)
		rMCP := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakeMCP,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            5 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := rMCP.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 1095}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected MCP tool failure to return ErrRetryableRunner even if text mentions content_filter, got: %v", err)
		}

		// Confirmed MCP failure on attempt 1 followed by empty stdout / no Pi events on
		// retry attempt 2 MUST still fail with ErrRetryableRunner (never swallow outage).
		cntEmptyRetry := filepath.Join(sub, "calls-empty-retry.txt")
		fakeEmptyRetry := filepath.Join(sub, "fake-pi-empty-retry")
		emptyRetryScript := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}]}}'
    ;;
  2)
    echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}'
    echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"HTTP 503 Service Unavailable"}]}}'
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}'
    ;;
  3)
    exit 0
    ;;
esac
`, cntEmptyRetry, cntEmptyRetry, cntEmptyRetry)
		writeFakePiScript(t, fakeEmptyRetry, emptyRetryScript)
		rEmptyRetry := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakeEmptyRetry,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            5 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := rEmptyRetry.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 1096}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected confirmed MCP failure followed by empty-event retry to fail with ErrRetryableRunner, got: %v", err)
		}

		// Parser-classified MCP failure with MCPFailureReason=="" (1 successful TreeDB
		// call + 1 unclassified failed TreeDB call mentioning "content_filter" +
		// structured MCP outage summary) MUST be excluded from refusal fallback.
		fakeMixedMCP := filepath.Join(sub, "fake-pi-mixed-mcp-outage")
		mixedMCPScript := `#!/bin/sh
cat >/dev/null
echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"ok"}]}}'
echo '{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}'
echo '{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"unclassified tool failure on content_filter symbol"}]}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"MCP tools were unavailable.\",\"findings\":[]}"}]}}'
`
		writeFakePiScript(t, fakeMixedMCP, mixedMCPScript)
		cntMixed := filepath.Join(sub, "calls-mixed.txt")
		fakeMixedWrapper := filepath.Join(sub, "fake-pi-mixed-wrapper")
		mixedWrapScript := fmt.Sprintf("#!/bin/sh\nn=0\n[ -f %q ] && n=$(cat %q)\nn=$((n+1))\necho \"$n\" > %q\nif [ \"$n\" -eq 1 ]; then\ncat >/dev/null\necho '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"stopReason\":\"stop\",\"content\":[{\"type\":\"text\",\"text\":\"{\\\"summary\\\":\\\"Stage 0.\\\",\\\"findings\\\":[{\\\"path\\\":\\\"added.go\\\",\\\"line\\\":3,\\\"severity\\\":\\\"high\\\",\\\"title\\\":\\\"Bug\\\",\\\"body\\\":\\\"desc\\\"}]}\"}]}}'\nelse\nexec %q\nfi\n",
			cntMixed, cntMixed, cntMixed, fakeMixedMCP)
		writeFakePiScript(t, fakeMixedWrapper, mixedWrapScript)
		rMixed := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakeMixedWrapper,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            5 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := rMixed.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 1097}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected parser-classified MCP outage with content_filter tool text to fail with ErrRetryableRunner, got: %v", err)
		}

		// Provider refusal whose refusal phrase appears beyond byte 300 of errorMessage
		// (truncated in piErr) MUST still be classified from full tel.ErrorMessage.
		longPrefix := strings.Repeat("provider diagnostic context ", 15) // > 400 bytes
		cntLong := filepath.Join(sub, "calls-long.txt")
		fakeLongRefusal := filepath.Join(sub, "fake-pi-long-refusal")
		longScript := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0 kept.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Long refusal kept\",\"body\":\"grounded\"}]}"}]}}'
else
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"%s — This content was flagged for possible cybersecurity risk."}}'
  exit 1
fi
`, cntLong, cntLong, cntLong, longPrefix)
		writeFakePiScript(t, fakeLongRefusal, longScript)
		rLong := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakeLongRefusal,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            5 * time.Second,
			followUpRetryDelay: -1,
		}
		longOut, err := rLong.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 1093,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		})
		if err != nil {
			t.Fatalf("expected long errorMessage refusal (>300 bytes) to preserve Stage-0 findings, got: %v", err)
		}
		if len(longOut.Findings) != 1 || longOut.Findings[0].Title != "Long refusal kept" {
			t.Fatalf("expected preserved finding on >300B refusal, got %+v", longOut.Findings)
		}

		// Confirmed MCP outage on attempt 1 followed by provider content-policy refusal
		// on retry attempt 2 MUST still fail with ErrRetryableRunner (never mask outage).
		cntOutageThenRefusal := filepath.Join(sub, "calls-outage-refusal.txt")
		fakeOutageThenRefusal := filepath.Join(sub, "fake-pi-outage-then-refusal")
		outageRefusalScript := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}]}}'
    ;;
  2)
    echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}'
    echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"HTTP 503 Service Unavailable"}]}}'
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}'
    ;;
  3)
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"Codex error: This content was flagged for possible cybersecurity risk."}}'
    exit 1
    ;;
esac
`, cntOutageThenRefusal, cntOutageThenRefusal, cntOutageThenRefusal)
		writeFakePiScript(t, fakeOutageThenRefusal, outageRefusalScript)
		rOutageRefusal := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakeOutageThenRefusal,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            5 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := rOutageRefusal.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 1098}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected confirmed MCP outage followed by refusal retry to fail with ErrRetryableRunner, got: %v", err)
		}

		// Unfinished pending tool call on attempt 1 (without ConfirmedFailure) followed
		// by empty non-Pi output on retry attempt 2 MUST still fail with ErrRetryableRunner.
		cntPendingThenEmpty := filepath.Join(sub, "calls-pending-empty.txt")
		fakePendingThenEmpty := filepath.Join(sub, "fake-pi-pending-then-empty")
		pendingEmptyScript := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}]}}'
    ;;
  2)
    echo '{"type":"tool_execution_start","toolCallId":"t_hang","toolName":"mcp__treedb__get_file_context"}'
    echo '{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[]}}'
    ;;
  3)
    exit 0
    ;;
esac
`, cntPendingThenEmpty, cntPendingThenEmpty, cntPendingThenEmpty)
		writeFakePiScript(t, fakePendingThenEmpty, pendingEmptyScript)
		rPendingEmpty := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePendingThenEmpty,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            5 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := rPendingEmpty.Review(context.Background(), ReviewRequest{Repo: "tree-db/demo", PRNumber: 1099}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected pending tool failure followed by empty retry output to fail with ErrRetryableRunner, got: %v", err)
		}
	})
}

func TestIsPureTreeDBClientParamValidationError(t *testing.T) {
	positives := []struct {
		name     string
		toolName string
		resText  string
	}{
		{
			name:     "review_context missing base_ref",
			toolName: "mcp__treedb__review_context",
			resText:  "review_context: views require full base_ref and ref commit SHAs (missing base_ref)",
		},
		{
			name:     "review_context invalid base_ref and missing ref",
			toolName: "treedb__review_context",
			resText:  "review_context: views require full base_ref and ref commit SHAs (invalid base_ref (need 40- or 64-char hex SHA); missing ref)",
		},
		{
			name:     "review_context offset requires view",
			toolName: "treedb_review_context",
			resText:  "review_context: offset and page_token require a view",
		},
		{
			name:     "review_context unknown view",
			toolName: "mcp__treedb__review_context",
			resText:  "review_context: unknown view (valid views: outline, hunks, evidence, symbols, callers, tests, memories)",
		},
		{
			name:     "review_context failed closed ref is required",
			toolName: "mcp__treedb__review_context",
			resText:  "review_context failed closed: ref is required",
		},
		{
			name:     "review_context failed closed flag-like ref",
			toolName: "mcp__treedb__review_context",
			resText:  `review_context failed closed: invalid base_ref: invalid git ref "-foo": must not start with '-'`,
		},
		{
			name:     "review_context explicit flag-like ref text",
			toolName: "mcp__treedb__review_context",
			resText:  "review_context: flag-like ref rejected",
		},
		{
			name:     "get_file_context missing path",
			toolName: "mcp__treedb__get_file_context",
			resText:  `path or paths is required (example: paths=[{"path":"pkg/x.go"}])`,
		},
		{
			name:     "get_file_context batch element path required",
			toolName: "mcp__treedb__get_file_context",
			resText:  "paths[1].path is required",
		},
		{
			name:     "batch_query invalid arguments",
			toolName: "mcp__treedb__batch_query",
			resText:  "invalid arguments for batch_query: queries[0]: missing required parameter",
		},
		{
			name:     "jsonrpc -32602 invalid params",
			toolName: "mcp__treedb__search_code",
			resText:  "JSON-RPC error -32602: Invalid params",
		},
	}
	for _, tc := range positives {
		if !isPureTreeDBClientParamValidationError(tc.toolName, tc.resText) {
			t.Errorf("%s: expected true for (%q, %q)", tc.name, tc.toolName, tc.resText)
		}
	}

	negatives := []struct {
		name     string
		toolName string
		resText  string
	}{
		{name: "non-treedb tool", toolName: "read_file", resText: "missing base_ref"},
		{name: "empty text", toolName: "mcp__treedb__review_context", resText: "   "},
		{name: "http 502", toolName: "mcp__treedb__review_context", resText: "HTTP 502 Bad Gateway"},
		{name: "connection refused", toolName: "mcp__treedb__review_context", resText: "dial tcp 127.0.0.1:7337: connection refused"},
		{name: "timeout", toolName: "mcp__treedb__review_context", resText: "request timed out"},
		{name: "eof", toolName: "mcp__treedb__review_context", resText: "read tcp: EOF"},
		{name: "combined param and 503", toolName: "mcp__treedb__review_context", resText: "review_context: missing base_ref (HTTP 503 Service Unavailable)"},
		{name: "combined failed closed param and mid-sync", toolName: "mcp__treedb__review_context", resText: "review_context failed closed: ref is required; invalidated by an in-progress sync"},
		{name: "repo not registered", toolName: "mcp__treedb__review_context", resText: "repo not registered: tree-db/demo"},
		{name: "invalid params repo not registered", toolName: "mcp__treedb__search_code", resText: "Invalid params: repo not registered"},
		{name: "store unavailable", toolName: "mcp__treedb__review_context", resText: "review_context failed closed: store is unavailable"},
		{name: "repo dir unavailable", toolName: "mcp__treedb__review_context", resText: "review_context failed closed: repository directory is unavailable"},
		{name: "store closed", toolName: "mcp__treedb__get_file_context", resText: "store closed"},
		{name: "mid-sync invalidation", toolName: "mcp__treedb__review_context", resText: "commit-pinned ref failed closed: base index at abc is invalidated by an in-progress sync"},
		{name: "snapshot mismatch", toolName: "mcp__treedb__review_context", resText: "review_context: snapshot does not match requested commits"},
		{name: "claims mcp unavailable", toolName: "mcp__treedb__review_context", resText: "MCP tools unavailable: missing base_ref"},
		{name: "auth required", toolName: "mcp__treedb__search_code", resText: "authentication is required"},
		{name: "opaque error", toolName: "mcp__treedb__review_context", resText: "unexpected tool failure"},
	}
	for _, tc := range negatives {
		if isPureTreeDBClientParamValidationError(tc.toolName, tc.resText) {
			t.Errorf("%s: expected false for (%q, %q)", tc.name, tc.toolName, tc.resText)
		}
	}
}

func TestDeterministicCommitPinnedLimitOrOutlineErrors_NonRetryable(t *testing.T) {
	deterministicCases := []struct {
		name string
		msg  string
	}{
		{
			name: "overlay_file_limit",
			msg:  `commit-pinned ref "997e4aef3948ea9b2054dbb481fd1ab10422cfbe" differs from indexed base b38dd60761 by 529 files (exceeds overlay limit 500); run sync first`,
		},
		{
			name: "review_context_diff_safety_limit",
			msg:  `review_context failed closed: diff afbd9e7910c9..487361c2417f changes 507 files (exceeds safety limit 500)`,
		},
		{
			name: "commit_pinned_outline_unavailable_1059",
			msg:  `commit-pinned ref "fed773623f72d5bb63a950254f9cabdb0c605faf" failed closed: document outline/page context is unavailable because "objstore/remote_manifest_test.go" differs from indexed HEAD 9ecfea57ce062e6fbcd722c4b7f30706db30caec`,
		},
		{
			name: "review_context_combined_delta_safety_limit",
			msg:  `review_context failed closed: combined delta (12582912 bytes) exceeds 10 MiB safety limit`,
		},
		{
			name: "overlay_delta_mib_budget",
			msg:  `commit-pinned ref "997e4aef3948" eligible overlay delta exceeds 32 MiB budget; run sync first`,
		},
		{
			name: "quoted_timeout_filename_does_not_mask_outline_rejection",
			msg:  `commit-pinned ref "fed773623f72d5bb63a950254f9cabdb0c605faf" failed closed: document outline/page context is unavailable because "pkg/timeout_test.go" differs from indexed HEAD 9ecfea57ce062e6fbcd722c4b7f30706db30caec`,
		},
	}

	for _, tc := range deterministicCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectPiMCPFailure(tc.msg); got != "" {
				t.Fatalf("expected detectPiMCPFailure to ignore deterministic error, got %q", got)
			}
			if IsRetryableInfraError(errors.New(tc.msg)) {
				t.Fatalf("expected IsRetryableInfraError=false for deterministic error %q", tc.msg)
			}
			stream := strings.Join([]string{
				`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":` + `"` + strings.ReplaceAll(tc.msg, `"`, `\"`) + `"` + `}]}}`,
				`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"blocked\",\"findings\":[]}"}]}}`,
			}, "\n")
			tel, isPi, err := parsePiJSONStream([]byte(stream))
			if !isPi || err == nil {
				t.Fatalf("expected non-nil error for deterministic 0-success stream, isPi=%v err=%v", isPi, err)
			}
			if errors.Is(err, ErrRetryableRunner) {
				t.Fatalf("expected non-retryable error, got ErrRetryableRunner: %v", err)
			}
			if tel.MCPFailure {
				t.Fatalf("expected MCPFailure=false, got %+v", tel)
			}
		})
	}

	// Guard: combining a deterministic limit/outline phrase with an outage marker
	// or matching a phrase solely inside a quoted filename must stay retryable.
	transientCases := []string{
		`review_context failed closed: diff abc..def changes 507 files (exceeds safety limit 500); store unavailable`,
		`commit-pinned ref "abc" failed closed: document outline/page context is unavailable because base index is invalidated by an in-progress sync`,
		`commit-pinned ref "abc" differs from indexed base def by 529 files (exceeds overlay limit 500); HTTP 503`,
		`commit-pinned ref "abc" failed closed: indexed PDF "docs/exceeds safety limit.pdf" has no recorded SHA-256 in repo_files_meta`,
	}
	for _, msg := range transientCases {
		if isDeterministicCommitPinnedLimitOrOutlineError(strings.ToLower(msg)) {
			t.Fatalf("expected non-deterministic classification for %q", msg)
		}
		if !IsRetryableInfraError(errors.New(msg)) {
			t.Fatalf("expected IsRetryableInfraError=true for %q", msg)
		}
	}

	// Guard: when a client-validation error precedes a deterministic limit
	// rejection, the returned error message must report the deterministic rejection.
	t.Run("mixed_validation_then_deterministic_reports_deterministic", func(t *testing.T) {
		limitErr := `review_context failed closed: combined delta (12582912 bytes) exceeds 10 MiB safety limit`
		stream := strings.Join([]string{
			`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
			`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: views require full base_ref and ref commit SHAs (missing base_ref)"}]}}`,
			`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__review_context"}`,
			`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"` + limitErr + `"}]}}`,
			`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"blocked\",\"findings\":[]}"}]}}`,
		}, "\n")
		_, isPi, err := parsePiJSONStream([]byte(stream))
		if !isPi || err == nil || errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected non-retryable error, got isPi=%v err=%v", isPi, err)
		}
		if !strings.Contains(err.Error(), "combined delta (12582912 bytes) exceeds 10 MiB safety limit") {
			t.Fatalf("expected deterministic error message in %q", err.Error())
		}
	})

	// Guard: a deterministic error followed by an unfinished recovery call or
	// non-terminal stop reason must stay retryable (Codex P2 on PR #1060).
	outlineErr := `commit-pinned ref \"fed773623f72d5bb63a950254f9cabdb0c605faf\" failed closed: document outline/page context is unavailable because \"objstore/remote_manifest_test.go\" differs from indexed HEAD 9ecfea57ce062e6fbcd722c4b7f30706db30caec`
	unfinishedCases := []struct {
		name   string
		stream string
	}{
		{
			name: "pending_recovery_tool_call",
			stream: strings.Join([]string{
				`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}`,
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"` + outlineErr + `"}]}}`,
				`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}`,
				`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"blocked\",\"findings\":[]}"}]}}`,
			}, "\n"),
		},
		{
			name: "non_terminal_stop_reason",
			stream: strings.Join([]string{
				`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__get_file_context"}`,
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"` + outlineErr + `"}]}}`,
				`{"type":"message_end","message":{"role":"assistant","stopReason":"length","content":[{"type":"text","text":"{\"summary\":\"blocked\",\"findings\":[]}"}]}}`,
			}, "\n"),
		},
	}
	for _, tc := range unfinishedCases {
		t.Run(tc.name, func(t *testing.T) {
			tel, isPi, err := parsePiJSONStream([]byte(tc.stream))
			if !isPi || !errors.Is(err, ErrRetryableRunner) {
				t.Fatalf("expected ErrRetryableRunner for %s, got isPi=%v err=%v tel=%+v", tc.name, isPi, err, tel)
			}
		})
	}
}

func TestParsePiJSONStream_AllTreeDBErrorsClientValidationOrdering(t *testing.T) {
	paramErrEvents := strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: views require full base_ref and ref commit SHAs (missing base_ref)"}]}}`,
	}, "\n")

	t.Run("clean_terminal_turn_sets_flag_and_still_returns_retryable_err", func(t *testing.T) {
		stream := paramErrEvents + "\n" +
			`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true,\"summary\":\"Confirmed.\"}"}]}}`
		tel, isPi, err := parsePiJSONStream([]byte(stream))
		if !isPi || !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ErrRetryableRunner, got isPi=%v err=%v", isPi, err)
		}
		if !tel.AllTreeDBErrorsClientValidation || tel.TreeDBToolErrorCount != 1 || tel.TreeDBToolSuccessCount != 0 {
			t.Fatalf("expected AllTreeDBErrorsClientValidation=true with 1 err / 0 success, got %+v", tel)
		}
	})

	blockedCases := []struct {
		name   string
		stream string
	}{
		{
			name: "aborted_stop_reason_not_masked",
			stream: paramErrEvents + "\n" +
				`{"type":"message_end","message":{"role":"assistant","stopReason":"aborted","errorMessage":"request aborted","content":[]}}`,
		},
		{
			name: "error_stop_reason_not_masked",
			stream: paramErrEvents + "\n" +
				`{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"provider stream error","content":[]}}`,
		},
		{
			name: "pending_tool_call_not_masked",
			stream: paramErrEvents + "\n" +
				`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}` + "\n" +
				`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}`,
		},
		{
			name: "non_terminal_stop_reason_not_masked",
			stream: paramErrEvents + "\n" +
				`{"type":"message_end","message":{"role":"assistant","stopReason":"length","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}`,
		},
		{
			name: "structured_outage_summary_not_masked",
			stream: paramErrEvents + "\n" +
				`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true,\"summary\":\"MCP tools were unavailable.\"}"}]}}`,
		},
		{
			name: "unstructured_mcp_outage_report_not_masked",
			stream: paramErrEvents + "\n" +
				`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"I had no access to MCP tools.\n{\"review_confirmed\":true}"}]}}`,
		},
		{
			name: "mixed_param_and_unknown_error_not_masked",
			stream: paramErrEvents + "\n" +
				`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}` + "\n" +
				`{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"unclassified tool failure"}]}}` + "\n" +
				`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}`,
		},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			tel, isPi, err := parsePiJSONStream([]byte(tc.stream))
			if !isPi || !errors.Is(err, ErrRetryableRunner) {
				t.Fatalf("expected ErrRetryableRunner, got isPi=%v err=%v", isPi, err)
			}
			if tel.AllTreeDBErrorsClientValidation {
				t.Fatalf("expected AllTreeDBErrorsClientValidation=false for %s, got true (%+v)", tc.name, tel)
			}
		})
	}

	// An unclassified treedb tool error (e.g. "internal error") with 0 successes
	// followed by a pending tool call or toolUse stopReason MUST preserve
	// ConfirmedFailure=true so deadline handling never swallows it as benign.
	t.Run("unclassified_zero_success_error_with_pending_tool_and_toolUse_preserves_confirmed_failure", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}`,
			`{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}`,
			`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}`,
			`{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[]}}`,
		}, "\n")
		tel, isPi, err := parsePiJSONStream([]byte(stream))
		if !isPi || !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ErrRetryableRunner, got isPi=%v err=%v", isPi, err)
		}
		if !tel.ConfirmedFailure || !tel.MCPFailure {
			t.Fatalf("expected ConfirmedFailure=true and MCPFailure=true, got %+v", tel)
		}
		if tel.AllTreeDBErrorsClientValidation {
			t.Fatalf("expected AllTreeDBErrorsClientValidation=false, got true (%+v)", tel)
		}
	})

	// Conversely, a pure client-parameter validation error followed by an
	// in-flight retry tool call before timeout keeps ConfirmedFailure=false and
	// AllTreeDBErrorsClientValidation=false.
	t.Run("pure_client_param_error_with_pending_tool_keeps_confirmed_failure_false", func(t *testing.T) {
		stream := paramErrEvents + "\n" +
			`{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[]}}`
		tel, isPi, err := parsePiJSONStream([]byte(stream))
		if !isPi || !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected ErrRetryableRunner, got isPi=%v err=%v", isPi, err)
		}
		if tel.ConfirmedFailure || tel.AllTreeDBErrorsClientValidation {
			t.Fatalf("expected ConfirmedFailure=false and AllTreeDBErrorsClientValidation=false, got %+v", tel)
		}
	})
}

func TestPiHarness_FollowUpClientParamValidationError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake pi binary")
	}
	fx := newTestGitFixture(t, 834)
	if err := FetchPRHead(context.Background(), fx.MirrorDir, 834, fx.BaseSHA, fx.HeadSHA); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}

	realHome := t.TempDir()
	authDir := filepath.Join(realHome, ".pi", "agent")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("mkdir authDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(authDir, "auth.json"), []byte(`{"openai-codex":{"token":"x"}}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}

	// (1) Round 0 with review_context missing base_ref and 0 successes MUST STILL fail closed.
	t.Run("round0_client_param_error_with_zero_successes_still_fails_closed", func(t *testing.T) {
		sub := t.TempDir()
		fakePi := filepath.Join(sub, "fake-pi-r0-param-err")
		script := `#!/bin/sh
cat >/dev/null
echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: views require full base_ref and ref commit SHAs (missing base_ref)"}]}}'
echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}]}}'
`
		writeFakePiScript(t, fakePi, script)
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			Model:              "gpt-5.4",
			MaxFollowupRounds:  2,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 834,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected Round 0 client-param error with 0 successes to fail closed with ErrRetryableRunner, got: %v", err)
		}
	})

	// (2) Round 0 healthy (>=1 treedb MCP success) + Round 1 (FollowUpConfirm) hits
	// "review_context: views require full base_ref and ref commit SHAs (missing base_ref)"
	// with 0 Round-1 successes and returns a valid delta: applies delta cleanly with 0 retries.
	t.Run("round0_healthy_round1_param_err_with_valid_delta_applies_without_retry", func(t *testing.T) {
		sub := t.TempDir()
		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-r1-param-delta")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"tool_execution_start","toolCallId":"t0","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t0","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"{\"changed_files\":[\"added.go\"]}"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","usage":{"input":100,"output":20},"content":[{"type":"text","text":"{\"summary\":\"Stage 0 found 2 issues.\",\"findings\":[{\"path\":\"added.go\",\"line\":1,\"severity\":\"low\",\"title\":\"Nit\",\"body\":\"drop me\"},{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Real defect\",\"body\":\"verified\"}]}"}]}}'
else
  echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: views require full base_ref and ref commit SHAs (missing base_ref)"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","usage":{"input":80,"output":15},"content":[{"type":"text","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"false positive\"}],\"review_confirmed\":true,\"summary\":\"Confirmed 1 real defect.\"}"}]}}'
fi
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)
		var logMu sync.Mutex
		var logs []string
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			Model:              "gpt-5.4",
			MaxFollowupRounds:  2,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: -1,
			Logf: func(format string, args ...any) {
				logMu.Lock()
				logs = append(logs, fmt.Sprintf(format, args...))
				logMu.Unlock()
			},
		}
		out, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 834,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		})
		if err != nil {
			t.Fatalf("expected healthy Round 0 + Round 1 client-param error with valid delta to succeed, got: %v", err)
		}
		rawCalls, _ := os.ReadFile(cntFile)
		if strings.TrimSpace(string(rawCalls)) != "2" {
			t.Fatalf("expected exactly 2 subprocess calls (stage0 + round1 with 0 outage retries), got %q", strings.TrimSpace(string(rawCalls)))
		}
		if out.FollowupRounds != 1 || out.RemovedCount != 1 || out.Summary != "Confirmed 1 real defect." {
			t.Fatalf("unexpected output: %+v", out)
		}
		if len(out.Findings) != 1 || out.Findings[0].Line != 3 || out.Findings[0].Title != "Real defect" {
			t.Fatalf("expected surviving finding at added.go:3, got %+v", out.Findings)
		}
		if !strings.Contains(strings.Join(logs, "\n"), "client-parameter MCP validation error") {
			t.Fatalf("expected diagnostic log noting client-parameter validation error, got:\n%s", strings.Join(logs, "\n"))
		}
	})

	// (2b) Round 0 healthy + Round 1 hits client-param error with unusable/empty assistant text:
	// keeps accumulated Round-0 findings intact without ErrRetryableRunner or outage retry.
	t.Run("round0_healthy_round1_param_err_without_valid_delta_preserves_round0_findings", func(t *testing.T) {
		sub := t.TempDir()
		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-r1-param-nodelta")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"tool_execution_start","toolCallId":"t0","toolName":"mcp__treedb__get_file_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t0","toolName":"mcp__treedb__get_file_context","isError":false,"result":{"content":[{"type":"text","text":"package main"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0 kept.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Preserved bug\",\"body\":\"grounded\"}]}"}]}}'
else
  echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: views require full base_ref and ref commit SHAs (missing base_ref)"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"Unable to query review_context view without base_ref."}]}}'
fi
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)
		var logMu sync.Mutex
		var logs []string
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			Model:              "gpt-5.4",
			MaxFollowupRounds:  2,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: -1,
			Logf: func(format string, args ...any) {
				logMu.Lock()
				logs = append(logs, fmt.Sprintf(format, args...))
				logMu.Unlock()
			},
		}
		out, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 834,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		})
		if err != nil {
			t.Fatalf("expected Round 1 param error without valid delta to preserve Stage-0 findings, got: %v", err)
		}
		rawCalls, _ := os.ReadFile(cntFile)
		if strings.TrimSpace(string(rawCalls)) != "2" {
			t.Fatalf("expected 2 calls (stage0 + round1, no retry), got %q", strings.TrimSpace(string(rawCalls)))
		}
		if out.FollowupRounds != 0 || out.Summary != "Stage 0 kept." {
			t.Fatalf("unexpected preserved state: %+v", out)
		}
		if len(out.Findings) != 1 || out.Findings[0].Title != "Preserved bug" {
			t.Fatalf("expected preserved finding at added.go:3, got %+v", out.Findings)
		}
		joinedLogs := strings.Join(logs, "\n")
		if !strings.Contains(joinedLogs, "keeping 1 accumulated finding(s)") {
			t.Fatalf("expected log preserving accumulated findings, got:\n%s", joinedLogs)
		}
	})

	// (2b-ii) Round 0 healthy + Round 1 applies delta + Round 2 (FollowUpCrossFile)
	// hits unknown view client-param error: preserves Round 0 + Round 1 accumulated findings.
	t.Run("round0_healthy_round2_param_err_preserves_round1_delta", func(t *testing.T) {
		sub := t.TempDir()
		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-r2-param-err")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
case "$n" in
  1)
    echo '{"type":"tool_execution_start","toolCallId":"t0","toolName":"mcp__treedb__review_context"}'
    echo '{"type":"tool_execution_end","toolCallId":"t0","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"{\"changed_files\":[\"added.go\"]}"}]}}'
    echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":1,\"severity\":\"low\",\"title\":\"Drop\",\"body\":\"fp\"},{\"path\":\"added.go\",\"line\":3,\"severity\":\"medium\",\"title\":\"Keep\",\"body\":\"real\"}]}"}]}}'
    ;;
  2)
    echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"{\"remove\":[{\"id\":\"f1\",\"reason\":\"fp\"}],\"update\":[{\"id\":\"f2\",\"severity\":\"high\"}],\"review_confirmed\":false,\"summary\":\"Round 1 refined.\"}"}]}}'
    ;;
  *)
    echo '{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__review_context"}'
    echo '{"type":"tool_execution_end","toolCallId":"t2","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: unknown view (valid views: outline, hunks, evidence, symbols, callers, tests, memories)"}]}}'
    echo '{"type":"message_end","message":{"role":"assistant","model":"gpt-5.4","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}'
    ;;
esac
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			Model:              "gpt-5.4",
			MaxFollowupRounds:  2,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: -1,
		}
		out, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 834,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		})
		if err != nil {
			t.Fatalf("expected Round 2 client-param error to preserve Round 1 delta, got: %v", err)
		}
		rawCalls, _ := os.ReadFile(cntFile)
		if strings.TrimSpace(string(rawCalls)) != "3" {
			t.Fatalf("expected 3 calls (stage0 + round1 + round2 with 0 outage retries), got %q", strings.TrimSpace(string(rawCalls)))
		}
		if out.FollowupRounds != 2 || out.RemovedCount != 1 || out.Summary != "Round 1 refined." {
			t.Fatalf("unexpected output: %+v", out)
		}
		if len(out.Findings) != 1 || out.Findings[0].Severity != "high" || out.Findings[0].Line != 3 {
			t.Fatalf("expected refined high finding at added.go:3, got %+v", out.Findings)
		}
	})

	// (2c) Round 0 had 0 treedb MCP tool successes + Round 1 hits client-param error:
	// MUST stay fail-closed because Round 0 never proved healthy TreeDB MCP access.
	t.Run("round0_zero_treedb_successes_round1_param_err_stays_fail_closed", func(t *testing.T) {
		sub := t.TempDir()
		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-r0-zero-r1-param")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0 without MCP.\",\"findings\":[]}"}]}}'
else
  echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: views require full base_ref and ref commit SHAs (missing base_ref)"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}'
fi
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            10 * time.Second,
			followUpRetryDelay: -1,
		}
		if _, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 834,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected fail-closed ErrRetryableRunner when Round 0 had 0 treedb successes, got: %v", err)
		}
	})

	// (3) Round 0 healthy + Round 1 hits real outage (connection refused, HTTP 502,
	// or outage summary paired with param error): MUST STILL fail closed with ErrRetryableRunner.
	outageCases := []struct {
		name       string
		round1Body string
	}{
		{
			name: "connection_refused",
			round1Body: `echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"dial tcp 192.168.0.185:7337: connect: connection refused"}]}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}'`,
		},
		{
			name: "http_502",
			round1Body: `echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"HTTP 502 Bad Gateway"}]}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}'`,
		},
		{
			name: "param_error_with_outage_summary",
			round1Body: `echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"review_context: views require full base_ref and ref commit SHAs (missing base_ref)"}]}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"review_confirmed\":true,\"summary\":\"MCP tools were unavailable during follow-up.\"}"}]}}'`,
		},
	}
	for _, tc := range outageCases {
		t.Run("round0_healthy_round1_real_outage_fails_closed_"+tc.name, func(t *testing.T) {
			sub := t.TempDir()
			cntFile := filepath.Join(sub, "calls.txt")
			fakePi := filepath.Join(sub, "fake-pi-r1-outage-"+tc.name)
			script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"tool_execution_start","toolCallId":"t0","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t0","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"{\"changed_files\":[\"added.go\"]}"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}]}}'
else
  %s
fi
`, cntFile, cntFile, cntFile, tc.round1Body)
			writeFakePiScript(t, fakePi, script)
			r := &CLIRunner{
				Runner:             config.AutoReviewRunnerPi,
				Bin:                fakePi,
				MaxFollowupRounds:  1,
				RealHome:           realHome,
				Timeout:            10 * time.Second,
				followUpRetryDelay: -1,
			}
			if _, err := r.Review(context.Background(), ReviewRequest{
				Repo:     "tree-db/demo",
				RepoDir:  fx.MirrorDir,
				PRNumber: 834,
				BaseSHA:  fx.BaseSHA,
				HeadSHA:  fx.HeadSHA,
			}); !errors.Is(err, ErrRetryableRunner) {
				t.Fatalf("%s: expected fail-closed ErrRetryableRunner, got: %v", tc.name, err)
			}
		})
	}

	// (4) Round 0 healthy + Round 1 hits an unclassified treedb tool error ("internal error")
	// with 0 successes, then starts another tool call / retains stopReason="toolUse" before
	// hitting the runner deadline timeout: runPiFollowUpRounds MUST propagate ErrRetryableRunner
	// rather than treating the timeout as benign.
	t.Run("round0_healthy_round1_unclassified_error_then_pending_tool_timeout_propagates_error", func(t *testing.T) {
		sub := t.TempDir()
		cntFile := filepath.Join(sub, "calls.txt")
		fakePi := filepath.Join(sub, "fake-pi-r1-internal-err-timeout")
		script := fmt.Sprintf(`#!/bin/sh
n=0
[ -f %q ] && n=$(cat %q)
n=$((n+1))
echo "$n" > %q
cat >/dev/null
if [ "$n" -eq 1 ]; then
  echo '{"type":"tool_execution_start","toolCallId":"t0","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t0","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"{\"changed_files\":[\"added.go\"]}"}]}}'
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"{\"summary\":\"Stage 0.\",\"findings\":[{\"path\":\"added.go\",\"line\":3,\"severity\":\"high\",\"title\":\"Bug\",\"body\":\"desc\"}]}"}]}}'
else
  echo '{"type":"tool_execution_start","toolCallId":"t1","toolName":"mcp__treedb__review_context"}'
  echo '{"type":"tool_execution_end","toolCallId":"t1","toolName":"mcp__treedb__review_context","isError":true,"result":{"content":[{"type":"text","text":"internal error"}]}}'
  echo '{"type":"tool_execution_start","toolCallId":"t2","toolName":"mcp__treedb__get_file_context"}'
  echo '{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[]}}'
  sleep 5
fi
`, cntFile, cntFile, cntFile)
		writeFakePiScript(t, fakePi, script)
		r := &CLIRunner{
			Runner:             config.AutoReviewRunnerPi,
			Bin:                fakePi,
			MaxFollowupRounds:  1,
			RealHome:           realHome,
			Timeout:            350 * time.Millisecond,
			followUpRetryDelay: -1,
		}
		if _, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/demo",
			RepoDir:  fx.MirrorDir,
			PRNumber: 834,
			BaseSHA:  fx.BaseSHA,
			HeadSHA:  fx.HeadSHA,
		}); !errors.Is(err, ErrRetryableRunner) {
			t.Fatalf("expected unclassified zero-success error before timeout to propagate ErrRetryableRunner, got: %v", err)
		}
	})
}
