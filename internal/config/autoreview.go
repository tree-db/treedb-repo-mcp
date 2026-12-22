package config

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	AutoReviewModeDryRun  = "dry_run"
	AutoReviewModeShadow  = "shadow"
	AutoReviewModeComment = "comment"

	AutoReviewSeverityCritical = "critical"
	AutoReviewSeverityHigh     = "high"
	AutoReviewSeverityMedium   = "medium"
	AutoReviewSeverityLow      = "low"

	AutoReviewRunnerAgy        = "agy"
	AutoReviewRunnerClaude     = "claude"
	AutoReviewRunnerCodex      = "codex"
	AutoReviewRunnerCodexAlpha = "codex-alpha"
	AutoReviewRunnerGemini     = "gemini"
	AutoReviewRunnerOpenCode   = "opencode"
	AutoReviewRunnerPi         = "pi"
	AutoReviewRunnerCommand    = "command"

	AutoReviewPipelineSingle    = "single"
	AutoReviewPipelineMultipass = "multipass"

	DefaultAutoReviewMode                  = AutoReviewModeShadow
	DefaultAutoReviewPipelineMode          = AutoReviewPipelineSingle
	DefaultAutoReviewPollInterval          = 60 * time.Second
	DefaultAutoReviewMaxConcurrency        = 2
	DefaultAutoReviewTimeout               = 8 * time.Minute
	DefaultAutoReviewStaticAnalysisTimeout = 90 * time.Second
	DefaultAutoReviewMinSeverity           = AutoReviewSeverityMedium
	DefaultAutoReviewRunner                = AutoReviewRunnerAgy
	DefaultAutoReviewMCPProfile            = "review"
)

// PassConfig holds the effective (runner, model, effort) settings for one pass
// of the multi-pass review pipeline.
type PassConfig struct {
	Runner string `json:"runner,omitempty"`
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// AutoReviewConfig configures the optional allowlisted GitHub PR auto-review
// subsystem in repos.toml ([auto_review]) or repos.json ("auto_review").
type AutoReviewConfig struct {
	Enabled               bool     `json:"enabled,omitempty"`
	Mode                  string   `json:"mode,omitempty"`
	PipelineMode          string   `json:"pipeline_mode,omitempty"`
	Allowlist             []string `json:"allowlist,omitempty"`
	Denylist              []string `json:"denylist,omitempty"`
	PollInterval          string   `json:"poll_interval,omitempty"`
	MaxConcurrency        int      `json:"max_concurrency,omitempty"`
	Timeout               string   `json:"timeout,omitempty"`
	SkipDrafts            *bool    `json:"skip_drafts,omitempty"`
	SkipBots              *bool    `json:"skip_bots,omitempty"`
	SkipExistingBefore    string   `json:"skip_existing_before,omitempty"`
	MinSeverity           string   `json:"min_severity,omitempty"`
	Runner                string   `json:"runner,omitempty"`
	RunnerBin             string   `json:"runner_bin,omitempty"`
	RunnerPrefixArgs      []string `json:"runner_prefix_args,omitempty"`
	RunnerProvider        string   `json:"runner_provider,omitempty"`
	RunnerModel           string   `json:"runner_model,omitempty"`
	RunnerEffort          string   `json:"runner_effort,omitempty"`
	RunnerExtension       string   `json:"runner_extension,omitempty"`
	RunnerArgs            []string `json:"runner_args,omitempty"`
	MaxFollowupRounds     int      `json:"max_followup_rounds,omitempty"`
	Pass1Runner           string   `json:"pass1_runner,omitempty"`
	Pass1Model            string   `json:"pass1_model,omitempty"`
	Pass1Effort           string   `json:"pass1_effort,omitempty"`
	Pass2Runner           string   `json:"pass2_runner,omitempty"`
	Pass2Model            string   `json:"pass2_model,omitempty"`
	Pass2Effort           string   `json:"pass2_effort,omitempty"`
	Pass3Runner           string   `json:"pass3_runner,omitempty"`
	Pass3Model            string   `json:"pass3_model,omitempty"`
	Pass3Effort           string   `json:"pass3_effort,omitempty"`
	MCPProfile            string   `json:"mcp_profile,omitempty"`
	OrgDiscovery          *bool    `json:"org_discovery,omitempty"`
	StaticAnalysisEnabled bool     `json:"static_analysis_enabled,omitempty"`
	StaticAnalysisTimeout string   `json:"static_analysis_timeout,omitempty"`
	RetainDefenderGuards  *bool    `json:"retain_defender_guards,omitempty"`
	WebhookSecretEnv      string   `json:"webhook_secret_env,omitempty"`
}

// Configured reports whether any [auto_review] field is populated.
func (a *AutoReviewConfig) Configured() bool {
	if a == nil {
		return false
	}
	return a.Enabled ||
		strings.TrimSpace(a.Mode) != "" ||
		strings.TrimSpace(a.PipelineMode) != "" ||
		len(a.Allowlist) > 0 ||
		len(a.Denylist) > 0 ||
		strings.TrimSpace(a.PollInterval) != "" ||
		a.MaxConcurrency != 0 ||
		strings.TrimSpace(a.Timeout) != "" ||
		a.SkipDrafts != nil ||
		a.SkipBots != nil ||
		strings.TrimSpace(a.SkipExistingBefore) != "" ||
		strings.TrimSpace(a.MinSeverity) != "" ||
		strings.TrimSpace(a.Runner) != "" ||
		strings.TrimSpace(a.RunnerBin) != "" ||
		len(a.RunnerPrefixArgs) > 0 ||
		strings.TrimSpace(a.RunnerProvider) != "" ||
		strings.TrimSpace(a.RunnerModel) != "" ||
		strings.TrimSpace(a.RunnerEffort) != "" ||
		strings.TrimSpace(a.RunnerExtension) != "" ||
		len(a.RunnerArgs) > 0 ||
		a.MaxFollowupRounds != 0 ||
		strings.TrimSpace(a.Pass1Runner) != "" ||
		strings.TrimSpace(a.Pass1Model) != "" ||
		strings.TrimSpace(a.Pass1Effort) != "" ||
		strings.TrimSpace(a.Pass2Runner) != "" ||
		strings.TrimSpace(a.Pass2Model) != "" ||
		strings.TrimSpace(a.Pass2Effort) != "" ||
		strings.TrimSpace(a.Pass3Runner) != "" ||
		strings.TrimSpace(a.Pass3Model) != "" ||
		strings.TrimSpace(a.Pass3Effort) != "" ||
		strings.TrimSpace(a.MCPProfile) != "" ||
		a.OrgDiscovery != nil ||
		a.StaticAnalysisEnabled ||
		strings.TrimSpace(a.StaticAnalysisTimeout) != "" ||
		a.RetainDefenderGuards != nil ||
		strings.TrimSpace(a.WebhookSecretEnv) != ""
}

// EffectivePipelineMode returns the normalized pipeline mode (default "single").
func (a *AutoReviewConfig) EffectivePipelineMode() string {
	if a == nil {
		return DefaultAutoReviewPipelineMode
	}
	m := strings.ToLower(strings.TrimSpace(a.PipelineMode))
	if m == "" {
		return DefaultAutoReviewPipelineMode
	}
	return m
}

// EffectivePassConfig returns the effective (runner, model, effort) settings
// for the requested pass (1, 2, or 3), falling back to top-level Runner and
// RunnerModel when per-pass overrides are unset.
func (a *AutoReviewConfig) EffectivePassConfig(pass int) PassConfig {
	cfg := PassConfig{
		Runner: a.EffectiveRunner(),
	}
	if a == nil {
		return cfg
	}
	cfg.Model = strings.TrimSpace(a.RunnerModel)

	var runner, model, effort string
	switch pass {
	case 1:
		runner, model, effort = a.Pass1Runner, a.Pass1Model, a.Pass1Effort
	case 2:
		runner, model, effort = a.Pass2Runner, a.Pass2Model, a.Pass2Effort
	case 3:
		runner, model, effort = a.Pass3Runner, a.Pass3Model, a.Pass3Effort
	default:
		return cfg
	}
	if r := strings.ToLower(strings.TrimSpace(runner)); r != "" {
		cfg.Runner = r
	}
	if m := strings.TrimSpace(model); m != "" {
		cfg.Model = m
	}
	if e := strings.ToLower(strings.TrimSpace(effort)); e != "" {
		cfg.Effort = e
	}
	return cfg
}

// EffectiveMode returns the normalized auto-review mode (default "shadow").
func (a *AutoReviewConfig) EffectiveMode() string {
	if a == nil {
		return DefaultAutoReviewMode
	}
	m := strings.ToLower(strings.TrimSpace(a.Mode))
	if m == "" {
		return DefaultAutoReviewMode
	}
	return m
}

// EffectivePollInterval returns the parsed polling interval (default 60s).
func (a *AutoReviewConfig) EffectivePollInterval() (time.Duration, error) {
	if a == nil {
		return DefaultAutoReviewPollInterval, nil
	}
	raw := strings.TrimSpace(a.PollInterval)
	if raw == "" {
		return DefaultAutoReviewPollInterval, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid poll_interval %q: %w", a.PollInterval, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("poll_interval must be > 0, got %s", d)
	}
	return d, nil
}

// EffectiveMaxConcurrency returns the max concurrent review worker count (default 2).
func (a *AutoReviewConfig) EffectiveMaxConcurrency() int {
	if a == nil || a.MaxConcurrency <= 0 {
		return DefaultAutoReviewMaxConcurrency
	}
	return a.MaxConcurrency
}

// EffectiveTimeout returns the per-PR review execution timeout (default 8m).
func (a *AutoReviewConfig) EffectiveTimeout() (time.Duration, error) {
	if a == nil {
		return DefaultAutoReviewTimeout, nil
	}
	raw := strings.TrimSpace(a.Timeout)
	if raw == "" {
		return DefaultAutoReviewTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout %q: %w", a.Timeout, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("timeout must be > 0, got %s", d)
	}
	return d, nil
}

// EffectiveSkipDrafts reports whether draft PRs are skipped (default true).
func (a *AutoReviewConfig) EffectiveSkipDrafts() bool {
	if a == nil || a.SkipDrafts == nil {
		return true
	}
	return *a.SkipDrafts
}

// EffectiveSkipBots reports whether bot-authored PRs are skipped (default true).
func (a *AutoReviewConfig) EffectiveSkipBots() bool {
	if a == nil || a.SkipBots == nil {
		return true
	}
	return *a.SkipBots
}

// EffectiveSkipExistingBefore parses the optional RFC3339 skip_existing_before timestamp.
func (a *AutoReviewConfig) EffectiveSkipExistingBefore() (time.Time, bool, error) {
	if a == nil {
		return time.Time{}, false, nil
	}
	raw := strings.TrimSpace(a.SkipExistingBefore)
	if raw == "" {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("invalid skip_existing_before %q (expected RFC3339): %w", a.SkipExistingBefore, err)
	}
	return t.UTC(), true, nil
}

// EffectiveMinSeverity returns the minimum finding severity to report (default "medium").
func (a *AutoReviewConfig) EffectiveMinSeverity() string {
	if a == nil {
		return DefaultAutoReviewMinSeverity
	}
	s := strings.ToLower(strings.TrimSpace(a.MinSeverity))
	if s == "" {
		return DefaultAutoReviewMinSeverity
	}
	return s
}

// EffectiveRunner returns the normalized CLI runner kind (default "agy").
func (a *AutoReviewConfig) EffectiveRunner() string {
	if a == nil {
		return DefaultAutoReviewRunner
	}
	r := strings.ToLower(strings.TrimSpace(a.Runner))
	if r == "" {
		return DefaultAutoReviewRunner
	}
	return r
}

// EffectiveMCPProfile returns the MCP wire profile query value (default "review").
func (a *AutoReviewConfig) EffectiveMCPProfile() string {
	if a == nil {
		return DefaultAutoReviewMCPProfile
	}
	p := strings.TrimSpace(a.MCPProfile)
	if p == "" {
		return DefaultAutoReviewMCPProfile
	}
	return p
}

// EffectiveOrgDiscovery reports whether org-wide PR discovery is enabled.
// When unset, defaults to true iff allowlist contains at least one concrete org/* wildcard.
func (a *AutoReviewConfig) EffectiveOrgDiscovery() bool {
	if a == nil {
		return false
	}
	if a.OrgDiscovery != nil {
		return *a.OrgDiscovery
	}
	return hasAllowlistOrgWildcard(a.Allowlist)
}

// EffectiveStaticAnalysisTimeout returns the parsed opt-in static-analysis
// pre-pass timeout (default 90s).
func (a *AutoReviewConfig) EffectiveStaticAnalysisTimeout() (time.Duration, error) {
	if a == nil {
		return DefaultAutoReviewStaticAnalysisTimeout, nil
	}
	raw := strings.TrimSpace(a.StaticAnalysisTimeout)
	if raw == "" {
		return DefaultAutoReviewStaticAnalysisTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid static_analysis_timeout %q: %w", a.StaticAnalysisTimeout, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("static_analysis_timeout must be > 0, got %s", d)
	}
	return d, nil
}

// EffectiveRetainDefenderGuards reports whether Pass 3 Defender persists
// GuardMemoryCandidate invariants for disproved findings. Defaults to true in
// shadow and comment modes, and false in dry_run mode.
func (a *AutoReviewConfig) EffectiveRetainDefenderGuards() bool {
	if a == nil {
		return true
	}
	if a.RetainDefenderGuards != nil {
		return *a.RetainDefenderGuards
	}
	return a.EffectiveMode() != AutoReviewModeDryRun
}

// Validate enforces fail-closed validation on all [auto_review] fields.
func (a *AutoReviewConfig) Validate() error {
	if a == nil {
		return nil
	}
	switch a.EffectiveMode() {
	case AutoReviewModeDryRun, AutoReviewModeShadow, AutoReviewModeComment:
	default:
		return fmt.Errorf("invalid mode %q (supported: %q, %q, %q)", a.Mode, AutoReviewModeDryRun, AutoReviewModeShadow, AutoReviewModeComment)
	}

	switch a.EffectivePipelineMode() {
	case AutoReviewPipelineSingle, AutoReviewPipelineMultipass:
	default:
		return fmt.Errorf("invalid pipeline_mode %q (supported: %q, %q)", a.PipelineMode, AutoReviewPipelineSingle, AutoReviewPipelineMultipass)
	}

	if err := validateAutoReviewRunner(a.EffectiveRunner(), a.RunnerBin); err != nil {
		return err
	}
	if e := strings.ToLower(strings.TrimSpace(a.RunnerEffort)); e != "" {
		if err := validateAutoReviewEffort("runner_effort", e); err != nil {
			return err
		}
	}
	if a.MaxFollowupRounds < 0 {
		return fmt.Errorf("max_followup_rounds must be >= 0, got %d", a.MaxFollowupRounds)
	}
	if a.MaxFollowupRounds > 0 && a.EffectivePipelineMode() == AutoReviewPipelineMultipass {
		return errors.New("max_followup_rounds is only supported when pipeline_mode = \"single\"")
	}
	passOverrides := []struct {
		pass   int
		runner string
		effort string
	}{
		{pass: 1, runner: a.Pass1Runner, effort: a.Pass1Effort},
		{pass: 2, runner: a.Pass2Runner, effort: a.Pass2Effort},
		{pass: 3, runner: a.Pass3Runner, effort: a.Pass3Effort},
	}
	for _, po := range passOverrides {
		if r := strings.ToLower(strings.TrimSpace(po.runner)); r != "" {
			if err := validateAutoReviewRunner(r, a.RunnerBin); err != nil {
				return fmt.Errorf("pass%d_runner: %w", po.pass, err)
			}
		}
		if e := strings.ToLower(strings.TrimSpace(po.effort)); e != "" {
			if err := validateAutoReviewEffort(fmt.Sprintf("pass%d_effort", po.pass), e); err != nil {
				return err
			}
		}
	}

	switch a.EffectiveMinSeverity() {
	case AutoReviewSeverityCritical, AutoReviewSeverityHigh, AutoReviewSeverityMedium, AutoReviewSeverityLow:
	default:
		return fmt.Errorf("invalid min_severity %q (supported: %q, %q, %q, %q)", a.MinSeverity, AutoReviewSeverityCritical, AutoReviewSeverityHigh, AutoReviewSeverityMedium, AutoReviewSeverityLow)
	}

	if _, err := a.EffectivePollInterval(); err != nil {
		return err
	}
	if _, err := a.EffectiveTimeout(); err != nil {
		return err
	}
	if _, err := a.EffectiveStaticAnalysisTimeout(); err != nil {
		return err
	}
	if a.MaxConcurrency < 0 {
		return fmt.Errorf("max_concurrency must be >= 0, got %d", a.MaxConcurrency)
	}
	if _, _, err := a.EffectiveSkipExistingBefore(); err != nil {
		return err
	}

	validAllow := 0
	for i, pat := range a.Allowlist {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		norm := normalizeAutoReviewPattern(pat)
		if err := validateRepoGlobPattern(norm); err != nil {
			return fmt.Errorf("invalid allowlist[%d] pattern %q: %w", i, pat, err)
		}
		validAllow++
	}
	for i, pat := range a.Denylist {
		if strings.TrimSpace(pat) == "" {
			continue
		}
		norm := normalizeAutoReviewPattern(pat)
		if err := validateRepoGlobPattern(norm); err != nil {
			return fmt.Errorf("invalid denylist[%d] pattern %q: %w", i, pat, err)
		}
	}
	if a.Enabled && validAllow == 0 {
		return errors.New("allowlist must contain at least one repo pattern when enabled = true")
	}
	return nil
}

func validateAutoReviewEffort(field, effort string) error {
	switch effort {
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return nil
	default:
		return fmt.Errorf("invalid %s %q (supported: \"minimal\", \"low\", \"medium\", \"high\", \"xhigh\", \"max\")", field, effort)
	}
}

func validateAutoReviewRunner(runner, runnerBin string) error {
	switch runner {
	case AutoReviewRunnerAgy, AutoReviewRunnerClaude, AutoReviewRunnerCodex, AutoReviewRunnerCodexAlpha, AutoReviewRunnerGemini, AutoReviewRunnerOpenCode, AutoReviewRunnerPi:
		return nil
	case AutoReviewRunnerCommand:
		if strings.TrimSpace(runnerBin) == "" {
			return errors.New("runner_bin is required when runner = \"command\"")
		}
		return nil
	default:
		return fmt.Errorf("invalid runner %q (supported: %q, %q, %q, %q, %q, %q, %q, %q)", runner, AutoReviewRunnerAgy, AutoReviewRunnerClaude, AutoReviewRunnerCodex, AutoReviewRunnerCodexAlpha, AutoReviewRunnerGemini, AutoReviewRunnerOpenCode, AutoReviewRunnerPi, AutoReviewRunnerCommand)
	}
}

func validateRepoGlobPattern(norm string) error {
	owner, repo, ok := strings.Cut(norm, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return errors.New(`expected "owner/repo" or "owner/*" glob pattern`)
	}
	if _, err := path.Match(norm, "org/repo"); err != nil {
		return err
	}
	return nil
}

func normalizeAutoReviewPattern(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimPrefix(s, "ssh://git@")
	s = strings.TrimPrefix(s, "git@github.com:")
	s = strings.TrimPrefix(s, "www.github.com/")
	s = strings.TrimPrefix(s, "github.com/")
	s = strings.TrimLeft(s, "/")
	for {
		prev := s
		s = strings.TrimRight(s, "/")
		s = strings.TrimSuffix(s, ".git")
		if s == prev {
			break
		}
	}
	return s
}

func hasAllowlistOrgWildcard(allowlist []string) bool {
	for _, pat := range allowlist {
		norm := normalizeAutoReviewPattern(pat)
		owner, repo, ok := strings.Cut(norm, "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
			continue
		}
		if hasUnescapedGlobMeta(owner) {
			continue
		}
		if hasUnescapedGlobMeta(repo) {
			return true
		}
	}
	return false
}

func hasUnescapedGlobMeta(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '*', '?', '[':
			return true
		}
	}
	return false
}

func decodeAutoReviewConfigJSON(data []byte) (*AutoReviewConfig, error) {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var a AutoReviewConfig
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "enabled":
			a.Enabled, fErr = jsoncodec.Bool(val, dt)
		case "mode":
			a.Mode, fErr = jsoncodec.String(val, dt, &scratch)
		case "pipeline_mode":
			a.PipelineMode, fErr = jsoncodec.String(val, dt, &scratch)
		case "allowlist":
			a.Allowlist, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "denylist":
			a.Denylist, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "poll_interval":
			a.PollInterval, fErr = jsoncodec.String(val, dt, &scratch)
		case "max_concurrency":
			a.MaxConcurrency, fErr = jsoncodec.Int(val, dt)
		case "timeout":
			a.Timeout, fErr = jsoncodec.String(val, dt, &scratch)
		case "skip_drafts":
			a.SkipDrafts, fErr = jsoncodec.BoolPtr(val, dt)
		case "skip_bots":
			a.SkipBots, fErr = jsoncodec.BoolPtr(val, dt)
		case "skip_existing_before":
			a.SkipExistingBefore, fErr = jsoncodec.String(val, dt, &scratch)
		case "min_severity":
			a.MinSeverity, fErr = jsoncodec.String(val, dt, &scratch)
		case "runner":
			a.Runner, fErr = jsoncodec.String(val, dt, &scratch)
		case "runner_bin":
			a.RunnerBin, fErr = jsoncodec.String(val, dt, &scratch)
		case "runner_prefix_args":
			a.RunnerPrefixArgs, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "runner_provider":
			a.RunnerProvider, fErr = jsoncodec.String(val, dt, &scratch)
		case "runner_model":
			a.RunnerModel, fErr = jsoncodec.String(val, dt, &scratch)
		case "runner_effort":
			a.RunnerEffort, fErr = jsoncodec.String(val, dt, &scratch)
		case "runner_extension":
			a.RunnerExtension, fErr = jsoncodec.String(val, dt, &scratch)
		case "runner_args":
			a.RunnerArgs, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "max_followup_rounds":
			a.MaxFollowupRounds, fErr = jsoncodec.Int(val, dt)
		case "pass1_runner":
			a.Pass1Runner, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass1_model":
			a.Pass1Model, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass1_effort":
			a.Pass1Effort, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass2_runner":
			a.Pass2Runner, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass2_model":
			a.Pass2Model, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass2_effort":
			a.Pass2Effort, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass3_runner":
			a.Pass3Runner, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass3_model":
			a.Pass3Model, fErr = jsoncodec.String(val, dt, &scratch)
		case "pass3_effort":
			a.Pass3Effort, fErr = jsoncodec.String(val, dt, &scratch)
		case "mcp_profile":
			a.MCPProfile, fErr = jsoncodec.String(val, dt, &scratch)
		case "org_discovery":
			a.OrgDiscovery, fErr = jsoncodec.BoolPtr(val, dt)
		case "static_analysis_enabled":
			a.StaticAnalysisEnabled, fErr = jsoncodec.Bool(val, dt)
		case "static_analysis_timeout":
			a.StaticAnalysisTimeout, fErr = jsoncodec.String(val, dt, &scratch)
		case "retain_defender_guards":
			a.RetainDefenderGuards, fErr = jsoncodec.BoolPtr(val, dt)
		case "webhook_secret_env":
			a.WebhookSecretEnv, fErr = jsoncodec.String(val, dt, &scratch)
		default:
			fErr = fmt.Errorf("unknown auto_review key %q", string(key))
		}
		return fErr
	})
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func setAutoReviewTOMLKey(a *AutoReviewConfig, key, valRaw string) error {
	switch key {
	case "enabled":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.enabled: %w", err)
		}
		a.Enabled = v
	case "mode":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.mode: %w", err)
		}
		a.Mode = v
	case "pipeline_mode":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pipeline_mode: %w", err)
		}
		a.PipelineMode = v
	case "allowlist":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.allowlist: %w", err)
		}
		a.Allowlist = v
	case "denylist":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.denylist: %w", err)
		}
		a.Denylist = v
	case "poll_interval":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.poll_interval: %w", err)
		}
		a.PollInterval = v
	case "max_concurrency":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.max_concurrency: %w", err)
		}
		a.MaxConcurrency = int(v)
	case "timeout":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.timeout: %w", err)
		}
		a.Timeout = v
	case "skip_drafts":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.skip_drafts: %w", err)
		}
		a.SkipDrafts = &v
	case "skip_bots":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.skip_bots: %w", err)
		}
		a.SkipBots = &v
	case "skip_existing_before":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.skip_existing_before: %w", err)
		}
		a.SkipExistingBefore = v
	case "min_severity":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.min_severity: %w", err)
		}
		a.MinSeverity = v
	case "runner":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner: %w", err)
		}
		a.Runner = v
	case "runner_bin":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner_bin: %w", err)
		}
		a.RunnerBin = v
	case "runner_prefix_args":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner_prefix_args: %w", err)
		}
		a.RunnerPrefixArgs = v
	case "runner_provider":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner_provider: %w", err)
		}
		a.RunnerProvider = v
	case "runner_model":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner_model: %w", err)
		}
		a.RunnerModel = v
	case "runner_effort":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner_effort: %w", err)
		}
		a.RunnerEffort = v
	case "runner_extension":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner_extension: %w", err)
		}
		a.RunnerExtension = v
	case "runner_args":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.runner_args: %w", err)
		}
		a.RunnerArgs = v
	case "max_followup_rounds":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.max_followup_rounds: %w", err)
		}
		a.MaxFollowupRounds = int(v)
	case "pass1_runner":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass1_runner: %w", err)
		}
		a.Pass1Runner = v
	case "pass1_model":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass1_model: %w", err)
		}
		a.Pass1Model = v
	case "pass1_effort":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass1_effort: %w", err)
		}
		a.Pass1Effort = v
	case "pass2_runner":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass2_runner: %w", err)
		}
		a.Pass2Runner = v
	case "pass2_model":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass2_model: %w", err)
		}
		a.Pass2Model = v
	case "pass2_effort":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass2_effort: %w", err)
		}
		a.Pass2Effort = v
	case "pass3_runner":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass3_runner: %w", err)
		}
		a.Pass3Runner = v
	case "pass3_model":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass3_model: %w", err)
		}
		a.Pass3Model = v
	case "pass3_effort":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.pass3_effort: %w", err)
		}
		a.Pass3Effort = v
	case "mcp_profile":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.mcp_profile: %w", err)
		}
		a.MCPProfile = v
	case "org_discovery":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.org_discovery: %w", err)
		}
		a.OrgDiscovery = &v
	case "static_analysis_enabled":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.static_analysis_enabled: %w", err)
		}
		a.StaticAnalysisEnabled = v
	case "static_analysis_timeout":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.static_analysis_timeout: %w", err)
		}
		a.StaticAnalysisTimeout = v
	case "retain_defender_guards":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.retain_defender_guards: %w", err)
		}
		a.RetainDefenderGuards = &v
	case "webhook_secret_env":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("auto_review.webhook_secret_env: %w", err)
		}
		a.WebhookSecretEnv = strings.TrimSpace(v)
	default:
		return fmt.Errorf("unknown auto_review key %q", key)
	}
	return nil
}

func writeAutoReviewTOML(b *strings.Builder, a AutoReviewConfig) {
	fmt.Fprintf(b, "enabled = %t\n", a.Enabled)
	if strings.TrimSpace(a.Mode) != "" {
		fmt.Fprintf(b, "mode = %s\n", strconv.Quote(a.Mode))
	}
	if strings.TrimSpace(a.PipelineMode) != "" {
		fmt.Fprintf(b, "pipeline_mode = %s\n", strconv.Quote(a.PipelineMode))
	}
	if len(a.Allowlist) > 0 {
		fmt.Fprintf(b, "allowlist = %s\n", formatTOMLOrderedStringArray(a.Allowlist))
	}
	if len(a.Denylist) > 0 {
		fmt.Fprintf(b, "denylist = %s\n", formatTOMLOrderedStringArray(a.Denylist))
	}
	if strings.TrimSpace(a.PollInterval) != "" {
		fmt.Fprintf(b, "poll_interval = %s\n", strconv.Quote(a.PollInterval))
	}
	if a.MaxConcurrency != 0 {
		fmt.Fprintf(b, "max_concurrency = %d\n", a.MaxConcurrency)
	}
	if strings.TrimSpace(a.Timeout) != "" {
		fmt.Fprintf(b, "timeout = %s\n", strconv.Quote(a.Timeout))
	}
	if a.SkipDrafts != nil {
		fmt.Fprintf(b, "skip_drafts = %t\n", *a.SkipDrafts)
	}
	if a.SkipBots != nil {
		fmt.Fprintf(b, "skip_bots = %t\n", *a.SkipBots)
	}
	if strings.TrimSpace(a.SkipExistingBefore) != "" {
		fmt.Fprintf(b, "skip_existing_before = %s\n", strconv.Quote(a.SkipExistingBefore))
	}
	if strings.TrimSpace(a.MinSeverity) != "" {
		fmt.Fprintf(b, "min_severity = %s\n", strconv.Quote(a.MinSeverity))
	}
	if strings.TrimSpace(a.Runner) != "" {
		fmt.Fprintf(b, "runner = %s\n", strconv.Quote(a.Runner))
	}
	if strings.TrimSpace(a.RunnerBin) != "" {
		fmt.Fprintf(b, "runner_bin = %s\n", strconv.Quote(a.RunnerBin))
	}
	if len(a.RunnerPrefixArgs) > 0 {
		fmt.Fprintf(b, "runner_prefix_args = %s\n", formatTOMLOrderedStringArray(a.RunnerPrefixArgs))
	}
	if strings.TrimSpace(a.RunnerProvider) != "" {
		fmt.Fprintf(b, "runner_provider = %s\n", strconv.Quote(a.RunnerProvider))
	}
	if strings.TrimSpace(a.RunnerModel) != "" {
		fmt.Fprintf(b, "runner_model = %s\n", strconv.Quote(a.RunnerModel))
	}
	if strings.TrimSpace(a.RunnerEffort) != "" {
		fmt.Fprintf(b, "runner_effort = %s\n", strconv.Quote(a.RunnerEffort))
	}
	if strings.TrimSpace(a.RunnerExtension) != "" {
		fmt.Fprintf(b, "runner_extension = %s\n", strconv.Quote(a.RunnerExtension))
	}
	if len(a.RunnerArgs) > 0 {
		fmt.Fprintf(b, "runner_args = %s\n", formatTOMLOrderedStringArray(a.RunnerArgs))
	}
	if a.MaxFollowupRounds > 0 {
		fmt.Fprintf(b, "max_followup_rounds = %d\n", a.MaxFollowupRounds)
	}
	if strings.TrimSpace(a.Pass1Runner) != "" {
		fmt.Fprintf(b, "pass1_runner = %s\n", strconv.Quote(a.Pass1Runner))
	}
	if strings.TrimSpace(a.Pass1Model) != "" {
		fmt.Fprintf(b, "pass1_model = %s\n", strconv.Quote(a.Pass1Model))
	}
	if strings.TrimSpace(a.Pass1Effort) != "" {
		fmt.Fprintf(b, "pass1_effort = %s\n", strconv.Quote(a.Pass1Effort))
	}
	if strings.TrimSpace(a.Pass2Runner) != "" {
		fmt.Fprintf(b, "pass2_runner = %s\n", strconv.Quote(a.Pass2Runner))
	}
	if strings.TrimSpace(a.Pass2Model) != "" {
		fmt.Fprintf(b, "pass2_model = %s\n", strconv.Quote(a.Pass2Model))
	}
	if strings.TrimSpace(a.Pass2Effort) != "" {
		fmt.Fprintf(b, "pass2_effort = %s\n", strconv.Quote(a.Pass2Effort))
	}
	if strings.TrimSpace(a.Pass3Runner) != "" {
		fmt.Fprintf(b, "pass3_runner = %s\n", strconv.Quote(a.Pass3Runner))
	}
	if strings.TrimSpace(a.Pass3Model) != "" {
		fmt.Fprintf(b, "pass3_model = %s\n", strconv.Quote(a.Pass3Model))
	}
	if strings.TrimSpace(a.Pass3Effort) != "" {
		fmt.Fprintf(b, "pass3_effort = %s\n", strconv.Quote(a.Pass3Effort))
	}
	if strings.TrimSpace(a.MCPProfile) != "" {
		fmt.Fprintf(b, "mcp_profile = %s\n", strconv.Quote(a.MCPProfile))
	}
	if a.OrgDiscovery != nil {
		fmt.Fprintf(b, "org_discovery = %t\n", *a.OrgDiscovery)
	}
	if a.StaticAnalysisEnabled {
		fmt.Fprintf(b, "static_analysis_enabled = %t\n", a.StaticAnalysisEnabled)
	}
	if strings.TrimSpace(a.StaticAnalysisTimeout) != "" {
		fmt.Fprintf(b, "static_analysis_timeout = %s\n", strconv.Quote(a.StaticAnalysisTimeout))
	}
	if a.RetainDefenderGuards != nil {
		fmt.Fprintf(b, "retain_defender_guards = %t\n", *a.RetainDefenderGuards)
	}
	if strings.TrimSpace(a.WebhookSecretEnv) != "" {
		fmt.Fprintf(b, "webhook_secret_env = %s\n", strconv.Quote(strings.TrimSpace(a.WebhookSecretEnv)))
	}
}
