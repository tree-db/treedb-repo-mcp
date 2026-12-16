package config

import (
	"testing"
	"time"
)

func TestResolveSingleRepoEntry_GitHubPollIntervalExplicit(t *testing.T) {
	repoDir := t.TempDir()

	t.Run("inherited_default_not_explicit", func(t *testing.T) {
		reg := RegistryConfig{
			Defaults: RepoSettings{
				GitHubPollInterval: "60s",
			},
		}
		got, err := ResolveSingleRepoEntry(reg, RepoEntry{
			Name: "acme/inherited",
			Path: repoDir,
		})
		if err != nil {
			t.Fatalf("ResolveSingleRepoEntry: %v", err)
		}
		if got.Config.GitHubPollInterval != 60*time.Second {
			t.Fatalf("GitHubPollInterval=%v, want 60s", got.Config.GitHubPollInterval)
		}
		if got.GitHubPollIntervalExplicit {
			t.Fatalf("GitHubPollIntervalExplicit=true, want false for inherited default")
		}
	})

	t.Run("per_repo_override_is_explicit", func(t *testing.T) {
		reg := RegistryConfig{
			Defaults: RepoSettings{
				GitHubPollInterval: "60s",
			},
		}
		got, err := ResolveSingleRepoEntry(reg, RepoEntry{
			Name: "acme/override",
			Path: repoDir,
			RepoSettings: RepoSettings{
				GitHubPollInterval: "45s",
			},
		})
		if err != nil {
			t.Fatalf("ResolveSingleRepoEntry: %v", err)
		}
		if got.Config.GitHubPollInterval != 45*time.Second {
			t.Fatalf("GitHubPollInterval=%v, want 45s", got.Config.GitHubPollInterval)
		}
		if !got.GitHubPollIntervalExplicit {
			t.Fatalf("GitHubPollIntervalExplicit=false, want true for explicit per-repo override")
		}
	})
}
