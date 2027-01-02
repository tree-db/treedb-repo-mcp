package autoreview

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

type harnessCommand struct {
	Bin        string
	Args       []string
	StdinData  []byte
	ExtraEnv   map[string]string
	CleanupDir string
}

// Harness adapts a CLI coding/review agent (agy, claude, codex, codex-alpha,
// gemini, opencode, pi, or custom command) to CLIRunner with isolated MCP
// wiring and a scoped environment allowlist.
type Harness interface {
	Name() string
	AllowedEnvKeys() []string
	BuildCommand(r *CLIRunner, req ReviewRequest, prompt, mcpURL string) (harnessCommand, error)
}

var builtinHarnesses = map[string]Harness{
	config.AutoReviewRunnerAgy:        agyHarness{},
	config.AutoReviewRunnerClaude:     claudeHarness{},
	config.AutoReviewRunnerCodex:      codexHarness{name: config.AutoReviewRunnerCodex, defaultBin: "codex"},
	config.AutoReviewRunnerCodexAlpha: codexHarness{name: config.AutoReviewRunnerCodexAlpha, defaultBin: "npx", defaultPrefix: []string{"--yes", "@openai/codex@alpha", "--no-daemon"}},
	config.AutoReviewRunnerGemini:     geminiHarness{},
	config.AutoReviewRunnerOpenCode:   opencodeHarness{},
	config.AutoReviewRunnerPi:         piHarness{},
	config.AutoReviewRunnerCommand:    commandHarness{},
}

// LookupHarness resolves a registered auto-review CLI harness by canonical name.
func LookupHarness(kind string) (Harness, bool) {
	h, ok := builtinHarnesses[strings.ToLower(strings.TrimSpace(kind))]
	return h, ok
}

// SupportedHarnesses returns the sorted list of built-in CLI harness names.
func SupportedHarnesses() []string {
	out := make([]string, 0, len(builtinHarnesses))
	for name := range builtinHarnesses {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

type agyHarness struct{}

func (agyHarness) Name() string { return config.AutoReviewRunnerAgy }

func (agyHarness) AllowedEnvKeys() []string {
	return []string{
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GOOGLE_CLOUD_PROJECT",
		"GOOGLE_CLOUD_LOCATION",
		"GOOGLE_APPLICATION_CREDENTIALS",
		"GOOGLE_GENAI_USE_VERTEXAI",
	}
}

func (agyHarness) BuildCommand(r *CLIRunner, _ ReviewRequest, prompt, mcpURL string) (harnessCommand, error) {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		bin = "agy"
	}
	tempHome, err := r.prepareAgyTempHome(mcpURL)
	if err != nil {
		return harnessCommand{}, err
	}
	args := append([]string(nil), r.PrefixArgs...)
	args = append(args,
		"-p", prompt,
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--sandbox",
		"--dangerously-skip-permissions",
	)
	if m := strings.TrimSpace(r.Model); m != "" {
		args = append(args, "--model", m)
	}
	args = append(args, r.Args...)
	return harnessCommand{
		Bin:        bin,
		Args:       args,
		ExtraEnv:   map[string]string{"HOME": tempHome},
		CleanupDir: tempHome,
	}, nil
}

type claudeHarness struct{}

func (claudeHarness) Name() string { return config.AutoReviewRunnerClaude }

func (claudeHarness) AllowedEnvKeys() []string {
	return []string{
		"ANTHROPIC_API_KEY",
		"ANTHROPIC_BASE_URL",
		"ANTHROPIC_MODEL",
		"ANTHROPIC_AUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CONFIG_DIR",
	}
}

func (claudeHarness) BuildCommand(r *CLIRunner, _ ReviewRequest, prompt, mcpURL string) (harnessCommand, error) {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		bin = "claude"
	}
	tmpDir, mcpCfgPath, err := r.prepareClaudeMCPConfig(mcpURL)
	if err != nil {
		return harnessCommand{}, err
	}
	args := append([]string(nil), r.PrefixArgs...)
	args = append(args,
		"-p", prompt,
		"--output-format", "stream-json",
		"--verbose",
		"--setting-sources", "",
		"--mcp-config", mcpCfgPath,
		"--strict-mcp-config",
		"--allowedTools", "mcp__treedb__*,Read,Glob,Grep,Bash(git diff *),Bash(git show *),Bash(git log *),Bash(git status*),Bash(git grep *),Bash(git ls-files*),Bash(git blame *),Bash(git rev-parse *),Bash(git cat-file *)",
		"--disallowedTools", "Edit,Write,NotebookEdit,WebFetch,WebSearch",
	)
	if m := strings.TrimSpace(r.Model); m != "" {
		args = append(args, "--model", m)
	}
	args = append(args, r.Args...)
	return harnessCommand{
		Bin:        bin,
		Args:       args,
		CleanupDir: tmpDir,
	}, nil
}

type codexHarness struct {
	name          string
	defaultBin    string
	defaultPrefix []string
}

func (c codexHarness) Name() string { return c.name }

func (codexHarness) AllowedEnvKeys() []string {
	return []string{
		"OPENAI_API_KEY",
		"OPENAI_BASE_URL",
		"OPENAI_ORG_ID",
		"OPENAI_PROJECT",
		"CODEX_API_KEY",
		"CODEX_HOME",
		"NPM_CONFIG_CACHE",
		"NPM_CONFIG_YES",
		"NODE_OPTIONS",
		"NODE_EXTRA_CA_CERTS",
	}
}

func (c codexHarness) BuildCommand(r *CLIRunner, req ReviewRequest, prompt, mcpURL string) (harnessCommand, error) {
	opts := parseCodexCommandOptions(c, r)
	if r.MaxFollowupRounds > 0 && opts.hasEphemeral {
		return harnessCommand{}, errors.New("autoreview: codex runner_args must not include --ephemeral when max_followup_rounds > 0")
	}

	args := make([]string, 0, len(opts.preExec)+len(opts.execExtra)+16)
	args = append(args, opts.preExec...)
	if r.MaxFollowupRounds > 0 {
		args = append(args, "exec", "--json", "--skip-git-repo-check")
	} else {
		args = append(args, "exec", "--json", "--ephemeral", "--skip-git-repo-check")
	}
	if !opts.hasIgnoreUserConfig && !opts.hasProfile {
		args = append(args, "--ignore-user-config")
	}
	if !opts.hasSandboxOverride {
		args = append(args, "-s", "read-only")
	}
	var (
		extraEnv   map[string]string
		cleanupDir string
	)
	if r.MaxFollowupRounds > 0 {
		baseEnv := r.Env
		if baseEnv == nil {
			baseEnv = os.Environ()
		}
		tempCodexHome, err := r.prepareCodexTempHome(baseEnv, req.RepoDir, opts.hasProfile, opts.profiles...)
		if err != nil {
			return harnessCommand{}, err
		}
		cleanupDir = tempCodexHome
		extraEnv = map[string]string{"CODEX_HOME": tempCodexHome}
	}
	if mcpURL != "" {
		args = append(args, "-c", fmt.Sprintf("mcp_servers.treedb.url=%s", strconv.Quote(mcpURL)))
		authArgs, authEnv := codexMCPAuthArgsAndEnv(r.mcpAuthHeaderForURL(mcpURL))
		args = append(args, authArgs...)
		if len(authEnv) > 0 {
			if extraEnv == nil {
				extraEnv = authEnv
			} else {
				for k, v := range authEnv {
					extraEnv[k] = v
				}
			}
		}
	}
	if m := strings.TrimSpace(r.Model); m != "" {
		args = append(args, "--model", m)
	}
	if eff := normalizeCodexEffort(r.Effort); eff != "" &&
		!hasCodexConfigKey(opts.preExec[opts.preScanStart:], "model_reasoning_effort") &&
		!hasCodexConfigKey(opts.execExtra, "model_reasoning_effort") {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%s", strconv.Quote(eff)))
	}
	args = append(args, opts.execExtra...)
	if !sliceContainsExact(opts.execExtra, "--") {
		args = append(args, "--")
	}
	args = append(args, "-")
	return harnessCommand{
		Bin:        opts.bin,
		Args:       args,
		StdinData:  []byte(prompt),
		ExtraEnv:   extraEnv,
		CleanupDir: cleanupDir,
	}, nil
}

func normalizeCodexEffort(raw string) string {
	eff := strings.ToLower(strings.TrimSpace(raw))
	if eff == "" {
		return ""
	}
	if eff == "max" {
		return "xhigh"
	}
	return eff
}

func hasCodexConfigKey(args []string, key string) bool {
	matchesKey := func(kv string) bool {
		k, _, ok := strings.Cut(kv, "=")
		return ok && strings.TrimSpace(k) == key
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case a == "-c" || a == "--config":
			if i+1 < len(args) {
				if matchesKey(args[i+1]) {
					return true
				}
				i++
			}
		case strings.HasPrefix(a, "--config="):
			if matchesKey(strings.TrimPrefix(a, "--config=")) {
				return true
			}
		case strings.HasPrefix(a, "-c="):
			if matchesKey(strings.TrimPrefix(a, "-c=")) {
				return true
			}
		}
	}
	return false
}

func normalizeURLPort(scheme, host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if strings.EqualFold(scheme, "http") && strings.HasSuffix(h, ":80") {
		return strings.TrimSuffix(h, ":80")
	}
	if strings.EqualFold(scheme, "https") && strings.HasSuffix(h, ":443") {
		return strings.TrimSuffix(h, ":443")
	}
	return h
}

func normalizeMCPURLPath(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return "/"
	}
	return trimmed
}

func mcpQueriesMatchIgnoringProfile(baseRaw, targetRaw string) bool {
	baseQ, err := url.ParseQuery(baseRaw)
	if err != nil {
		return false
	}
	targetQ, err := url.ParseQuery(targetRaw)
	if err != nil {
		return false
	}
	baseQ.Del("profile")
	targetQ.Del("profile")
	return baseQ.Encode() == targetQ.Encode()
}

// mcpAuthHeaderForURL binds MCPAuthHeader forwarding to the runner's configured
// MCPBaseURL origin, path, and non-profile query parameters so a ReviewRequest.MCPURL
// override cannot exfiltrate credentials to a different host or endpoint.
// When MCPBaseURL is empty (e.g. direct harness unit tests), the configured
// header is forwarded as-is.
func (r *CLIRunner) mcpAuthHeaderForURL(targetMCPURL string) string {
	if r == nil {
		return ""
	}
	auth := strings.TrimSpace(r.MCPAuthHeader)
	if auth == "" {
		return ""
	}
	base := strings.TrimSpace(r.MCPBaseURL)
	if base == "" {
		return auth
	}
	target := strings.TrimSpace(targetMCPURL)
	if target == "" {
		return ""
	}
	baseU, err := url.Parse(base)
	if err != nil || baseU.Scheme == "" || baseU.Host == "" {
		return ""
	}
	targetU, err := url.Parse(target)
	if err != nil || targetU.Scheme == "" || targetU.Host == "" {
		return ""
	}
	if !strings.EqualFold(baseU.Scheme, targetU.Scheme) {
		return ""
	}
	if normalizeURLPort(baseU.Scheme, baseU.Host) != normalizeURLPort(targetU.Scheme, targetU.Host) {
		return ""
	}
	if normalizeMCPURLPath(baseU.Path) != normalizeMCPURLPath(targetU.Path) {
		return ""
	}
	if !mcpQueriesMatchIgnoringProfile(baseU.RawQuery, targetU.RawQuery) {
		return ""
	}
	return auth
}

func codexMCPAuthArgsAndEnv(authHeader string) ([]string, map[string]string) {
	auth := strings.TrimSpace(authHeader)
	if auth == "" {
		return nil, nil
	}
	const bearerPrefix = "Bearer "
	if len(auth) >= len(bearerPrefix) && strings.EqualFold(auth[:len(bearerPrefix)], bearerPrefix) {
		if tok := strings.TrimSpace(auth[len(bearerPrefix):]); tok != "" {
			return []string{"-c", `mcp_servers.treedb.bearer_token_env_var="TREEDB_MCP_BEARER_TOKEN"`},
				map[string]string{"TREEDB_MCP_BEARER_TOKEN": tok}
		}
	}
	return []string{"-c", `mcp_servers.treedb.env_http_headers.Authorization="TREEDB_MCP_AUTH_HEADER"`},
		map[string]string{"TREEDB_MCP_AUTH_HEADER": auth}
}

type geminiMCPServerEntry struct {
	HTTPURL string `json:"httpUrl"`
	Trust   bool   `json:"trust,omitempty"`
}

type geminiMCPGlobalSettings struct {
	AutoAllowInHeadless bool `json:"autoAllowInHeadless,omitempty"`
}

type geminiAuthSettings struct {
	SelectedType string `json:"selectedType,omitempty"`
}

type geminiSecuritySettings struct {
	Auth *geminiAuthSettings `json:"auth,omitempty"`
}

type geminiSettingsFile struct {
	MCP        *geminiMCPGlobalSettings        `json:"mcp,omitempty"`
	Security   *geminiSecuritySettings         `json:"security,omitempty"`
	MCPServers map[string]geminiMCPServerEntry `json:"mcpServers"`
}

type geminiHarness struct{}

func (geminiHarness) Name() string { return config.AutoReviewRunnerGemini }

func (geminiHarness) AllowedEnvKeys() []string {
	return []string{
		"GEMINI_API_KEY",
		"GOOGLE_API_KEY",
		"GOOGLE_CLOUD_PROJECT",
		"GOOGLE_CLOUD_LOCATION",
		"GOOGLE_APPLICATION_CREDENTIALS",
		"GOOGLE_GENAI_USE_VERTEXAI",
	}
}

func (geminiHarness) BuildCommand(r *CLIRunner, _ ReviewRequest, prompt, mcpURL string) (harnessCommand, error) {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		bin = "gemini"
	}
	tempHome, err := r.prepareGeminiTempHome(mcpURL)
	if err != nil {
		return harnessCommand{}, err
	}
	args := append([]string(nil), r.PrefixArgs...)
	args = append(args, "-p", prompt, "--output-format", "json")
	if m := strings.TrimSpace(r.Model); m != "" {
		args = append(args, "--model", m)
	}
	args = append(args, r.Args...)
	return harnessCommand{
		Bin:        bin,
		Args:       args,
		ExtraEnv:   map[string]string{"HOME": tempHome},
		CleanupDir: tempHome,
	}, nil
}

func (r *CLIRunner) prepareGeminiTempHome(mcpURL string) (string, error) {
	tempHome, err := os.MkdirTemp("", "treedb-gemini-home-*")
	if err != nil {
		return "", fmt.Errorf("autoreview: create gemini temp home: %w", err)
	}
	gemDir := filepath.Join(tempHome, ".gemini")
	if err := os.MkdirAll(gemDir, 0o700); err != nil {
		_ = os.RemoveAll(tempHome)
		return "", fmt.Errorf("autoreview: create gemini config dir: %w", err)
	}
	realHome := r.effectiveRealHome()
	hasOAuthCreds := false
	if realHome != "" {
		for _, authFile := range []string{"oauth_creds.json", "google_accounts.json"} {
			src := filepath.Join(realHome, ".gemini", authFile)
			if _, statErr := os.Stat(src); statErr == nil {
				_ = os.Symlink(src, filepath.Join(gemDir, authFile))
				if authFile == "oauth_creds.json" {
					hasOAuthCreds = true
				}
			}
		}
	}
	cfg := geminiSettingsFile{
		MCPServers: map[string]geminiMCPServerEntry{},
	}
	if mcpURL != "" {
		cfg.MCP = &geminiMCPGlobalSettings{AutoAllowInHeadless: true}
		cfg.MCPServers["treedb"] = geminiMCPServerEntry{HTTPURL: mcpURL, Trust: true}
	}
	if hasOAuthCreds {
		cfg.Security = &geminiSecuritySettings{
			Auth: &geminiAuthSettings{SelectedType: "oauth-personal"},
		}
	}
	data, err := marshalNoEscapeHTML(cfg)
	if err != nil {
		_ = os.RemoveAll(tempHome)
		return "", fmt.Errorf("autoreview: marshal gemini settings.json: %w", err)
	}
	if err := os.WriteFile(filepath.Join(gemDir, "settings.json"), data, 0o600); err != nil {
		_ = os.RemoveAll(tempHome)
		return "", fmt.Errorf("autoreview: write gemini settings.json: %w", err)
	}
	return tempHome, nil
}

type opencodeMCPServerEntry struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Enabled bool              `json:"enabled"`
	Headers map[string]string `json:"headers,omitempty"`
}

type opencodeConfigFile struct {
	Permission map[string]string                 `json:"permission,omitempty"`
	MCP        map[string]opencodeMCPServerEntry `json:"mcp"`
}

type opencodeHarness struct{}

func (opencodeHarness) Name() string { return config.AutoReviewRunnerOpenCode }

func (opencodeHarness) AllowedEnvKeys() []string {
	return []string{
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"GEMINI_API_KEY",
		"OPENROUTER_API_KEY",
		"OPENCODE_CONFIG",
	}
}

func (opencodeHarness) BuildCommand(r *CLIRunner, _ ReviewRequest, prompt, mcpURL string) (harnessCommand, error) {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		bin = "opencode"
	}
	tmpDir, cfgPath, err := r.prepareOpenCodeConfig(mcpURL)
	if err != nil {
		return harnessCommand{}, err
	}
	args := append([]string(nil), r.PrefixArgs...)
	args = append(args, "run", "--format", "json")
	if m := strings.TrimSpace(r.Model); m != "" {
		args = append(args, "--model", m)
	}
	args = append(args, r.Args...)
	if !sliceContainsExact(r.Args, "--") {
		args = append(args, "--")
	}
	args = append(args, prompt)
	return harnessCommand{
		Bin:        bin,
		Args:       args,
		ExtraEnv:   map[string]string{"OPENCODE_CONFIG": cfgPath},
		CleanupDir: tmpDir,
	}, nil
}

func (r *CLIRunner) prepareOpenCodeConfig(mcpURL string) (string, string, error) {
	tmpDir, err := os.MkdirTemp("", "treedb-opencode-cfg-*")
	if err != nil {
		return "", "", fmt.Errorf("autoreview: create opencode temp dir: %w", err)
	}
	cfg := opencodeConfigFile{
		Permission: map[string]string{
			"edit":     "deny",
			"write":    "deny",
			"bash":     "deny",
			"webfetch": "deny",
			"read":     "allow",
			"grep":     "allow",
			"glob":     "allow",
			"list":     "allow",
		},
		MCP: map[string]opencodeMCPServerEntry{},
	}
	if mcpURL != "" {
		entry := opencodeMCPServerEntry{
			Type:    "remote",
			URL:     mcpURL,
			Enabled: true,
		}
		if auth := r.mcpAuthHeaderForURL(mcpURL); auth != "" {
			entry.Headers = map[string]string{"Authorization": auth}
		}
		cfg.MCP["treedb"] = entry
	}
	data, err := marshalNoEscapeHTML(cfg)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", "", fmt.Errorf("autoreview: marshal opencode.json: %w", err)
	}
	cfgPath := filepath.Join(tmpDir, "opencode.json")
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", "", fmt.Errorf("autoreview: write opencode.json: %w", err)
	}
	return tmpDir, cfgPath, nil
}

type commandHarness struct{}

func (commandHarness) Name() string { return config.AutoReviewRunnerCommand }

func (commandHarness) AllowedEnvKeys() []string { return nil }

func (commandHarness) BuildCommand(r *CLIRunner, req ReviewRequest, prompt, _ string) (harnessCommand, error) {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		return harnessCommand{}, errors.New("autoreview: runner_bin is required when runner = \"command\"")
	}
	args := make([]string, 0, len(r.PrefixArgs)+len(r.Args))
	args = append(args, r.PrefixArgs...)
	args = append(args, r.Args...)
	return harnessCommand{
		Bin:       bin,
		Args:      args,
		StdinData: []byte(prompt),
		ExtraEnv: map[string]string{
			"TREEDB_REVIEW_REPO":     req.Repo,
			"TREEDB_REVIEW_PR":       strconv.Itoa(req.PRNumber),
			"TREEDB_REVIEW_BASE_SHA": strings.ToLower(strings.TrimSpace(req.BaseSHA)),
			"TREEDB_REVIEW_HEAD_SHA": strings.ToLower(strings.TrimSpace(req.HeadSHA)),
		},
	}, nil
}

func sliceContainsExact(items []string, needle string) bool {
	for _, s := range items {
		if s == needle {
			return true
		}
	}
	return false
}

// ensureBinDirInPATH prepends filepath.Dir(bin) to PATH when bin specifies a
// path separator (e.g. /home/user/.nvm/versions/node/v24.14.1/bin/npx) so
// wrapper scripts using `#!/usr/bin/env node` resolve sibling binaries even
// under minimal service PATHs.
func ensureBinDirInPATH(env []string, bin string) []string {
	if !strings.ContainsRune(bin, os.PathSeparator) && !strings.ContainsRune(bin, '/') {
		return env
	}
	dir := filepath.Dir(bin)
	if dir == "" || dir == "." {
		return env
	}
	curPath := ""
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, "PATH") {
			curPath = v
			break
		}
	}
	for _, entry := range filepath.SplitList(curPath) {
		if entry == dir {
			return env
		}
	}
	nextPath := dir
	if curPath != "" {
		nextPath = dir + string(os.PathListSeparator) + curPath
	}
	return setEnvKey(env, "PATH", nextPath)
}
