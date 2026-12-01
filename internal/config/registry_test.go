package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRegistryTOMLRoundTripAndResolve(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "gomap")
	repoB := filepath.Join(tmp, "physics")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}
	dataA := filepath.Join(tmp, "data-a")
	dataB := filepath.Join(tmp, "data-b")
	sock := filepath.Join(tmp, "multi.sock")

	tomlSrc := `
# Multi-repo configuration
socket_path = "` + sock + `"
http_addr = "127.0.0.1:7337"

[defaults]
disable_github = true
git_poll_interval = "30s"
durability_profile = "command_wal_durable"
include_extensions = ["toml", "yaml"]

[[repos]]
name = "snissn/gomap"
path = '` + repoA + `'
data_dir = "` + dataA + `"
disable_watch = true

[[repos]]
name = "snissn/physics"
path = "` + repoB + `"
data_dir = "` + dataB + `"
disable_github = false
github_repo = "snissn/physics"
`
	regPath := filepath.Join(tmp, "repos.toml")
	if err := os.WriteFile(regPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	resolved, gotSock, gotHTTP, err := ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	if gotSock != sock {
		t.Fatalf("socket = %q, want %q", gotSock, sock)
	}
	if gotHTTP != "127.0.0.1:7337" {
		t.Fatalf("http = %q", gotHTTP)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved count = %d, want 2", len(resolved))
	}
	if resolved[0].Name != "snissn/gomap" || !resolved[0].Config.DisableGitHub || !resolved[0].Config.DisableWatch {
		t.Fatalf("unexpected repo[0]: %+v", resolved[0])
	}
	if resolved[0].Config.GitPollInterval != 30*time.Second {
		t.Fatalf("git_poll_interval = %v, want 30s", resolved[0].Config.GitPollInterval)
	}
	if resolved[0].Config.EffectiveDurabilityProfile() != DurabilityProfileCommandWALDurable {
		t.Fatalf("durability = %q", resolved[0].Config.EffectiveDurabilityProfile())
	}
	if resolved[1].Name != "snissn/physics" || resolved[1].Config.DisableGitHub {
		t.Fatalf("repo[1] override failed: %+v", resolved[1])
	}

	// Round-trip save & reload
	savedPath := filepath.Join(tmp, "saved.toml")
	if err := SaveRegistry(savedPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reg2, err := LoadRegistry(savedPath)
	if err != nil {
		t.Fatalf("LoadRegistry saved: %v", err)
	}
	resolved2, _, _, err := ResolveRepoConfigs(reg2, savedPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs saved: %v", err)
	}
	if len(resolved2) != 2 || resolved2[0].Name != "snissn/gomap" || resolved2[1].Name != "snissn/physics" {
		t.Fatalf("round-trip mismatch: %+v", resolved2)
	}
}

func TestRegistryAddRemoveAndDuplicateRejection(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "alpha")
	repoB := filepath.Join(tmp, "beta")
	_ = os.MkdirAll(repoA, 0o755)
	_ = os.MkdirAll(repoB, 0o755)

	regPath := filepath.Join(tmp, "repos.toml")
	noGH := true
	if _, added, err := AddRepoToRegistry(regPath, RepoEntry{
		Name:         "org/alpha",
		Path:         repoA,
		RepoSettings: RepoSettings{DisableGitHub: &noGH},
	}); err != nil {
		t.Fatalf("AddRepo alpha: %v", err)
	} else if added.Name != "org/alpha" {
		t.Fatalf("unexpected added: %+v", added)
	}

	if _, _, err := AddRepoToRegistry(regPath, RepoEntry{
		Name: "org/beta",
		Path: repoB,
	}); err != nil {
		t.Fatalf("AddRepo beta: %v", err)
	}

	reg, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Repos) != 2 {
		t.Fatalf("want 2 repos, got %d", len(reg.Repos))
	}

	// Duplicate name detection in ResolveRepoConfigs
	dup := reg
	dup.Repos = append(dup.Repos, RepoEntry{Name: "ORG/ALPHA", Path: repoB})
	if _, _, _, err := ResolveRepoConfigs(dup, regPath); err == nil {
		t.Fatal("expected duplicate repo name error")
	}

	regAfter, removed, err := RemoveRepoFromRegistry(regPath, "org/alpha")
	if err != nil {
		t.Fatalf("RemoveRepo: %v", err)
	}
	if removed != "org/alpha" || len(regAfter.Repos) != 1 || regAfter.Repos[0].Name != "org/beta" {
		t.Fatalf("unexpected after remove: removed=%q repos=%+v", removed, regAfter.Repos)
	}
}

func TestRegistryCanonicalSocketAndEmbeddingOverrides(t *testing.T) {
	tmp := t.TempDir()
	dir1 := filepath.Join(tmp, "proj1")
	dir2 := filepath.Join(tmp, "proj2")
	repo1 := filepath.Join(dir1, "r1")
	repo2 := filepath.Join(dir2, "r2")
	_ = os.MkdirAll(repo1, 0o755)
	_ = os.MkdirAll(repo2, 0o755)

	reg1 := filepath.Join(dir1, "repos.toml")
	reg2 := filepath.Join(dir2, "repos.toml")

	// Distinct directories must hash to distinct sockets even when invoked with the same basename.
	s1 := DefaultMultiSocketPath(reg1)
	s2 := DefaultMultiSocketPath(reg2)
	if s1 == s2 {
		t.Fatalf("expected distinct sockets for distinct registry paths, both got %q", s1)
	}
	// Relative and absolute references to the same file must hash identically.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })
	if err := os.Chdir(dir1); err != nil {
		t.Fatal(err)
	}
	if relSock := DefaultMultiSocketPath("repos.toml"); relSock != s1 {
		t.Fatalf("relative socket %q != abs socket %q", relSock, s1)
	}

	// Broken embedding config (missing dims) must fail ResolveRepoConfigs.
	brokenTOML := `
[[repos]]
name = "r1"
path = "` + repo1 + `"
[repos.embedding]
provider = "openai_compat"
`
	if err := os.WriteFile(reg1, []byte(brokenTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	parsedBroken, err := LoadRegistry(reg1)
	if err != nil {
		t.Fatalf("LoadRegistry broken: %v", err)
	}
	if _, _, _, err := ResolveRepoConfigs(parsedBroken, reg1); err == nil {
		t.Fatal("expected error when embedding provider is set without positive dimensions")
	}

	// Explicit disable override [repos.embedding] provider = "" must survive SaveRegistry -> LoadRegistry.
	overrideTOML := `
[defaults]
include_extensions = [
  "toml",
  "yaml",
]
[defaults.embedding]
provider = "hashing"
dimensions = 64

[[repos]]
name = "r1"
path = "` + repo1 + `"

[[repos]]
name = "r2"
path = "` + repo2 + `"
[repos.embedding]
provider = ""
`
	if err := os.WriteFile(reg1, []byte(overrideTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed, err := LoadRegistry(reg1)
	if err != nil {
		t.Fatalf("LoadRegistry override: %v", err)
	}
	savedPath := filepath.Join(tmp, "resaved.toml")
	if err := SaveRegistry(savedPath, parsed); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reloaded, err := LoadRegistry(savedPath)
	if err != nil {
		t.Fatalf("LoadRegistry reloaded: %v", err)
	}
	resolved, _, _, err := ResolveRepoConfigs(reloaded, savedPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs reloaded: %v", err)
	}
	if !resolved[0].Config.Embedding.Enabled() {
		t.Fatalf("expected r1 to inherit defaults.embedding")
	}
	if resolved[1].Config.Embedding.Enabled() {
		t.Fatalf("expected r2 explicit disable override to survive SaveRegistry, got %+v", resolved[1].Config.Embedding)
	}

	// Reject malformed TOML single quotes and empty array elements.
	if _, err := ParseRegistryTOML("socket_path = 'a' 'b'\n"); err == nil {
		t.Fatal("expected error for internal single quote")
	}
	if _, err := ParseRegistryTOML("[defaults]\ninclude_extensions = [\"a\", , \"b\"]\n"); err == nil {
		t.Fatal("expected error for empty array element")
	}
}

func TestRegistryAliasesTOMLJSONNormalizationAndAutoDetect(t *testing.T) {
	tmp := t.TempDir()
	repoAstra := filepath.Join(tmp, "astra-work")
	if err := os.MkdirAll(repoAstra, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit(repoAstra, "init", "-b", "main")
	runGit(repoAstra, "remote", "add", "origin", "https://github.com/snissn/kpx-work.git")

	repoManual := filepath.Join(tmp, "manual-repo")
	if err := os.MkdirAll(repoManual, 0o755); err != nil {
		t.Fatal(err)
	}

	tomlSrc := `
[[repos]]
name = "snissn/astra-work"
path = "` + repoAstra + `"
github_repo = "snissn/astra-work"
data_dir = "` + filepath.Join(tmp, "data-astra") + `"
disable_github = true

[[repos]]
name = "snissn/new-name"
path = "` + repoManual + `"
github_repo = "snissn/canonical-gh"
data_dir = "` + filepath.Join(tmp, "data-manual") + `"
aliases = [
  "  snissn/old-name  ",
  "",
  "SNISSN/OLD-NAME",
  "snissn/new-name",
  "SNISSN/CANONICAL-GH",
  "snissn/legacy-v1",
]
`
	regPath := filepath.Join(tmp, "repos.toml")
	if err := os.WriteFile(regPath, []byte(tomlSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry TOML: %v", err)
	}
	resolved, _, _, err := ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs TOML: %v", err)
	}
	if len(resolved) != 2 {
		t.Fatalf("resolved len = %d, want 2", len(resolved))
	}
	// Auto-detected origin "snissn/kpx-work" differs from name & github_repo "snissn/astra-work".
	if !reflect.DeepEqual(resolved[0].Aliases, []string{"snissn/kpx-work"}) {
		t.Fatalf("astra-work aliases = %v, want [snissn/kpx-work]", resolved[0].Aliases)
	}
	// Manual aliases normalized: trimmed, empty dropped, self-alias matching name dropped,
	// differing github_repo kept (deduplicated case-insensitively).
	wantManual := []string{"snissn/old-name", "SNISSN/CANONICAL-GH", "snissn/legacy-v1"}
	if !reflect.DeepEqual(resolved[1].Aliases, wantManual) {
		t.Fatalf("manual aliases = %v, want %v", resolved[1].Aliases, wantManual)
	}

	// FormatRegistryTOML round-trip preserves aliases.
	formatted := FormatRegistryTOML(reg)
	if !strings.Contains(formatted, "aliases = ") {
		t.Fatalf("expected FormatRegistryTOML to emit aliases, got:\n%s", formatted)
	}
	parsedBack, err := ParseRegistryTOML(formatted)
	if err != nil {
		t.Fatalf("ParseRegistryTOML round-trip: %v", err)
	}
	resolvedBack, _, _, err := ResolveRepoConfigs(parsedBack, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs round-trip: %v", err)
	}
	if !reflect.DeepEqual(resolvedBack[0].Aliases, []string{"snissn/kpx-work"}) {
		t.Fatalf("round-trip astra-work aliases = %v", resolvedBack[0].Aliases)
	}
	if len(resolvedBack[1].Aliases) != 3 {
		t.Fatalf("round-trip manual aliases = %v, want 3 entries", resolvedBack[1].Aliases)
	}

	// Regression: RepoEntry with custom name and omitted github_repo must still include
	// the origin-detected GitHubRepo slug ("snissn/kpx-work") in Aliases.
	omitGHReg := RegistryConfig{
		Repos: []RepoEntry{
			{
				Name:    "snissn/astra-work",
				Path:    repoAstra,
				DataDir: filepath.Join(tmp, "data-astra-omit-gh"),
			},
		},
	}
	omitResolved, _, _, err := ResolveRepoConfigs(omitGHReg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs omitted github_repo: %v", err)
	}
	if !reflect.DeepEqual(omitResolved[0].Aliases, []string{"snissn/kpx-work"}) {
		t.Fatalf("omitted github_repo aliases = %v, want [snissn/kpx-work]", omitResolved[0].Aliases)
	}

	// JSON registry parsing with aliases + explicit alias matching auto-detected origin is deduplicated.
	jsonPath := filepath.Join(tmp, "repos.json")
	jsonSrc := `{
  "repos": [
    {
      "name": "snissn/astra-work",
      "path": "` + repoAstra + `",
      "github_repo": "snissn/astra-work",
      "data_dir": "` + filepath.Join(tmp, "data-astra-json") + `",
      "aliases": ["SNISSN/KPX-WORK", "snissn/kpx-legacy"]
    }
  ]
}`
	if err := os.WriteFile(jsonPath, []byte(jsonSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	jsonReg, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry JSON: %v", err)
	}
	jsonResolved, _, _, err := ResolveRepoConfigs(jsonReg, jsonPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs JSON: %v", err)
	}
	wantJSON := []string{"SNISSN/KPX-WORK", "snissn/kpx-legacy"}
	if !reflect.DeepEqual(jsonResolved[0].Aliases, wantJSON) {
		t.Fatalf("json aliases = %v, want %v (auto-detected origin should be deduped)", jsonResolved[0].Aliases, wantJSON)
	}
}
