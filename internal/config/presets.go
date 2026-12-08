package config

import (
	"fmt"
	"sort"
	"strings"
)

// DefaultEmbedPreset is the empirically selected CI/CPU default based on 4-vCPU
// code-retrieval benchmarks (see benchmarks/ci-embedders/RESULTS.md):
// EmbeddingGemma 2 UD-Q4_K_XL (168 MB, 0.761 vec MRR@10, 0.797 hybrid MRR@10, 22ms p50).
const DefaultEmbedPreset = "embeddinggemma-2"

// EmbedPreset defines a named, reproducible embedding model configuration
// suitable for GitHub Actions CPU runners, local laptops, or GPU servers.
type EmbedPreset struct {
	Name              string   `json:"name"`
	Aliases           []string `json:"aliases,omitempty"`
	Description       string   `json:"description"`
	Runtime           string   `json:"runtime"` // "llama_cpp" | "onnx_python" | "openai_compat" | "none"
	Provider          string   `json:"provider"`
	Model             string   `json:"model"`
	HuggingFaceRepo   string   `json:"hf_repo,omitempty"`
	ArtifactFile      string   `json:"artifact_file,omitempty"`
	Pooling           string   `json:"pooling,omitempty"` // "mean" or "last" for llama.cpp
	License           string   `json:"license,omitempty"`
	ContextTokens     int      `json:"context_tokens,omitempty"`
	DefaultDims       int      `json:"default_dims"`
	MatryoshkaDims    []int    `json:"matryoshka_dims,omitempty"`
	QueryPrefix       string   `json:"query_prefix,omitempty"`
	CorpusQueryPrefix string   `json:"corpus_query_prefix,omitempty"`
	Normalize         bool     `json:"normalize"`
	SendDimensions    bool     `json:"send_dimensions,omitempty"`
	DefaultBatchSize  int      `json:"default_batch_size,omitempty"`
	DefaultBaseURL    string   `json:"default_base_url,omitempty"`
	RecommendedFor    string   `json:"recommended_for"`
	Notes             string   `json:"notes,omitempty"`
}

var builtinEmbedPresets = []EmbedPreset{
	{
		Name:              "embeddinggemma-2",
		Aliases:           []string{"default", "embeddinggemma-2-q4", "gemma2"},
		Description:       "Google DeepMind EmbeddingGemma 2 (UD-Q4_K_XL GGUF, 768d, 8K ctx) — measured CI/CPU default",
		Runtime:           "llama_cpp",
		Provider:          "openai_compat",
		Model:             "embeddinggemma-2-UD-Q4_K_XL.gguf",
		HuggingFaceRepo:   "unsloth/embeddinggemma-2-GGUF",
		ArtifactFile:      "embeddinggemma-2-UD-Q4_K_XL.gguf",
		Pooling:           "mean",
		License:           "apache-2.0",
		ContextTokens:     8192,
		DefaultDims:       768,
		MatryoshkaDims:    []int{128, 256, 512, 768},
		QueryPrefix:       "task: code retrieval | query: ",
		CorpusQueryPrefix: "task: search result | query: ",
		Normalize:         true,
		DefaultBatchSize:  16,
		DefaultBaseURL:    "http://127.0.0.1:8089/v1",
		RecommendedFor:    "ci-default",
		Notes:             "168 MB GGUF; 4-vCPU benchmark: 0.761 vec MRR@10, 0.797 hybrid MRR@10, 1.39 ch/s, 22ms p50.",
	},
	{
		Name:              "embeddinggemma-2-q8",
		Description:       "Google DeepMind EmbeddingGemma 2 (Q8_0 GGUF, 768d, 8K ctx) — higher precision CPU quant",
		Runtime:           "llama_cpp",
		Provider:          "openai_compat",
		Model:             "embeddinggemma-2-Q8_0.gguf",
		HuggingFaceRepo:   "unsloth/embeddinggemma-2-GGUF",
		ArtifactFile:      "embeddinggemma-2-Q8_0.gguf",
		Pooling:           "mean",
		License:           "apache-2.0",
		ContextTokens:     8192,
		DefaultDims:       768,
		MatryoshkaDims:    []int{128, 256, 512, 768},
		QueryPrefix:       "task: code retrieval | query: ",
		CorpusQueryPrefix: "task: search result | query: ",
		Normalize:         true,
		DefaultBatchSize:  16,
		DefaultBaseURL:    "http://127.0.0.1:8089/v1",
		RecommendedFor:    "high-accuracy-cpu",
		Notes:             "296 MB GGUF; 4-vCPU benchmark: 0.729 vec MRR@10, 0.800 hybrid MRR@10, 1.06 ch/s, 34ms p50.",
	},
	{
		Name:              "embeddinggemma-2-256",
		Aliases:           []string{"gemma2-256"},
		Description:       "EmbeddingGemma 2 with 256d Matryoshka truncation (3x smaller vector index)",
		Runtime:           "llama_cpp",
		Provider:          "openai_compat",
		Model:             "embeddinggemma-2-UD-Q4_K_XL.gguf",
		HuggingFaceRepo:   "unsloth/embeddinggemma-2-GGUF",
		ArtifactFile:      "embeddinggemma-2-UD-Q4_K_XL.gguf",
		Pooling:           "mean",
		License:           "apache-2.0",
		ContextTokens:     8192,
		DefaultDims:       256,
		MatryoshkaDims:    []int{128, 256, 512, 768},
		QueryPrefix:       "task: code retrieval | query: ",
		CorpusQueryPrefix: "task: search result | query: ",
		Normalize:         true,
		SendDimensions:    true,
		DefaultBatchSize:  16,
		DefaultBaseURL:    "http://127.0.0.1:8089/v1",
		RecommendedFor:    "compact-index",
		Notes:             "168 MB GGUF; 4-vCPU benchmark: 0.760 vec MRR@10, 0.780 hybrid MRR@10 at 256d.",
	},
	{
		Name:             "jina-code-v2",
		Aliases:          []string{"jina-code-v2-gguf", "jina-v2-code"},
		Description:      "Jina Code Embeddings V2 (Q4_K_M GGUF, 768d, 8K ALiBi ctx) — fastest ultra-light CPU option",
		Runtime:          "llama_cpp",
		Provider:         "openai_compat",
		Model:            "jina-embeddings-v2-base-code-Q4_K_M.gguf",
		HuggingFaceRepo:  "gaianet/jina-embeddings-v2-base-code-GGUF",
		ArtifactFile:     "jina-embeddings-v2-base-code-Q4_K_M.gguf",
		Pooling:          "mean",
		License:          "apache-2.0",
		ContextTokens:    8192,
		DefaultDims:      768,
		Normalize:        true,
		DefaultBatchSize: 32,
		DefaultBaseURL:   "http://127.0.0.1:8089/v1",
		RecommendedFor:   "ci-fast",
		Notes:            "104 MB GGUF, 322 MB RSS; 4-vCPU benchmark: 2.14 ch/s (9.4s per 20-chunk PR), 14ms p50, 0.731 hybrid MRR@10.",
	},
	{
		Name:             "jina-code-v2-onnx",
		Aliases:          []string{"jina-code-v2-onnx-int8"},
		Description:      "Jina Code Embeddings V2 (INT8 ONNX via pure CPU onnxruntime, 768d, zero PyTorch)",
		Runtime:          "onnx_python",
		Provider:         "openai_compat",
		Model:            "jinaai/jina-embeddings-v2-base-code",
		HuggingFaceRepo:  "jinaai/jina-embeddings-v2-base-code",
		ArtifactFile:     "onnx/model_quantized.onnx",
		License:          "apache-2.0",
		ContextTokens:    8192,
		DefaultDims:      768,
		Normalize:        true,
		DefaultBatchSize: 16,
		DefaultBaseURL:   "http://127.0.0.1:8089/v1",
		RecommendedFor:   "onnx-cpu",
		Notes:            "154 MB INT8 ONNX; 4-vCPU benchmark: 1.85 ch/s, 7ms p50 query latency, 0.739 hybrid MRR@10.",
	},
	{
		Name:              "qwen3-embedding-0.6b",
		Aliases:           []string{"qwen3-0.6b"},
		Description:       "Qwen3-Embedding-0.6B (Q8_0 GGUF, 1024d, 32K ctx, instruction-aware)",
		Runtime:           "llama_cpp",
		Provider:          "openai_compat",
		Model:             "Qwen3-Embedding-0.6B-Q8_0.gguf",
		HuggingFaceRepo:   "Qwen/Qwen3-Embedding-0.6B-GGUF",
		ArtifactFile:      "Qwen3-Embedding-0.6B-Q8_0.gguf",
		Pooling:           "last",
		License:           "apache-2.0",
		ContextTokens:     32768,
		DefaultDims:       1024,
		MatryoshkaDims:    []int{128, 256, 512, 768, 1024},
		QueryPrefix:       "Instruct: Given a code search query, retrieve relevant source code passages\nQuery: ",
		CorpusQueryPrefix: "Instruct: Given a document search query, retrieve relevant passages that answer the query\nQuery: ",
		Normalize:         true,
		DefaultBatchSize:  8,
		DefaultBaseURL:    "http://127.0.0.1:8089/v1",
		RecommendedFor:    "long-context-32k",
		Notes:             "610 MB GGUF; 32K context window; 4-vCPU benchmark: 0.51 ch/s, 89ms p50, 0.730 hybrid MRR@10.",
	},
	{
		Name:              "qwen3-embedding-0.6b-512",
		Description:       "Qwen3-Embedding-0.6B with 512d Matryoshka truncation (32K ctx)",
		Runtime:           "llama_cpp",
		Provider:          "openai_compat",
		Model:             "Qwen3-Embedding-0.6B-Q8_0.gguf",
		HuggingFaceRepo:   "Qwen/Qwen3-Embedding-0.6B-GGUF",
		ArtifactFile:      "Qwen3-Embedding-0.6B-Q8_0.gguf",
		Pooling:           "last",
		License:           "apache-2.0",
		ContextTokens:     32768,
		DefaultDims:       512,
		MatryoshkaDims:    []int{128, 256, 512, 768, 1024},
		QueryPrefix:       "Instruct: Given a code search query, retrieve relevant source code passages\nQuery: ",
		CorpusQueryPrefix: "Instruct: Given a document search query, retrieve relevant passages that answer the query\nQuery: ",
		Normalize:         true,
		SendDimensions:    true,
		DefaultBatchSize:  8,
		DefaultBaseURL:    "http://127.0.0.1:8089/v1",
		RecommendedFor:    "long-context-compact",
		Notes:             "610 MB GGUF; 512d Matryoshka truncation, 0.686 vec MRR@10.",
	},
	{
		Name:             "bge-m3",
		Aliases:          []string{"baai/bge-m3"},
		Description:      "BAAI/bge-m3 (1024d, 8K ctx) — multilingual GPU server preset",
		Runtime:          "openai_compat",
		Provider:         "openai_compat",
		Model:            "BAAI/bge-m3",
		HuggingFaceRepo:  "BAAI/bge-m3",
		License:          "mit",
		ContextTokens:    8192,
		DefaultDims:      1024,
		Normalize:        true,
		DefaultBatchSize: 128,
		DefaultBaseURL:   "http://127.0.0.1:8089/v1",
		RecommendedFor:   "gpu-server",
		Notes:            "Best on dedicated GPU server (e.g. RTX 5060 Ti); 13.5 ch/s GPU, 0.743 hybrid MRR@10.",
	},
	{
		Name:           "lexical",
		Aliases:        []string{"none", "bm25"},
		Description:    "Zero-embedding pure lexical BM25F + positional phrase + AST symbol search",
		Runtime:        "none",
		Provider:       "",
		DefaultDims:    0,
		RecommendedFor: "zero-deps",
		Notes:          "0 MB model, <1ms query latency, 0.720 MRR@10 / 0.960 R@5 on code queries.",
	},
}

// ListEmbedPresets returns a copy of all built-in embedding presets in deterministic order.
func ListEmbedPresets() []EmbedPreset {
	out := make([]EmbedPreset, len(builtinEmbedPresets))
	copy(out, builtinEmbedPresets)
	return out
}

// LookupEmbedPreset resolves a preset by canonical name or case-insensitive alias.
func LookupEmbedPreset(name string) (EmbedPreset, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return EmbedPreset{}, false
	}
	for _, p := range builtinEmbedPresets {
		if strings.ToLower(p.Name) == key {
			return p, true
		}
		for _, a := range p.Aliases {
			if strings.ToLower(a) == key {
				return p, true
			}
		}
	}
	return EmbedPreset{}, false
}

// AvailableEmbedPresetNames returns sorted canonical preset names for error messages.
func AvailableEmbedPresetNames() []string {
	names := make([]string, len(builtinEmbedPresets))
	for i, p := range builtinEmbedPresets {
		names[i] = p.Name
	}
	sort.Strings(names)
	return names
}

// ApplyEmbedPreset populates unset fields on cfg from the named preset without
// overwriting explicit caller overrides (BaseURL, Dimensions, Model, QueryPrefix, BatchSize).
// It uses git_repo query prefixes; call ApplyEmbedPresetForSourceKind for corpus-aware prefixes.
func ApplyEmbedPreset(cfg *EmbeddingConfig, presetName string) error {
	return ApplyEmbedPresetForSourceKind(cfg, presetName, SourceKindGitRepo)
}

// ApplyEmbedPresetForSourceKind populates unset fields on cfg from the named preset
// using source-kind-appropriate asymmetric query prefixes (corpus document retrieval
// prefixes when sourceKind resolves to "corpus", code retrieval prefixes otherwise)
// without overwriting custom caller overrides. If cfg.QueryPrefix equals the opposite
// source kind's preset default (e.g. inherited from persisted registry defaults), it
// is adapted to sourceKind; callers accepting an explicit user override (such as CLI
// --embed-query-prefix or per-source registry config) reapply that override afterward.
func ApplyEmbedPresetForSourceKind(cfg *EmbeddingConfig, presetName, sourceKind string) error {
	if cfg == nil {
		return nil
	}
	name := strings.TrimSpace(presetName)
	if name == "" {
		name = strings.TrimSpace(cfg.Preset)
	}
	if name == "" {
		return nil
	}
	if strings.EqualFold(name, "auto") {
		name = DefaultEmbedPreset
		cfg.Managed = true
		if strings.TrimSpace(cfg.IdleTTL) == "" {
			cfg.IdleTTL = "5m"
		}
	}
	p, ok := LookupEmbedPreset(name)
	if !ok {
		return fmt.Errorf("unknown embed preset %q (available: %s)", name, strings.Join(AvailableEmbedPresetNames(), ", "))
	}
	cfg.Preset = p.Name
	if p.Runtime == "none" {
		cfg.Provider = ""
		cfg.Managed = false
		cfg.Dimensions = 0
		cfg.Model = ""
		cfg.BaseURL = ""
		cfg.BaseURLs = nil
		cfg.QueryPrefix = ""
		return nil
	}
	if cfg.Managed && p.Runtime == "llama_cpp" {
		if strings.TrimSpace(cfg.Provider) == "" || strings.TrimSpace(cfg.Provider) == "openai_compat" {
			cfg.Provider = "managed_llama"
		}
		cfg.BaseURL = ""
		cfg.BaseURLs = nil
		if strings.TrimSpace(cfg.IdleTTL) == "" {
			cfg.IdleTTL = "5m"
		}
	} else if strings.TrimSpace(cfg.Provider) == "" {
		cfg.Provider = p.Provider
	}
	if strings.TrimSpace(cfg.Model) == "" {
		cfg.Model = p.Model
	}
	if !cfg.Managed && len(cfg.EffectiveBaseURLs()) == 0 && p.DefaultBaseURL != "" {
		cfg.BaseURL = p.DefaultBaseURL
	}
	if cfg.Dimensions <= 0 {
		cfg.Dimensions = p.DefaultDims
	} else if len(p.MatryoshkaDims) > 0 {
		validDim := false
		for _, md := range p.MatryoshkaDims {
			if cfg.Dimensions == md {
				validDim = true
				break
			}
		}
		if !validDim {
			return fmt.Errorf("preset %q supports Matryoshka dimensions %v, got %d", p.Name, p.MatryoshkaDims, cfg.Dimensions)
		}
		if cfg.Dimensions < p.MatryoshkaDims[len(p.MatryoshkaDims)-1] {
			cfg.SendDimensions = true
		}
	}
	if p.SendDimensions {
		cfg.SendDimensions = true
	}
	if cfg.MaxContextTokens <= 0 && p.ContextTokens > 0 {
		cfg.MaxContextTokens = p.ContextTokens
	}
	normKind, _ := NormalizeSourceKind(sourceKind)
	curPrefix := cfg.QueryPrefix
	if strings.TrimSpace(curPrefix) == "" ||
		(normKind == SourceKindCorpus && p.CorpusQueryPrefix != "" && curPrefix == p.QueryPrefix) ||
		(normKind != SourceKindCorpus && p.QueryPrefix != "" && curPrefix == p.CorpusQueryPrefix) {
		if normKind == SourceKindCorpus && p.CorpusQueryPrefix != "" {
			cfg.QueryPrefix = p.CorpusQueryPrefix
		} else if p.QueryPrefix != "" {
			cfg.QueryPrefix = p.QueryPrefix
		}
	}
	if cfg.BatchSize <= 0 && p.DefaultBatchSize > 0 {
		cfg.BatchSize = p.DefaultBatchSize
	}
	if p.Normalize {
		cfg.Normalize = true
	}
	return nil
}
