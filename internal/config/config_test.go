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
	include := []string{
		"README.md", "src/main.go", "proofs/Bell.lean", "paper/main.tex", "sim/run.py", "Makefile",
		"sklearn/metrics/_argkmin.pyx.tp", "scipy/linalg/cython_blas.pyx", "scipy/special/loops.c.src",
		"config/flipt.schema.cue", "go.mod", "ui/window.glade", "pkg/BUILD", "defs.bzl", "Comp.svelte",
	}
	for _, p := range include {
		if _, _, ok, reason := cfg.ClassifyRepoFile(p); !ok {
			t.Fatalf("expected %q included, skipped: %s", p, reason)
		}
	}
	exclude := []string{"results.json", "data.json.in", "scan.csv", "data.npz", "out.f64le", "paper.pdf", "plot.png", "run.log", "notes.md.bak-20250918"}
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

func TestEmbeddingConfigValidationFingerprintAndOptionsMap(t *testing.T) {
	base := EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 768,
		BaseURL:    "http://127.0.0.1:8080/v1",
		Model:      "nomic-embed",
		Normalize:  true,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("base.Validate(): %v", err)
	}
	if got := base.EffectiveEncodingFormat(); got != EncodingFormatFloat {
		t.Fatalf("default EffectiveEncodingFormat = %q, want %q", got, EncodingFormatFloat)
	}
	if got := base.EffectiveVectorMode(); got != VectorModeQuantizedRerank {
		t.Fatalf("default EffectiveVectorMode = %q, want %q", got, VectorModeQuantizedRerank)
	}

	opts := base.OptionsMap()
	if opts["batch_size"] != "128" {
		t.Fatalf("default openai_compat batch_size = %q, want 128", opts["batch_size"])
	}
	if _, exists := opts["encoding_format"]; exists {
		t.Fatalf("expected encoding_format omitted by default, got %q", opts["encoding_format"])
	}

	withBase64Exact := base
	withBase64Exact.EncodingFormat = EncodingFormatBase64
	withBase64Exact.VectorMode = VectorModeExact
	withBase64Exact.BatchSize = 64
	if err := withBase64Exact.Validate(); err != nil {
		t.Fatalf("withBase64Exact.Validate(): %v", err)
	}
	if withBase64Exact.Fingerprint() != base.Fingerprint() {
		t.Fatalf("EncodingFormat/VectorMode must not change Fingerprint(): got %q vs %q", withBase64Exact.Fingerprint(), base.Fingerprint())
	}
	opts64 := withBase64Exact.OptionsMap()
	if opts64["encoding_format"] != EncodingFormatBase64 {
		t.Fatalf("expected encoding_format=base64 in OptionsMap, got %+v", opts64)
	}
	if opts64["batch_size"] != "64" {
		t.Fatalf("expected explicit batch_size=64, got %q", opts64["batch_size"])
	}

	withFloat := base
	withFloat.ExtraOptions = map[string]string{"encoding_format": EncodingFormatBase64}
	withFloat.EncodingFormat = EncodingFormatFloat
	if err := withFloat.Validate(); err != nil {
		t.Fatalf("withFloat.Validate(): %v", err)
	}
	if _, exists := withFloat.OptionsMap()["encoding_format"]; exists {
		t.Fatalf("expected explicit float encoding_format to override ExtraOptions, got %+v", withFloat.OptionsMap())
	}

	badEncoding := base
	badEncoding.EncodingFormat = "protobuf"
	if err := badEncoding.Validate(); err == nil {
		t.Fatalf("expected error for unsupported encoding_format")
	}

	badVectorMode := base
	badVectorMode.VectorMode = "quantized_only"
	if err := badVectorMode.Validate(); err == nil {
		t.Fatalf("expected error for unsupported vector_mode")
	}

	badMaxTokens := base
	badMaxTokens.MaxContextTokens = -1
	if err := badMaxTokens.Validate(); err == nil {
		t.Fatalf("expected error for negative max_context_tokens")
	}

	withContext := base
	withContext.MaxContextTokens = 512
	if err := withContext.Validate(); err != nil {
		t.Fatalf("withContext.Validate(): %v", err)
	}
	if withContext.Fingerprint() != base.Fingerprint() {
		t.Fatalf("MaxContextTokens must not change Fingerprint(): got %q vs %q", withContext.Fingerprint(), base.Fingerprint())
	}
	if got := withContext.OptionsMap()["max_context_tokens"]; got != "512" {
		t.Fatalf("expected max_context_tokens=512 in OptionsMap, got %q", got)
	}

	withPrefix := base
	withPrefix.QueryPrefix = "Represent this sentence for searching relevant passages: "
	if withPrefix.Fingerprint() == base.Fingerprint() {
		t.Fatalf("QueryPrefix must change Fingerprint(): got identical %q", withPrefix.Fingerprint())
	}
	// Trailing space in QueryPrefix must be significant.
	withPrefixNoSpace := base
	withPrefixNoSpace.QueryPrefix = "Represent this sentence for searching relevant passages:"
	if withPrefix.Fingerprint() == withPrefixNoSpace.Fingerprint() {
		t.Fatalf("QueryPrefix trailing space must be preserved in Fingerprint()")
	}

	hashBase := EmbeddingConfig{Provider: "hashing", Dimensions: 32}
	hashPrefix := EmbeddingConfig{Provider: "hashing", Dimensions: 32, QueryPrefix: "query: "}
	if hashBase.Fingerprint() == hashPrefix.Fingerprint() {
		t.Fatalf("hashing QueryPrefix must change Fingerprint()")
	}

	cfg := Config{ChunkSizeRunes: 1200, ChunkOverlapRunes: 120}
	if got := cfg.ChunkConfigFingerprint(); got != "v2|start|snap:1200:120" {
		t.Fatalf("ChunkConfigFingerprint() = %q, want %q", got, "v2|start|snap:1200:120")
	}
}
