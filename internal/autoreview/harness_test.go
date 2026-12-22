package autoreview

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
{
  echo "PATH=$PATH"
  echo "OPENAI_API_KEY=${OPENAI_API_KEY:-<unset>}"
  echo "GITHUB_TOKEN=${GITHUB_TOKEN:-<unset>}"
  echo "ANTHROPIC_API_KEY=${ANTHROPIC_API_KEY:-<unset>}"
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

	r := &CLIRunner{
		Runner:     config.AutoReviewRunnerCodexAlpha,
		Bin:        fakeNpx,
		Model:      "gpt-6.3-astra",
		Args:       []string{"--dangerously-bypass-approvals-and-sandbox", "-c", `model_reasoning_effort="medium"`},
		MCPBaseURL: "http://127.0.0.1:7337/mcp",
		MCPProfile: "review",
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
	if out.InputTokens != 1200 || out.OutputTokens != 85 {
		t.Fatalf("expected tokens (1200, 85), got (%d, %d)", out.InputTokens, out.OutputTokens)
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
		"ARG=--yes\nARG=@openai/codex@alpha\nARG=--no-daemon\nARG=exec\n",
		"ARG=--dangerously-bypass-approvals-and-sandbox\n",
		"ARG=--model\nARG=gpt-6.3-astra\n",
		`ARG=-c` + "\n" + `ARG=model_reasoning_effort="medium"` + "\n",
		`ARG=mcp_servers.treedb.url="http://127.0.0.1:7337/mcp?profile=review"` + "\n",
	} {
		if !strings.Contains(inspect, want) {
			t.Fatalf("codex-alpha inspect missing %q;\nfull:\n%s", want, inspect)
		}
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
	if len(npxCmd.Args) < 2 || npxCmd.Args[len(npxCmd.Args)-2] != "--" || npxCmd.Args[len(npxCmd.Args)-1] != "check" {
		t.Fatalf("expected '--' separator before positional prompt, got args=%v", npxCmd.Args)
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
