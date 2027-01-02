package autoreview

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

type fakeFileInfo struct {
	name  string
	size  int64
	isDir bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() os.FileMode  { return 0o600 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.isDir }
func (f fakeFileInfo) Sys() any           { return nil }

func makeTestPreflightEnv(home string, envVars map[string]string, bins map[string]string, files map[string]fakeFileInfo) PreflightEnv {
	return PreflightEnv{
		HomeDir: home,
		LookupEnv: func(k string) (string, bool) {
			v, ok := envVars[k]
			return v, ok
		},
		LookPath: func(bin string) (string, error) {
			if p, ok := bins[bin]; ok {
				return p, nil
			}
			return "", errors.New("not found")
		},
		Stat: func(p string) (os.FileInfo, error) {
			if fi, ok := files[filepath.Clean(p)]; ok {
				return fi, nil
			}
			return nil, os.ErrNotExist
		},
	}
}

func TestInspectRunnerReadiness_CodexAuthAndBinaryMatrix(t *testing.T) {
	home := "/fake/home"

	t.Run("codex_oauth_file_default_home", func(t *testing.T) {
		env := makeTestPreflightEnv(
			home,
			nil,
			map[string]string{"codex": "/usr/local/bin/codex"},
			map[string]fakeFileInfo{
				filepath.Join(home, ".codex", "auth.json"): {name: "auth.json", size: 256},
			},
		)
		got := InspectRunnerReadiness("codex", "", env)
		if got.Runner != "codex" || got.Binary != "codex" || !got.BinaryFound || !got.AuthReady || !got.Ready || got.AuthSource != "codex_oauth_file" {
			t.Fatalf("unexpected codex oauth readiness: %+v", got)
		}
		if got.Hint != "" {
			t.Fatalf("expected empty hint when ready, got %q", got.Hint)
		}
	})

	t.Run("codex_custom_CODEX_HOME_overrides_default", func(t *testing.T) {
		customHome := "/custom/codex-home"
		env := makeTestPreflightEnv(
			home,
			map[string]string{"CODEX_HOME": customHome},
			map[string]string{"codex": "/usr/local/bin/codex"},
			map[string]fakeFileInfo{
				filepath.Join(customHome, "auth.json"): {name: "auth.json", size: 128},
			},
		)
		got := InspectRunnerReadiness("codex", "", env)
		if !got.AuthReady || got.AuthSource != "codex_oauth_file" || !got.Ready {
			t.Fatalf("expected CODEX_HOME auth.json ready, got %+v", got)
		}

		// When CODEX_HOME is set and lacks auth.json, default ~/.codex/auth.json must NOT be used.
		envMissing := makeTestPreflightEnv(
			home,
			map[string]string{"CODEX_HOME": customHome},
			map[string]string{"codex": "/usr/local/bin/codex"},
			map[string]fakeFileInfo{
				filepath.Join(home, ".codex", "auth.json"): {name: "auth.json", size: 128},
			},
		)
		gotMissing := InspectRunnerReadiness("codex", "", envMissing)
		if gotMissing.AuthReady || gotMissing.AuthSource != "missing" || gotMissing.Ready {
			t.Fatalf("expected CODEX_HOME without auth.json to report missing auth, got %+v", gotMissing)
		}
	})

	t.Run("codex_empty_auth_file_ignored", func(t *testing.T) {
		env := makeTestPreflightEnv(
			home,
			nil,
			map[string]string{"codex": "/usr/local/bin/codex"},
			map[string]fakeFileInfo{
				filepath.Join(home, ".codex", "auth.json"): {name: "auth.json", size: 0},
			},
		)
		got := InspectRunnerReadiness("codex", "", env)
		if got.AuthReady || got.AuthSource != "missing" || got.Ready {
			t.Fatalf("expected 0-byte auth.json to be treated as missing, got %+v", got)
		}
	})

	t.Run("codex_OPENAI_API_KEY_and_CODEX_API_KEY", func(t *testing.T) {
		const secretOpenAI = "sk-test-super-secret-openai-value-999"
		envOpenAI := makeTestPreflightEnv(
			home,
			map[string]string{"OPENAI_API_KEY": secretOpenAI},
			map[string]string{"codex": "/usr/local/bin/codex"},
			nil,
		)
		got := InspectRunnerReadiness("codex", "", envOpenAI)
		if !got.AuthReady || got.AuthSource != "env:OPENAI_API_KEY" || !got.Ready {
			t.Fatalf("expected env:OPENAI_API_KEY ready, got %+v", got)
		}

		const secretCodex = "codex-secret-token-value-888"
		envCodex := makeTestPreflightEnv(
			home,
			map[string]string{"CODEX_API_KEY": secretCodex},
			map[string]string{"npx": "/usr/local/bin/npx"},
			nil,
		)
		gotAlpha := InspectRunnerReadiness("codex-alpha", "", envCodex)
		if gotAlpha.Binary != "npx" || !gotAlpha.BinaryFound || !gotAlpha.AuthReady || gotAlpha.AuthSource != "env:CODEX_API_KEY" || !gotAlpha.Ready {
			t.Fatalf("expected codex-alpha env:CODEX_API_KEY ready, got %+v", gotAlpha)
		}

		// Verify serialized JSON never leaks secret env values.
		raw, err := jsoncodec.Marshal(struct {
			Codex      RunnerReadiness `json:"codex"`
			CodexAlpha RunnerReadiness `json:"codex_alpha"`
		}{Codex: got, CodexAlpha: gotAlpha})
		if err != nil {
			t.Fatalf("jsoncodec.Marshal: %v", err)
		}
		if strings.Contains(string(raw), secretOpenAI) || strings.Contains(string(raw), secretCodex) {
			t.Fatalf("serialized RunnerReadiness leaked secret token: %s", string(raw))
		}
	})

	t.Run("codex_missing_binary_and_missing_auth", func(t *testing.T) {
		env := makeTestPreflightEnv(home, nil, nil, nil)
		got := InspectRunnerReadiness("codex", "", env)
		if got.BinaryFound || got.AuthReady || got.Ready || got.AuthSource != "missing" {
			t.Fatalf("expected missing binary + auth, got %+v", got)
		}
		if !strings.Contains(got.Hint, "codex login") || !strings.Contains(got.Hint, "OPENAI_API_KEY") {
			t.Fatalf("expected actionable codex hint, got %q", got.Hint)
		}
	})
}

func TestInspectRunnerReadiness_OtherBuiltinRunners(t *testing.T) {
	home := "/fake/home"

	t.Run("pi_auth_file_and_env_override", func(t *testing.T) {
		env := makeTestPreflightEnv(
			home,
			map[string]string{"PI_CODING_AGENT_DIR": "~/custom-pi"},
			map[string]string{"pi": "/usr/local/bin/pi"},
			map[string]fakeFileInfo{
				filepath.Join(home, "custom-pi", "auth.json"): {name: "auth.json", size: 64},
			},
		)
		got := InspectRunnerReadiness("pi", "", env)
		if !got.Ready || got.AuthSource != "pi_auth_file" {
			t.Fatalf("expected pi_auth_file ready, got %+v", got)
		}

		envKey := makeTestPreflightEnv(
			home,
			map[string]string{"OPENROUTER_API_KEY": "sk-or-secret-test"},
			map[string]string{"pi": "/usr/local/bin/pi"},
			nil,
		)
		gotKey := InspectRunnerReadiness("pi", "", envKey)
		if !gotKey.Ready || gotKey.AuthSource != "env:OPENROUTER_API_KEY" {
			t.Fatalf("expected pi env:OPENROUTER_API_KEY ready, got %+v", gotKey)
		}
	})

	t.Run("claude_gemini_opencode_agy_command", func(t *testing.T) {
		env := makeTestPreflightEnv(
			home,
			map[string]string{
				"ANTHROPIC_API_KEY": "sk-ant-secret",
				"GEMINI_API_KEY":    "AIza-secret",
				"OPENAI_API_KEY":    "sk-openai-secret",
			},
			map[string]string{
				"claude":      "/usr/local/bin/claude",
				"gemini":      "/usr/local/bin/gemini",
				"opencode":    "/usr/local/bin/opencode",
				"agy":         "/usr/local/bin/agy",
				"/opt/my-rev": "/opt/my-rev",
			},
			map[string]fakeFileInfo{
				filepath.Join(home, ".claude", ".credentials.json"): {name: ".credentials.json", size: 42},
				filepath.Join(home, ".gemini", "oauth_creds.json"):  {name: "oauth_creds.json", size: 42},
				filepath.Join(home, ".gemini", "antigravity-cli"):   {name: "antigravity-cli", isDir: true},
			},
		)

		claudeGot := InspectRunnerReadiness("claude", "", env)
		if !claudeGot.Ready || claudeGot.AuthSource != "claude_credentials_file" {
			t.Fatalf("unexpected claude readiness: %+v", claudeGot)
		}
		geminiGot := InspectRunnerReadiness("gemini", "", env)
		if !geminiGot.Ready || geminiGot.AuthSource != "gemini_oauth_file" {
			t.Fatalf("unexpected gemini readiness: %+v", geminiGot)
		}
		opencodeGot := InspectRunnerReadiness("opencode", "", env)
		if !opencodeGot.Ready || opencodeGot.AuthSource != "env:OPENAI_API_KEY" {
			t.Fatalf("unexpected opencode readiness: %+v", opencodeGot)
		}
		agyGot := InspectRunnerReadiness("agy", "", env)
		if !agyGot.Ready || agyGot.AuthSource != "agy_profile_dir" {
			t.Fatalf("unexpected agy readiness: %+v", agyGot)
		}
		cmdGot := InspectRunnerReadiness("command", "/opt/my-rev", env)
		if !cmdGot.Ready || !cmdGot.BinaryFound || cmdGot.AuthSource != "custom" {
			t.Fatalf("unexpected command readiness: %+v", cmdGot)
		}
	})
}

func TestPreflight_InspectAllRunnersReadiness_DeterministicOrderAndActiveBin(t *testing.T) {
	home := "/fake/home"
	env := makeTestPreflightEnv(
		home,
		map[string]string{"OPENAI_API_KEY": "sk-secret-never-return"},
		map[string]string{"/opt/custom-codex": "/opt/custom-codex"},
		nil,
	)
	activeCfg := &config.AutoReviewConfig{
		Enabled:   true,
		Runner:    "codex",
		RunnerBin: "/opt/custom-codex",
	}

	got := InspectAllRunnersReadiness(env, activeCfg)
	wantOrder := []string{"codex", "pi", "claude", "gemini", "opencode", "agy", "codex-alpha"}
	if len(got) != len(wantOrder) {
		t.Fatalf("got %d runners, want %d: %+v", len(got), len(wantOrder), got)
	}
	for i, want := range wantOrder {
		if got[i].Runner != want {
			t.Fatalf("runner[%d] = %q, want %q", i, got[i].Runner, want)
		}
	}
	if got[0].Binary != "/opt/custom-codex" || !got[0].BinaryFound || !got[0].Ready {
		t.Fatalf("expected activeCfg.RunnerBin applied to codex, got %+v", got[0])
	}
}

func TestPreflight_InspectAutoReviewPreflight_WarningsAndNoSecretLeak(t *testing.T) {
	home := t.TempDir()
	// Write a real auth.json with a sentinel secret to guarantee preflight NEVER reads or serializes file contents.
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const fileSecret = "eyJhbGciOiJSUzI1NiJ9.REAL_DISK_SECRET_TOKEN_DO_NOT_READ"
	if err := os.WriteFile(filepath.Join(codexDir, "auth.json"), []byte(`{"access_token":"`+fileSecret+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const envSecret = "sk-env-secret-do-not-leak-777"
	env := PreflightEnv{
		HomeDir: home,
		LookupEnv: func(k string) (string, bool) {
			if k == "OPENAI_API_KEY" {
				return envSecret, true
			}
			return "", false
		},
		LookPath: func(bin string) (string, error) {
			if bin == "codex" {
				return "/usr/local/bin/codex", nil
			}
			return "", errors.New("not found")
		},
		Stat: os.Stat,
	}

	// Case 1: missing http_addr + runner_provider on codex + implicit org_discovery via org/* without allow_repo_admin.
	reg := &config.RegistryConfig{
		HTTPAddr:       "",
		AllowRepoAdmin: false,
		AutoReview: &config.AutoReviewConfig{
			Enabled:        true,
			Runner:         "codex",
			RunnerProvider: "openai",
			Allowlist:      []string{"acme/*"},
		},
	}

	pf := InspectAutoReviewPreflight(reg, env)
	if !pf.Enabled {
		t.Fatalf("expected Enabled=true")
	}
	if pf.HTTPAddrSet || pf.HTTPWarning == "" {
		t.Fatalf("expected HTTPAddrSet=false and non-empty HTTPWarning, got %+v", pf)
	}
	if !pf.ActiveRunner.Ready || pf.ActiveRunner.AuthSource != "codex_oauth_file" {
		t.Fatalf("expected active codex runner ready via codex_oauth_file, got %+v", pf.ActiveRunner)
	}
	joinedWarnings := strings.Join(pf.ConfigWarnings, "\n")
	if !strings.Contains(joinedWarnings, "runner_provider") {
		t.Fatalf("expected runner_provider warning on codex, got %v", pf.ConfigWarnings)
	}
	if !strings.Contains(joinedWarnings, "org_discovery") || !strings.Contains(joinedWarnings, "allow_repo_admin") {
		t.Fatalf("expected org_discovery + allow_repo_admin warning, got %v", pf.ConfigWarnings)
	}

	raw, err := jsoncodec.Marshal(pf)
	if err != nil {
		t.Fatalf("jsoncodec.Marshal(pf): %v", err)
	}
	if strings.Contains(string(raw), fileSecret) || strings.Contains(string(raw), envSecret) {
		t.Fatalf("AutoReviewPreflight JSON leaked secret token: %s", string(raw))
	}

	// Case 2: explicit org_discovery=false suppresses org_discovery warning; runner=pi allows runner_provider; http_addr set clears HTTPWarning.
	orgFalse := false
	regClean := &config.RegistryConfig{
		HTTPAddr:       "127.0.0.1:7337",
		AllowRepoAdmin: false,
		AutoReview: &config.AutoReviewConfig{
			Enabled:        true,
			Runner:         "pi",
			RunnerProvider: "openai",
			Allowlist:      []string{"acme/*"},
			OrgDiscovery:   &orgFalse,
		},
	}
	pfClean := InspectAutoReviewPreflight(regClean, env)
	if !pfClean.HTTPAddrSet || pfClean.HTTPWarning != "" {
		t.Fatalf("expected clean HTTP preflight, got %+v", pfClean)
	}
	if len(pfClean.ConfigWarnings) != 0 {
		t.Fatalf("expected zero config warnings for pi + org_discovery=false, got %v", pfClean.ConfigWarnings)
	}

	// Case 3: nil registry must not panic.
	pfNil := InspectAutoReviewPreflight(nil, env)
	if pfNil.Enabled || pfNil.HTTPAddrSet || pfNil.HTTPWarning != "" || len(pfNil.Runners) != 7 {
		t.Fatalf("unexpected nil registry preflight: %+v", pfNil)
	}

	// Case 4: explicit org_discovery=true without allow_repo_admin warns even without wildcard allowlist.
	orgTrue := true
	pfExplicitOrg := InspectAutoReviewPreflight(&config.RegistryConfig{
		HTTPAddr:       "127.0.0.1:7337",
		AllowRepoAdmin: false,
		AutoReview: &config.AutoReviewConfig{
			Enabled:      true,
			Runner:       "codex",
			Allowlist:    []string{"acme/app"},
			OrgDiscovery: &orgTrue,
		},
	}, env)
	if !strings.Contains(strings.Join(pfExplicitOrg.ConfigWarnings, "\n"), "org_discovery") {
		t.Fatalf("expected org_discovery warning when explicit org_discovery=true without allow_repo_admin, got %v", pfExplicitOrg.ConfigWarnings)
	}
}

func TestInspectRunnerReadiness_PiProviderCredentials(t *testing.T) {
	home := "/fake/home"

	t.Run("openai_codex_is_oauth_only_rejects_OPENAI_API_KEY_without_auth_json", func(t *testing.T) {
		env := makeTestPreflightEnv(
			home,
			map[string]string{"OPENAI_API_KEY": "sk-openai-only-secret"},
			map[string]string{"pi": "/usr/local/bin/pi"},
			nil,
		)
		got := InspectRunnerReadinessWithProvider("pi", "", "openai-codex", env)
		if got.AuthReady || got.Ready || got.AuthSource != "missing" {
			t.Fatalf("expected openai-codex without auth.json to require OAuth, got %+v", got)
		}
		if !strings.Contains(got.Hint, "openai-codex") || !strings.Contains(got.Hint, "auth.json") {
			t.Fatalf("expected actionable openai-codex OAuth hint, got %q", got.Hint)
		}

		// With auth.json present, openai-codex is ready.
		envWithAuth := makeTestPreflightEnv(
			home,
			map[string]string{"OPENAI_API_KEY": "sk-openai-only-secret"},
			map[string]string{"pi": "/usr/local/bin/pi"},
			map[string]fakeFileInfo{
				filepath.Join(home, ".pi", "agent", "auth.json"): {name: "auth.json", size: 64},
			},
		)
		gotReady := InspectRunnerReadinessWithProvider("pi", "", "openai-codex", envWithAuth)
		if !gotReady.AuthReady || !gotReady.Ready || gotReady.AuthSource != "pi_auth_file" {
			t.Fatalf("expected openai-codex with auth.json ready, got %+v", gotReady)
		}
	})

	t.Run("explicit_provider_rejects_unrelated_api_key_and_accepts_matching_key", func(t *testing.T) {
		envWrong := makeTestPreflightEnv(
			home,
			map[string]string{"OPENAI_API_KEY": "sk-openai-secret"},
			map[string]string{"pi": "/usr/local/bin/pi"},
			nil,
		)
		gotWrong := InspectRunnerReadinessWithProvider("pi", "", "anthropic", envWrong)
		if gotWrong.AuthReady || gotWrong.Ready || gotWrong.AuthSource != "missing" {
			t.Fatalf("expected anthropic provider to reject OPENAI_API_KEY, got %+v", gotWrong)
		}
		if !strings.Contains(gotWrong.Hint, "ANTHROPIC_API_KEY") {
			t.Fatalf("expected ANTHROPIC_API_KEY in hint, got %q", gotWrong.Hint)
		}

		envRight := makeTestPreflightEnv(
			home,
			map[string]string{"ANTHROPIC_API_KEY": "sk-ant-secret"},
			map[string]string{"pi": "/usr/local/bin/pi"},
			nil,
		)
		gotRight := InspectRunnerReadinessWithProvider("pi", "", "anthropic", envRight)
		if !gotRight.AuthReady || !gotRight.Ready || gotRight.AuthSource != "env:ANTHROPIC_API_KEY" {
			t.Fatalf("expected anthropic provider with ANTHROPIC_API_KEY ready, got %+v", gotRight)
		}

		// InspectAutoReviewPreflight and InspectAllRunnersReadiness must propagate RunnerProvider.
		reg := &config.RegistryConfig{
			HTTPAddr: "127.0.0.1:7337",
			AutoReview: &config.AutoReviewConfig{
				Enabled:        true,
				Runner:         "pi",
				RunnerProvider: "openai-codex",
			},
		}
		pf := InspectAutoReviewPreflight(reg, envWrong)
		if pf.ActiveRunner.AuthReady || pf.ActiveRunner.Ready || pf.Ready {
			t.Fatalf("expected preflight active pi/openai-codex runner to be unready without auth.json, got %+v", pf.ActiveRunner)
		}
		for _, rr := range pf.Runners {
			if rr.Runner == "pi" && (rr.AuthReady || rr.Ready) {
				t.Fatalf("expected InspectAllRunnersReadiness pi entry to respect active RunnerProvider, got %+v", rr)
			}
		}
	})
}

func TestPreflight_BinaryPathSemanticsAndMTLSBlocker(t *testing.T) {
	home := "/fake/home"

	t.Run("tilde_runner_bin_is_not_expanded_and_fails_probe", func(t *testing.T) {
		env := makeTestPreflightEnv(
			home,
			map[string]string{"OPENAI_API_KEY": "sk-secret"},
			map[string]string{
				filepath.Join(home, "bin", "pi"): filepath.Join(home, "bin", "pi"),
			},
			nil,
		)
		got := InspectRunnerReadiness("pi", "~/bin/pi", env)
		if got.BinaryFound || got.Ready {
			t.Fatalf("expected unexpanded ~/bin/pi NOT to be approved, got %+v", got)
		}
		if !strings.Contains(got.Hint, "absolute path") {
			t.Fatalf("expected absolute path hint for ~/bin/pi, got %q", got.Hint)
		}
	})

	t.Run("relative_runner_bin_reports_unverified_hint_and_config_warning", func(t *testing.T) {
		env := makeTestPreflightEnv(home, nil, nil, nil)
		got := InspectRunnerReadiness("command", "./bin/review", env)
		if got.BinaryFound || got.Ready || !IsRelativeRunnerBin(got.Binary) {
			t.Fatalf("expected unverified relative binary ./bin/review, got %+v", got)
		}
		if !strings.Contains(got.Hint, "relative path") || !strings.Contains(got.Hint, "absolute path") {
			t.Fatalf("expected relative-path recommendation hint, got %q", got.Hint)
		}

		pf := InspectAutoReviewPreflight(&config.RegistryConfig{
			HTTPAddr: "127.0.0.1:7337",
			AutoReview: &config.AutoReviewConfig{
				Enabled:   true,
				Runner:    "command",
				RunnerBin: "./bin/review",
			},
		}, env)
		if !strings.Contains(strings.Join(pf.ConfigWarnings, "\n"), "relative path") {
			t.Fatalf("expected config warning for relative runner_bin, got %v", pf.ConfigWarnings)
		}
	})

	t.Run("mtls_require_client_cert_blocks_auto_review", func(t *testing.T) {
		env := makeTestPreflightEnv(
			home,
			map[string]string{"OPENAI_API_KEY": "sk-secret"},
			map[string]string{"codex": "/usr/local/bin/codex"},
			nil,
		)
		reg := &config.RegistryConfig{
			HTTPAddr: "127.0.0.1:7337",
			TLS: &config.TLSConfig{
				CertFile:          "/etc/treedb/server.crt",
				KeyFile:           "/etc/treedb/server.key",
				ClientCAFile:      "/etc/treedb/ca.crt",
				RequireClientCert: true,
			},
			AutoReview: &config.AutoReviewConfig{
				Enabled:   true,
				Runner:    "codex",
				Allowlist: []string{"acme/app"},
			},
		}
		pf := InspectAutoReviewPreflight(reg, env)
		if !pf.HTTPBlocked || pf.HTTPError == "" || pf.Ready {
			t.Fatalf("expected mTLS RequireClientCert to mark HTTPBlocked=true and Ready=false, got %+v", pf)
		}
		if !strings.Contains(pf.HTTPError, "require_client_cert") {
			t.Fatalf("expected HTTPError to mention require_client_cert, got %q", pf.HTTPError)
		}
	})

	t.Run("pi_auth_path_shared_expansion_and_realhome_precedence", func(t *testing.T) {
		customPi := filepath.Join(home, "custom-pi")
		lookup := func(k string) (string, bool) {
			if k == "PI_CODING_AGENT_DIR" {
				return "~/custom-pi", true
			}
			return "", false
		}
		wantExpanded := filepath.Join(customPi, "auth.json")
		if got := resolvePiAuthFilePath("", home, lookup); got != wantExpanded {
			t.Fatalf("preflight resolvePiAuthFilePath=%q, want %q", got, wantExpanded)
		}
		r := &CLIRunner{}
		env := []string{"HOME=" + home, "PI_CODING_AGENT_DIR=~/custom-pi"}
		if got := r.resolvePiAuthPath(env); got != wantExpanded {
			t.Fatalf("runtime resolvePiAuthPath=%q, want %q", got, wantExpanded)
		}
		overrideHome := filepath.Join(t.TempDir(), "real-home")
		rOverride := &CLIRunner{RealHome: overrideHome}
		wantOverride := filepath.Join(overrideHome, ".pi", "agent", "auth.json")
		if got := rOverride.resolvePiAuthPath(env); got != wantOverride {
			t.Fatalf("RealHome precedence resolvePiAuthPath=%q, want %q", got, wantOverride)
		}
	})

	t.Run("relative_runner_bin_not_probed_via_lookpath", func(t *testing.T) {
		lookPathCalled := false
		env := PreflightEnv{
			HomeDir:   home,
			LookupEnv: func(k string) (string, bool) { return "", false },
			LookPath: func(bin string) (string, error) {
				lookPathCalled = true
				return "/cwd/" + bin, nil
			},
			Stat: func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		}
		res := InspectRunnerReadiness("command", "./bin/review", env)
		if lookPathCalled {
			t.Fatal("expected LookPath NOT to be called for repo-relative runner_bin")
		}
		if res.BinaryFound || res.Ready {
			t.Fatalf("expected relative runner_bin unverified (BinaryFound=false, Ready=false), got %+v", res)
		}
		if !strings.Contains(res.Hint, "relative path") {
			t.Fatalf("expected relative path hint, got %q", res.Hint)
		}
	})

	t.Run("opencode_auth_json_xdg_and_default_home", func(t *testing.T) {
		defaultAuth := filepath.Join(home, ".local", "share", "opencode", "auth.json")
		envDefault := makeTestPreflightEnv(home, nil, map[string]string{"opencode": "/usr/local/bin/opencode"}, map[string]fakeFileInfo{defaultAuth: {name: "auth.json", size: 42}})
		resDefault := InspectRunnerReadiness("opencode", "", envDefault)
		if !resDefault.Ready || !resDefault.AuthReady || resDefault.AuthSource != "opencode_auth_file" {
			t.Fatalf("expected opencode ready from default auth.json, got %+v", resDefault)
		}

		xdgData := filepath.Join(t.TempDir(), "xdg-data")
		xdgAuth := filepath.Join(xdgData, "opencode", "auth.json")
		envXDG := makeTestPreflightEnv(home, map[string]string{"XDG_DATA_HOME": xdgData}, map[string]string{"opencode": "/usr/local/bin/opencode"}, map[string]fakeFileInfo{xdgAuth: {name: "auth.json", size: 42}})
		resXDG := InspectRunnerReadiness("opencode", "", envXDG)
		if !resXDG.Ready || !resXDG.AuthReady || resXDG.AuthSource != "opencode_auth_file" {
			t.Fatalf("expected opencode ready from XDG auth.json, got %+v", resXDG)
		}
	})
}
