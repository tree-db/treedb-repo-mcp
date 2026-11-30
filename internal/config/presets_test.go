package config_test

import (
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
)

func TestEmbedPresetsLookupAndApply(t *testing.T) {
	p, ok := config.LookupEmbedPreset("default")
	if !ok || p.Name != config.DefaultEmbedPreset {
		t.Fatalf("expected default preset -> %q, got ok=%v name=%q", config.DefaultEmbedPreset, ok, p.Name)
	}

	var cfg config.EmbeddingConfig
	if err := config.ApplyEmbedPreset(&cfg, "embeddinggemma-2"); err != nil {
		t.Fatalf("ApplyEmbedPreset(embeddinggemma-2): %v", err)
	}
	if cfg.Provider != "openai_compat" || cfg.Dimensions != 768 || cfg.QueryPrefix == "" || cfg.MaxContextTokens != 8192 {
		t.Fatalf("unexpected preset config: %+v", cfg)
	}

	// Matryoshka override preserves explicit BaseURL and enables SendDimensions.
	cfgMRL := config.EmbeddingConfig{
		BaseURL:    "http://127.0.0.1:9999/v1",
		Dimensions: 256,
	}
	if err := config.ApplyEmbedPreset(&cfgMRL, "embeddinggemma-2"); err != nil {
		t.Fatalf("ApplyEmbedPreset MRL 256: %v", err)
	}
	if cfgMRL.BaseURL != "http://127.0.0.1:9999/v1" || cfgMRL.Dimensions != 256 || !cfgMRL.SendDimensions {
		t.Fatalf("expected explicit BaseURL + 256d SendDimensions=true, got %+v", cfgMRL)
	}

	// Unsupported MRL dimension fails cleanly.
	cfgBadDim := config.EmbeddingConfig{Dimensions: 333}
	if err := config.ApplyEmbedPreset(&cfgBadDim, "embeddinggemma-2"); err == nil {
		t.Fatalf("expected error for invalid MRL dimension 333")
	}

	// Lexical preset disables provider.
	cfgLex := config.EmbeddingConfig{Provider: "openai_compat", Dimensions: 768}
	if err := config.ApplyEmbedPreset(&cfgLex, "lexical"); err != nil {
		t.Fatalf("ApplyEmbedPreset(lexical): %v", err)
	}
	if cfgLex.Enabled() {
		t.Fatalf("expected lexical preset to disable embeddings, got %+v", cfgLex)
	}

	// Unknown preset fails cleanly.
	if err := config.ApplyEmbedPreset(&cfg, "does-not-exist"); err == nil {
		t.Fatalf("expected error for unknown preset")
	}
}
