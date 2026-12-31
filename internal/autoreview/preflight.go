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

func resolvePiAgentDir(env PreflightEnv) string {
	if v, ok := env.LookupEnv("PI_CODING_AGENT_DIR"); ok && strings.TrimSpace(v) != "" {
		return expandPreflightHomePath(v, env.HomeDir)
	}
	if env.HomeDir == "" {
		return ""
	}
	return filepath.Join(env.HomeDir, ".pi", "agent")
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

// InspectRunnerReadiness checks binary availability and strictly non-secret
// authentication indicators for the requested auto-review CLI runner.
// It NEVER reads, parses, logs, or returns any credential file contents or
// environment variable values.
func InspectRunnerReadiness(runner, runnerBin string, env PreflightEnv) RunnerReadiness {
	normEnv := env.normalized()
	kind := strings.ToLower(strings.TrimSpace(runner))
	if kind == "" {
		kind = config.DefaultAutoReviewRunner
	}

	customBin := strings.TrimSpace(runnerBin)
	bin := customBin
	if bin == "" {
		bin = defaultBinaryForRunner(kind)
	}

	binaryFound := false
	if bin != "" {
		lookupTarget := expandPreflightHomePath(bin, normEnv.HomeDir)
		if _, err := normEnv.LookPath(lookupTarget); err == nil {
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
		res.Hint = buildRunnerHint(kind, bin, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerPi:
		piDir := resolvePiAgentDir(normEnv)
		if piDir != "" && statNonEmptyFile(normEnv.Stat, filepath.Join(piDir, "auth.json")) {
			res.AuthReady = true
			res.AuthSource = "pi_auth_file"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv,
			"OPENAI_API_KEY",
			"OPENROUTER_API_KEY",
			"ANTHROPIC_API_KEY",
			"MISTRAL_API_KEY",
			"GEMINI_API_KEY",
			"XAI_API_KEY",
		); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, customBin != "", res.BinaryFound, res.AuthReady)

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
		res.Hint = buildRunnerHint(kind, bin, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerGemini:
		if normEnv.HomeDir != "" && statNonEmptyFile(normEnv.Stat, filepath.Join(normEnv.HomeDir, ".gemini", "oauth_creds.json")) {
			res.AuthReady = true
			res.AuthSource = "gemini_oauth_file"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv, "GEMINI_API_KEY", "GOOGLE_API_KEY"); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerOpenCode:
		if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv,
			"OPENAI_API_KEY",
			"ANTHROPIC_API_KEY",
			"GEMINI_API_KEY",
			"OPENROUTER_API_KEY",
		); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerAgy:
		if normEnv.HomeDir != "" && statExistsDirOrNonEmptyFile(normEnv.Stat, filepath.Join(normEnv.HomeDir, ".gemini", "antigravity-cli")) {
			res.AuthReady = true
			res.AuthSource = "agy_profile_dir"
		} else if envKey, ok := firstNonEmptyEnv(normEnv.LookupEnv, "GEMINI_API_KEY", "GOOGLE_API_KEY"); ok {
			res.AuthReady = true
			res.AuthSource = "env:" + envKey
		}
		res.Ready = res.BinaryFound && res.AuthReady
		res.Hint = buildRunnerHint(kind, bin, customBin != "", res.BinaryFound, res.AuthReady)

	case config.AutoReviewRunnerCommand:
		res.AuthReady = true
		res.AuthSource = "custom"
		res.Ready = res.BinaryFound
		if bin == "" {
			res.Hint = `Set auto_review.runner_bin when runner = "command"`
		} else if !res.BinaryFound {
			res.Hint = fmt.Sprintf("Custom runner binary %q not found on PATH; install it or update auto_review.runner_bin", bin)
		}

	default:
		res.Ready = false
		res.Hint = fmt.Sprintf("Unsupported runner %q (supported: %s)", kind, strings.Join(SupportedHarnesses(), ", "))
	}

	return res
}

func buildRunnerHint(kind, bin string, customBin, binaryFound, authReady bool) string {
	if binaryFound && authReady {
		return ""
	}
	var binHint string
	if !binaryFound {
		if customBin {
			binHint = fmt.Sprintf("Configured runner_bin %q not found on PATH; install it or update auto_review.runner_bin", bin)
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
			authHint = "Run 'pi' to sign in (~/.pi/agent/auth.json) or export a provider API key (OPENAI_API_KEY, ANTHROPIC_API_KEY, OPENROUTER_API_KEY)"
		case config.AutoReviewRunnerClaude:
			authHint = "Run 'claude login' or export ANTHROPIC_API_KEY / CLAUDE_CODE_OAUTH_TOKEN"
		case config.AutoReviewRunnerGemini:
			authHint = "Run 'gemini' to sign in (~/.gemini/oauth_creds.json) or export GEMINI_API_KEY"
		case config.AutoReviewRunnerOpenCode:
			authHint = "Export a provider API key (OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, or OPENROUTER_API_KEY)"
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
// agy, codex-alpha), applying activeCfg.RunnerBin to the active runner.
func InspectAllRunnersReadiness(env PreflightEnv, activeCfg *config.AutoReviewConfig) []RunnerReadiness {
	normEnv := env.normalized()
	activeRunner := ""
	activeBin := ""
	if activeCfg != nil {
		activeRunner = activeCfg.EffectiveRunner()
		activeBin = strings.TrimSpace(activeCfg.RunnerBin)
	}

	out := make([]RunnerReadiness, 0, len(preflightRunnerOrder)+1)
	for _, kind := range preflightRunnerOrder {
		bin := ""
		if kind == activeRunner {
			bin = activeBin
		}
		out = append(out, InspectRunnerReadiness(kind, bin, normEnv))
	}
	if activeRunner == config.AutoReviewRunnerCommand {
		out = append(out, InspectRunnerReadiness(activeRunner, activeBin, normEnv))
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
	httpWarning := ""
	if enabled && !httpAddrSet {
		httpWarning = `http_addr is not set in repos.toml; set http_addr = "127.0.0.1:7337" or pass --http 127.0.0.1:7337 when starting the daemon`
	}

	activeKind := config.DefaultAutoReviewRunner
	activeBin := ""
	if activeCfg != nil {
		activeKind = activeCfg.EffectiveRunner()
		activeBin = strings.TrimSpace(activeCfg.RunnerBin)
	}
	activeReadiness := InspectRunnerReadiness(activeKind, activeBin, normEnv)
	allRunners := InspectAllRunnersReadiness(normEnv, activeCfg)

	var configWarnings []string
	if activeCfg != nil {
		if prov := strings.TrimSpace(activeCfg.RunnerProvider); prov != "" && activeKind != config.AutoReviewRunnerPi {
			configWarnings = append(configWarnings,
				fmt.Sprintf("runner_provider=%q is set with runner=%q, which ignores runner_provider (only runner=\"pi\" uses runner_provider)", prov, activeKind))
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
		ActiveRunner:   activeReadiness,
		Runners:        allRunners,
		ConfigWarnings: configWarnings,
		Ready:          activeReadiness.Ready,
	}
}
