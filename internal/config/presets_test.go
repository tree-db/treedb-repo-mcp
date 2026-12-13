package config_test

import (
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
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

func TestEmbedPresetsCorpusQueryPrefixVsGitRepo(t *testing.T) {
	// 1. Git repo preserves code retrieval prefix unchanged.
	var gemmaGit config.EmbeddingConfig
	if err := config.ApplyEmbedPresetForSourceKind(&gemmaGit, "embeddinggemma-2", config.SourceKindGitRepo); err != nil {
		t.Fatalf("ApplyEmbedPresetForSourceKind gemma git: %v", err)
	}
	if gemmaGit.QueryPrefix != "task: code retrieval | query: " {
		t.Fatalf("gemma git QueryPrefix = %q, want code retrieval prefix", gemmaGit.QueryPrefix)
	}

	// 2. Corpus switches embeddinggemma-2 (and q8/256 variants) to document search prefix.
	for _, preset := range []string{"embeddinggemma-2", "embeddinggemma-2-q8", "embeddinggemma-2-256"} {
		var gemmaCorpus config.EmbeddingConfig
		if err := config.ApplyEmbedPresetForSourceKind(&gemmaCorpus, preset, config.SourceKindCorpus); err != nil {
			t.Fatalf("ApplyEmbedPresetForSourceKind %s corpus: %v", preset, err)
		}
		if gemmaCorpus.QueryPrefix != "task: search result | query: " {
			t.Fatalf("%s corpus QueryPrefix = %q, want %q", preset, gemmaCorpus.QueryPrefix, "task: search result | query: ")
		}
	}

	// 3. Qwen3 switches to document/prose retrieval instruction on corpus while git stays code instruction.
	var qwenGit, qwenCorpus config.EmbeddingConfig
	if err := config.ApplyEmbedPresetForSourceKind(&qwenGit, "qwen3-embedding-0.6b", config.SourceKindGitRepo); err != nil {
		t.Fatalf("qwen git: %v", err)
	}
	if err := config.ApplyEmbedPresetForSourceKind(&qwenCorpus, "qwen3-embedding-0.6b", config.SourceKindCorpus); err != nil {
		t.Fatalf("qwen corpus: %v", err)
	}
	if qwenGit.QueryPrefix != "Instruct: Given a code search query, retrieve relevant source code passages\nQuery: " {
		t.Fatalf("qwen git QueryPrefix = %q", qwenGit.QueryPrefix)
	}
	wantQwenCorpus := "Instruct: Given a document search query, retrieve relevant passages that answer the query\nQuery: "
	if qwenCorpus.QueryPrefix != wantQwenCorpus {
		t.Fatalf("qwen corpus QueryPrefix = %q, want %q", qwenCorpus.QueryPrefix, wantQwenCorpus)
	}

	// 4. Explicit caller QueryPrefix is never overwritten even for corpus.
	explicit := config.EmbeddingConfig{QueryPrefix: "custom: "}
	if err := config.ApplyEmbedPresetForSourceKind(&explicit, "embeddinggemma-2", config.SourceKindCorpus); err != nil {
		t.Fatalf("explicit prefix: %v", err)
	}
	if explicit.QueryPrefix != "custom: " {
		t.Fatalf("explicit QueryPrefix overwritten: got %q", explicit.QueryPrefix)
	}

	// 5. Persisted preset default code QueryPrefix still switches to CorpusQueryPrefix for corpus
	// (and persisted CorpusQueryPrefix switches back to code QueryPrefix for git_repo).
	persistedCodePrefix := config.EmbeddingConfig{
		Preset:      "embeddinggemma-2",
		QueryPrefix: "task: code retrieval | query: ",
	}
	if err := config.ApplyEmbedPresetForSourceKind(&persistedCodePrefix, "embeddinggemma-2", config.SourceKindCorpus); err != nil {
		t.Fatalf("persisted code prefix -> corpus: %v", err)
	}
	if persistedCodePrefix.QueryPrefix != "task: search result | query: " {
		t.Fatalf("expected persisted default code prefix to adapt to corpus, got %q", persistedCodePrefix.QueryPrefix)
	}
	if err := config.ApplyEmbedPresetForSourceKind(&persistedCodePrefix, "embeddinggemma-2", config.SourceKindGitRepo); err != nil {
		t.Fatalf("persisted corpus prefix -> git_repo: %v", err)
	}
	if persistedCodePrefix.QueryPrefix != "task: code retrieval | query: " {
		t.Fatalf("expected persisted default corpus prefix to adapt to git_repo, got %q", persistedCodePrefix.QueryPrefix)
	}
}
