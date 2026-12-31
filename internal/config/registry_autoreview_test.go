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

func TestAutoReviewConfig_PipelineModeSingleOnly(t *testing.T) {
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

	if !(&AutoReviewConfig{PipelineMode: AutoReviewPipelineSingle}).Configured() {
		t.Fatal("Configured() = false for pipeline_mode=single, want true")
	}

	// Explicit pipeline_mode = "single" remains accepted for config compatibility
	// and round-trips through TOML and JSON.
	tomlSrc := `
[auto_review]
enabled = true
allowlist = ["github.com/tree-db/*"]
pipeline_mode = "single"
runner = "pi"
runner_provider = "openai-codex"
runner_model = "gpt-6.2-sol"
runner_effort = "medium"
max_followup_rounds = 2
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
	if ar.EffectivePipelineMode() != AutoReviewPipelineSingle {
		t.Fatalf("EffectivePipelineMode() = %q, want %q", ar.EffectivePipelineMode(), AutoReviewPipelineSingle)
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

	// Validation fails closed on retired multipass and unknown pipeline_mode values.
	for _, badMode := range []string{"multipass", "swarm"} {
		if err := (&AutoReviewConfig{PipelineMode: badMode}).Validate(); err == nil {
			t.Fatalf("Validate(pipeline_mode=%q) succeeded, want error", badMode)
		}
	}

	// Retired per-pass TOML/JSON keys fail closed as unknown keys.
	for _, key := range []string{"pass1_model", "pass1_effort", "pass2_model", "pass2_effort"} {
		if _, err := ParseRegistryTOML("[auto_review]\n" + key + " = \"x\"\n"); err == nil {
			t.Fatalf("expected ParseRegistryTOML to reject retired key %q", key)
		}
		var out RegistryConfig
		if err := decodeRegistryConfigJSON([]byte(`{"auto_review":{"`+key+`":"x"}}`), &out); err == nil {
			t.Fatalf("expected decodeRegistryConfigJSON to reject retired key %q", key)
		}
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

func TestAutoReviewConfig_RepoPriorityTiers(t *testing.T) {
	// Defaults and EffectiveLowPriorityMaxConcurrency clamping.
	var nilCfg *AutoReviewConfig
	if got := nilCfg.EffectiveLowPriorityMaxConcurrency(); got != 1 {
		t.Fatalf("nil.EffectiveLowPriorityMaxConcurrency() = %d, want 1", got)
	}
	effCases := []struct {
		name string
		cfg  AutoReviewConfig
		want int
	}{
		{name: "default maxC=2 unset low", cfg: AutoReviewConfig{}, want: 1},
		{name: "maxC=1 unset low never deadlocks", cfg: AutoReviewConfig{MaxConcurrency: 1}, want: 1},
		{name: "maxC=2 unset low reserves 1", cfg: AutoReviewConfig{MaxConcurrency: 2}, want: 1},
		{name: "maxC=4 unset low reserves 1", cfg: AutoReviewConfig{MaxConcurrency: 4}, want: 3},
		{name: "maxC=4 explicit low=1", cfg: AutoReviewConfig{MaxConcurrency: 4, LowPriorityMaxConcurrency: 1}, want: 1},
		{name: "maxC=4 explicit low=2", cfg: AutoReviewConfig{MaxConcurrency: 4, LowPriorityMaxConcurrency: 2}, want: 2},
		{name: "maxC=2 explicit low>maxC clamped", cfg: AutoReviewConfig{MaxConcurrency: 2, LowPriorityMaxConcurrency: 5}, want: 2},
		{name: "maxC=1 explicit low>maxC clamped", cfg: AutoReviewConfig{MaxConcurrency: 1, LowPriorityMaxConcurrency: 3}, want: 1},
	}
	for _, tc := range effCases {
		if got := tc.cfg.EffectiveLowPriorityMaxConcurrency(); got != tc.want {
			t.Fatalf("%s: EffectiveLowPriorityMaxConcurrency() = %d, want %d", tc.name, got, tc.want)
		}
	}

	// Configured() reflects each new field individually.
	if !(&AutoReviewConfig{HighPriorityRepos: []string{"tree-db/treedb"}}).Configured() {
		t.Fatal("Configured() = false for high_priority_repos, want true")
	}
	if !(&AutoReviewConfig{LowPriorityRepos: []string{"tree-db/rusty-gopher"}}).Configured() {
		t.Fatal("Configured() = false for low_priority_repos, want true")
	}
	if !(&AutoReviewConfig{LowPriorityMaxConcurrency: 1}).Configured() {
		t.Fatal("Configured() = false for low_priority_max_concurrency, want true")
	}

	// TOML and JSON round-trip.
	tomlSrc := `
[auto_review]
enabled = true
mode = "shadow"
allowlist = ["github.com/tree-db/*"]
high_priority_repos = ["github.com/tree-db/treedb", "tree-db/treedb-repo-mcp"]
low_priority_repos = ["github.com/tree-db/rusty-gopher", "tree-db/archive-*"]
max_concurrency = 3
low_priority_max_concurrency = 1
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
	wantHigh := []string{"github.com/tree-db/treedb", "tree-db/treedb-repo-mcp"}
	wantLow := []string{"github.com/tree-db/rusty-gopher", "tree-db/archive-*"}
	if !reflect.DeepEqual(ar.HighPriorityRepos, wantHigh) {
		t.Fatalf("HighPriorityRepos = %#v, want %#v", ar.HighPriorityRepos, wantHigh)
	}
	if !reflect.DeepEqual(ar.LowPriorityRepos, wantLow) {
		t.Fatalf("LowPriorityRepos = %#v, want %#v", ar.LowPriorityRepos, wantLow)
	}
	if ar.LowPriorityMaxConcurrency != 1 {
		t.Fatalf("LowPriorityMaxConcurrency = %d, want 1", ar.LowPriorityMaxConcurrency)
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

	// Fail-closed validation errors.
	invalidCases := []struct {
		name string
		cfg  AutoReviewConfig
	}{
		{name: "negative low_priority_max_concurrency", cfg: AutoReviewConfig{LowPriorityMaxConcurrency: -1}},
		{name: "malformed high_priority_repos glob", cfg: AutoReviewConfig{HighPriorityRepos: []string{"tree-db/[bad"}}},
		{name: "high_priority_repos missing slash", cfg: AutoReviewConfig{HighPriorityRepos: []string{"tree-db"}}},
		{name: "high_priority_repos empty normalized", cfg: AutoReviewConfig{HighPriorityRepos: []string{"https://github.com/"}}},
		{name: "malformed low_priority_repos glob", cfg: AutoReviewConfig{LowPriorityRepos: []string{"tree-db/[bad"}}},
		{name: "low_priority_repos missing slash", cfg: AutoReviewConfig{LowPriorityRepos: []string{"tree-db"}}},
		{name: "low_priority_repos 3 segments", cfg: AutoReviewConfig{LowPriorityRepos: []string{"tree-db/a/b"}}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate(%+v) succeeded, want error", tc.cfg)
			}
		})
	}

	// Type errors in TOML/JSON fail closed.
	if _, err := ParseRegistryTOML("[auto_review]\nlow_priority_max_concurrency = \"one\"\n"); err == nil {
		t.Fatal("expected error for non-integer low_priority_max_concurrency in TOML")
	}
	if _, err := ParseRegistryTOML("[auto_review]\nhigh_priority_repos = \"tree-db/treedb\"\n"); err == nil {
		t.Fatal("expected error for non-array high_priority_repos in TOML")
	}
	var out RegistryConfig
	if err := decodeRegistryConfigJSON([]byte(`{"auto_review":{"low_priority_max_concurrency":"one"}}`), &out); err == nil {
		t.Fatal("expected error for non-integer low_priority_max_concurrency in JSON")
	}
	if err := decodeRegistryConfigJSON([]byte(`{"auto_review":{"low_priority_repos":"tree-db/rusty-gopher"}}`), &out); err == nil {
		t.Fatal("expected error for non-array low_priority_repos in JSON")
	}
}

func TestExampleReposCodexTOML_LoadsAndValidates(t *testing.T) {
	examplePath := filepath.Join("..", "..", "examples", "pr-review-demo", "repos.codex.example.toml")
	reg, err := LoadRegistry(examplePath)
	if err != nil {
		t.Fatalf("LoadRegistry(%s): %v", examplePath, err)
	}
	if reg.HTTPAddr != "127.0.0.1:7337" {
		t.Fatalf("http_addr = %q, want 127.0.0.1:7337", reg.HTTPAddr)
	}
	if !reg.AllowRepoAdmin {
		t.Fatalf("expected allow_repo_admin = true in starter Codex template")
	}
	if reg.AutoReview == nil {
		t.Fatalf("expected [auto_review] section in starter Codex template")
	}
	ar := reg.AutoReview
	if err := ar.Validate(); err != nil {
		t.Fatalf("AutoReview.Validate(): %v", err)
	}
	if !ar.Enabled {
		t.Fatalf("expected auto_review.enabled = true")
	}
	if ar.EffectiveMode() != AutoReviewModeShadow {
		t.Fatalf("mode = %q, want %q", ar.EffectiveMode(), AutoReviewModeShadow)
	}
	if ar.EffectiveRunner() != AutoReviewRunnerCodex {
		t.Fatalf("runner = %q, want %q", ar.EffectiveRunner(), AutoReviewRunnerCodex)
	}
	if ar.RunnerProvider != "" {
		t.Fatalf("runner_provider = %q, want empty for codex runner", ar.RunnerProvider)
	}
	if ar.RunnerEffort != "medium" {
		t.Fatalf("runner_effort = %q, want medium", ar.RunnerEffort)
	}
	if ar.MaxFollowupRounds != 2 {
		t.Fatalf("max_followup_rounds = %d, want 2", ar.MaxFollowupRounds)
	}
	if ar.EffectiveMCPProfile() != DefaultAutoReviewMCPProfile {
		t.Fatalf("mcp_profile = %q, want %q", ar.EffectiveMCPProfile(), DefaultAutoReviewMCPProfile)
	}
	if _, _, _, err := ResolveRepoConfigs(reg, "/tmp/repos.toml"); err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
}
