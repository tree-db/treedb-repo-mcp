package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
)

func runFetch(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runFetchWithWriters(ctx, args, os.Stdout, os.Stderr)
}

func runFetchWithWriters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.SetOutput(stderr)

	tag := fs.String("tag", "", "Optional release tag override (default: treedb-index-latest when omitted from spec)")
	intoDir := fs.String("into", "", "Optional destination data-dir to install treedb/ directly into (bypasses pack cache)")
	cacheDir := fs.String("cache-dir", envString("TREEDB_MCP_PACK_CACHE_DIR", config.DefaultPackCacheDir()), "Pack cache root directory")
	maxBytes := fs.Int64("max-bytes", releasepack.DefaultMaxFetchBytes, "Pre-download size guardrail in bytes for archive and unpacked sizes (default: 512 MiB)")
	yes := fs.Bool("yes", false, "Bypass --max-bytes pre-download size guardrail")
	refresh := fs.Bool("refresh", false, "Force remote manifest re-check even for versioned tags")
	offline := fs.Bool("offline", false, "Serve from local cache only; never make network requests")
	embedPreset := fs.String("embed-preset", "", "Optional expected embedding preset for fingerprint verification")
	embedProvider := fs.String("embed-provider", "", "Optional expected embedding provider for fingerprint verification")
	embedModel := fs.String("embed-model", "", "Optional expected embedding model for fingerprint verification")
	embedDims := fs.Int("embed-dims", 0, "Optional expected embedding dimensions for fingerprint verification")
	embedURL := fs.String("embed-url", "", "Optional expected embedding base URL for openai_compat fingerprint verification")
	embedFingerprint := fs.String("embed-fingerprint", "", "Optional explicit expected embedding fingerprint")
	allowFPMismatch := fs.Bool("allow-fingerprint-mismatch", false, "Allow fetching a pack whose embedding fingerprint differs")
	apiBase := fs.String("api-base", os.Getenv("TREEDB_MCP_RELEASEPACK_API_BASE"), "Optional GitHub API base URL override")

	posArgs, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(posArgs) != 1 {
		return errors.New("fetch requires exactly one target spec: <owner>/<repo>[@<tag>]")
	}
	spec := strings.TrimSpace(posArgs[0])

	expectedFP := strings.TrimSpace(*embedFingerprint)
	var expectedEmb *config.EmbeddingConfig
	if expectedFP == "" && (strings.TrimSpace(*embedPreset) != "" || strings.TrimSpace(*embedProvider) != "") {
		emb := config.EmbeddingConfig{
			Preset:     strings.TrimSpace(*embedPreset),
			Provider:   strings.TrimSpace(*embedProvider),
			Model:      strings.TrimSpace(*embedModel),
			Dimensions: *embedDims,
			BaseURL:    strings.TrimSpace(*embedURL),
			Normalize:  true,
		}
		if emb.Preset != "" {
			if err := config.ApplyEmbedPreset(&emb, emb.Preset); err != nil {
				return err
			}
		}
		if err := emb.Validate(); err != nil {
			return err
		}
		expectedFP = emb.Fingerprint()
		embCopy := emb
		expectedEmb = &embCopy
	}

	opts := releasepack.FetchOptions{
		Spec:                     spec,
		Tag:                      strings.TrimSpace(*tag),
		CacheDir:                 strings.TrimSpace(*cacheDir),
		MaxBytes:                 *maxBytes,
		Yes:                      *yes,
		Refresh:                  *refresh,
		Offline:                  *offline,
		ExpectedEmbedFingerprint: expectedFP,
		ExpectedEmbedding:        expectedEmb,
		AllowFingerprintMismatch: *allowFPMismatch,
		APIBaseURL:               strings.TrimSpace(*apiBase),
	}

	var res releasepack.FetchResult
	if dst := strings.TrimSpace(*intoDir); dst != "" {
		res, err = releasepack.FetchIntoDir(ctx, opts, config.ExpandHomePath(dst))
	} else {
		res, err = releasepack.Fetch(ctx, opts)
	}
	if err != nil {
		return err
	}

	enc := jsoncodec.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

func runCache(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runCacheWithWriters(ctx, args, os.Stdout, os.Stderr)
}

type cacheListOutput struct {
	CacheDir   string                   `json:"cache_dir"`
	Count      int                      `json:"count"`
	TotalBytes int64                    `json:"total_bytes"`
	Entries    []releasepack.CacheEntry `json:"entries"`
}

func runCacheWithWriters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	_ = ctx
	if len(args) == 0 {
		return errors.New("cache requires a subcommand: ls or prune")
	}
	sub := strings.TrimSpace(args[0])
	subArgs := args[1:]

	switch sub {
	case "ls", "list":
		fs := flag.NewFlagSet("cache ls", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cacheDir := fs.String("cache-dir", envString("TREEDB_MCP_PACK_CACHE_DIR", config.DefaultPackCacheDir()), "Pack cache root directory")
		asJSON := fs.Bool("json", false, "Print cache listing as JSON")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("cache ls does not accept positional arguments: %s", strings.Join(fs.Args(), " "))
		}
		resolved := releasepack.ResolveCacheDir(*cacheDir)
		entries, err := releasepack.CacheList(resolved)
		if err != nil {
			return err
		}
		var total int64
		for _, e := range entries {
			total += e.Bytes
		}
		if *asJSON {
			enc := jsoncodec.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(cacheListOutput{
				CacheDir:   resolved,
				Count:      len(entries),
				TotalBytes: total,
				Entries:    entries,
			})
		}
		if len(entries) == 0 {
			fmt.Fprintf(stdout, "(cache empty: %s)\n", resolved)
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "REPO\tTAG\tSHA\tACTIVE\tBYTES\tLAST_ACCESSED")
		for _, e := range entries {
			shortSHA := e.IndexedSHA
			if len(shortSHA) > 12 {
				shortSHA = shortSHA[:12]
			}
			if shortSHA == "" && len(e.ArchiveSHA256) >= 12 {
				shortSHA = e.ArchiveSHA256[:12]
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%d\t%s\n", e.Repo, e.Tag, shortSHA, e.Active, e.Bytes, e.LastAccessedAt)
		}
		return tw.Flush()

	case "prune":
		fs := flag.NewFlagSet("cache prune", flag.ContinueOnError)
		fs.SetOutput(stderr)
		cacheDir := fs.String("cache-dir", envString("TREEDB_MCP_PACK_CACHE_DIR", config.DefaultPackCacheDir()), "Pack cache root directory")
		budgetBytes := fs.Int64("budget-bytes", releasepack.DefaultCacheBudgetBytes, "Target maximum total cache size in bytes (default: 4 GiB)")
		asJSON := fs.Bool("json", false, "Print prune summary as JSON")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf("cache prune does not accept positional arguments: %s", strings.Join(fs.Args(), " "))
		}
		res, err := releasepack.CachePrune(*cacheDir, *budgetBytes)
		if err != nil {
			return err
		}
		if *asJSON {
			enc := jsoncodec.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		}
		fmt.Fprintf(stdout, "pruned %d generation(s), reclaimed %d bytes (%d -> %d bytes, budget %d bytes)\n",
			len(res.Removed), res.BytesReclaimed, res.BytesBefore, res.BytesAfter, res.BudgetBytes)
		return nil

	default:
		return fmt.Errorf("unknown cache subcommand %q (want ls or prune)", sub)
	}
}
