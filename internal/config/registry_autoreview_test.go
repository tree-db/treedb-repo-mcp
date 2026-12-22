package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func boolPtr(v bool) *bool { return &v }

func TestRegistryAutoReviewConfig_TOMLAndJSONRoundTrip(t *testing.T) {
	tomlSrc := `
http_addr = "127.0.0.1:7337"
allow_repo_admin = true

[auto_review]
enabled = true
mode = "comment"
allowlist = [
  "github.com/tree-db/*",
  "https://github.com/snissn/gomap",
]
denylist = ["github.com/tree-db/treedb-scratch"]
poll_interval = "45s"
max_concurrency = 4
timeout = "10m"
skip_drafts = false
skip_bots = false
skip_existing_before = "2026-12-14T12:00:00Z"
min_severity = "high"
runner = "codex-alpha"
runner_bin = "/usr/local/bin/npx"
runner_prefix_args = ["--yes", "@openai/codex@alpha", "--no-daemon"]
runner_model = "gpt-6.3-astra"
runner_args = ["--dangerously-bypass-approvals-and-sandbox", "-c", "model_reasoning_effort=\"medium\""]
mcp_profile = "review"
org_discovery = false

[[repos]]
name = "tree-db/treedb-repo-mcp"
path = "/tmp/treedb-repo-mcp"
`

	reg, err := ParseRegistryTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.AutoReview == nil {
		t.Fatalf("expected reg.AutoReview != nil")
	}
	ar := reg.AutoReview
	if err := ar.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	if !ar.Enabled || ar.Mode != "comment" || ar.PollInterval != "45s" || ar.MaxConcurrency != 4 || ar.Timeout != "10m" {
		t.Fatalf("unexpected core fields: %+v", *ar)
	}
	if ar.EffectiveSkipDrafts() || ar.EffectiveSkipBots() || ar.EffectiveOrgDiscovery() {
		t.Fatalf("explicit false pointers not preserved: skip_drafts=%v skip_bots=%v org_discovery=%v",
			ar.EffectiveSkipDrafts(), ar.EffectiveSkipBots(), ar.EffectiveOrgDiscovery())
	}
	if ar.SkipExistingBefore != "2026-12-14T12:00:00Z" || ar.MinSeverity != "high" ||
		ar.Runner != "codex-alpha" || ar.RunnerBin != "/usr/local/bin/npx" ||
		ar.RunnerModel != "gpt-6.3-astra" || ar.MCPProfile != "review" {
		t.Fatalf("unexpected runner/filter fields: %+v", *ar)
	}
	wantPrefixArgs := []string{"--yes", "@openai/codex@alpha", "--no-daemon"}
	if !reflect.DeepEqual(ar.RunnerPrefixArgs, wantPrefixArgs) {
		t.Fatalf("runner_prefix_args = %#v, want %#v (order must be preserved)", ar.RunnerPrefixArgs, wantPrefixArgs)
	}
	wantAllow := []string{"github.com/tree-db/*", "https://github.com/snissn/gomap"}
	if !reflect.DeepEqual(ar.Allowlist, wantAllow) {
		t.Fatalf("allowlist = %#v, want %#v", ar.Allowlist, wantAllow)
	}
	wantDeny := []string{"github.com/tree-db/treedb-scratch"}
	if !reflect.DeepEqual(ar.Denylist, wantDeny) {
		t.Fatalf("denylist = %#v, want %#v", ar.Denylist, wantDeny)
	}
	wantArgs := []string{"--dangerously-bypass-approvals-and-sandbox", "-c", `model_reasoning_effort="medium"`}
	if !reflect.DeepEqual(ar.RunnerArgs, wantArgs) {
		t.Fatalf("runner_args = %#v, want %#v (order must be preserved)", ar.RunnerArgs, wantArgs)
	}

	// Format back to TOML and re-parse.
	formatted := FormatRegistryTOML(reg)
	if !strings.Contains(formatted, "[auto_review]\n") {
		t.Fatalf("formatted TOML missing [auto_review] section:\n%s", formatted)
	}
	reparsed, err := ParseRegistryTOML(formatted)
	if err != nil {
		t.Fatalf("re-parse formatted TOML: %v", err)
	}
	if !reflect.DeepEqual(reparsed.AutoReview, reg.AutoReview) {
		t.Fatalf("TOML round-trip mismatch:\n got: %#v\nwant: %#v", reparsed.AutoReview, reg.AutoReview)
	}

	// SaveRegistry + LoadRegistry JSON round-trip via jsoncodec.
	jsonPath := filepath.Join(t.TempDir(), "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if !reflect.DeepEqual(loadedJSON.AutoReview, reg.AutoReview) {
		t.Fatalf("JSON round-trip mismatch:\n got: %#v\nwant: %#v", loadedJSON.AutoReview, reg.AutoReview)
	}
}

func TestRegistryAutoReviewConfig_AddAndRemoveRepoPreservesSection(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatalf("mkdir repoA: %v", err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatalf("mkdir repoB: %v", err)
	}

	regPath := filepath.Join(tmp, "repos.toml")
	initial := RegistryConfig{
		HTTPAddr:       "127.0.0.1:7337",
		AllowRepoAdmin: true,
		AutoReview: &AutoReviewConfig{
			Enabled:        true,
			Mode:           "shadow",
			Allowlist:      []string{"github.com/tree-db/*"},
			Denylist:       []string{"tree-db/archive-*"},
			PollInterval:   "60s",
			MaxConcurrency: 2,
			Timeout:        "8m",
			SkipDrafts:     boolPtr(true),
			SkipBots:       boolPtr(false),
			MinSeverity:    "medium",
			Runner:         "agy",
			MCPProfile:     "review",
		},
		Repos: []RepoEntry{
			{Name: "tree-db/repo-a", Path: repoA, DataDir: filepath.Join(tmp, "data-a")},
		},
	}
	if err := SaveRegistry(regPath, initial); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}

	// Dynamic register_repo path uses AddRepoToRegistry; [auto_review] MUST survive intact.
	updated, _, err := AddRepoToRegistry(regPath, RepoEntry{
		Name:    "tree-db/repo-b",
		Path:    repoB,
		DataDir: filepath.Join(tmp, "data-b"),
	})
	if err != nil {
		t.Fatalf("AddRepoToRegistry: %v", err)
	}
	if !reflect.DeepEqual(updated.AutoReview, initial.AutoReview) {
		t.Fatalf("AddRepoToRegistry stripped/altered AutoReview:\n got: %#v\nwant: %#v", updated.AutoReview, initial.AutoReview)
	}

	reloaded, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry after AddRepoToRegistry: %v", err)
	}
	if !reflect.DeepEqual(reloaded.AutoReview, initial.AutoReview) {
		t.Fatalf("reloaded AutoReview mismatch after AddRepoToRegistry:\n got: %#v\nwant: %#v", reloaded.AutoReview, initial.AutoReview)
	}

	// RemoveRepoFromRegistry must also preserve [auto_review].
	if _, _, err := RemoveRepoFromRegistry(regPath, "tree-db/repo-b"); err != nil {
		t.Fatalf("RemoveRepoFromRegistry: %v", err)
	}
	reloadedAfterRemove, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry after RemoveRepoFromRegistry: %v", err)
	}
	if !reflect.DeepEqual(reloadedAfterRemove.AutoReview, initial.AutoReview) {
		t.Fatalf("reloaded AutoReview mismatch after RemoveRepoFromRegistry:\n got: %#v\nwant: %#v", reloadedAfterRemove.AutoReview, initial.AutoReview)
	}
}

func TestAutoReviewConfig_Defaults(t *testing.T) {
	var cfg AutoReviewConfig
	if err := cfg.Validate(); err != nil {
		t.Fatalf("zero AutoReviewConfig should be valid (disabled): %v", err)
	}
	if cfg.EffectiveMode() != "shadow" {
		t.Fatalf("EffectiveMode() = %q, want shadow", cfg.EffectiveMode())
	}
	if poll, err := cfg.EffectivePollInterval(); err != nil || poll != 60*time.Second {
		t.Fatalf("EffectivePollInterval() = %v, %v; want 60s", poll, err)
	}
	if cfg.EffectiveMaxConcurrency() != 2 {
		t.Fatalf("EffectiveMaxConcurrency() = %d, want 2", cfg.EffectiveMaxConcurrency())
	}
	if timeout, err := cfg.EffectiveTimeout(); err != nil || timeout != 8*time.Minute {
		t.Fatalf("EffectiveTimeout() = %v, %v; want 8m", timeout, err)
	}
	if !cfg.EffectiveSkipDrafts() {
		t.Fatalf("EffectiveSkipDrafts() = false, want true")
	}
	if !cfg.EffectiveSkipBots() {
		t.Fatalf("EffectiveSkipBots() = false, want true")
	}
	if cfg.EffectiveMinSeverity() != "medium" {
		t.Fatalf("EffectiveMinSeverity() = %q, want medium", cfg.EffectiveMinSeverity())
	}
	if cfg.EffectiveRunner() != "agy" {
		t.Fatalf("EffectiveRunner() = %q, want agy", cfg.EffectiveRunner())
	}
	if cfg.EffectiveMCPProfile() != "review" {
		t.Fatalf("EffectiveMCPProfile() = %q, want review", cfg.EffectiveMCPProfile())
	}
	if cfg.EffectiveOrgDiscovery() {
		t.Fatalf("EffectiveOrgDiscovery() with empty allowlist = true, want false")
	}

	exactOnly := AutoReviewConfig{Allowlist: []string{"github.com/tree-db/treedb"}}
	if exactOnly.EffectiveOrgDiscovery() {
		t.Fatalf("EffectiveOrgDiscovery() with exact repo allowlist = true, want false")
	}

	wildcard := AutoReviewConfig{Allowlist: []string{"github.com/tree-db/*"}}
	if !wildcard.EffectiveOrgDiscovery() {
		t.Fatalf("EffectiveOrgDiscovery() with org/* wildcard = false, want true")
	}

	wildcardDisabled := AutoReviewConfig{
		Allowlist:    []string{"github.com/tree-db/*"},
		OrgDiscovery: boolPtr(false),
	}
	if wildcardDisabled.EffectiveOrgDiscovery() {
		t.Fatalf("EffectiveOrgDiscovery() with explicit false = true, want false")
	}
}

func TestAutoReviewConfig_ValidationFailClosed(t *testing.T) {
	cases := []struct {
		name string
		cfg  AutoReviewConfig
	}{
		{
			name: "enabled with empty allowlist",
			cfg:  AutoReviewConfig{Enabled: true},
		},
		{
			name: "enabled with whitespace allowlist",
			cfg:  AutoReviewConfig{Enabled: true, Allowlist: []string{"   "}},
		},
		{
			name: "invalid mode",
			cfg:  AutoReviewConfig{Mode: "approve"},
		},
		{
			name: "invalid runner",
			cfg:  AutoReviewConfig{Runner: "gpt-magic"},
		},
		{
			name: "command runner without runner_bin",
			cfg:  AutoReviewConfig{Runner: "command"},
		},
		{
			name: "invalid min_severity",
			cfg:  AutoReviewConfig{MinSeverity: "nit"},
		},
		{
			name: "invalid poll_interval syntax",
			cfg:  AutoReviewConfig{PollInterval: "notaduration"},
		},
		{
			name: "zero poll_interval",
			cfg:  AutoReviewConfig{PollInterval: "0s"},
		},
		{
			name: "negative poll_interval",
			cfg:  AutoReviewConfig{PollInterval: "-10s"},
		},
		{
			name: "invalid timeout syntax",
			cfg:  AutoReviewConfig{Timeout: "forever"},
		},
		{
			name: "zero timeout",
			cfg:  AutoReviewConfig{Timeout: "0s"},
		},
		{
			name: "negative timeout",
			cfg:  AutoReviewConfig{Timeout: "-1m"},
		},
		{
			name: "negative max_concurrency",
			cfg:  AutoReviewConfig{MaxConcurrency: -1},
		},
		{
			name: "invalid skip_existing_before",
			cfg:  AutoReviewConfig{SkipExistingBefore: "2026-12-14"},
		},
		{
			name: "malformed allowlist glob",
			cfg:  AutoReviewConfig{Allowlist: []string{"tree-db/[unclosed"}},
		},
		{
			name: "allowlist missing slash",
			cfg:  AutoReviewConfig{Enabled: true, Allowlist: []string{"tree-db"}},
		},
		{
			name: "malformed denylist glob",
			cfg:  AutoReviewConfig{Denylist: []string{"tree-db/[unclosed"}},
		},
		{
			name: "nonblank denylist normalizing to empty",
			cfg:  AutoReviewConfig{Allowlist: []string{"tree-db/*"}, Denylist: []string{"https://github.com/"}},
		},
		{
			name: "nonblank allowlist normalizing to empty",
			cfg:  AutoReviewConfig{Allowlist: []string{"https://github.com/"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate(%+v) succeeded; want error", tc.cfg)
			}
		})
	}

	// Unknown TOML key must fail closed.
	if _, err := ParseRegistryTOML("[auto_review]\nunknown_key = true\n"); err == nil {
		t.Fatalf("expected error for unknown TOML key in [auto_review]")
	}

	// Unknown JSON key must fail closed.
	var reg RegistryConfig
	if err := decodeRegistryConfigJSON([]byte(`{"auto_review":{"bogus":1}}`), &reg); err == nil {
		t.Fatalf("expected error for unknown JSON key in auto_review")
	}
}

func TestAutoReviewConfig_StaticAnalysisValidation(t *testing.T) {
	var def AutoReviewConfig
	if def.StaticAnalysisEnabled {
		t.Fatalf("StaticAnalysisEnabled default = true, want false")
	}
	if def.Configured() {
		t.Fatalf("zero AutoReviewConfig.Configured() = true, want false")
	}
	if d, err := def.EffectiveStaticAnalysisTimeout(); err != nil || d != DefaultAutoReviewStaticAnalysisTimeout {
		t.Fatalf("EffectiveStaticAnalysisTimeout() = %v, %v; want %v, nil", d, err, DefaultAutoReviewStaticAnalysisTimeout)
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("Validate(default) unexpected error: %v", err)
	}

	enabledOnly := AutoReviewConfig{StaticAnalysisEnabled: true}
	if !enabledOnly.Configured() {
		t.Fatalf("Configured() = false when StaticAnalysisEnabled=true, want true")
	}
	timeoutOnly := AutoReviewConfig{StaticAnalysisTimeout: "45s"}
	if !timeoutOnly.Configured() {
		t.Fatalf("Configured() = false when StaticAnalysisTimeout set, want true")
	}
	if d, err := timeoutOnly.EffectiveStaticAnalysisTimeout(); err != nil || d != 45*time.Second {
		t.Fatalf("EffectiveStaticAnalysisTimeout() = %v, %v; want 45s, nil", d, err)
	}

	// TOML and JSON round-trip.
	tomlSrc := `
[auto_review]
enabled = true
allowlist = ["github.com/tree-db/*"]
static_analysis_enabled = true
static_analysis_timeout = "45s"
`
	reg, err := ParseRegistryTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.AutoReview == nil || !reg.AutoReview.StaticAnalysisEnabled || reg.AutoReview.StaticAnalysisTimeout != "45s" {
		t.Fatalf("unexpected parsed AutoReview: %#v", reg.AutoReview)
	}
	if err := reg.AutoReview.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}

	formatted := FormatRegistryTOML(reg)
	reparsed, err := ParseRegistryTOML(formatted)
	if err != nil {
		t.Fatalf("re-parse TOML: %v", err)
	}
	if !reflect.DeepEqual(reparsed.AutoReview, reg.AutoReview) {
		t.Fatalf("TOML round-trip mismatch:\n got: %#v\nwant: %#v", reparsed.AutoReview, reg.AutoReview)
	}

	jsonPath := filepath.Join(t.TempDir(), "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if !reflect.DeepEqual(loadedJSON.AutoReview, reg.AutoReview) {
		t.Fatalf("JSON round-trip mismatch:\n got: %#v\nwant: %#v", loadedJSON.AutoReview, reg.AutoReview)
	}

	// Invalid values fail closed.
	invalidCases := []struct {
		name string
		cfg  AutoReviewConfig
	}{
		{name: "bad syntax", cfg: AutoReviewConfig{StaticAnalysisTimeout: "soon"}},
		{name: "zero timeout", cfg: AutoReviewConfig{StaticAnalysisTimeout: "0s"}},
		{name: "negative timeout", cfg: AutoReviewConfig{StaticAnalysisTimeout: "-10s"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate(%+v) succeeded, want error", tc.cfg)
			}
		})
	}
	if _, err := ParseRegistryTOML("[auto_review]\nstatic_analysis_enabled = \"yes\"\n"); err == nil {
		t.Fatalf("expected error for non-bool static_analysis_enabled in TOML")
	}
	if _, err := ParseRegistryTOML("[auto_review]\nstatic_analysis_timeout = 123\n"); err == nil {
		t.Fatalf("expected error for non-string static_analysis_timeout in TOML")
	}
	if err := decodeRegistryConfigJSON([]byte(`{"auto_review":{"static_analysis_enabled":"yes"}}`), &reg); err == nil {
		t.Fatalf("expected error for non-bool static_analysis_enabled in JSON")
	}
	if err := decodeRegistryConfigJSON([]byte(`{"auto_review":{"static_analysis_timeout":123}}`), &reg); err == nil {
		t.Fatalf("expected error for non-string static_analysis_timeout in JSON")
	}
}

func TestAutoReviewConfig_PerPassOverrides(t *testing.T) {
	var def AutoReviewConfig
	if def.EffectivePipelineMode() != AutoReviewPipelineSingle {
		t.Fatalf("EffectivePipelineMode() default = %q, want %q", def.EffectivePipelineMode(), AutoReviewPipelineSingle)
	}
	if def.Configured() {
		t.Fatalf("zero AutoReviewConfig.Configured() = true, want false")
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("Validate(default) unexpected error: %v", err)
	}

	// Fallback to top-level Runner/RunnerModel when pass overrides are unset.
	base := AutoReviewConfig{
		Runner:      "codex-alpha",
		RunnerModel: "gpt-6.3-astra",
	}
	for _, pass := range []int{1, 2, 3, 99} {
		got := base.EffectivePassConfig(pass)
		want := PassConfig{Runner: "codex-alpha", Model: "gpt-6.3-astra"}
		if got != want {
			t.Fatalf("EffectivePassConfig(%d) = %+v, want %+v", pass, got, want)
		}
	}

	// Configured() detects pipeline_mode and any per-pass field.
	for name, cfg := range map[string]AutoReviewConfig{
		"pipeline_mode": {PipelineMode: "multipass"},
		"pass1_runner":  {Pass1Runner: "claude"},
		"pass1_model":   {Pass1Model: "claude-opus-4-6"},
		"pass1_effort":  {Pass1Effort: "low"},
		"pass2_runner":  {Pass2Runner: "codex"},
		"pass2_model":   {Pass2Model: "gpt-6.3-astra"},
		"pass2_effort":  {Pass2Effort: "xhigh"},
		"pass3_runner":  {Pass3Runner: "gemini"},
		"pass3_model":   {Pass3Model: "gemini-3-pro"},
		"pass3_effort":  {Pass3Effort: "high"},
	} {
		if !cfg.Configured() {
			t.Fatalf("Configured() = false for %s, want true", name)
		}
	}

	// TOML and JSON round-trip with mixed overrides and fallbacks.
	tomlSrc := `
[auto_review]
enabled = true
allowlist = ["github.com/tree-db/*"]
pipeline_mode = "multipass"
runner = "codex-alpha"
runner_model = "gpt-6.3-astra"
pass1_runner = "claude"
pass1_model = "claude-sonnet-4-6"
pass1_effort = "medium"
pass2_effort = "xhigh"
pass3_runner = "gemini"
pass3_model = "gemini-3-pro"
pass3_effort = "HIGH"
`
	reg, err := ParseRegistryTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	ar := reg.AutoReview
	if ar == nil {
		t.Fatal("expected AutoReview != nil")
	}
	if err := ar.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	if ar.EffectivePipelineMode() != AutoReviewPipelineMultipass {
		t.Fatalf("EffectivePipelineMode() = %q, want %q", ar.EffectivePipelineMode(), AutoReviewPipelineMultipass)
	}
	if got, want := ar.EffectivePassConfig(1), (PassConfig{Runner: "claude", Model: "claude-sonnet-4-6", Effort: "medium"}); got != want {
		t.Fatalf("EffectivePassConfig(1) = %+v, want %+v", got, want)
	}
	if got, want := ar.EffectivePassConfig(2), (PassConfig{Runner: "codex-alpha", Model: "gpt-6.3-astra", Effort: "xhigh"}); got != want {
		t.Fatalf("EffectivePassConfig(2) = %+v, want %+v", got, want)
	}
	if got, want := ar.EffectivePassConfig(3), (PassConfig{Runner: "gemini", Model: "gemini-3-pro", Effort: "high"}); got != want {
		t.Fatalf("EffectivePassConfig(3) = %+v, want %+v", got, want)
	}

	formatted := FormatRegistryTOML(reg)
	reparsed, err := ParseRegistryTOML(formatted)
	if err != nil {
		t.Fatalf("re-parse TOML: %v", err)
	}
	if !reflect.DeepEqual(reparsed.AutoReview, ar) {
		t.Fatalf("TOML round-trip mismatch:\n got: %#v\nwant: %#v", reparsed.AutoReview, ar)
	}

	jsonPath := filepath.Join(t.TempDir(), "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if !reflect.DeepEqual(loadedJSON.AutoReview, ar) {
		t.Fatalf("JSON round-trip mismatch:\n got: %#v\nwant: %#v", loadedJSON.AutoReview, ar)
	}

	// Validation fails closed on invalid pipeline_mode, pass runners, and efforts.
	invalidCases := []struct {
		name string
		cfg  AutoReviewConfig
	}{
		{name: "invalid pipeline_mode", cfg: AutoReviewConfig{PipelineMode: "swarm"}},
		{name: "invalid pass1_runner", cfg: AutoReviewConfig{Pass1Runner: "bogus"}},
		{name: "pass2_runner command without runner_bin", cfg: AutoReviewConfig{Pass2Runner: "command"}},
		{name: "invalid pass3_runner", cfg: AutoReviewConfig{Pass3Runner: "bogus"}},
		{name: "invalid pass1_effort", cfg: AutoReviewConfig{Pass1Effort: "turbo"}},
		{name: "invalid pass2_effort", cfg: AutoReviewConfig{Pass2Effort: "extreme"}},
		{name: "invalid pass3_effort", cfg: AutoReviewConfig{Pass3Effort: "ultra"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate(%+v) succeeded, want error", tc.cfg)
			}
		})
	}
}

func TestAutoReviewConfig_RetainDefenderGuards(t *testing.T) {
	var nilCfg *AutoReviewConfig
	if !nilCfg.EffectiveRetainDefenderGuards() {
		t.Fatalf("nil EffectiveRetainDefenderGuards() = false, want true")
	}

	// Default is true in shadow and comment modes, false in dry_run mode.
	cases := []struct {
		mode string
		want bool
	}{
		{mode: "", want: true},
		{mode: AutoReviewModeShadow, want: true},
		{mode: AutoReviewModeComment, want: true},
		{mode: AutoReviewModeDryRun, want: false},
	}
	for _, tc := range cases {
		cfg := AutoReviewConfig{Mode: tc.mode}
		if got := cfg.EffectiveRetainDefenderGuards(); got != tc.want {
			t.Fatalf("mode %q: EffectiveRetainDefenderGuards() = %t, want %t", tc.mode, got, tc.want)
		}
	}

	// Explicit override wins over mode default.
	f := false
	tr := true
	if (&AutoReviewConfig{Mode: AutoReviewModeShadow, RetainDefenderGuards: &f}).EffectiveRetainDefenderGuards() {
		t.Fatalf("explicit false in shadow mode should return false")
	}
	if !(&AutoReviewConfig{Mode: AutoReviewModeDryRun, RetainDefenderGuards: &tr}).EffectiveRetainDefenderGuards() {
		t.Fatalf("explicit true in dry_run mode should return true")
	}
	if !(&AutoReviewConfig{RetainDefenderGuards: &f}).Configured() {
		t.Fatalf("Configured() = false when RetainDefenderGuards is set, want true")
	}

	// TOML and JSON round-trip.
	tomlSrc := `
[auto_review]
enabled = true
mode = "dry_run"
allowlist = ["tree-db/*"]
retain_defender_guards = true
`
	reg, err := ParseRegistryTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.AutoReview == nil || reg.AutoReview.RetainDefenderGuards == nil || !*reg.AutoReview.RetainDefenderGuards {
		t.Fatalf("TOML retain_defender_guards not parsed: %#v", reg.AutoReview)
	}
	reparsed, err := ParseRegistryTOML(FormatRegistryTOML(reg))
	if err != nil {
		t.Fatalf("re-parse TOML: %v", err)
	}
	if !reflect.DeepEqual(reparsed.AutoReview, reg.AutoReview) {
		t.Fatalf("TOML round-trip mismatch:\n got: %#v\nwant: %#v", reparsed.AutoReview, reg.AutoReview)
	}

	jsonPath := filepath.Join(t.TempDir(), "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	if !reflect.DeepEqual(loadedJSON.AutoReview, reg.AutoReview) {
		t.Fatalf("JSON round-trip mismatch:\n got: %#v\nwant: %#v", loadedJSON.AutoReview, reg.AutoReview)
	}

	// Non-bool fails closed in TOML and JSON.
	if _, err := ParseRegistryTOML("[auto_review]\nretain_defender_guards = \"yes\"\n"); err == nil {
		t.Fatalf("expected error for non-bool retain_defender_guards in TOML")
	}
	if err := decodeRegistryConfigJSON([]byte(`{"auto_review":{"retain_defender_guards":"yes"}}`), &reg); err == nil {
		t.Fatalf("expected error for non-bool retain_defender_guards in JSON")
	}
}

func TestAutoReviewConfig_PiRunnerFieldsAndValidation(t *testing.T) {
	tomlSrc := `
[auto_review]
enabled = true
mode = "shadow"
allowlist = ["tree-db/*"]
runner = "pi"
runner_provider = "openai-codex"
runner_model = "gpt-5.4"
runner_effort = "high"
runner_extension = "/opt/pi-treedb/dist/index.js"
max_followup_rounds = 2
`
	reg, err := ParseRegistryTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseRegistryTOML pi: %v", err)
	}
	ar := reg.AutoReview
	if ar == nil || ar.Runner != AutoReviewRunnerPi || ar.RunnerProvider != "openai-codex" ||
		ar.RunnerModel != "gpt-5.4" || ar.RunnerEffort != "high" ||
		ar.RunnerExtension != "/opt/pi-treedb/dist/index.js" || ar.MaxFollowupRounds != 2 {
		t.Fatalf("unexpected parsed pi AutoReviewConfig: %#v", ar)
	}
	reparsed, err := ParseRegistryTOML(FormatRegistryTOML(reg))
	if err != nil {
		t.Fatalf("re-parse TOML pi: %v", err)
	}
	if !reflect.DeepEqual(reparsed.AutoReview, ar) {
		t.Fatalf("TOML round-trip mismatch:\n got: %#v\nwant: %#v", reparsed.AutoReview, ar)
	}

	jsonPath := filepath.Join(t.TempDir(), "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry JSON pi: %v", err)
	}
	loadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON pi: %v", err)
	}
	if !reflect.DeepEqual(loadedJSON.AutoReview, ar) {
		t.Fatalf("JSON round-trip mismatch:\n got: %#v\nwant: %#v", loadedJSON.AutoReview, ar)
	}

	if err := (&AutoReviewConfig{Runner: AutoReviewRunnerPi, RunnerEffort: "extreme"}).Validate(); err == nil {
		t.Fatal("expected error for invalid runner_effort")
	}
	if err := (&AutoReviewConfig{Runner: AutoReviewRunnerPi, MaxFollowupRounds: -1}).Validate(); err == nil {
		t.Fatal("expected error for negative max_followup_rounds")
	}
	if err := (&AutoReviewConfig{Runner: AutoReviewRunnerPi, PipelineMode: AutoReviewPipelineMultipass, MaxFollowupRounds: 1}).Validate(); err == nil {
		t.Fatal("expected error for max_followup_rounds with pipeline_mode=multipass")
	}
	if !(&AutoReviewConfig{RunnerProvider: "openrouter"}).Configured() {
		t.Fatal("expected Configured() = true when runner_provider is set")
	}
	if !(&AutoReviewConfig{RunnerEffort: "low"}).Configured() {
		t.Fatal("expected Configured() = true when runner_effort is set")
	}
	if !(&AutoReviewConfig{RunnerExtension: "/ext.js"}).Configured() {
		t.Fatal("expected Configured() = true when runner_extension is set")
	}
	if !(&AutoReviewConfig{MaxFollowupRounds: 1}).Configured() {
		t.Fatal("expected Configured() = true when max_followup_rounds is set")
	}
}
