package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRegistryDynamicFieldsAndValidation(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tomlSrc := `
socket_path = "` + filepath.Join(tmp, "multi.sock") + `"
http_addr = "0.0.0.0:7337"
default_repo = "snissn/physics"
managed_mirrors_dir = "` + filepath.Join(tmp, "mirrors") + `"
managed_data_dir = "` + filepath.Join(tmp, "data") + `"
control_db_dir = "` + filepath.Join(tmp, "control-db") + `"
traces_db_dir = "` + filepath.Join(tmp, "traces-db") + `"
disable_traces_db = true
allow_repo_admin = true
repo_idle_ttl = "14d"
max_managed_repos = 24
max_concurrent_maintenance = 2
lexical_first_backfill = true

[[repos]]
name = "snissn/physics"
path = "` + repoDir + `"
pinned = true
auto_managed = false
added_at = "2026-11-30T00:00:00Z"
added_by = "owner"
`
	reg, err := ParseRegistryTOML(tomlSrc)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.DefaultRepo != "snissn/physics" || !reg.AllowRepoAdmin || reg.RepoIdleTTL != "14d" || reg.MaxManagedRepos != 24 || reg.MaxConcurrentMaintenance != 2 || reg.EffectiveMaxConcurrentMaintenance() != 2 || !reg.EffectiveLexicalFirstBackfill() {
		t.Fatalf("unexpected parsed registry: %+v", reg)
	}
	if (RegistryConfig{}).EffectiveMaxConcurrentMaintenance() != 1 {
		t.Fatalf("default EffectiveMaxConcurrentMaintenance = %d, want 1", (RegistryConfig{}).EffectiveMaxConcurrentMaintenance())
	}
	ttl, err := reg.EffectiveRepoIdleTTL()
	if err != nil || ttl != 14*24*time.Hour {
		t.Fatalf("EffectiveRepoIdleTTL = %v, %v; want 14d", ttl, err)
	}

	regPath := filepath.Join(tmp, "repos.toml")
	if err := SaveRegistry(regPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	reloaded, err := LoadRegistry(regPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if reloaded.DefaultRepo != reg.DefaultRepo || reloaded.RepoIdleTTL != "14d" || !reloaded.AllowRepoAdmin || len(reloaded.Repos) != 1 || !reloaded.Repos[0].Pinned || reloaded.Repos[0].AddedBy != "owner" {
		t.Fatalf("round-trip mismatch: %+v", reloaded)
	}
	if reloaded.TracesDBDir != filepath.Join(tmp, "traces-db") || !reloaded.DisableTracesDB || reloaded.MaxConcurrentMaintenance != 2 {
		t.Fatalf("traces_db_dir / disable_traces_db / max_concurrent_maintenance TOML round-trip mismatch: %+v", reloaded)
	}

	jsonPath := filepath.Join(tmp, "repos.json")
	if err := SaveRegistry(jsonPath, reg); err != nil {
		t.Fatalf("SaveRegistry(json): %v", err)
	}
	reloadedJSON, err := LoadRegistry(jsonPath)
	if err != nil {
		t.Fatalf("LoadRegistry(json): %v", err)
	}
	if reloadedJSON.TracesDBDir != filepath.Join(tmp, "traces-db") || !reloadedJSON.DisableTracesDB || reloadedJSON.MaxConcurrentMaintenance != 2 {
		t.Fatalf("traces_db_dir / disable_traces_db / max_concurrent_maintenance JSON round-trip mismatch: %+v", reloadedJSON)
	}

	// Extended duration tests
	if d, err := ParseExtendedDuration("7d"); err != nil || d != 7*24*time.Hour {
		t.Fatalf("ParseExtendedDuration(7d) = %v, %v", d, err)
	}
	if d, err := ParseExtendedDuration("0s"); err != nil || d != 0 {
		t.Fatalf("ParseExtendedDuration(0s) = %v, %v", d, err)
	}
	if _, err := ParseExtendedDuration("-1d"); err == nil {
		t.Fatal("expected error for negative duration")
	}

	// GitHub slug validation
	valid := []string{"snissn/gomap", "octocat/Hello-World", "org.name/repo_1.2", "snissn/physics.git"}
	for _, s := range valid {
		if _, err := ValidateGitHubRepoSlug(s); err != nil {
			t.Fatalf("expected valid slug %q, got %v", s, err)
		}
	}
	invalid := []string{"", "justone", "a/b/c", "../etc/passwd", "org/-bad", "-org/repo", "https://github.com/a/b", "org/repo;rm -rf /", "org/a..b"}
	for _, s := range invalid {
		if _, err := ValidateGitHubRepoSlug(s); err == nil {
			t.Fatalf("expected invalid slug %q to fail", s)
		}
	}
}
