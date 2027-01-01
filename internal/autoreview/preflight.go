package autoreview

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

// PreflightEnv injects filesystem, PATH, and environment lookups so runner
// readiness checks remain pure, deterministic, and unit-testable. Nil fields
// default to standard os / os/exec functions.
type PreflightEnv struct {
	HomeDir   string
	LookupEnv func(string) (string, bool)
	LookPath  func(string) (string, error)
	Stat      func(string) (os.FileInfo, error)
}

// RunnerReadiness reports strictly non-secret availability and authentication
// readiness for a single auto-review CLI runner.
type RunnerReadiness struct {
	Runner      string `json:"runner"`
	Binary      string `json:"binary"`
	BinaryFound bool   `json:"binary_found"`
	AuthReady   bool   `json:"auth_ready"`
	AuthSource  string `json:"auth_source"`
	Ready       bool   `json:"ready"`
	Hint        string `json:"hint,omitempty"`
}

// AutoReviewPreflight summarizes non-secret readiness and configuration checks
// for [auto_review] so CLI doctor and the local /dashboard UI share one probe.
type AutoReviewPreflight struct {
	Enabled        bool              `json:"enabled"`
	HTTPAddrSet    bool              `json:"http_addr_set"`
	HTTPWarning    string            `json:"http_warning,omitempty"`
	HTTPBlocked    bool              `json:"http_blocked,omitempty"`
	HTTPError      string            `json:"http_error,omitempty"`
	ActiveRunner   RunnerReadiness   `json:"active_runner"`
	Runners        []RunnerReadiness `json:"runners"`
	ConfigWarnings []string          `json:"config_warnings,omitempty"`
	Ready          bool              `json:"ready"`
}

var preflightRunnerOrder = []string{
	config.AutoReviewRunnerCodex,
	config.AutoReviewRunnerPi,
	config.AutoReviewRunnerClaude,
	config.AutoReviewRunnerGemini,
	config.AutoReviewRunnerOpenCode,
	config.AutoReviewRunnerAgy,
	config.AutoReviewRunnerCodexAlpha,
}

func (e PreflightEnv) normalized() PreflightEnv {
	out := e
	hasCustomLookup := out.LookupEnv != nil
	if out.LookupEnv == nil {
		out.LookupEnv = os.LookupEnv
	}
	if out.LookPath == nil {
		out.LookPath = exec.LookPath
	}
	if out.Stat == nil {
		out.Stat = os.Stat
	}
	out.HomeDir = strings.TrimSpace(out.HomeDir)
	if out.HomeDir == "" {
		if hasCustomLookup {
			if h, ok := out.LookupEnv("HOME"); ok && strings.TrimSpace(h) != "" {
				out.HomeDir = strings.TrimSpace(h)
			} else if h, ok := out.LookupEnv("USERPROFILE"); ok && strings.TrimSpace(h) != "" {
				out.HomeDir = strings.TrimSpace(h)
			}
		} else {
			if h, err := os.UserHomeDir(); err == nil {
				out.HomeDir = strings.TrimSpace(h)
			}
		}
	}
	return out
}

func expandPreflightHomePath(p, homeDir string) string {
	p = strings.TrimSpace(p)
	if p == "" || homeDir == "" {
		return p
	}
	if p == "~" {
		return homeDir
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(homeDir, p[2:])
	}
	return p
}

func statNonEmptyFile(statFn func(string) (os.FileInfo, error), path string) bool {
	if strings.TrimSpace(path) == "" || statFn == nil {
		return false
	}
	fi, err := statFn(path)
	if err != nil || fi == nil || fi.IsDir() {
		return false
	}
	return fi.Size() > 0
}

func statExistsDirOrNonEmptyFile(statFn func(string) (os.FileInfo, error), path string) bool {
	if strings.TrimSpace(path) == "" || statFn == nil {
		return false
	}
	fi, err := statFn(path)
	if err != nil || fi == nil {
		return false
	}
	return fi.IsDir() || fi.Size() > 0
}

func firstNonEmptyEnv(lookup func(string) (string, bool), keys ...string) (string, bool) {
	if lookup == nil {
		return "", false
	}
	for _, k := range keys {
		if val, ok := lookup(k); ok && strings.TrimSpace(val) != "" {
			return k, true
		}
	}
	return "", false
}

func defaultBinaryForRunner(runner string) string {
	switch runner {
	case config.AutoReviewRunnerCodex:
		return "codex"
	case config.AutoReviewRunnerCodexAlpha:
		return "npx"
	case config.AutoReviewRunnerPi:
		return "pi"
	case config.AutoReviewRunnerClaude:
		return "claude"
	case config.AutoReviewRunnerGemini:
		return "gemini"
	case config.AutoReviewRunnerOpenCode:
		return "opencode"
	case config.AutoReviewRunnerAgy:
		return "agy"
	default:
		return ""
	}
}

func resolveCodexHome(env PreflightEnv) string {
	if v, ok := env.LookupEnv("CODEX_HOME"); ok && strings.TrimSpace(v) != "" {
		return expandPreflightHomePath(v, env.HomeDir)
	}
	if env.HomeDir == "" {
		return ""
	}
	return filepath.Join(env.HomeDir, ".codex")
}

// resolvePiAuthFilePath shares Pi auth.json resolution between preflight and
// runtime CLIRunner.resolvePiAuthPath, applying explicit realHome precedence
// and home expansion on PI_CODING_AGENT_DIR.
func resolvePiAuthFilePath(realHome, homeDir string, lookupEnv func(string) (string, bool)) string {
	if h := strings.TrimSpace(realHome); h != "" {
		return filepath.Join(h, ".pi", "agent", "auth.json")
	}
	if lookupEnv != nil {
		if v, ok := lookupEnv("PI_CODING_AGENT_DIR"); ok && strings.TrimSpace(v) != "" {
			return filepath.Join(expandPreflightHomePath(v, homeDir), "auth.json")
		}
	}
	if h := strings.TrimSpace(homeDir); h != "" {
		return filepath.Join(h, ".pi", "agent", "auth.json")
	}
	return ""
}

func resolveOpenCodeDataDir(env PreflightEnv) string {
	if v, ok := env.LookupEnv("XDG_DATA_HOME"); ok && strings.TrimSpace(v) != "" {
		return filepath.Join(expandPreflightHomePath(v, env.HomeDir), "opencode")
	}
	if env.HomeDir == "" {
		return ""
	}
	return filepath.Join(env.HomeDir, ".local", "share", "opencode")
}

func resolveClaudeConfigDir(env PreflightEnv) string {
	if v, ok := env.LookupEnv("CLAUDE_CONFIG_DIR"); ok && strings.TrimSpace(v) != "" {
		return expandPreflightHomePath(v, env.HomeDir)
	}
	if env.HomeDir == "" {
		return ""
	}
	return filepath.Join(env.HomeDir, ".claude")
}

func hasLeadingTilde(p string) bool {
	return p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`)
}

func hasPathSeparator(p string) bool {
	return strings.ContainsRune(p, '/') || strings.ContainsRune(p, os.PathSeparator)
}

// IsRelativeRunnerBin reports whether bin is a relative path with a directory
// separator (e.g. "./bin/review" or "tools/rev"), excluding unexpanded "~/"
// paths. CLIRunner executes relative binaries against each review repository's
// working directory rather than doctor's cwd.
func IsRelativeRunnerBin(bin string) bool {
	b := strings.TrimSpace(bin)
	if b == "" || hasLeadingTilde(b) {
		return false
	}
	return hasPathSeparator(b) && !filepath.IsAbs(b)
}

// piAPIKeyEnvKeysForProvider mirrors hasPiAPIKeyForProvider in pi_harness.go so
// preflight applies the exact same provider-specific credential requirements.
func piAPIKeyEnvKeysForProvider(provider string) []string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai-codex":
		// OAuth-only provider: always requires auth.json.
		return nil
	case "openai":
		return []string{"OPENAI_API_KEY"}
	case "openrouter":
		return []string{"OPENROUTER_API_KEY"}
	case "anthropic":
		return []string{"ANTHROPIC_API_KEY"}
	case "mistral":
		return []string{"MISTRAL_API_KEY"}
	case "google", "gemini":
		return []string{"GEMINI_API_KEY"}
	case "xai":
		return []string{"XAI_API_KEY"}
	case "":
		return []string{
			"OPENAI_API_KEY",
			"OPENROUTER_API_KEY",
			"ANTHROPIC_API_KEY",
			"MISTRAL_API_KEY",
			"GEMINI_API_KEY",
			"XAI_API_KEY",
		}
	default:
		return nil
	}
}

// InspectRunnerReadiness checks binary availability and strictly non-secret
// authentication indicators for the requested auto-review CLI runner.
// It NEVER reads, parses, logs, or returns any credential file contents or
// environment variable values.
func InspectRunnerReadiness(runner, runnerBin string, env PreflightEnv) RunnerReadiness {
	return InspectRunnerReadinessWithProvider(runner, runnerBin, "", env)
}

// InspectRunnerReadinessWithProvider checks binary availability and strictly
// non-secret authentication indicators for the requested auto-review CLI runner,
// applying provider-specific credential rules (e.g. Pi runner_provider).
func InspectRunnerReadinessWithProvider(runner, runnerBin, provider string, env PreflightEnv) RunnerReadiness {
	normEnv := env.normalized()
	kind := strings.ToLower(strings.TrimSpace(runner))
	if kind == "" {
		kind = config.DefaultAutoReviewRunner
	}
	normProvider := strings.ToLower(strings.TrimSpace(provider))

	customBin := strings.TrimSpace(runnerBin)
	bin := customBin
	if bin == "" {
		bin = defaultBinaryForRunner(kind)
	}

	binaryFound := false
	// Match CLIRunner.Review / exec.CommandContext semantics: never expand "~/"
	// on binary paths, probe raw bin via LookPath directly, and treat
	// repository-relative paths (e.g. "./bin/review") as unverified because
	// doctor does not know the review repository's working directory.
	if bin != "" && !hasLeadingTilde(bin) && !IsRelativeRunnerBin(bin) {
		if _, err := normEnv.LookPath(bin); err == nil {
			binaryFound = true
		}
	}

	res := RunnerReadiness{
		Runner:      kind,
		Binary:      bin,
		BinaryFound: binaryFound,
		AuthSource:  "missing",
	}

	switch kind {
	case config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha:
		codexHome := resolveCodexHome(normEnv)
		if codexHome != "" && statNonEmptyFile(normEnv.Stat, filepath.Join(codexHome, "auth.json")) {
			res.AuthReady = true
			res.AuthSource = "codex_oauth_file"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv, "OPENAI_API_KEY", "CODEX_API_KEY"); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, normProvider, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerPi:
		piAuthPath := resolvePiAuthFilePath("", normEnv.HomeDir, normEnv.LookupEnv)
		if piAuthPath != "" && statNonEmptyFile(normEnv.Stat, piAuthPath) {
			res.AuthReady = true
			res.AuthSource = "pi_auth_file"
		} else if allowedKeys := piAPIKeyEnvKeysForProvider(normProvider); len(allowedKeys) > 0 {
			if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv, allowedKeys...); ok {
				res.AuthReady = true
				res.AuthSource = "env:" + envKey
			}
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, normProvider, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerClaude:
		claudeDir := resolveClaudeConfigDir(normEnv)
		if claudeDir != "" && statNonEmptyFile(normEnv.Stat, filepath.Join(claudeDir, ".credentials.json")) {
			res.AuthReady = true
			res.AuthSource = "claude_credentials_file"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv,
			"ANTHROPIC_API_KEY",
			"CLAUDE_CODE_OAUTH_TOKEN",
			"ANTHROPIC_AUTH_TOKEN",
		); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, normProvider, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerGemini:
		if normEnv.HomeDir != "" && statNonEmptyFile(normEnv.Stat, filepath.Join(normEnv.HomeDir, ".gemini", "oauth_creds.json")) {
			res.AuthReady = true
			res.AuthSource = "gemini_oauth_file"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv, "GEMINI_API_KEY", "GOOGLE_API_KEY"); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, normProvider, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerOpenCode:
		openCodeDir := resolveOpenCodeDataDir(normEnv)
		if openCodeDir != "" && statNonEmptyFile(normEnv.Stat, filepath.Join(openCodeDir, "auth.json")) {
			res.AuthReady = true
			res.AuthSource = "opencode_auth_file"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv,
			"OPENAI_API_KEY",
			"ANTHROPIC_API_KEY",
			"GEMINI_API_KEY",
			"OPENROUTER_API_KEY",
		); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, normProvider, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerAgy:
		if normEnv.HomeDir != "" && statExistsDirOrNonEmptyFile(normEnv.Stat, filepath.Join(normEnv.HomeDir, ".gemini", "antigravity-cli")) {
			res.AuthReady = true
			res.AuthSource = "agy_profile_dir"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv, "GEMINI_API_KEY", "GOOGLE_API_KEY"); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, normProvider, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerCommand:
		res.AuthReady = true
		res.AuthSource = "custom"
		res.Ready = res.BinaryFound
		if bin == "" {
			res.Hint = `Set auto_review.runner_bin when runner = "command"`
		} else if !res.BinaryFound {
			res.Hint = buildMissingCustomBinHint(bin)
		}

	default:
		res.Ready = false
		res.Hint = fmt.Sprintf("Unsupported runner %q (supported: %s)", kind, strings.Join(SupportedHarnesses(), ", "))
	}

	return res
}

func buildMissingCustomBinHint(bin string) string {
	if hasLeadingTilde(bin) {
		return fmt.Sprintf("Configured runner_bin %q uses '~' which is not expanded by exec; set an absolute path in auto_review.runner_bin", bin)
	}
	if IsRelativeRunnerBin(bin) {
		return fmt.Sprintf("Configured runner_bin %q is a relative path resolved against each review repository at runtime and cannot be verified here; use an absolute path or a binary on PATH in auto_review.runner_bin", bin)
	}
	return fmt.Sprintf("Configured runner_bin %q not found on PATH; install it or update auto_review.runner_bin", bin)
}

func buildRunnerHint(kind, bin, provider string, customBin, binaryFound, authReady bool) string {
	if binaryFound && authReady {
		return ""
	}
	var binHint string
	if !binaryFound {
		if customBin {
			binHint = buildMissingCustomBinHint(bin)
		} else {
			switch kind {
			case config.AutoReviewRunnerCodex:
				binHint = "Install Codex CLI ('npm install -g @openai/codex') or set auto_review.runner_bin"
			case config.AutoReviewRunnerCodexAlpha:
				binHint = "Install Node.js/npm so 'npx' is on PATH or set auto_review.runner_bin"
			case config.AutoReviewRunnerPi:
				binHint = "Install Pi CLI ('pi' on PATH) or set auto_review.runner_bin"
			case config.AutoReviewRunnerClaude:
				binHint = "Install Claude Code CLI ('claude' on PATH) or set auto_review.runner_bin"
			case config.AutoReviewRunnerGemini:
				binHint = "Install Gemini CLI ('gemini' on PATH) or set auto_review.runner_bin"
			case config.AutoReviewRunnerOpenCode:
				binHint = "Install OpenCode CLI ('opencode' on PATH) or set auto_review.runner_bin"
			case config.AutoReviewRunnerAgy:
				binHint = "Install Antigravity CLI ('agy' on PATH) or set auto_review.runner_bin"
			}
		}
	}
	var authHint string
	if !authReady {
		switch kind {
		case config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha:
			authHint = "Run 'codex login' (ChatGPT subscription) or export OPENAI_API_KEY"
		case config.AutoReviewRunnerPi:
			if provider == "openai-codex" {
				authHint = `Run 'pi' to sign in (~/.pi/agent/auth.json); provider "openai-codex" is OAuth-only and requires auth.json`
			} else if provider != "" {
				if keys := piAPIKeyEnvKeysForProvider(provider); len(keys) > 0 {
					authHint = fmt.Sprintf("Run 'pi' to sign in (~/.pi/agent/auth.json) or export %s for provider %q", strings.Join(keys, " / "), provider)
				} else {
					authHint = fmt.Sprintf("Run 'pi' to sign in (~/.pi/agent/auth.json) for provider %q", provider)
				}
			} else {
				authHint = "Run 'pi' to sign in (~/.pi/agent/auth.json) or export a provider API key (OPENAI_API_KEY, ANTHROPIC_API_KEY, OPENROUTER_API_KEY)"
			}
		case config.AutoReviewRunnerClaude:
			authHint = "Run 'claude login' or export ANTHROPIC_API_KEY / CLAUDE_CODE_OAUTH_TOKEN"
		case config.AutoReviewRunnerGemini:
			authHint = "Run 'gemini' to sign in (~/.gemini/oauth_creds.json) or export GEMINI_API_KEY"
		case config.AutoReviewRunnerOpenCode:
			authHint = "Run 'opencode auth login' (~/.local/share/opencode/auth.json) or export a provider API key (OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, or OPENROUTER_API_KEY)"
		case config.AutoReviewRunnerAgy:
			authHint = "Sign in with 'agy' (~/.gemini/antigravity-cli) or export GEMINI_API_KEY"
		}
	}
	if binHint != "" && authHint != "" {
		return binHint + "; " + authHint
	}
	if binHint != "" {
		return binHint
	}
	return authHint
}

// InspectAllRunnersReadiness returns deterministic priority-ordered readiness
// for all built-in interactive runners (codex, pi, claude, gemini, opencode,
// agy, codex-alpha), applying activeCfg.RunnerBin and activeCfg.RunnerProvider
// to the active runner.
func InspectAllRunnersReadiness(env PreflightEnv, activeCfg *config.AutoReviewConfig) []RunnerReadiness {
	normEnv := env.normalized()
	activeRunner := ""
	activeBin := ""
	activeProvider := ""
	if activeCfg != nil {
		activeRunner = activeCfg.EffectiveRunner()
		activeBin = strings.TrimSpace(activeCfg.RunnerBin)
		activeProvider = strings.TrimSpace(activeCfg.RunnerProvider)
	}

	out := make([]RunnerReadiness, 0, len(preflightRunnerOrder)+1)
	for _, kind := range preflightRunnerOrder {
		bin := ""
		prov := ""
		if kind == activeRunner {
			bin = activeBin
			prov = activeProvider
		}
		out = append(out, InspectRunnerReadinessWithProvider(kind, bin, prov, normEnv))
	}
	if activeRunner == config.AutoReviewRunnerCommand {
		out = append(out, InspectRunnerReadinessWithProvider(activeRunner, activeBin, "", normEnv))
	}
	return out
}

// InspectAutoReviewPreflight evaluates non-secret readiness and configuration
// warnings for [auto_review] in reg.
func InspectAutoReviewPreflight(reg *config.RegistryConfig, env PreflightEnv) AutoReviewPreflight {
	normEnv := env.normalized()
	var activeCfg *config.AutoReviewConfig
	if reg != nil {
		activeCfg = reg.AutoReview
	}

	enabled := activeCfg != nil && activeCfg.Enabled
	httpAddrSet := reg != nil && strings.TrimSpace(reg.HTTPAddr) != ""
	httpBlocked := enabled && reg != nil && reg.TLS != nil && reg.TLS.RequireClientCert
	httpError := ""
	if httpBlocked {
		httpError = "auto_review cannot connect to loopback MCP when tls.require_client_cert = true (auto-review will be disabled at daemon startup)"
	}
	httpWarning := ""
	if enabled && !httpBlocked && !httpAddrSet {
		httpWarning = `http_addr is not set in repos.toml; set http_addr = "127.0.0.1:7337" or pass --http 127.0.0.1:7337 when starting the daemon`
	}

	activeKind := config.DefaultAutoReviewRunner
	activeBin := ""
	activeProvider := ""
	if activeCfg != nil {
		activeKind = activeCfg.EffectiveRunner()
		activeBin = strings.TrimSpace(activeCfg.RunnerBin)
		activeProvider = strings.TrimSpace(activeCfg.RunnerProvider)
	}
	activeReadiness := InspectRunnerReadinessWithProvider(activeKind, activeBin, activeProvider, normEnv)
	allRunners := InspectAllRunnersReadiness(normEnv, activeCfg)

	var configWarnings []string
	if activeCfg != nil {
		if activeProvider != "" && activeKind != config.AutoReviewRunnerPi {
			configWarnings = append(configWarnings,
				fmt.Sprintf("runner_provider=%q is set with runner=%q, which ignores runner_provider (only runner=\"pi\" uses runner_provider)", activeProvider, activeKind))
		}
		if IsRelativeRunnerBin(activeBin) {
			configWarnings = append(configWarnings,
				fmt.Sprintf("runner_bin=%q is a relative path resolved against each review repository working directory at runtime; prefer an absolute path or binary on PATH", activeBin))
		}
		if activeCfg.EffectiveOrgDiscovery() && (reg == nil || !reg.AllowRepoAdmin) {
			configWarnings = append(configWarnings,
				"org_discovery is enabled without allow_repo_admin = true; newly discovered org repositories cannot be auto-registered for review")
		}
	}

	return AutoReviewPreflight{
		Enabled:        enabled,
		HTTPAddrSet:    httpAddrSet,
		HTTPWarning:    httpWarning,
		HTTPBlocked:    httpBlocked,
		HTTPError:      httpError,
		ActiveRunner:   activeReadiness,
		Runners:        allRunners,
		ConfigWarnings: configWarnings,
		Ready:          activeReadiness.Ready && !httpBlocked,
	}
}
