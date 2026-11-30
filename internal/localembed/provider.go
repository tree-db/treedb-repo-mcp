package localembed

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/snissn/gomap/TreeDB/collections/embedding"
)

const (
	// ProviderName is the TreeDB embedding.Registry provider name for the
	// Go-managed local llama-server (Metal on Apple Silicon, CPU elsewhere).
	ProviderName = "managed_llama"
)

func init() {
	_ = embedding.DefaultRegistry().Register(ProviderName, newManagedLlamaEmbedder)
}

type managedEmbedder struct {
	mgr  *Manager
	spec Spec
}

func newManagedLlamaEmbedder(cfg embedding.Config) (embedding.Embedder, error) {
	if cfg.Dimensions <= 0 {
		return nil, fmt.Errorf("%s: dimensions must be > 0", ProviderName)
	}
	opts := cfg.Options
	spec := Spec{
		Preset:          strings.TrimSpace(opts["preset"]),
		Model:           strings.TrimSpace(opts["model"]),
		HuggingFaceRepo: strings.TrimSpace(opts["hf_repo"]),
		ArtifactFile:    strings.TrimSpace(opts["artifact_file"]),
		ExpectedSHA256:  strings.TrimSpace(opts["artifact_sha256"]),
		Pooling:         strings.TrimSpace(opts["pooling"]),
		Dimensions:      cfg.Dimensions,
		Normalize:       !strings.EqualFold(strings.TrimSpace(opts["normalize"]), "false"),
		SendDimensions:  strings.EqualFold(strings.TrimSpace(opts["send_dimensions"]), "true"),
		IdleTTL:         DefaultIdleTTL,
		CacheDir:        strings.TrimSpace(opts["cache_dir"]),
	}
	if spec.ArtifactFile == "" {
		spec.ArtifactFile = spec.Model
	}
	if spec.ArtifactFile == "" {
		return nil, fmt.Errorf("%s: model or artifact_file option is required", ProviderName)
	}
	if raw := strings.TrimSpace(opts["batch_size"]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			spec.BatchSize = n
		}
	}
	if raw := strings.TrimSpace(opts["max_context_tokens"]); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			spec.ContextTokens = n
		}
	}
	if raw := strings.TrimSpace(opts["idle_ttl"]); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid idle_ttl %q: %w", ProviderName, raw, err)
		}
		spec.IdleTTL = d
	}
	if raw := strings.TrimSpace(opts["use_gpu"]); raw != "" {
		v := strings.EqualFold(raw, "true") || raw == "1"
		spec.UseGPU = &v
	}
	return &managedEmbedder{
		mgr:  DefaultManager(),
		spec: spec,
	}, nil
}

func (e *managedEmbedder) EmbedBatch(ctx context.Context, texts [][]byte) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, embedding.ErrEmptyBatch
	}
	strs := make([]string, len(texts))
	for i, b := range texts {
		strs[i] = string(b)
	}
	return e.mgr.Embed(ctx, e.spec, strs)
}

func (e *managedEmbedder) Dimensions() int {
	return e.spec.Dimensions
}

func (e *managedEmbedder) MaxContextTokens() int {
	return e.spec.effectiveContextTokens()
}
