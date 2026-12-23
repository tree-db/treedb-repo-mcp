package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"treedb.dev/objstore"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runPack(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runPackWithWriters(ctx, args, os.Stdout, os.Stderr)
}

func runPackWithWriters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	outDir := fs.String("out", "", "Output directory for treedb-index-<shortsha>.tar.zst, treedb-index-manifest.json, and treedb-index.sha256 (required)")
	doSync := fs.Bool("sync", false, "Sync repository before checkpointing and packing (default: false)")
	gitRef := fs.String("git-ref", "", "Optional git ref label recorded in the manifest (e.g. refs/heads/main)")
	tag := fs.String("tag", "", "Optional release tag label recorded in the manifest (e.g. treedb-index-latest)")
	archiveSuffix := fs.String("archive-suffix", "", "Optional immutable generation suffix appended before .tar.zst (e.g. r12345-1 for same-SHA CI reruns)")
	builtAtRaw := fs.String("built-at", "", "Optional RFC 3339 UTC timestamp recorded in the manifest (defaults deterministically to max source file mtime)")
	doCheckpoint := fs.Bool("checkpoint", true, "Maintain and checkpoint a private copy before packing (applies when --sync=false). False verifies the source and allows small sparse layouts up to four segment files")
	includeGitHub := fs.Bool("include-github", false, "When --sync is set, also sync GitHub issues/PRs/comments (default: false)")
	emitRemoteLayout := fs.Bool("emit-remote-layout", false, "Also emit tiny index-only archive (treedb-index-meta-*.tar.zst) and per-segment .log assets for HTTP Range queries")
	if err := fs.Parse(args); err != nil {
		return err
	}

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	outPath := strings.TrimSpace(*outDir)
	if outPath == "" {
		return errors.New("pack requires --out <dir>")
	}
	if *doSync && explicit["checkpoint"] && !*doCheckpoint {
		return errors.New("pack: --checkpoint=false cannot be combined with --sync")
	}

	var packOpts releasepack.PackOptions
	var borrowedInventory *objstore.SnapshotInventory
	packOpts.OutDir = outPath
	packOpts.SchemaVersion = store.SchemaVersion
	packOpts.TreeDBRepoMCPVersion = mcpserver.ServerVersion
	packOpts.GitRef = strings.TrimSpace(*gitRef)
	packOpts.Tag = strings.TrimSpace(*tag)
	packOpts.ArchiveSuffix = strings.TrimSpace(*archiveSuffix)
	packOpts.EmitRemoteLayout = *emitRemoteLayout
	if raw := strings.TrimSpace(*builtAtRaw); raw != "" {
		ts, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return fmt.Errorf("pack: invalid --built-at %q (want RFC 3339): %w", raw, err)
		}
		packOpts.BuiltAt = ts.UTC()
	}

	if *doSync {
		cf.noGitHub = !*includeGitHub
		cfg, err := cf.toConfig()
		if err != nil {
			return err
		}
		if explicit["github-repo"] && strings.TrimSpace(cf.githubRepo) != "" {
			cfg.GitHubRepo = strings.TrimSpace(cf.githubRepo)
		}

		st, err := store.OpenForSync(cfg)
		if err != nil {
			return err
		}

		logf := func(format string, a ...any) {
			fmt.Fprintf(stderr, "[pack] "+format+"\n", a...)
		}

		repoStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{Logf: logf})
		if err == nil {
			err = repoStats.IncompleteError()
		}
		if err != nil {
			_ = st.Close()
			return fmt.Errorf("sync repo: %w", err)
		}
		if !cfg.DisableGitHub && strings.TrimSpace(cfg.GitHubRepo) != "" {
			ghClient, ghErr := ingest.NewGitHubClient("")
			if ghErr != nil {
				_ = st.Close()
				return fmt.Errorf("init github client: %w", ghErr)
			}
			ghClient.Logf = logf
			if _, err := ingest.SyncGitHub(ctx, st, ghClient, false); err != nil {
				_ = st.Close()
				return fmt.Errorf("sync github: %w", err)
			}
		}

		if err := st.PreparePortableSnapshot(ctx); err != nil {
			_ = st.Close()
			return fmt.Errorf("prepare portable snapshot: %w", err)
		}

		rec, _, _ := st.GetSyncState("repo")
		ghRec, _, _ := st.GetSyncState("github")
		analyzerSpec := st.TextAnalyzerFor(st.RepoChunks)
		if err := st.Close(); err != nil {
			return fmt.Errorf("close store: %w", err)
		}

		indexedSHA := strings.TrimSpace(rec.HeadSHA)
		if indexedSHA == "" {
			indexedSHA = strings.TrimSpace(repoStats.HeadSHA)
		}
		repoSlug := strings.TrimSpace(cfg.GitHubRepo)
		if repoSlug == "" {
			repoSlug = strings.TrimSpace(rec.GitHubRepo)
		}
		if repoSlug == "" {
			repoSlug = strings.TrimSpace(ghRec.GitHubRepo)
		}

		packOpts.DataDir = cfg.DataDir
		packOpts.Repo = repoSlug
		packOpts.SourceKind = firstNonEmpty(rec.SourceKind, cfg.ResolvedSourceKind())
		packOpts.IndexedSHA = indexedSHA
		packOpts.FilesIndexed = rec.FilesIndexed
		packOpts.ChunksIndexed = rec.ChunksIndexed
		packOpts.SymbolsIndexed = rec.SymbolsIndexed
		packOpts.EmbedPreset = cfg.Embedding.Preset
		packOpts.EmbedProvider = firstNonEmpty(cfg.Embedding.Provider, rec.EmbedProvider)
		packOpts.EmbedModel = firstNonEmpty(cfg.Embedding.Model, rec.EmbedModel)
		packOpts.EmbedDims = firstPositive(cfg.Embedding.Dimensions, rec.EmbedDims)
		packOpts.EmbedFingerprint = firstNonEmpty(cfg.Embedding.Fingerprint(), rec.EmbedFingerprint)
		packOpts.TextAnalyzer = string(analyzerSpec.Analyzer)
		packOpts.TextAnalyzerFingerprint = store.TextAnalyzerFingerprintFor(analyzerSpec.Analyzer, analyzerSpec.Options)
	} else {
		// --sync=false: never invoke DefaultConfig(".") / DetectGitHubRepo(".")
		// and never initialize an empty database.
		rawDataDir := strings.TrimSpace(cf.dataDir)
		if rawDataDir == "" {
			return errors.New("pack requires --data-dir <dir> when --sync is false")
		}
		absDataDir, err := filepath.Abs(rawDataDir)
		if err != nil {
			return fmt.Errorf("resolve data dir: %w", err)
		}
		indexPath := filepath.Join(absDataDir, "treedb", "index.db")
		fi, statErr := os.Stat(indexPath)
		if statErr != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("pack: existing TreeDB index not found at %q (pass --sync to index first)", indexPath)
		}

		durProfile := config.DurabilityProfileAuto
		if explicit["durability-profile"] {
			durProfile = strings.TrimSpace(cf.durabilityProfile)
		}
		cfg := config.Config{
			DataDir:           absDataDir,
			DisableGitHub:     true,
			DisableWatch:      true,
			DurabilityProfile: durProfile,
		}
		if explicit["embed-preset"] || explicit["embed-provider"] || explicit["embed-managed"] {
			embCfg, err := cf.buildEmbeddingConfig()
			if err != nil {
				return err
			}
			cfg.Embedding = embCfg
		}
		if err := cfg.ValidateDurabilityProfile(); err != nil {
			return err
		}

		if *doCheckpoint {
			privateDataDir, cleanup, err := releasepack.CloneBorrowedPhysicalStore(ctx, absDataDir, outPath)
			if err != nil {
				return err
			}
			defer cleanup()
			cfg.DataDir = privateDataDir
		} else if err := releasepack.RequireBorrowedSourceLock(absDataDir); err != nil {
			return err
		}

		st, err := store.Open(cfg, !*doCheckpoint)
		if err != nil {
			return err
		}
		if err := ingest.IncompletePDFs(st); err != nil {
			_ = st.Close()
			return err
		}
		if *doCheckpoint {
			if err := st.PreparePortableSnapshot(ctx); err != nil {
				_ = st.Close()
				return fmt.Errorf("prepare portable snapshot: %w", err)
			}
		}
		rec, _, err := st.GetSyncState("repo")
		if err != nil {
			_ = st.Close()
			return fmt.Errorf("read sync_state repo: %w", err)
		}
		ghRec, _, _ := st.GetSyncState("github")
		analyzerSpec := st.TextAnalyzerFor(st.RepoChunks)
		if !*doCheckpoint {
			inventory, err := objstore.CaptureSnapshotInventory(ctx, cfg.DBDir())
			if err != nil {
				_ = st.Close()
				return fmt.Errorf("capture borrowed snapshot metadata cut: %w", err)
			}
			borrowedInventory = &inventory
		}
		if err := st.Close(); err != nil {
			return fmt.Errorf("close store: %w", err)
		}

		repoSlug := strings.TrimSpace(rec.GitHubRepo)
		if repoSlug == "" {
			repoSlug = strings.TrimSpace(ghRec.GitHubRepo)
		}
		if explicit["github-repo"] {
			repoSlug = strings.TrimSpace(cf.githubRepo)
		}

		sourceKind := strings.TrimSpace(rec.SourceKind)
		if explicit["source-kind"] && strings.TrimSpace(cf.sourceKind) != "" {
			normKind, err := config.NormalizeSourceKind(cf.sourceKind)
			if err != nil {
				return err
			}
			if normKind != "" {
				sourceKind = normKind
			}
		}

		packOpts.DataDir = cfg.DataDir
		packOpts.Repo = repoSlug
		packOpts.SourceKind = sourceKind
		packOpts.IndexedSHA = strings.TrimSpace(rec.HeadSHA)
		packOpts.FilesIndexed = rec.FilesIndexed
		packOpts.ChunksIndexed = rec.ChunksIndexed
		packOpts.SymbolsIndexed = rec.SymbolsIndexed
		packOpts.EmbedPreset = strings.TrimSpace(cfg.Embedding.Preset)
		packOpts.EmbedProvider = firstNonEmpty(cfg.Embedding.Provider, rec.EmbedProvider)
		packOpts.EmbedModel = firstNonEmpty(cfg.Embedding.Model, rec.EmbedModel)
		packOpts.EmbedDims = firstPositive(cfg.Embedding.Dimensions, rec.EmbedDims)
		packOpts.EmbedFingerprint = firstNonEmpty(cfg.Embedding.Fingerprint(), rec.EmbedFingerprint)
		packOpts.TextAnalyzer = string(analyzerSpec.Analyzer)
		packOpts.TextAnalyzerFingerprint = store.TextAnalyzerFingerprintFor(analyzerSpec.Analyzer, analyzerSpec.Options)
	}

	res, prep, err := releasepack.PrepareAndPackPhysicalStore(ctx, packOpts, borrowedInventory)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "[pack] snapshot value logs %d -> %d, leaf logs %d -> %d, rewritten=%t %s\n",
		prep.Before.ValueFiles, prep.After.ValueFiles, prep.Before.LeafFiles, prep.After.LeafFiles, prep.Rewritten, prep.SkipReason)

	enc := jsoncodec.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res.Manifest)
}

func runVerifyPack(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runVerifyPackWithWriters(ctx, args, os.Stdout, os.Stderr)
}

func runVerifyPackWithWriters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("verify-pack", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "Directory containing treedb-index-manifest.json and archive")
	manifestPath := fs.String("manifest", "", "Explicit path to treedb-index-manifest.json")
	maxUnpacked := fs.Int64("max-unpacked-bytes", releasepack.DefaultMaxUnpackedBytes, "Maximum unpacked bytes allowed during verification")
	smokeQuery := fs.String("smoke-query", "", "Optional smoke lexical search query (default: func for git_repo, a for corpus)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(*dir) == "" && strings.TrimSpace(*manifestPath) == "" {
		return errors.New("verify-pack requires --dir <out-dir> or --manifest <path>")
	}

	res, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
		Dir:              strings.TrimSpace(*dir),
		ManifestPath:     strings.TrimSpace(*manifestPath),
		MaxUnpackedBytes: *maxUnpacked,
		SmokeQuery:       strings.TrimSpace(*smokeQuery),
	})
	if err != nil {
		return err
	}

	enc := jsoncodec.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

func (f commonFlags) buildEmbeddingConfig() (config.EmbeddingConfig, error) {
	return f.buildEmbeddingConfigForSourceKind(config.SourceKindGitRepo)
}

func (f commonFlags) buildEmbeddingConfigForSourceKind(sourceKind string) (config.EmbeddingConfig, error) {
	if strings.TrimSpace(f.embedPreset) == "" && strings.TrimSpace(f.embedProvider) == "" && !f.embedManaged {
		return config.EmbeddingConfig{}, nil
	}
	preset := strings.TrimSpace(f.embedPreset)
	if preset == "" && f.embedManaged && strings.TrimSpace(f.embedProvider) == "" {
		preset = config.DefaultEmbedPreset
	}
	emb := config.EmbeddingConfig{
		Preset:           preset,
		Provider:         strings.TrimSpace(f.embedProvider),
		Managed:          f.embedManaged,
		IdleTTL:          strings.TrimSpace(f.embedIdleTTL),
		Dimensions:       f.embedDims,
		BaseURL:          strings.TrimSpace(f.embedURL),
		Model:            strings.TrimSpace(f.embedModel),
		APIKeyEnv:        strings.TrimSpace(f.embedAPIEnv),
		BatchSize:        f.embedBatch,
		Normalize:        f.embedNorm,
		SendDimensions:   f.embedSendDims,
		EncodingFormat:   strings.TrimSpace(f.embedEncodingFormat),
		VectorMode:       strings.TrimSpace(f.embedVectorMode),
		MaxContextTokens: f.embedMaxTokens,
		QueryPrefix:      f.embedQueryPrefix,
	}
	explicitQueryPrefix := f.embedQueryPrefix
	if preset != "" {
		if f.embedBatch == config.DefaultOpenAICompatBatchSize && os.Getenv("TREEDB_MCP_EMBED_BATCH_SIZE") == "" {
			emb.BatchSize = 0
		}
		if err := config.ApplyEmbedPresetForSourceKind(&emb, preset, sourceKind); err != nil {
			return config.EmbeddingConfig{}, err
		}
		if strings.TrimSpace(explicitQueryPrefix) != "" {
			emb.QueryPrefix = explicitQueryPrefix
		}
	}
	if err := emb.Validate(); err != nil {
		return config.EmbeddingConfig{}, err
	}
	return emb, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}
