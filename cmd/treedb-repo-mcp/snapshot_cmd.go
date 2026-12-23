package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/snapshot"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runEmbedPresets(args []string) error {
	fs := flag.NewFlagSet("embed-presets", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Output presets as JSON")
	_ = fs.Parse(args)

	presets := config.ListEmbedPresets()
	if *asJSON {
		enc := jsoncodec.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"default": config.DefaultEmbedPreset,
			"presets": presets,
		})
	}
	fmt.Printf("Default CI/CPU preset: %s\n\n", config.DefaultEmbedPreset)
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PRESET\tRUNTIME\tDIMS\tCTX\tRECOMMENDED FOR\tNOTES")
	for _, p := range presets {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\t%s\n", p.Name, p.Runtime, p.DefaultDims, p.ContextTokens, p.RecommendedFor, p.Notes)
	}
	return tw.Flush()
}

func runSnapshot(args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ExitOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	outDir := fs.String("out", "", "Output directory for treedb-index.tar.gz and treedb-snapshot-manifest.json (required)")
	includeGitHub := fs.Bool("include-github", false, "Also sync GitHub issues/PRs/comments into the snapshot (default: false)")
	baseBranch := fs.String("base-branch", "", "Optional git base branch label recorded in the manifest")
	_ = fs.Parse(args)

	if strings.TrimSpace(*outDir) == "" {
		return errors.New("snapshot requires --out <dir>")
	}
	if !*includeGitHub {
		cf.noGitHub = true
	}
	cfg, err := cf.toConfig()
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	st, err := store.Open(cfg, false)
	if err != nil {
		return err
	}
	defer st.Close()

	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "[snapshot] "+format+"\n", a...)
	}

	repoStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{Logf: logf})
	if err == nil {
		err = repoStats.IncompleteError()
	}
	if err != nil {
		return fmt.Errorf("sync repo: %w", err)
	}
	if !cfg.DisableGitHub && strings.TrimSpace(cfg.GitHubRepo) != "" {
		ghClient, ghErr := ingest.NewGitHubClient("")
		if ghErr != nil {
			return fmt.Errorf("init github client: %w", ghErr)
		}
		if _, err := ingest.SyncGitHub(ctx, st, ghClient, false); err != nil {
			return fmt.Errorf("sync github: %w", err)
		}
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		return fmt.Errorf("maintain store: %w", err)
	}

	rec, _, _ := st.GetSyncState("repo")
	indexedSHA := strings.TrimSpace(rec.HeadSHA)
	if indexedSHA == "" {
		indexedSHA = strings.TrimSpace(repoStats.HeadSHA)
	}
	m, err := snapshot.ExportStore(ctx, st, *outDir, snapshot.Manifest{
		GitHubRepo:       cfg.GitHubRepo,
		IndexedSHA:       indexedSHA,
		BaseBranch:       strings.TrimSpace(*baseBranch),
		FilesIndexed:     rec.FilesIndexed,
		ChunksIndexed:    rec.ChunksIndexed,
		SymbolsIndexed:   rec.SymbolsIndexed,
		EmbedPreset:      cfg.Embedding.Preset,
		EmbedProvider:    cfg.Embedding.Provider,
		EmbedModel:       cfg.Embedding.Model,
		EmbedDims:        cfg.Embedding.Dimensions,
		EmbedFingerprint: cfg.Embedding.Fingerprint(),
	})
	if err != nil {
		return err
	}

	enc := jsoncodec.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(m)
}

func runPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ExitOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	tag := fs.String("tag", snapshot.DefaultReleaseTag, "GitHub Release tag holding the snapshot")
	embedFP := fs.String("embed-fingerprint", "", "Optional expected embedding fingerprint (defaults to configured embedding fingerprint)")
	allowMismatch := fs.Bool("allow-fingerprint-mismatch", false, "Allow hydrating a snapshot with a different embedding fingerprint")
	apiBase := fs.String("api-base", "", "Optional GitHub API base URL override")
	_ = fs.Parse(args)

	if strings.TrimSpace(cf.githubRepo) == "" {
		return errors.New("pull requires --github-repo <owner/repo>")
	}
	if strings.TrimSpace(cf.dataDir) == "" {
		return errors.New("pull requires --data-dir <dir>")
	}
	validSlug, err := config.ValidateGitHubRepoSlug(cf.githubRepo)
	if err != nil {
		return err
	}
	cfg, err := cf.toConfig()
	if err != nil {
		return err
	}
	cfg.GitHubRepo = validSlug
	fp := strings.TrimSpace(*embedFP)
	var expectedEmb *config.EmbeddingConfig
	if fp == "" {
		emb := cfg.Embedding
		expectedEmb = &emb
	}

	ctx, cancel := signalContext()
	defer cancel()

	res, err := snapshot.PullFromGitHubRelease(ctx, snapshot.PullOptions{
		GitHubRepo:               validSlug,
		Tag:                      strings.TrimSpace(*tag),
		DestDataDir:              cfg.DataDir,
		StoreConfig:              cfg,
		ExpectedEmbedFingerprint: fp,
		ExpectedEmbedding:        expectedEmb,
		AllowFingerprintMismatch: *allowMismatch,
		APIBaseURL:               strings.TrimSpace(*apiBase),
	})
	if err != nil {
		return err
	}
	enc := jsoncodec.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}
