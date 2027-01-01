package autoreview

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestSupportedHarnesses_RegistryComplete(t *testing.T) {
	got := SupportedHarnesses()
	want := []string{
		config.AutoReviewRunnerAgy,
		config.AutoReviewRunnerClaude,
		config.AutoReviewRunnerCodex,
		config.AutoReviewRunnerCodexAlpha,
		config.AutoReviewRunnerCommand,
		config.AutoReviewRunnerGemini,
		config.AutoReviewRunnerOpenCode,
		config.AutoReviewRunnerPi,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SupportedHarnesses() = %v, want %v", got, want)
	}
}

func TestCodexAlphaHarness_FlagOrdering_BypassSandbox_AndPATHPrepend(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "nvm", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir binDir: %v", err)
	}
	inspectPath := filepath.Join(tmp, "inspect.txt")
	fakeNpx := filepath.Join(binDir, "npx")
	script := fmt.Sprintf(`#!/bin/sh
STDIN_PROMPT="$(cat)"
{
  echo "PATH=$PATH"
  echo "OPENAI_API_KEY=${OPENAI_API_KEY:-<unset>}"
  echo "GITHUB_TOKEN=${GITHUB_TOKEN:-<unset>}"
  echo "ANTHROPIC_API_KEY=${ANTHROPIC_API_KEY:-<unset>}"
  echo "TREEDB_MCP_BEARER_TOKEN=${TREEDB_MCP_BEARER_TOKEN:-<unset>}"
  echo "STDIN_HAS_DIFF=$(printf '%%s' "$STDIN_PROMPT" | grep -c 'diff --git a/a.go b/a.go' || true)"
  printf 'ARGC=%%s\n' "$#"
  for a in "$@"; do
    printf 'ARG=%%s\n' "$a"
  done
} > %q
cat <<'EOF'
{"type":"thread.started","thread_id":"th_123"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"it_1","type":"mcp_tool_call","server":"treedb","tool":"review_context"}}
{"type":"item.completed","item":{"id":"it_2","type":"agent_message","text":"{\"summary\":\"Codex alpha clean.\",\"findings\":[]}"}}
{"type":"turn.completed","usage":{"input_tokens":1200,"cached_input_tokens":400,"output_tokens":85}}
EOF
`, inspectPath)
	if err := os.WriteFile(fakeNpx, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake npx: %v", err)
	}

	mcpStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mcpStub.Close()
	mcpBaseURL := mcpStub.URL + "/mcp"

	r := &CLIRunner{
		Runner:        config.AutoReviewRunnerCodexAlpha,
		Bin:           fakeNpx,
		Model:         "gpt-6.3-astra",
		Args:          []string{"--dangerously-bypass-approvals-and-sandbox", "-c", `model_reasoning_effort="medium"`},
		MCPBaseURL:    mcpBaseURL,
		MCPProfile:    "review",
		MCPAuthHeader: "Bearer codex-alpha-secret",
		Env: []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + tmp,
			"OPENAI_API_KEY=sk-openai-test",
			"GITHUB_TOKEN=ghp_secret",
			"ANTHROPIC_API_KEY=sk-ant-secret",
		},
		Timeout: 15 * time.Second,
	}

	out, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/treedb-repo-mcp",
		PRNumber: 463,
		BaseSHA:  "1111111111111111111111111111111111111111",
		HeadSHA:  "2222222222222222222222222222222222222222",
		Diff:     "diff --git a/a.go b/a.go\n",
	})
	if err != nil {
		t.Fatalf("codex-alpha Review failed: %v", err)
	}
	if out.Summary != "Codex alpha clean." || len(out.Findings) != 0 {
		t.Fatalf("unexpected output: %+v", out)
	}
	if out.InputTokens != 1200 || out.CacheReadTokens != 400 || out.OutputTokens != 85 || out.Turns != 1 || out.ToolCalls != 1 {
		t.Fatalf("expected telemetry (in=1200, cacheRead=400, out=85, turns=1, tools=1), got (%d, %d, %d, %d, %d)",
			out.InputTokens, out.CacheReadTokens, out.OutputTokens, out.Turns, out.ToolCalls)
	}
	if out.Runner != config.AutoReviewRunnerCodexAlpha || out.Model != "gpt-6.3-astra" {
		t.Fatalf("unexpected runner/model metadata: %+v", out)
	}

	rawInspect, err := os.ReadFile(inspectPath)
	if err != nil {
		t.Fatalf("read inspect: %v", err)
	}
	inspect := string(rawInspect)
	for _, want := range []string{
		"PATH=" + binDir + string(os.PathListSeparator) + "/usr/bin:/bin",
		"OPENAI_API_KEY=sk-openai-test",
		"GITHUB_TOKEN=<unset>",
		"ANTHROPIC_API_KEY=<unset>",
		"TREEDB_MCP_BEARER_TOKEN=codex-alpha-secret",
		"STDIN_HAS_DIFF=1",
		"ARG=--yes\nARG=@openai/codex@alpha\nARG=--no-daemon\nARG=exec\n",
		"ARG=--dangerously-bypass-approvals-and-sandbox\n",
		"ARG=--model\nARG=gpt-6.3-astra\n",
		`ARG=-c` + "\n" + `ARG=model_reasoning_effort="medium"` + "\n",
		fmt.Sprintf("ARG=mcp_servers.treedb.url=%q\n", mcpBaseURL+"?profile=review"),
		`ARG=-c` + "\n" + `ARG=mcp_servers.treedb.bearer_token_env_var="TREEDB_MCP_BEARER_TOKEN"` + "\n",
		"ARG=--\nARG=-\n",
	} {
		if !strings.Contains(inspect, want) {
			t.Fatalf("codex-alpha inspect missing %q;\nfull:\n%s", want, inspect)
		}
	}
	if strings.Contains(inspect, "ARG=codex-alpha-secret") || strings.Contains(inspect, "diff --git a/a.go b/a.go") {
		t.Fatalf("codex-alpha must not leak bearer secret or prompt diff into argv:\n%s", inspect)
	}
	if strings.Contains(inspect, "ARG=-s\nARG=read-only\n") {
		t.Fatalf("codex-alpha must omit -s read-only when --dangerously-bypass-approvals-and-sandbox is set:\n%s", inspect)
	}
}

func TestCodexHarness_HoistsNoDaemonBeforeExec(t *testing.T) {
	h, ok := LookupHarness(config.AutoReviewRunnerCodex)
	if !ok {
		t.Fatal("missing codex harness")
	}
	cmd, err := h.BuildCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerCodex,
		Model:  "gpt-6.3-astra",
		Args:   []string{"--dangerously-bypass-approvals-and-sandbox", "--no-daemon", "-c", `model_reasoning_effort="medium"`},
	}, ReviewRequest{}, "prompt-body", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	noDaemonIdx, execIdx := -1, -1
	for i, a := range cmd.Args {
		if a == "--no-daemon" {
			noDaemonIdx = i
		}
		if a == "exec" {
			execIdx = i
		}
	}
	if noDaemonIdx < 0 || execIdx < 0 || noDaemonIdx >= execIdx {
		t.Fatalf("expected --no-daemon before exec, got args=%v", cmd.Args)
	}
}

func TestParseRunnerOutput_CodexJSONL_ErrorAndMultiTurn(t *testing.T) {
	failJSONL := strings.Join([]string{
		`{"type":"thread.started","thread_id":"t1"}`,
		`{"type":"turn.failed","error":{"message":"model gpt-6.3-astra rate limited"}}`,
	}, "\n")
	if _, err := ParseRunnerOutput([]byte(failJSONL)); err == nil || !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("expected rate limited error from turn.failed, got: %v", err)
	}

	multiTurn := strings.Join([]string{
		`{"type":"turn.completed","usage":{"input_tokens":500,"output_tokens":40}}`,
		"{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"```json\\n{\\\"summary\\\":\\\"Two turns ok\\\",\\\"findings\\\":[]}\\n```\"}}",
		`{"type":"turn.completed","usage":{"input_tokens":700,"output_tokens":60}}`,
	}, "\n")
	out, err := ParseRunnerOutput([]byte(multiTurn))
	if err != nil {
		t.Fatalf("ParseRunnerOutput multi-turn codex: %v", err)
	}
	if out.Summary != "Two turns ok" || out.InputTokens != 1200 || out.OutputTokens != 100 {
		t.Fatalf("unexpected multi-turn codex output: %+v", out)
	}
}

func TestGeminiAndOpenCodeHarnesses_BuildIsolatedConfigs(t *testing.T) {
	gHarness, ok := LookupHarness(config.AutoReviewRunnerGemini)
	if !ok {
		t.Fatal("missing gemini harness")
	}
	gCmd, err := gHarness.BuildCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerGemini,
		Model:  "gemini-2.5-pro",
	}, ReviewRequest{}, "check diff", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("gemini BuildCommand: %v", err)
	}
	defer os.RemoveAll(gCmd.CleanupDir)
	settingsRaw, err := os.ReadFile(filepath.Join(gCmd.CleanupDir, ".gemini", "settings.json"))
	if err != nil {
		t.Fatalf("read gemini settings.json: %v", err)
	}
	if !strings.Contains(string(settingsRaw), `"httpUrl":"http://127.0.0.1:7337/mcp?profile=review"`) ||
		!strings.Contains(string(settingsRaw), `"autoAllowInHeadless":true`) {
		t.Fatalf("unexpected gemini settings.json: %s", settingsRaw)
	}

	// Verify Gemini OAuth selection is preserved when real ~/.gemini/oauth_creds.json exists.
	fakeRealHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fakeRealHome, ".gemini"), 0o700); err != nil {
		t.Fatalf("mkdir fakeRealHome/.gemini: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fakeRealHome, ".gemini", "oauth_creds.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write oauth_creds.json: %v", err)
	}
	gOAuthCmd, err := gHarness.BuildCommand(&CLIRunner{
		Runner:   config.AutoReviewRunnerGemini,
		RealHome: fakeRealHome,
	}, ReviewRequest{}, "check diff", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("gemini oauth BuildCommand: %v", err)
	}
	defer os.RemoveAll(gOAuthCmd.CleanupDir)
	oauthSettings, err := os.ReadFile(filepath.Join(gOAuthCmd.CleanupDir, ".gemini", "settings.json"))
	if err != nil {
		t.Fatalf("read gemini oauth settings.json: %v", err)
	}
	if !strings.Contains(string(oauthSettings), `"selectedType":"oauth-personal"`) {
		t.Fatalf("expected oauth-personal auth selection in gemini settings.json: %s", oauthSettings)
	}

	ocHarness, ok := LookupHarness(config.AutoReviewRunnerOpenCode)
	if !ok {
		t.Fatal("missing opencode harness")
	}
	ocCmd, err := ocHarness.BuildCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerOpenCode,
		Model:  "openai/gpt-6.3-astra",
	}, ReviewRequest{}, "check diff", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("opencode BuildCommand: %v", err)
	}
	defer os.RemoveAll(ocCmd.CleanupDir)
	cfgPath := ocCmd.ExtraEnv["OPENCODE_CONFIG"]
	ocRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read opencode.json: %v", err)
	}
	if !strings.Contains(string(ocRaw), `"url":"http://127.0.0.1:7337/mcp?profile=review"`) ||
		!strings.Contains(string(ocRaw), `"edit":"deny"`) ||
		!strings.Contains(string(ocRaw), `"bash":"deny"`) {
		t.Fatalf("unexpected opencode.json: %s", ocRaw)
	}

	// Verify OpenCode JSONL (`part.text` + `step_finish` `part.tokens` incl. cache) parses end-to-end.
	ocJSONL := strings.Join([]string{
		`{"type":"step_start","part":{"type":"step-start"}}`,
		`{"type":"text","part":{"type":"text","text":"{\"summary\":\"OpenCode clean.\",\"findings\":[]}"}}`,
		`{"type":"step_finish","part":{"type":"step-finish","tokens":{"input":910,"output":42,"cache":{"read":300,"write":50}}}}`,
	}, "\n")
	ocOut, err := ParseRunnerOutput([]byte(ocJSONL))
	if err != nil {
		t.Fatalf("ParseRunnerOutput opencode JSONL: %v", err)
	}
	if ocOut.Summary != "OpenCode clean." || ocOut.InputTokens != 1260 || ocOut.OutputTokens != 42 {
		t.Fatalf("unexpected opencode parsed output: %+v", ocOut)
	}

	// Terminal OpenCode error after earlier text must fail closed (not return stale text).
	ocErrJSONL := strings.Join([]string{
		`{"type":"text","part":{"type":"text","text":"{\"summary\":\"partial\",\"findings\":[]}"}}`,
		`{"type":"error","error":{"data":{"message":"provider stream aborted"}}}`,
	}, "\n")
	if _, err := ParseRunnerOutput([]byte(ocErrJSONL)); err == nil || !strings.Contains(err.Error(), "provider stream aborted") {
		t.Fatalf("expected terminal OpenCode error to fail closed, got: %v", err)
	}

	// Verify codex prefix-arg sandbox override suppresses default -s read-only.
	cxHarness, _ := LookupHarness(config.AutoReviewRunnerCodex)
	cxCmd, err := cxHarness.BuildCommand(&CLIRunner{
		Runner:     config.AutoReviewRunnerCodex,
		PrefixArgs: []string{"--dangerously-bypass-approvals-and-sandbox", "--no-daemon"},
	}, ReviewRequest{}, "check", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("codex prefix sandbox BuildCommand: %v", err)
	}
	for i := 0; i < len(cxCmd.Args)-1; i++ {
		if cxCmd.Args[i] == "-s" && cxCmd.Args[i+1] == "read-only" {
			t.Fatalf("expected prefix sandbox override to suppress -s read-only, got args=%v", cxCmd.Args)
		}
	}

	// Verify transient Codex retry error followed by turn.completed succeeds.
	recoveredJSONL := strings.Join([]string{
		`{"type":"error","message":"Reconnecting... 1/5"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"{\"summary\":\"Recovered ok.\",\"findings\":[]}"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":400,"output_tokens":30}}`,
	}, "\n")
	recOut, err := ParseRunnerOutput([]byte(recoveredJSONL))
	if err != nil {
		t.Fatalf("expected recovered transient error to succeed, got: %v", err)
	}
	if recOut.Summary != "Recovered ok." || recOut.InputTokens != 400 {
		t.Fatalf("unexpected recovered output: %+v", recOut)
	}

	// Verify npx -p @openai/codex@alpha codex prefix still keeps --ignore-user-config.
	npxCmd, err := cxHarness.BuildCommand(&CLIRunner{
		Runner:     config.AutoReviewRunnerCodex,
		Bin:        "/opt/nvm/bin/npx",
		PrefixArgs: []string{"--yes", "-p", "@openai/codex@alpha", "codex", "--no-daemon"},
	}, ReviewRequest{}, "check", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("npx -p BuildCommand: %v", err)
	}
	if !sliceContainsExact(npxCmd.Args, "--ignore-user-config") {
		t.Fatalf("expected --ignore-user-config to be preserved when npx uses -p <pkg>, got args=%v", npxCmd.Args)
	}
	if len(npxCmd.Args) < 2 || npxCmd.Args[len(npxCmd.Args)-2] != "--" || npxCmd.Args[len(npxCmd.Args)-1] != "-" {
		t.Fatalf("expected '-- -' stdin marker at end of args, got args=%v", npxCmd.Args)
	}
	if string(npxCmd.StdinData) != "check" {
		t.Fatalf("expected StdinData=%q, got %q", "check", string(npxCmd.StdinData))
	}
	// If runner_args already includes "--", do not emit a duplicate "--".
	dupCmd, err := cxHarness.BuildCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerCodex,
		Args:   []string{"--"},
	}, ReviewRequest{}, "check", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("codex dup -- BuildCommand: %v", err)
	}
	dashCount := 0
	for _, a := range dupCmd.Args {
		if a == "--" {
			dashCount++
		}
	}
	if dashCount != 1 {
		t.Fatalf("expected exactly one '--' separator, got %d in args=%v", dashCount, dupCmd.Args)
	}
}

func TestFallbackReviewRetrieval(t *testing.T) {
	for _, hint := range []string{"head_sha as ref", "path_glob", "max_per_parent", "end_line plus one", "in parallel", "batch_query"} {
		if !strings.Contains(DefaultCodeReviewSkillMD, hint) {
			t.Errorf("missing fallback review guidance %q", hint)
		}
	}
}

func TestCodexHarness_EffortWiringAndOverrides(t *testing.T) {
	h, ok := LookupHarness(config.AutoReviewRunnerCodex)
	if !ok {
		t.Fatal("missing codex harness")
	}

	// 1. Effort: "medium" -> -c model_reasoning_effort="medium" before execExtra.
	cmdMed, err := h.BuildCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerCodex,
		Effort: "medium",
		Args:   []string{"--color", "never"},
	}, ReviewRequest{}, "prompt", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("BuildCommand medium: %v", err)
	}
	effortIdx, colorIdx := -1, -1
	for i := 0; i < len(cmdMed.Args); i++ {
		if cmdMed.Args[i] == "-c" && i+1 < len(cmdMed.Args) && cmdMed.Args[i+1] == `model_reasoning_effort="medium"` {
			effortIdx = i
		}
		if cmdMed.Args[i] == "--color" {
			colorIdx = i
		}
	}
	if effortIdx < 0 {
		t.Fatalf("expected -c model_reasoning_effort=\"medium\", got args=%v", cmdMed.Args)
	}
	if colorIdx < 0 || effortIdx >= colorIdx {
		t.Fatalf("expected model_reasoning_effort before execExtra (--color), got effortIdx=%d colorIdx=%d args=%v", effortIdx, colorIdx, cmdMed.Args)
	}

	// 2. Effort: "max" -> normalized to "xhigh".
	cmdMax, err := h.BuildCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerCodex,
		Effort: " MAX ",
	}, ReviewRequest{}, "prompt", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("BuildCommand max: %v", err)
	}
	foundXHigh := false
	for i := 0; i < len(cmdMax.Args)-1; i++ {
		if cmdMax.Args[i] == "-c" && cmdMax.Args[i+1] == `model_reasoning_effort="xhigh"` {
			foundXHigh = true
		}
	}
	if !foundXHigh {
		t.Fatalf("expected Effort=max normalized to model_reasoning_effort=\"xhigh\", got args=%v", cmdMax.Args)
	}

	// 3. Explicit overrides via -c, --config=, --config, or PrefixArgs must not be duplicated.
	overrideCases := []struct {
		name       string
		prefixArgs []string
		args       []string
	}{
		{name: "args_-c", args: []string{"-c", `model_reasoning_effort="low"`}},
		{name: "args_--config=", args: []string{`--config=model_reasoning_effort="low"`}},
		{name: "args_--config", args: []string{"--config", `model_reasoning_effort="low"`}},
		{name: "prefix_-c", prefixArgs: []string{"-c", `model_reasoning_effort="low"`}},
	}
	for _, tc := range overrideCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := h.BuildCommand(&CLIRunner{
				Runner:     config.AutoReviewRunnerCodex,
				Effort:     "high",
				PrefixArgs: tc.prefixArgs,
				Args:       tc.args,
			}, ReviewRequest{}, "prompt", "http://127.0.0.1:7337/mcp")
			if err != nil {
				t.Fatalf("BuildCommand %s: %v", tc.name, err)
			}
			count := 0
			for _, a := range cmd.Args {
				if strings.Contains(a, "model_reasoning_effort") {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("expected exactly 1 model_reasoning_effort entry, got %d in args=%v", count, cmd.Args)
			}
		})
	}
}

func TestCodexHarness_StdinPromptDelivery(t *testing.T) {
	promptText := "review this large diff\n<untrusted_pr_content>diff --git a/x.go b/x.go</untrusted_pr_content>"
	for _, runnerKind := range []string{config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha} {
		h, ok := LookupHarness(runnerKind)
		if !ok {
			t.Fatalf("missing harness %s", runnerKind)
		}
		cmd, err := h.BuildCommand(&CLIRunner{
			Runner: runnerKind,
		}, ReviewRequest{}, promptText, "http://127.0.0.1:7337/mcp")
		if err != nil {
			t.Fatalf("%s BuildCommand: %v", runnerKind, err)
		}
		if string(cmd.StdinData) != promptText {
			t.Fatalf("%s expected StdinData=%q, got %q", runnerKind, promptText, string(cmd.StdinData))
		}
		if len(cmd.Args) < 2 || cmd.Args[len(cmd.Args)-2] != "--" || cmd.Args[len(cmd.Args)-1] != "-" {
			t.Fatalf("%s expected argv to end with [-- -], got args=%v", runnerKind, cmd.Args)
		}
		for _, a := range cmd.Args {
			if strings.Contains(a, "review this large diff") {
				t.Fatalf("%s prompt leaked into argv: %v", runnerKind, cmd.Args)
			}
		}
	}

	// Preserve single "--" when execExtra already includes "--".
	h, _ := LookupHarness(config.AutoReviewRunnerCodex)
	cmdDash, err := h.BuildCommand(&CLIRunner{
		Runner: config.AutoReviewRunnerCodex,
		Args:   []string{"--"},
	}, ReviewRequest{}, promptText, "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("BuildCommand with --: %v", err)
	}
	dashCount := 0
	for _, a := range cmdDash.Args {
		if a == "--" {
			dashCount++
		}
	}
	if dashCount != 1 || cmdDash.Args[len(cmdDash.Args)-1] != "-" {
		t.Fatalf("expected single '--' followed by '-', got args=%v", cmdDash.Args)
	}
	if string(cmdDash.StdinData) != promptText {
		t.Fatalf("expected StdinData=%q, got %q", promptText, string(cmdDash.StdinData))
	}
}

func TestCodexHarness_MCPAuthHeaderForwarding(t *testing.T) {
	h, ok := LookupHarness(config.AutoReviewRunnerCodex)
	if !ok {
		t.Fatal("missing codex harness")
	}

	// 1. Bearer token -> bearer_token_env_var + ExtraEnv, never in argv.
	cmdBearer, err := h.BuildCommand(&CLIRunner{
		Runner:        config.AutoReviewRunnerCodex,
		MCPAuthHeader: "Bearer secret-tok",
	}, ReviewRequest{}, "prompt", "http://127.0.0.1:7337/mcp?profile=review")
	if err != nil {
		t.Fatalf("BuildCommand bearer: %v", err)
	}
	if got := cmdBearer.ExtraEnv["TREEDB_MCP_BEARER_TOKEN"]; got != "secret-tok" {
		t.Fatalf("expected ExtraEnv[TREEDB_MCP_BEARER_TOKEN]=secret-tok, got %q (env=%v)", got, cmdBearer.ExtraEnv)
	}
	foundBearerCfg := false
	for i := 0; i < len(cmdBearer.Args); i++ {
		if strings.Contains(cmdBearer.Args[i], "secret-tok") {
			t.Fatalf("raw bearer secret leaked into argv: %v", cmdBearer.Args)
		}
		if cmdBearer.Args[i] == "-c" && i+1 < len(cmdBearer.Args) &&
			cmdBearer.Args[i+1] == `mcp_servers.treedb.bearer_token_env_var="TREEDB_MCP_BEARER_TOKEN"` {
			foundBearerCfg = true
		}
	}
	if !foundBearerCfg {
		t.Fatalf("missing bearer_token_env_var config in args=%v", cmdBearer.Args)
	}

	// 2. Case-insensitive bearer prefix.
	cmdLower, err := h.BuildCommand(&CLIRunner{
		Runner:        config.AutoReviewRunnerCodex,
		MCPAuthHeader: "bearer   tok-lower",
	}, ReviewRequest{}, "prompt", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("BuildCommand lower bearer: %v", err)
	}
	if got := cmdLower.ExtraEnv["TREEDB_MCP_BEARER_TOKEN"]; got != "tok-lower" {
		t.Fatalf("expected ExtraEnv[TREEDB_MCP_BEARER_TOKEN]=tok-lower, got %q", got)
	}

	// 3. Non-Bearer auth header -> env_http_headers.Authorization + ExtraEnv, never in argv.
	cmdBasic, err := h.BuildCommand(&CLIRunner{
		Runner:        config.AutoReviewRunnerCodex,
		MCPAuthHeader: "Basic dXNlcjpwYXNz",
	}, ReviewRequest{}, "prompt", "http://127.0.0.1:7337/mcp")
	if err != nil {
		t.Fatalf("BuildCommand basic: %v", err)
	}
	if got := cmdBasic.ExtraEnv["TREEDB_MCP_AUTH_HEADER"]; got != "Basic dXNlcjpwYXNz" {
		t.Fatalf("expected ExtraEnv[TREEDB_MCP_AUTH_HEADER]=Basic dXNlcjpwYXNz, got %q", got)
	}
	foundHeaderCfg := false
	for i := 0; i < len(cmdBasic.Args); i++ {
		if strings.Contains(cmdBasic.Args[i], "dXNlcjpwYXNz") {
			t.Fatalf("raw auth header leaked into argv: %v", cmdBasic.Args)
		}
		if cmdBasic.Args[i] == "-c" && i+1 < len(cmdBasic.Args) &&
			cmdBasic.Args[i+1] == `mcp_servers.treedb.env_http_headers.Authorization="TREEDB_MCP_AUTH_HEADER"` {
			foundHeaderCfg = true
		}
	}
	if !foundHeaderCfg {
		t.Fatalf("missing env_http_headers.Authorization config in args=%v", cmdBasic.Args)
	}

	// 4. Empty mcpURL -> do not inject auth args or env.
	cmdNoMCP, err := h.BuildCommand(&CLIRunner{
		Runner:        config.AutoReviewRunnerCodex,
		MCPAuthHeader: "Bearer secret-tok",
	}, ReviewRequest{}, "prompt", "")
	if err != nil {
		t.Fatalf("BuildCommand no mcp: %v", err)
	}
	if len(cmdNoMCP.ExtraEnv) != 0 {
		t.Fatalf("expected empty ExtraEnv when mcpURL is empty, got %v", cmdNoMCP.ExtraEnv)
	}
}

func TestParseRunnerOutput_CodexTelemetry(t *testing.T) {
	codexJSONL := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th_123"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"it_1","type":"mcp_tool_call","server":"treedb","tool":"review_context"}}`,
		`{"type":"item.completed","item":{"id":"it_2","type":"agent_message","text":"{\"summary\":\"Codex clean.\",\"findings\":[]}"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1200,"cached_input_tokens":400,"output_tokens":85}}`,
	}, "\n")
	out, err := ParseRunnerOutput([]byte(codexJSONL))
	if err != nil {
		t.Fatalf("ParseRunnerOutput codex: %v", err)
	}
	if out.InputTokens != 1200 {
		t.Fatalf("InputTokens = %d, want 1200 (must not double-count cached_input_tokens)", out.InputTokens)
	}
	if out.CacheReadTokens != 400 {
		t.Fatalf("CacheReadTokens = %d, want 400", out.CacheReadTokens)
	}
	if out.OutputTokens != 85 {
		t.Fatalf("OutputTokens = %d, want 85", out.OutputTokens)
	}
	if out.Turns != 1 {
		t.Fatalf("Turns = %d, want 1", out.Turns)
	}
	if out.ToolCalls != 1 {
		t.Fatalf("ToolCalls = %d, want 1", out.ToolCalls)
	}
	if gotThread := extractCodexThreadID([]byte(codexJSONL)); gotThread != "th_123" {
		t.Fatalf("extractCodexThreadID = %q, want %q", gotThread, "th_123")
	}
	if gotEmpty := extractCodexThreadID([]byte(`{"type":"turn.started"}`)); gotEmpty != "" {
		t.Fatalf("extractCodexThreadID without thread.started = %q, want empty", gotEmpty)
	}

	// Verify multi-turn Codex JSONL accumulates CacheReadTokens, Turns, and ToolCalls.
	multiTurnCodex := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th_multi"}`,
		`{"type":"item.completed","item":{"id":"it_1","type":"mcp_tool_call","server":"treedb","tool":"review_context"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":500,"cached_input_tokens":150,"output_tokens":30}}`,
		`{"type":"item.completed","item":{"id":"it_2","type":"mcp_tool_call","server":"treedb","tool":"get_file_context"}}`,
		`{"type":"item.completed","item":{"id":"it_3","type":"agent_message","text":"{\"summary\":\"Multi ok\",\"findings\":[]}"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":700,"cached_input_tokens":250,"output_tokens":55}}`,
	}, "\n")
	mOut, err := ParseRunnerOutput([]byte(multiTurnCodex))
	if err != nil {
		t.Fatalf("ParseRunnerOutput multi-turn codex: %v", err)
	}
	if mOut.InputTokens != 1200 || mOut.CacheReadTokens != 400 || mOut.OutputTokens != 85 || mOut.Turns != 2 || mOut.ToolCalls != 2 {
		t.Fatalf("unexpected multi-turn codex telemetry: %+v", mOut)
	}

	// Verify Claude result envelope retains input_tokens addition AND populates CacheReadTokens.
	claudeNDJSON := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"result","subtype":"success","result":"{\"summary\":\"Claude ok\",\"findings\":[]}","usage":{"input_tokens":500,"cache_read_input_tokens":200,"cache_creation_input_tokens":50,"output_tokens":75},"duration_ms":300}`,
	}, "\n")
	cOut, err := ParseRunnerOutput([]byte(claudeNDJSON))
	if err != nil {
		t.Fatalf("ParseRunnerOutput claude: %v", err)
	}
	if cOut.InputTokens != 750 || cOut.CacheReadTokens != 200 || cOut.OutputTokens != 75 {
		t.Fatalf("unexpected claude telemetry: in=%d cacheRead=%d out=%d", cOut.InputTokens, cOut.CacheReadTokens, cOut.OutputTokens)
	}

	// Verify single-JSON envelope populates CacheReadTokens too.
	singleEnv := []byte(`{"type":"result","result":"{\"summary\":\"Single ok\",\"findings\":[]}","usage":{"input_tokens":1000,"cached_input_tokens":250,"output_tokens":40}}`)
	sOut, err := ParseRunnerOutput(singleEnv)
	if err != nil {
		t.Fatalf("ParseRunnerOutput single envelope: %v", err)
	}
	if sOut.InputTokens != 1000 || sOut.CacheReadTokens != 250 || sOut.OutputTokens != 40 {
		t.Fatalf("unexpected single envelope telemetry: in=%d cacheRead=%d out=%d", sOut.InputTokens, sOut.CacheReadTokens, sOut.OutputTokens)
	}
}

func TestCLIRunner_CodexNonZeroExitStdoutErrorExtraction(t *testing.T) {
	// 1. Non-zero exit with empty stderr and stdout turn.failed quota error -> IsProviderQuotaExhaustedError == true.
	for _, runnerKind := range []string{config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha} {
		t.Run(runnerKind+"_turn_failed_quota", func(t *testing.T) {
			script := filepath.Join(t.TempDir(), "fake-codex-quota.sh")
			body := `#!/bin/sh
printf '%s\n' '{"type":"thread.started","thread_id":"th_q1"}'
printf '%s\n' '{"type":"turn.failed","error":{"message":"You hit your usage limit"}}'
exit 1
`
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatalf("write script: %v", err)
			}
			r := &CLIRunner{
				Runner:  runnerKind,
				Bin:     script,
				Timeout: 10 * time.Second,
			}
			_, err := r.Review(context.Background(), ReviewRequest{
				Repo:     "tree-db/treedb-repo-mcp",
				PRNumber: 1118,
				BaseSHA:  strings.Repeat("a", 40),
				HeadSHA:  strings.Repeat("b", 40),
			})
			if err == nil {
				t.Fatalf("expected error on non-zero exit")
			}
			if !strings.Contains(err.Error(), "You hit your usage limit") {
				t.Fatalf("expected stdout turn.failed message in error, got: %v", err)
			}
			if !IsProviderQuotaExhaustedError(err) {
				t.Fatalf("expected IsProviderQuotaExhaustedError(err)==true, got false for: %v", err)
			}
		})
	}

	// 2. Transient reconnect error cleared by subsequent turn.completed -> falls back to stderr on crash.
	t.Run("transient_error_cleared_by_turn_completed", func(t *testing.T) {
		script := filepath.Join(t.TempDir(), "fake-codex-crash.sh")
		body := `#!/bin/sh
printf '%s\n' '{"type":"error","message":"Reconnecting... 1/5"}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":10}}'
echo "fatal runtime crash on stderr" >&2
exit 2
`
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		r := &CLIRunner{
			Runner:  config.AutoReviewRunnerCodex,
			Bin:     script,
			Timeout: 10 * time.Second,
		}
		_, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/treedb-repo-mcp",
			PRNumber: 1118,
			BaseSHA:  strings.Repeat("a", 40),
			HeadSHA:  strings.Repeat("b", 40),
		})
		if err == nil {
			t.Fatalf("expected error on non-zero exit")
		}
		if !strings.Contains(err.Error(), "fatal runtime crash on stderr") {
			t.Fatalf("expected stderr crash message after cleared transient error, got: %v", err)
		}
		if strings.Contains(err.Error(), "Reconnecting") {
			t.Fatalf("stale transient reconnect error should have been cleared by turn.completed: %v", err)
		}
	})

	// 3. turn.failed takes precedence over error even when error follows or precedes it.
	t.Run("turn_failed_precedence_over_error", func(t *testing.T) {
		script := filepath.Join(t.TempDir(), "fake-codex-prec.sh")
		body := `#!/bin/sh
printf '%s\n' '{"type":"turn.failed","error":{"message":"You hit your usage limit"}}'
printf '%s\n' '{"type":"error","message":"secondary stream notice"}'
exit 1
`
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatalf("write script: %v", err)
		}
		r := &CLIRunner{
			Runner:  config.AutoReviewRunnerCodex,
			Bin:     script,
			Timeout: 10 * time.Second,
		}
		_, err := r.Review(context.Background(), ReviewRequest{
			Repo:     "tree-db/treedb-repo-mcp",
			PRNumber: 1118,
			BaseSHA:  strings.Repeat("a", 40),
			HeadSHA:  strings.Repeat("b", 40),
		})
		if err == nil {
			t.Fatalf("expected error on non-zero exit")
		}
		if !IsProviderQuotaExhaustedError(err) || !strings.Contains(err.Error(), "You hit your usage limit") {
			t.Fatalf("expected turn.failed to take precedence over error, got: %v", err)
		}
	})
}

func TestParseRunnerOutput_ContentFilterRefusalAndNoFalsePositives(t *testing.T) {
	t.Parallel()

	refusalCases := []struct {
		name         string
		raw          string
		wantContains string
	}{
		{
			name:         "openai_error_code_content_filter",
			raw:          `{"error":{"code":"content_filter","type":"invalid_request_error","message":"Request blocked"}}`,
			wantContains: "[content_filter] Request blocked",
		},
		{
			name:         "openai_error_code_cybersecurity_only",
			raw:          `{"error":{"code":"cybersecurity_policy_violation"}}`,
			wantContains: "cybersecurity_policy_violation",
		},
		{
			name:         "openai_choices_finish_reason_content_filter",
			raw:          `{"choices":[{"finish_reason":"content_filter","message":{"content":""}}]}`,
			wantContains: "content_filter",
		},
		{
			name:         "openai_choices_message_refusal",
			raw:          `{"choices":[{"finish_reason":"stop","message":{"refusal":"Cannot review this diff due to safety policy."}}]}`,
			wantContains: "Cannot review this diff due to safety policy.",
		},
		{
			name:         "codex_turn_failed_cybersecurity",
			raw:          `{"type":"thread.started","thread_id":"th_cf1"}` + "\n" + `{"type":"turn.failed","error":{"message":"Your prompt was flagged for possible cybersecurity risk."}}`,
			wantContains: "cybersecurity risk",
		},
		{
			name:         "result_envelope_is_error_flagged_as_potentially",
			raw:          `{"type":"result","is_error":true,"result":"Your request was flagged as potentially violating policy."}`,
			wantContains: "flagged as potentially",
		},
	}
	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRunnerOutput([]byte(tc.raw))
			if !errors.Is(err, ErrContentFilterRefusal) {
				t.Fatalf("expected ErrContentFilterRefusal, got: %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantContains) {
				t.Fatalf("expected error to contain %q, got: %v", tc.wantContains, err)
			}
			if IsRetryableInfraError(err) {
				t.Fatalf("expected refusal error NOT to be retryable: %v", err)
			}
		})
	}

	// Normal PR review JSON discussing security and content filter must succeed.
	validReview := `{"summary":"Security review complete; content_filter helper looks safe.","findings":[{"path":"security.go","line":12,"severity":"low","title":"Note on content filter","body":"Consider logging content_filter metrics."}]}`
	out, err := ParseRunnerOutput([]byte(validReview))
	if err != nil {
		t.Fatalf("expected valid review mentioning security/content filter to succeed, got: %v", err)
	}
	if len(out.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(out.Findings))
	}
}

func TestCLIRunner_CodexContentFilterRefusal(t *testing.T) {
	script := filepath.Join(t.TempDir(), "fake-codex-refusal.sh")
	body := `#!/bin/sh
printf '%s\n' '{"type":"thread.started","thread_id":"th_cf2"}'
printf '%s\n' '{"type":"turn.failed","error":{"code":"content_filter","message":"This content was flagged for possible cybersecurity risk."}}'
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	r := &CLIRunner{
		Runner:  config.AutoReviewRunnerCodex,
		Bin:     script,
		Timeout: 10 * time.Second,
	}
	_, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/treedb-repo-mcp",
		PRNumber: 1105,
		BaseSHA:  strings.Repeat("a", 40),
		HeadSHA:  strings.Repeat("b", 40),
	})
	if err == nil {
		t.Fatalf("expected error on non-zero exit")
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
}

func TestMCPAuthHeaderForURL_BindsOriginAndPath(t *testing.T) {
	r := &CLIRunner{
		MCPBaseURL:    "http://127.0.0.1:7337/mcp",
		MCPAuthHeader: "Bearer secret-tok",
	}
	for _, allowed := range []string{
		"http://127.0.0.1:7337/mcp",
		"http://127.0.0.1:7337/mcp/",
		"http://127.0.0.1:7337/mcp?profile=review",
		"http://127.0.0.1:7337/mcp?profile=default",
	} {
		if got := r.mcpAuthHeaderForURL(allowed); got != "Bearer secret-tok" {
			t.Fatalf("expected auth forwarded for %q, got %q", allowed, got)
		}
	}
	for _, blocked := range []string{
		"https://127.0.0.1:7337/mcp",
		"http://127.0.0.1:9999/mcp",
		"http://attacker.example:7337/mcp",
		"http://127.0.0.1:7337/other",
		"http://127.0.0.1:7337/mcp?extra=1",
		"",
	} {
		if got := r.mcpAuthHeaderForURL(blocked); got != "" {
			t.Fatalf("expected auth withheld for %q, got %q", blocked, got)
		}
	}
	// Default port normalization.
	rHTTPS := &CLIRunner{
		MCPBaseURL:    "https://mcp.example.com/mcp",
		MCPAuthHeader: "Bearer tls-tok",
	}
	if got := rHTTPS.mcpAuthHeaderForURL("https://mcp.example.com:443/mcp?profile=review"); got != "Bearer tls-tok" {
		t.Fatalf("expected default https port match, got %q", got)
	}
}

func TestCodexNonZeroExit_PreservesBoundedStderrAfterStdoutError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh script")
	}
	dir := t.TempDir()
	fakeCodex := filepath.Join(dir, "fake-codex")
	script := `#!/bin/sh
echo '{"type":"error","message":"reconnecting to stream"}'
echo 'fatal: insufficient_quota exceeded' >&2
exit 1
`
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &CLIRunner{
		Runner:   config.AutoReviewRunnerCodex,
		Bin:      fakeCodex,
		RealHome: dir,
		Timeout:  5 * time.Second,
	}
	_, err := r.Review(context.Background(), ReviewRequest{
		Repo:     "tree-db/demo",
		PRNumber: 1125,
		BaseSHA:  strings.Repeat("a", 40),
		HeadSHA:  strings.Repeat("b", 40),
	})
	if err == nil {
		t.Fatal("expected non-zero exit error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "reconnecting to stream") || !strings.Contains(msg, "insufficient_quota exceeded") {
		t.Fatalf("expected both stdout error and stderr diagnostic preserved, got: %s", msg)
	}
}
