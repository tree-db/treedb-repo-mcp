package config

import "testing"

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
