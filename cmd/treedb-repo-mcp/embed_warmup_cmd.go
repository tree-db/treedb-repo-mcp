package main

import (
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
)

func runEmbedWarmup(args []string) error {
	fs := flag.NewFlagSet("embed-warmup", flag.ExitOnError)
	presetName := fs.String("preset", config.DefaultEmbedPreset, "Embedding preset to download and verify (e.g. embeddinggemma-2, embeddinggemma-2-q8, jina-code-v2, qwen3-embedding-0.6b)")
	idleTTL := fs.String("idle-ttl", "5m", "Idle auto-sleep duration for managed llama-server")
	asJSON := fs.Bool("json", false, "Print warmup status as JSON")
	_ = fs.Parse(args)

	emb := config.EmbeddingConfig{
		Preset:  strings.TrimSpace(*presetName),
		Managed: true,
		IdleTTL: strings.TrimSpace(*idleTTL),
	}
	if err := config.ApplyEmbedPreset(&emb, emb.Preset); err != nil {
		return err
	}
	p, ok := config.LookupEmbedPreset(emb.Preset)
	if !ok || p.Runtime != "llama_cpp" {
		return fmt.Errorf("embed-warmup requires a llama_cpp preset, got %q", emb.Preset)
	}
	ttl, err := time.ParseDuration(emb.IdleTTL)
	if err != nil {
		return fmt.Errorf("invalid --idle-ttl %q: %w", emb.IdleTTL, err)
	}

	ctx, cancel := signalContext()
	defer cancel()

	spec := localembed.Spec{
		Preset:          p.Name,
		Model:           p.Model,
		HuggingFaceRepo: p.HuggingFaceRepo,
		ArtifactFile:    p.ArtifactFile,
		Pooling:         p.Pooling,
		ContextTokens:   p.ContextTokens,
		Dimensions:      emb.Dimensions,
		Normalize:       emb.Normalize,
		BatchSize:       emb.BatchSize,
		IdleTTL:         ttl,
	}
	t0 := time.Now()
	st, err := localembed.DefaultManager().Warmup(ctx, spec)
	if err != nil {
		return err
	}
	vecs, err := localembed.DefaultManager().Embed(ctx, spec, []string{"treedb-repo-mcp warmup"})
	if err != nil {
		return err
	}
	elapsed := time.Since(t0)
	if *asJSON {
		out := map[string]any{
			"ok":         true,
			"preset":     p.Name,
			"backend":    st.Backend,
			"dims":       len(vecs[0]),
			"elapsed_ms": elapsed.Milliseconds(),
			"status":     st,
		}
		b, _ := jsoncodec.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	fmt.Printf("Managed embedder ready: preset=%s backend=%s dims=%d elapsed=%s\n", p.Name, st.Backend, len(vecs[0]), elapsed.Round(time.Millisecond))
	return nil
}
