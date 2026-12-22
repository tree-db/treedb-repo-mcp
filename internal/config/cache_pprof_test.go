package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryCacheAndPprofConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	repoA := filepath.Join(dir, "repo-a")
	repoB := filepath.Join(dir, "repo-b")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}

	reg := RegistryConfig{
		EnablePprof: true,
		Defaults: RepoSettings{
			LeafPageReadCacheEntries:  16384,
			GroupedFrameCacheEntries:  2048,
			GroupedFrameCacheMaxBytes: 32 << 20,
		},
		Repos: []RepoEntry{
			{
				Name:   "org/a",
				Path:   repoA,
				Pinned: true,
			},
			{
				Name: "org/b",
				Path: repoB,
				RepoSettings: RepoSettings{
					LeafPageReadCacheEntries:  -1,
					GroupedFrameCacheEntries:  -1,
					GroupedFrameCacheMaxBytes: -1,
				},
			},
		},
	}

	for _, ext := range []string{".toml", ".json"} {
		t.Run(ext, func(t *testing.T) {
			path := filepath.Join(dir, "repos"+ext)
			if err := SaveRegistry(path, reg); err != nil {
				t.Fatalf("SaveRegistry: %v", err)
			}
			loaded, err := LoadRegistry(path)
			if err != nil {
				t.Fatalf("LoadRegistry: %v", err)
			}
			if !loaded.EnablePprof {
				t.Fatalf("EnablePprof = false, want true")
			}
			if loaded.Defaults.LeafPageReadCacheEntries != 16384 ||
				loaded.Defaults.GroupedFrameCacheEntries != 2048 ||
				loaded.Defaults.GroupedFrameCacheMaxBytes != 32<<20 {
				t.Fatalf("Defaults cache = (%d, %d, %d), want (16384, 2048, %d)",
					loaded.Defaults.LeafPageReadCacheEntries,
					loaded.Defaults.GroupedFrameCacheEntries,
					loaded.Defaults.GroupedFrameCacheMaxBytes,
					int64(32<<20))
			}

			resolved, _, _, err := ResolveRepoConfigs(loaded, path)
			if err != nil {
				t.Fatalf("ResolveRepoConfigs: %v", err)
			}
			if len(resolved) != 2 {
				t.Fatalf("len(resolved) = %d, want 2", len(resolved))
			}
			a := resolved[0].Config
			if a.LeafPageReadCacheEntries != 16384 ||
				a.GroupedFrameCacheEntries != 2048 ||
				a.GroupedFrameCacheMaxBytes != 32<<20 {
				t.Fatalf("repo-a cache = (%d, %d, %d), want inherited defaults",
					a.LeafPageReadCacheEntries, a.GroupedFrameCacheEntries, a.GroupedFrameCacheMaxBytes)
			}
			b := resolved[1].Config
			if b.LeafPageReadCacheEntries != -1 ||
				b.GroupedFrameCacheEntries != -1 ||
				b.GroupedFrameCacheMaxBytes != -1 {
				t.Fatalf("repo-b cache = (%d, %d, %d), want (-1, -1, -1) override",
					b.LeafPageReadCacheEntries, b.GroupedFrameCacheEntries, b.GroupedFrameCacheMaxBytes)
			}
		})
	}
}
