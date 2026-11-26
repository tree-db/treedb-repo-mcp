package config

import (
	"testing"
	"time"
)

func TestParseGitHubRemoteURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"git@github.com:snissn/physics.git", "snissn/physics"},
		{"https://github.com/snissn/gomap.git", "snissn/gomap"},
		{"https://github.com/snissn/treedb-repo-mcp", "snissn/treedb-repo-mcp"},
	}
	for _, tc := range cases {
		got, err := ParseGitHubRemoteURL(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseGitHubRemoteURL(%q) = %q, %v want %q", tc.in, got, err, tc.want)
		}
	}
}

func TestClassifyRepoFileExcludesNumericAndBinary(t *testing.T) {
	cfg := Config{BotLogins: DefaultBotLogins()}
	include := []string{"README.md", "src/main.go", "proofs/Bell.lean", "paper/main.tex", "sim/run.py", "Makefile"}
	for _, p := range include {
		if _, _, ok, reason := cfg.ClassifyRepoFile(p); !ok {
			t.Fatalf("expected %q included, skipped: %s", p, reason)
		}
	}
	exclude := []string{"results.json", "scan.csv", "data.npz", "out.f64le", "paper.pdf", "plot.png", "run.log", "notes.md.bak-20250918"}
	for _, p := range exclude {
		if _, _, ok, _ := cfg.ClassifyRepoFile(p); ok {
			t.Fatalf("expected %q excluded by default", p)
		}
	}
	if !cfg.IsBotLogin("coderabbitai[bot]") || !cfg.IsBotLogin("chatgpt-codex-connector") || cfg.IsBotLogin("snissn") {
		t.Fatalf("bot login classification mismatch")
	}
}

func TestDefaultConfigEnablesGitPollAndValidatesArgs(t *testing.T) {
	cfg, err := DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	if cfg.GitPollInterval != 60*time.Second {
		t.Fatalf("expected default GitPollInterval=60s, got %s", cfg.GitPollInterval)
	}
	if err := cfg.ValidateGitPoll(); err != nil {
		t.Fatalf("ValidateGitPoll default: %v", err)
	}

	badCases := []Config{
		{GitPollInterval: -1 * time.Second},
		{GitPollInterval: time.Minute, GitRemote: "--upload-pack=evil"},
		{GitPollInterval: time.Minute, GitBranch: "-main"},
		{GitPollInterval: time.Minute, GitRemote: "origin extra"},
		{GitPollInterval: time.Minute, GitBranch: "main\nextra"},
		{GitPollInterval: time.Minute, GitRemote: "ext::sh"},
		{GitPollInterval: time.Minute, GitBranch: "main:refs/heads/other"},
		{GitPollInterval: time.Minute, GitBranch: "main\x00bad"},
	}
	for i, tc := range badCases {
		if err := tc.ValidateGitPoll(); err == nil {
			t.Fatalf("case %d (%+v): expected ValidateGitPoll error, got nil", i, tc)
		}
	}
}
