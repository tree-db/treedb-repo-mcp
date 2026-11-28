package main

import (
	"flag"
	"slices"
	"testing"
	"time"
)

func TestDurabilityProfileFlagAndDaemonAutoStartArgs(t *testing.T) {
	t.Setenv("TREEDB_MCP_DURABILITY_PROFILE", "")
	repoDir := t.TempDir()

	// 1. Default propagates --durability-profile auto to daemon auto-start args.
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := fs.Parse([]string{"--repo", repoDir}); err != nil {
		t.Fatalf("parse default flags: %v", err)
	}
	cfg, err := cf.toConfig()
	if err != nil {
		t.Fatalf("toConfig default: %v", err)
	}
	if got := cfg.EffectiveDurabilityProfile(); got != "auto" {
		t.Fatalf("expected EffectiveDurabilityProfile=auto, got %q", got)
	}
	args := cf.daemonAutoStartArgs(cfg)
	idxDef := slices.Index(args, "--durability-profile")
	if idxDef < 0 || idxDef+1 >= len(args) || args[idxDef+1] != "auto" {
		t.Fatalf("expected --durability-profile auto in auto-start args, got %v", args)
	}

	// 2. Env var TREEDB_MCP_DURABILITY_PROFILE binds and propagates; explicit CLI --durability-profile auto overrides it.
	t.Setenv("TREEDB_MCP_DURABILITY_PROFILE", "command_wal_durable")
	fsEnv := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cfEnv commonFlags
	bindCommonFlags(fsEnv, &cfEnv)
	if err := fsEnv.Parse([]string{"--repo", repoDir}); err != nil {
		t.Fatalf("parse env flags: %v", err)
	}
	cfgEnv, err := cfEnv.toConfig()
	if err != nil {
		t.Fatalf("toConfig env: %v", err)
	}
	if got := cfgEnv.EffectiveDurabilityProfile(); got != "command_wal_durable" {
		t.Fatalf("expected env EffectiveDurabilityProfile=command_wal_durable, got %q", got)
	}
	fsOverride := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cfOverride commonFlags
	bindCommonFlags(fsOverride, &cfOverride)
	if err := fsOverride.Parse([]string{"--repo", repoDir, "--durability-profile", "auto"}); err != nil {
		t.Fatalf("parse override flags: %v", err)
	}
	cfgOverride, err := cfOverride.toConfig()
	if err != nil {
		t.Fatalf("toConfig override: %v", err)
	}
	argsOverride := cfOverride.daemonAutoStartArgs(cfgOverride)
	idxOv := slices.Index(argsOverride, "--durability-profile")
	if idxOv < 0 || idxOv+1 >= len(argsOverride) || argsOverride[idxOv+1] != "auto" {
		t.Fatalf("expected --durability-profile auto override in auto-start args, got %v", argsOverride)
	}
	t.Setenv("TREEDB_MCP_DURABILITY_PROFILE", "")

	// 3. Explicit command_wal_durable propagates to auto-started daemon.
	fs2 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse([]string{"--repo", repoDir, "--durability-profile", "command_wal_durable"}); err != nil {
		t.Fatalf("parse command_wal_durable: %v", err)
	}
	cfg2, err := cf2.toConfig()
	if err != nil {
		t.Fatalf("toConfig command_wal_durable: %v", err)
	}
	args2 := cf2.daemonAutoStartArgs(cfg2)
	idx := slices.Index(args2, "--durability-profile")
	if idx < 0 || idx+1 >= len(args2) || args2[idx+1] != "command_wal_durable" {
		t.Fatalf("expected --durability-profile command_wal_durable in auto-start args, got %v", args2)
	}

	// 3. Invalid durability profile fails closed.
	fs3 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{"--repo", repoDir, "--durability-profile", "bogus"}); err != nil {
		t.Fatalf("parse bogus: %v", err)
	}
	if _, err := cf3.toConfig(); err == nil {
		t.Fatalf("expected error for unsupported durability profile")
	}

	// 4. Explicit no_wal_fast conflicts with embeddings and fails closed.
	fs4 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf4 commonFlags
	bindCommonFlags(fs4, &cf4)
	if err := fs4.Parse([]string{
		"--repo", repoDir,
		"--durability-profile", "no_wal_fast",
		"--embed-provider", "hashing",
		"--embed-dims", "64",
	}); err != nil {
		t.Fatalf("parse no_wal_fast + embed: %v", err)
	}
	if _, err := cf4.toConfig(); err == nil {
		t.Fatalf("expected error for no_wal_fast with embeddings enabled")
	}
}

func TestGitPollFlagsAndDaemonAutoStartArgs(t *testing.T) {
	repoDir := t.TempDir()

	// 1. Default flags enable --git-poll 1m0s and propagate it to auto-started daemon.
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := fs.Parse([]string{"--repo", repoDir}); err != nil {
		t.Fatalf("parse default flags: %v", err)
	}
	cfg, err := cf.toConfig()
	if err != nil {
		t.Fatalf("toConfig default: %v", err)
	}
	if cfg.GitPollInterval != 60*time.Second {
		t.Fatalf("expected default GitPollInterval=60s, got %s", cfg.GitPollInterval)
	}
	args := cf.daemonAutoStartArgs(cfg)
	idx := slices.Index(args, "--git-poll")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "1m0s" {
		t.Fatalf("expected --git-poll 1m0s in auto-start args, got %v", args)
	}

	// 2. Explicit --git-poll 0 propagates 0s and omits --git-remote / --git-branch.
	fs2 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse([]string{"--repo", repoDir, "--git-poll", "0", "--git-remote", "upstream", "--git-branch", "main"}); err != nil {
		t.Fatalf("parse disabled flags: %v", err)
	}
	cfg2, err := cf2.toConfig()
	if err != nil {
		t.Fatalf("toConfig disabled: %v", err)
	}
	if cfg2.GitPollInterval != 0 {
		t.Fatalf("expected GitPollInterval=0, got %s", cfg2.GitPollInterval)
	}
	args2 := cf2.daemonAutoStartArgs(cfg2)
	idx2 := slices.Index(args2, "--git-poll")
	if idx2 < 0 || idx2+1 >= len(args2) || args2[idx2+1] != "0s" {
		t.Fatalf("expected --git-poll 0s in auto-start args, got %v", args2)
	}
	if slices.Contains(args2, "--git-remote") || slices.Contains(args2, "--git-branch") {
		t.Fatalf("expected --git-remote/--git-branch omitted when disabled, got %v", args2)
	}

	// 3. Explicit --git-poll 30s --git-remote upstream --git-branch release propagates all three.
	fs3 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{"--repo", repoDir, "--git-poll", "30s", "--git-remote", "upstream", "--git-branch", "release"}); err != nil {
		t.Fatalf("parse custom flags: %v", err)
	}
	cfg3, err := cf3.toConfig()
	if err != nil {
		t.Fatalf("toConfig custom: %v", err)
	}
	args3 := cf3.daemonAutoStartArgs(cfg3)
	for k, want := range map[string]string{
		"--git-poll":   "30s",
		"--git-remote": "upstream",
		"--git-branch": "release",
	} {
		i := slices.Index(args3, k)
		if i < 0 || i+1 >= len(args3) || args3[i+1] != want {
			t.Fatalf("expected %s %s in auto-start args, got %v", k, want, args3)
		}
	}
}

func TestEmbedEncodingFormatAndVectorModeFlags(t *testing.T) {
	repoDir := t.TempDir()

	// 1. Default embed flags: batch size 128, vector mode quantized_rerank, encoding format empty.
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := fs.Parse([]string{
		"--repo", repoDir,
		"--embed-provider", "openai_compat",
		"--embed-dims", "768",
		"--embed-url", "http://127.0.0.1:8080/v1",
		"--embed-model", "test-model",
	}); err != nil {
		t.Fatalf("parse embed flags: %v", err)
	}
	cfg, err := cf.toConfig()
	if err != nil {
		t.Fatalf("toConfig default embed: %v", err)
	}
	if cfg.Embedding.BatchSize != 128 {
		t.Fatalf("expected default BatchSize=128, got %d", cfg.Embedding.BatchSize)
	}
	if cfg.Embedding.VectorMode != "quantized_rerank" {
		t.Fatalf("expected default VectorMode=quantized_rerank, got %q", cfg.Embedding.VectorMode)
	}
	if cfg.Embedding.EncodingFormat != "" {
		t.Fatalf("expected default EncodingFormat empty, got %q", cfg.Embedding.EncodingFormat)
	}
	args := cf.daemonAutoStartArgs(cfg)
	if idx := slices.Index(args, "--embed-batch-size"); idx < 0 || idx+1 >= len(args) || args[idx+1] != "128" {
		t.Fatalf("expected --embed-batch-size 128 in auto-start args, got %v", args)
	}
	if idx := slices.Index(args, "--embed-vector-mode"); idx < 0 || idx+1 >= len(args) || args[idx+1] != "quantized_rerank" {
		t.Fatalf("expected --embed-vector-mode quantized_rerank in auto-start args, got %v", args)
	}

	// 2. Explicit env vars + flags propagate --embed-encoding-format and --embed-vector-mode.
	t.Setenv("TREEDB_MCP_EMBED_ENCODING_FORMAT", "base64")
	t.Setenv("TREEDB_MCP_EMBED_VECTOR_MODE", "exact")
	fs2 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse([]string{
		"--repo", repoDir,
		"--embed-provider", "openai_compat",
		"--embed-dims", "768",
	}); err != nil {
		t.Fatalf("parse env embed flags: %v", err)
	}
	cfg2, err := cf2.toConfig()
	if err != nil {
		t.Fatalf("toConfig env embed: %v", err)
	}
	if cfg2.Embedding.EncodingFormat != "base64" || cfg2.Embedding.VectorMode != "exact" {
		t.Fatalf("expected base64/exact from env, got %+v", cfg2.Embedding)
	}
	args2 := cf2.daemonAutoStartArgs(cfg2)
	for k, want := range map[string]string{
		"--embed-encoding-format": "base64",
		"--embed-vector-mode":     "exact",
	} {
		i := slices.Index(args2, k)
		if i < 0 || i+1 >= len(args2) || args2[i+1] != want {
			t.Fatalf("expected %s %s in auto-start args, got %v", k, want, args2)
		}
	}

	// 3. Invalid --embed-encoding-format / --embed-vector-mode fail closed in toConfig.
	fs3 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{
		"--repo", repoDir,
		"--embed-provider", "hashing",
		"--embed-dims", "32",
		"--embed-vector-mode", "invalid_mode",
	}); err != nil {
		t.Fatalf("parse invalid vector mode: %v", err)
	}
	if _, err := cf3.toConfig(); err == nil {
		t.Fatalf("expected toConfig error for invalid --embed-vector-mode")
	}
}

func TestEmbedMaxTokensAndQueryPrefixFlags(t *testing.T) {
	repoDir := t.TempDir()

	// 1. CLI flags parse and propagate in daemonAutoStartArgs (preserving trailing space in prefix).
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	wantPrefix := "Represent this sentence for searching relevant passages: "
	if err := fs.Parse([]string{
		"--repo", repoDir,
		"--embed-provider", "openai_compat",
		"--embed-dims", "384",
		"--embed-url", "http://127.0.0.1:8080/v1",
		"--embed-model", "bge-small-en-v1.5",
		"--embed-max-tokens", "512",
		"--embed-query-prefix", wantPrefix,
	}); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	cfg, err := cf.toConfig()
	if err != nil {
		t.Fatalf("toConfig: %v", err)
	}
	if cfg.Embedding.MaxContextTokens != 512 {
		t.Fatalf("MaxContextTokens = %d, want 512", cfg.Embedding.MaxContextTokens)
	}
	if cfg.Embedding.QueryPrefix != wantPrefix {
		t.Fatalf("QueryPrefix = %q, want %q", cfg.Embedding.QueryPrefix, wantPrefix)
	}
	args := cf.daemonAutoStartArgs(cfg)
	for k, want := range map[string]string{
		"--embed-max-tokens":   "512",
		"--embed-query-prefix": wantPrefix,
	} {
		i := slices.Index(args, k)
		if i < 0 || i+1 >= len(args) || args[i+1] != want {
			t.Fatalf("expected %s %q in auto-start args, got %v", k, want, args)
		}
	}

	// 2. Environment variables bind cleanly.
	t.Setenv("TREEDB_MCP_EMBED_MAX_TOKENS", "1024")
	t.Setenv("TREEDB_MCP_EMBED_QUERY_PREFIX", "query: ")
	fs2 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse([]string{
		"--repo", repoDir,
		"--embed-provider", "hashing",
		"--embed-dims", "32",
	}); err != nil {
		t.Fatalf("parse env flags: %v", err)
	}
	cfg2, err := cf2.toConfig()
	if err != nil {
		t.Fatalf("toConfig env: %v", err)
	}
	if cfg2.Embedding.MaxContextTokens != 1024 || cfg2.Embedding.QueryPrefix != "query: " {
		t.Fatalf("unexpected env embedding config: %+v", cfg2.Embedding)
	}

	// 3. Negative --embed-max-tokens fails closed in toConfig.
	fs3 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{
		"--repo", repoDir,
		"--embed-provider", "hashing",
		"--embed-dims", "32",
		"--embed-max-tokens", "-5",
	}); err != nil {
		t.Fatalf("parse negative max tokens: %v", err)
	}
	if _, err := cf3.toConfig(); err == nil {
		t.Fatalf("expected toConfig error for negative --embed-max-tokens")
	}
}
