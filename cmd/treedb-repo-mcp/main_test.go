package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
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

func TestSyncMaintainPlanFreshVsIncrementalAndModes(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "a.go"), []byte("package pkg\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "b.go"), []byte("package pkg\n\nfunc B() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-maintain-plan")
	cfg.DisableGitHub = true

	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	defer st.Close()

	// 1. Fresh empty store -> freshBefore == true.
	freshBefore := isFreshColdSyncStore(st)
	if !freshBefore {
		t.Fatalf("expected isFreshColdSyncStore=true on empty store")
	}

	// 2. Cold sync with 0 deletions -> auto mode skips redundant post-sync maintenance (auto:skip).
	rStats1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	action, mode := resolveSyncMaintainPlan("", freshBefore, rStats1.FilesDeleted, st)
	if action != syncMaintainSkip || mode != "auto:skip" {
		t.Fatalf("cold sync plan = (%q, %q), want (%q, \"auto:skip\")", action, mode, syncMaintainSkip)
	}

	// 2b. Fresh cold sync with bloated leaf_vlog (> 256 MiB and > 2x value_vlog)
	// must trigger auto:compact so huge repos reclaim COW leaf segments by default.
	leafDir := filepath.Join(cfg.DBDir(), "leaf_vlog")
	if err := os.MkdirAll(leafDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dummyLeaf := filepath.Join(leafDir, "dummy-bloat-test.log")
	f, err := os.Create(dummyLeaf)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(260 << 20); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if a, m := resolveSyncMaintainPlan("", freshBefore, rStats1.FilesDeleted, st); a != syncMaintainCompactOnly || m != "auto:compact" {
		_ = os.Remove(dummyLeaf)
		t.Fatalf("bloated leaf_vlog cold sync plan = (%q, %q), want (%q, \"auto:compact\")", a, m, syncMaintainCompactOnly)
	}
	if err := os.Remove(dummyLeaf); err != nil {
		t.Fatal(err)
	}

	// 3. Explicit overrides work as expected.
	if a, m := resolveSyncMaintainPlan("full", freshBefore, 0, st); a != syncMaintainFull || m != "full" {
		t.Fatalf("full override = (%q, %q), want (%q, \"full\")", a, m, syncMaintainFull)
	}
	if a, m := resolveSyncMaintainPlan("compact", false, 5, st); a != syncMaintainCompactOnly || m != "compact" {
		t.Fatalf("compact override = (%q, %q), want (%q, \"compact\")", a, m, syncMaintainCompactOnly)
	}
	if a, m := resolveSyncMaintainPlan("skip", false, 5, st); a != syncMaintainSkip || m != "skip" {
		t.Fatalf("skip override = (%q, %q), want (%q, \"skip\")", a, m, syncMaintainSkip)
	}

	// 4. Subsequent sync sees isFreshColdSyncStore == false -> auto mode runs full maintain.
	if isFreshColdSyncStore(st) {
		t.Fatalf("expected isFreshColdSyncStore=false after initial sync")
	}
	if err := os.Remove(filepath.Join(repoDir, "pkg", "b.go")); err != nil {
		t.Fatal(err)
	}
	rStats2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("delete SyncRepo: %v", err)
	}
	if rStats2.FilesDeleted != 1 {
		t.Fatalf("expected FilesDeleted=1, got %d", rStats2.FilesDeleted)
	}
	// Both freshBefore=false and freshBefore=true with tombstones must select full maintain.
	if a, m := resolveSyncMaintainPlan("auto", false, rStats2.FilesDeleted, st); a != syncMaintainFull || m != "auto:full" {
		t.Fatalf("incremental delete plan = (%q, %q), want (%q, \"auto:full\")", a, m, syncMaintainFull)
	}
	if a, m := resolveSyncMaintainPlan("auto", true, 0, st); a != syncMaintainFull || m != "auto:full" {
		t.Fatalf("tombstone fallback plan = (%q, %q), want (%q, \"auto:full\")", a, m, syncMaintainFull)
	}
}

func TestRunSyncProfilesAndSmartMaintain(t *testing.T) {
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "hello.go"), []byte("package pkg\n\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(t.TempDir(), "data-sync-prof")
	cpuPath := filepath.Join(t.TempDir(), "sync.cpu.pprof")
	memPath := filepath.Join(t.TempDir(), "sync.mem.pprof")

	if err := runSync([]string{
		"--repo", repoDir,
		"--data-dir", dataDir,
		"--no-github",
		"--cpuprofile", cpuPath,
		"--memprofile", memPath,
	}); err != nil {
		t.Fatalf("runSync with profiles: %v", err)
	}
	for _, p := range []string{cpuPath, memPath} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("expected profile %q to exist: %v", p, err)
		}
		if info.Size() == 0 {
			t.Fatalf("expected profile %q to be non-empty", p)
		}
	}
}

func TestCorpusAndPDFFlagsAndDaemonAutoStartArgs(t *testing.T) {
	corpusDir := t.TempDir()
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. --dir alias + corpus auto-detection + corpus-aware embedding preset prefix + PDF flags propagate.
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := fs.Parse([]string{
		"--dir", corpusDir,
		"--source-kind", "corpus",
		"--max-doc-bytes", "67108864",
		"--pdf-extractor", "pdftotext",
		"--pdf-ocr", "off",
		"--pdf-max-pages", "500",
		"--pdf-chunk-size", "1400",
		"--pdf-chunk-overlap", "200",
		"--embed-preset", "embeddinggemma-2",
	}); err != nil {
		t.Fatalf("parse corpus flags: %v", err)
	}
	cfg, err := cf.toConfig()
	if err != nil {
		t.Fatalf("toConfig corpus: %v", err)
	}
	if cfg.RepoDir != corpusDir || !cfg.IsCorpus() || !cfg.EffectiveIndexPDFs() {
		t.Fatalf("unexpected corpus config: repo=%q kind=%q indexPDFs=%v", cfg.RepoDir, cfg.ResolvedSourceKind(), cfg.EffectiveIndexPDFs())
	}
	if cfg.Embedding.QueryPrefix != "task: search result | query: " {
		t.Fatalf("expected corpus QueryPrefix, got %q", cfg.Embedding.QueryPrefix)
	}
	args := cf.daemonAutoStartArgs(cfg)
	for k, want := range map[string]string{
		"--source-kind":       "corpus",
		"--max-doc-bytes":     "67108864",
		"--pdf-extractor":     "pdftotext",
		"--pdf-ocr":           "off",
		"--pdf-max-pages":     "500",
		"--pdf-chunk-size":    "1400",
		"--pdf-chunk-overlap": "200",
	} {
		i := slices.Index(args, k)
		if i < 0 || i+1 >= len(args) || args[i+1] != want {
			t.Fatalf("expected %s %s in auto-start args, got %v", k, want, args)
		}
	}

	// 2. Explicit --index-pdfs=false on corpus overrides auto-enable and propagates.
	fs2 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse([]string{"--dir", corpusDir, "--index-pdfs=false"}); err != nil {
		t.Fatalf("parse index-pdfs=false: %v", err)
	}
	cfg2, err := cf2.toConfig()
	if err != nil {
		t.Fatalf("toConfig index-pdfs=false: %v", err)
	}
	if cfg2.EffectiveIndexPDFs() {
		t.Fatalf("expected EffectiveIndexPDFs=false with --index-pdfs=false")
	}
	args2 := cf2.daemonAutoStartArgs(cfg2)
	if !slices.Contains(args2, "--index-pdfs=false") {
		t.Fatalf("expected --index-pdfs=false in auto-start args, got %v", args2)
	}

	// 3. Explicit --index-pdfs on git repo forces PDF indexing on while preserving git query prefix.
	fs3 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{"--repo", gitDir, "--index-pdfs", "--embed-preset", "embeddinggemma-2"}); err != nil {
		t.Fatalf("parse git + index-pdfs: %v", err)
	}
	cfg3, err := cf3.toConfig()
	if err != nil {
		t.Fatalf("toConfig git + index-pdfs: %v", err)
	}
	if cfg3.IsCorpus() || !cfg3.EffectiveIndexPDFs() {
		t.Fatalf("expected git_repo with EffectiveIndexPDFs=true, got corpus=%v indexPDFs=%v", cfg3.IsCorpus(), cfg3.EffectiveIndexPDFs())
	}
	if cfg3.Embedding.QueryPrefix != "task: code retrieval | query: " {
		t.Fatalf("git repo QueryPrefix changed unexpectedly: got %q", cfg3.Embedding.QueryPrefix)
	}
	args3 := cf3.daemonAutoStartArgs(cfg3)
	if !slices.Contains(args3, "--index-pdfs=true") {
		t.Fatalf("expected --index-pdfs=true in auto-start args, got %v", args3)
	}

	// 4. Invalid --source-kind fails closed.
	fs4 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf4 commonFlags
	bindCommonFlags(fs4, &cf4)
	if err := fs4.Parse([]string{"--dir", corpusDir, "--source-kind", "bogus"}); err != nil {
		t.Fatalf("parse bogus source-kind: %v", err)
	}
	if _, err := cf4.toConfig(); err == nil {
		t.Fatalf("expected toConfig error for invalid --source-kind")
	}

	// 5. --pack cannot be combined with --dir (alias for --repo).
	if err := validatePackFlagExclusion(map[string]bool{"dir": true}); err == nil {
		t.Fatalf("expected validatePackFlagExclusion to reject --dir with --pack")
	}

	// 6. Explicit --embed-query-prefix on corpus is preserved even if equal to code retrieval default.
	fs6 := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf6 commonFlags
	bindCommonFlags(fs6, &cf6)
	if err := fs6.Parse([]string{
		"--dir", corpusDir,
		"--embed-preset", "embeddinggemma-2",
		"--embed-query-prefix", "task: code retrieval | query: ",
	}); err != nil {
		t.Fatalf("parse explicit corpus query prefix: %v", err)
	}
	cfg6, err := cf6.toConfig()
	if err != nil {
		t.Fatalf("toConfig explicit corpus query prefix: %v", err)
	}
	if cfg6.Embedding.QueryPrefix != "task: code retrieval | query: " {
		t.Fatalf("explicit --embed-query-prefix on corpus overwritten: got %q", cfg6.Embedding.QueryPrefix)
	}
}

func TestResolveCLIProfile(t *testing.T) {
	cases := []struct {
		profile  string
		codeOnly bool
		want     string
		wantErr  bool
	}{
		{"", false, "full", false},
		{"full", false, "full", false},
		{"code", false, "code", false},
		{"docs", false, "docs", false},
		{"review", false, "review", false},
		{"", true, "code", false},
		{"code", true, "code", false},
		{"full", true, "code", false},
		{"docs", true, "", true},
		{"review", true, "", true},
		{"invalid", false, "", true},
	}
	for _, tc := range cases {
		got, err := resolveCLIProfile(tc.profile, tc.codeOnly)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("resolveCLIProfile(%q, %v) = %q, want error", tc.profile, tc.codeOnly, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("resolveCLIProfile(%q, %v) = (%q, %v), want (%q, nil)", tc.profile, tc.codeOnly, got, err, tc.want)
		}
	}
}

func TestPDFOCRCLIFlagsAndDaemonAutoStartArgs(t *testing.T) {
	corpusDir := t.TempDir()
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := fs.Parse([]string{
		"--repo", corpusDir,
		"--pdf-ocr", "cmd",
		"--pdf-ocr-cmd", "my-ocr-bin {image}",
		"--pdf-ocr-concurrency", "3",
		"--pdf-ocr-max-pages", "75",
		"--pdf-ocr-timeout", "30s",
	}); err != nil {
		t.Fatalf("parse pdf-ocr flags: %v", err)
	}
	cfg, err := cf.toConfig()
	if err != nil {
		t.Fatalf("toConfig: %v", err)
	}
	if cfg.EffectivePDFOCR() != "cmd" || cfg.EffectivePDFOCRCmd() != "my-ocr-bin {image}" ||
		cfg.EffectivePDFOCRConcurrency() != 3 || cfg.EffectivePDFOCRMaxPages() != 75 ||
		cfg.EffectivePDFOCRTimeout() != 30*time.Second {
		t.Fatalf("unexpected PDF OCR config from flags: %+v", cfg)
	}
	args := cf.daemonAutoStartArgs(cfg)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--pdf-ocr cmd",
		"--pdf-ocr-cmd my-ocr-bin {image}",
		"--pdf-ocr-concurrency 3",
		"--pdf-ocr-max-pages 75",
		"--pdf-ocr-timeout 30s",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in daemonAutoStartArgs, got: %s", want, joined)
		}
	}

	// Invalid PDF OCR CLI flag combinations must fail closed in toConfig.
	for name, badArgs := range map[string][]string{
		"bogus_mode":      {"--repo", corpusDir, "--pdf-ocr", "bogus"},
		"cmd_without_cmd": {"--repo", corpusDir, "--pdf-ocr", "cmd"},
		"off_with_cmd":    {"--repo", corpusDir, "--pdf-ocr", "off", "--pdf-ocr-cmd", "my-ocr {image}"},
		"neg_concurrency": {"--repo", corpusDir, "--pdf-ocr-concurrency", "-1"},
		"neg_max_pages":   {"--repo", corpusDir, "--pdf-ocr-max-pages", "-10"},
		"neg_timeout":     {"--repo", corpusDir, "--pdf-ocr-timeout", "-5s"},
	} {
		badFS := flag.NewFlagSet("mcp", flag.ContinueOnError)
		var badCF commonFlags
		bindCommonFlags(badFS, &badCF)
		if err := badFS.Parse(badArgs); err != nil {
			t.Fatalf("%s parse: %v", name, err)
		}
		if _, err := badCF.toConfig(); err == nil {
			t.Fatalf("%s expected toConfig validation error, got nil", name)
		}
	}
}

func TestRichDocCLIFlagsAndAutoStartPropagation(t *testing.T) {
	corpusDir := t.TempDir()
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Non-git corpus auto-enables EffectiveIndexRichDocs()=true.
	fs1 := flag.NewFlagSet("sync", flag.ContinueOnError)
	var cf1 commonFlags
	bindCommonFlags(fs1, &cf1)
	if err := fs1.Parse([]string{"--dir", corpusDir}); err != nil {
		t.Fatalf("parse corpus: %v", err)
	}
	cfg1, err := cf1.toConfig()
	if err != nil {
		t.Fatalf("toConfig corpus: %v", err)
	}
	if !cfg1.EffectiveIndexRichDocs() {
		t.Fatalf("expected corpus EffectiveIndexRichDocs=true")
	}

	// 2. Explicit --index-rich-docs=false on corpus overrides and propagates.
	fs2 := flag.NewFlagSet("daemon", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse([]string{"--dir", corpusDir, "--index-rich-docs=false"}); err != nil {
		t.Fatalf("parse index-rich-docs=false: %v", err)
	}
	cfg2, err := cf2.toConfig()
	if err != nil {
		t.Fatalf("toConfig index-rich-docs=false: %v", err)
	}
	if cfg2.EffectiveIndexRichDocs() {
		t.Fatalf("expected EffectiveIndexRichDocs=false")
	}
	if !slices.Contains(cf2.daemonAutoStartArgs(cfg2), "--index-rich-docs=false") {
		t.Fatalf("expected --index-rich-docs=false in daemonAutoStartArgs: %v", cf2.daemonAutoStartArgs(cfg2))
	}

	// 3. Explicit --index-rich-docs on git repo enables and propagates.
	fs3 := flag.NewFlagSet("pack", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{"--repo", gitDir, "--index-rich-docs"}); err != nil {
		t.Fatalf("parse git + index-rich-docs: %v", err)
	}
	cfg3, err := cf3.toConfig()
	if err != nil {
		t.Fatalf("toConfig git + index-rich-docs: %v", err)
	}
	if !cfg3.EffectiveIndexRichDocs() {
		t.Fatalf("expected git_repo EffectiveIndexRichDocs=true with --index-rich-docs")
	}
	if !slices.Contains(cf3.daemonAutoStartArgs(cfg3), "--index-rich-docs=true") {
		t.Fatalf("expected --index-rich-docs=true in daemonAutoStartArgs: %v", cf3.daemonAutoStartArgs(cfg3))
	}
}

func TestServeAndCloseDaemon(t *testing.T) {
	serveErr := errors.New("listen failed")
	closeErr := errors.New("store flush failed")
	for _, tt := range []struct {
		name     string
		serveErr error
		closeErr error
	}{
		{name: "clean"},
		{name: "serve only", serveErr: serveErr},
		{name: "close only", closeErr: closeErr},
		{name: "serve and close", serveErr: serveErr, closeErr: closeErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			served := false
			closeCalls := 0
			got := serveAndCloseDaemon(func() error {
				closeCalls++
				if !served {
					t.Error("closed before serving")
				}
				return tt.closeErr
			}, func() error {
				served = true
				return tt.serveErr
			})
			if closeCalls != 1 {
				t.Errorf("close called %d times, want 1", closeCalls)
			}
			if tt.closeErr == nil && got != tt.serveErr {
				t.Errorf("returned %v, want original serve result %v", got, tt.serveErr)
			}
			if tt.serveErr != nil && !errors.Is(got, tt.serveErr) {
				t.Errorf("returned %v, missing serve error %v", got, tt.serveErr)
			}
			if tt.closeErr != nil && !errors.Is(got, tt.closeErr) {
				t.Errorf("returned %v, missing close error %v", got, tt.closeErr)
			}
		})
	}
}
