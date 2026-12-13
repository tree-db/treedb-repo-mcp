package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/depresolve"
	"github.com/tree-db/treedb-repo-mcp/internal/hub"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
)

type mapOverrideFlag map[string]string

func (m *mapOverrideFlag) String() string {
	if m == nil || len(*m) == 0 {
		return ""
	}
	parts := make([]string, 0, len(*m))
	for k, v := range *m {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ",")
}

func (m *mapOverrideFlag) Set(val string) error {
	pkg, repo, ok := strings.Cut(val, "=")
	if !ok {
		return fmt.Errorf("invalid --map %q (expected pkg=owner/repo)", val)
	}
	pkg = strings.TrimSpace(pkg)
	if pkg == "" {
		return fmt.Errorf("invalid --map %q: empty package name", val)
	}
	validRepo, err := depresolve.ValidateGitHubRepo(repo)
	if err != nil {
		return fmt.Errorf("invalid --map %q: %w", val, err)
	}
	if *m == nil {
		*m = make(map[string]string)
	}
	(*m)[pkg] = validRepo
	return nil
}

type resolveItemOutput struct {
	depresolve.Dependency
	ProvenanceMode      string `json:"provenance_mode,omitempty"`
	AttestationRequired bool   `json:"attestation_required,omitempty"`
	Cached              bool   `json:"cached"`
	CachedTag           string `json:"cached_tag,omitempty"`
	PackDir             string `json:"pack_dir,omitempty"`
	Fetched             bool   `json:"fetched,omitempty"`
	CacheHit            bool   `json:"cache_hit,omitempty"`
	ResolvedTag         string `json:"resolved_tag,omitempty"`
	IndexedSHA          string `json:"indexed_sha,omitempty"`
	RemoteRange         bool   `json:"remote_range,omitempty"`
	MCPCommand          string `json:"mcp_command,omitempty"`
	QueryCommand        string `json:"query_command,omitempty"`
	FetchError          string `json:"fetch_error,omitempty"`
}

type resolveCLIOutput struct {
	Dir          string              `json:"dir"`
	CacheDir     string              `json:"cache_dir"`
	Lockfiles    []string            `json:"lockfiles,omitempty"`
	Count        int                 `json:"count"`
	Dependencies []resolveItemOutput `json:"dependencies"`
}

func runResolve(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runResolveWithWriters(ctx, args, os.Stdout, os.Stderr)
}

func runResolveWithWriters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("dir", ".", "Project directory containing lockfiles (go.mod, package-lock.json, pnpm-lock.yaml, yarn.lock, Cargo.lock, uv.lock, poetry.lock, requirements.txt)")
	pkgFilter := fs.String("package", "", "Optional package name filter")
	ecosystem := fs.String("ecosystem", "", "Optional ecosystem filter: go, npm, cargo, or pypi")
	var mapOverrides mapOverrideFlag
	fs.Var(&mapOverrides, "map", "Explicit package-to-GitHub repo mapping (pkg=owner/repo); may be repeated")
	doFetch := fs.Bool("fetch", false, "Fetch and verify matching release packs into local cache")
	remoteRange := fs.Bool("remote-range", false, "Use HTTP Range on-demand mode when fetching packs (index.db + metadata only)")
	cacheDir := fs.String("cache-dir", envString("TREEDB_MCP_PACK_CACHE_DIR", config.DefaultPackCacheDir()), "Pack cache root directory")
	apiBase := fs.String("api-base", os.Getenv("TREEDB_MCP_RELEASEPACK_API_BASE"), "Optional GitHub API base URL override")
	registryURL := envString("TREEDB_MCP_REGISTRY_URL", hub.DefaultRegistryURL)
	fs.StringVar(&registryURL, "registry", registryURL, "Federated hub registry URL or local JSON path (env TREEDB_MCP_REGISTRY_URL)")
	fs.StringVar(&registryURL, "registry-url", registryURL, "Alias for --registry")
	noRegistry := fs.Bool("no-registry", false, "Disable federated hub registry lookup (never make registry network calls)")
	upstreamOnly := fs.Bool("upstream-only", false, "Reject community_mirror entries from the federated registry")
	allowUnattested := fs.Bool("allow-unattested", false, "Allow unattested packs even when registry provenance sets attestation_required=true")
	asJSON := fs.Bool("json", false, "Emit structured JSON output")

	posArgs, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(posArgs) > 0 {
		return fmt.Errorf("resolve does not accept positional arguments: %s", strings.Join(posArgs, " "))
	}

	explicitRegistry := strings.TrimSpace(os.Getenv("TREEDB_MCP_REGISTRY_URL")) != ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "registry" || f.Name == "registry-url" {
			explicitRegistry = true
		}
	})

	res, err := depresolve.Resolve(depresolve.ResolveOptions{
		Dir:          strings.TrimSpace(*dir),
		Package:      strings.TrimSpace(*pkgFilter),
		Ecosystem:    strings.TrimSpace(*ecosystem),
		MapOverrides: map[string]string(mapOverrides),
	})
	if err != nil {
		return err
	}

	if strings.TrimSpace(*pkgFilter) != "" && len(res.Dependencies) == 0 {
		return fmt.Errorf("resolve: package %q not found in lockfiles under %s", strings.TrimSpace(*pkgFilter), res.Dir)
	}

	cacheRoot := releasepack.ResolveCacheDir(strings.TrimSpace(*cacheDir))

	var (
		catalog    hub.Catalog
		hasCatalog bool
	)
	needsRegistry := false
	for _, dep := range res.Dependencies {
		if dep.ResolvedBy != "override" && !dep.HasExplicitSource {
			needsRegistry = true
			break
		}
	}
	if !*noRegistry && strings.TrimSpace(registryURL) != "" && needsRegistry {
		timeout := 5 * time.Second
		if explicitRegistry {
			timeout = 15 * time.Second
		}
		hubClient := &hub.Client{
			HTTPClient: &http.Client{Timeout: timeout},
		}
		fetchRes, regErr := hubClient.FetchCatalog(ctx, strings.TrimSpace(registryURL), filepath.Join(cacheRoot, "hub-registry"))
		if regErr != nil {
			if explicitRegistry {
				return fmt.Errorf("resolve: fetch registry %q: %w", strings.TrimSpace(registryURL), regErr)
			}
			// Gracefully fall back to direct resolution when the default remote registry is unreachable.
		} else {
			catalog = fetchRes.Catalog
			hasCatalog = true
		}
	}

	items := make([]resolveItemOutput, 0, len(res.Dependencies))

	var firstTargetedFetchErr error
	attestVerifier := &hub.GHAttestationVerifier{}
	for _, dep := range res.Dependencies {
		var (
			prov           hub.Provenance
			provMode       string
			attestRequired bool
			mirrorRejected bool
		)
		if hasCatalog && dep.ResolvedBy != "override" && !dep.HasExplicitSource {
			srcRepo, tag, p, rErr := hub.ResolvePackage(catalog, dep.Ecosystem, dep.Name, dep.Version, *upstreamOnly)
			if rErr == nil {
				dep.GitHubRepo = srcRepo
				dep.CandidateTags = []string{tag}
				dep.ResolvedBy = "registry"
				prov = p
				provMode = p.Mode
				attestRequired = p.AttestationRequired
			} else if errors.Is(rErr, hub.ErrMirrorDisallowed) {
				mirrorRejected = true
			}
		}

		item := resolveItemOutput{
			Dependency:          dep,
			ProvenanceMode:      provMode,
			AttestationRequired: attestRequired,
		}
		if dep.GitHubRepo != "" {
			cached, cTag, cPackDir := checkLocalPackCache(cacheRoot, dep)
			if cached && attestRequired {
				artifactPath := filepath.Join(cPackDir, releasepack.ManifestFileName)
				if aErr := attestVerifier.Verify(ctx, hub.AttestationRequest{
					ArtifactPath:    artifactPath,
					Repo:            dep.GitHubRepo,
					Provenance:      prov,
					AllowUnattested: *allowUnattested,
				}); aErr != nil {
					cached = false
					cTag = ""
					cPackDir = ""
					item.FetchError = aErr.Error()
				}
			}
			item.Cached = cached
			item.CachedTag = cTag
			item.PackDir = cPackDir
		}

		if *doFetch {
			if dep.GitHubRepo == "" {
				if mirrorRejected {
					item.FetchError = "community_mirror entry rejected by --upstream-only"
				} else {
					item.FetchError = "no GitHub repo mapping (pass --map " + dep.Name + "=<owner>/<repo>)"
				}
				if strings.TrimSpace(*pkgFilter) != "" && firstTargetedFetchErr == nil {
					firstTargetedFetchErr = fmt.Errorf("resolve: %s: %s", dep.Name, item.FetchError)
				}
			} else {
				fetched, fErr := fetchResolvedDependency(ctx, dep, cacheRoot, strings.TrimSpace(*apiBase), *remoteRange)
				if fErr != nil {
					item.FetchError = fErr.Error()
					if strings.TrimSpace(*pkgFilter) != "" && firstTargetedFetchErr == nil {
						firstTargetedFetchErr = fmt.Errorf("resolve: fetch %s (%s): %w", dep.Name, dep.GitHubRepo, fErr)
					}
				} else if attestRequired {
					artifactPath := filepath.Join(fetched.PackDir, releasepack.ManifestFileName)
					if aErr := attestVerifier.Verify(ctx, hub.AttestationRequest{
						ArtifactPath:    artifactPath,
						Repo:            dep.GitHubRepo,
						Provenance:      prov,
						AllowUnattested: *allowUnattested,
					}); aErr != nil {
						item.FetchError = aErr.Error()
						item.Fetched = false
						item.Cached = false
						item.CachedTag = ""
						item.PackDir = ""
						if strings.TrimSpace(*pkgFilter) != "" && firstTargetedFetchErr == nil {
							firstTargetedFetchErr = fmt.Errorf("resolve: attestation verify %s (%s): %w", dep.Name, dep.GitHubRepo, aErr)
						}
					} else {
						item.Fetched = true
						item.Cached = true
						item.CacheHit = fetched.CacheHit
						item.ResolvedTag = fetched.Tag
						item.CachedTag = fetched.Tag
						item.PackDir = fetched.PackDir
						item.IndexedSHA = fetched.IndexedSHA
						item.RemoteRange = *remoteRange
						item.MCPCommand, item.QueryCommand = formatPackCommands(dep.GitHubRepo, fetched.Tag, *remoteRange)
					}
				} else {
					item.Fetched = true
					item.Cached = true
					item.CacheHit = fetched.CacheHit
					item.ResolvedTag = fetched.Tag
					item.CachedTag = fetched.Tag
					item.PackDir = fetched.PackDir
					item.IndexedSHA = fetched.IndexedSHA
					item.RemoteRange = *remoteRange
					item.MCPCommand, item.QueryCommand = formatPackCommands(dep.GitHubRepo, fetched.Tag, *remoteRange)
				}
			}
		} else if item.Cached && item.CachedTag != "" {
			item.MCPCommand, item.QueryCommand = formatPackCommands(dep.GitHubRepo, item.CachedTag, *remoteRange)
		}

		items = append(items, item)
	}

	out := resolveCLIOutput{
		Dir:          res.Dir,
		CacheDir:     cacheRoot,
		Lockfiles:    res.Lockfiles,
		Count:        len(items),
		Dependencies: items,
	}

	if *asJSON {
		enc := jsoncodec.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return err
		}
		return firstTargetedFetchErr
	}

	if len(items) == 0 {
		fmt.Fprintf(stdout, "(no dependencies found in %s)\n", res.Dir)
		return firstTargetedFetchErr
	}

	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	if *doFetch {
		fmt.Fprintln(tw, "ECOSYSTEM\tPACKAGE\tVERSION\tGITHUB_REPO\tRESOLVED_TAG\tSTATUS")
		for _, it := range items {
			repoCol := it.GitHubRepo
			if repoCol == "" {
				repoCol = "-"
			}
			tagCol := it.ResolvedTag
			if tagCol == "" {
				tagCol = "-"
			}
			status := "ok"
			if it.FetchError != "" {
				status = "error: " + it.FetchError
			} else if it.CacheHit {
				status = "cached"
			} else if it.Fetched {
				status = "fetched"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", it.Ecosystem, it.Name, it.Version, repoCol, tagCol, status)
		}
	} else {
		fmt.Fprintln(tw, "ECOSYSTEM\tPACKAGE\tVERSION\tGITHUB_REPO\tCANDIDATE_TAGS\tCACHED")
		for _, it := range items {
			repoCol := it.GitHubRepo
			if repoCol == "" {
				repoCol = "-"
			}
			tagsCol := strings.Join(it.CandidateTags, ",")
			if tagsCol == "" {
				tagsCol = "-"
			}
			cachedCol := "no"
			if it.Cached {
				cachedCol = "yes (" + it.CachedTag + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", it.Ecosystem, it.Name, it.Version, repoCol, tagsCol, cachedCol)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if *doFetch {
		printedHeader := false
		for _, it := range items {
			if it.MCPCommand == "" {
				continue
			}
			if !printedHeader {
				fmt.Fprintln(stdout, "\nReady-to-run commands:")
				printedHeader = true
			}
			fmt.Fprintf(stdout, "  # %s (%s@%s)\n", it.Name, it.GitHubRepo, it.ResolvedTag)
			fmt.Fprintf(stdout, "  %s\n", it.MCPCommand)
			fmt.Fprintf(stdout, "  %s\n", it.QueryCommand)
		}
	}

	return firstTargetedFetchErr
}

func formatPackCommands(repo, tag string, remoteRange bool) (mcpCmd, queryCmd string) {
	spec := repo
	if tag != "" {
		spec += "@" + tag
	}
	rrFlag := ""
	if remoteRange {
		rrFlag = " --remote-range"
	}
	quotedSpec := "'" + strings.ReplaceAll(spec, "'", `'\''`) + "'"
	mcpCmd = fmt.Sprintf("treedb-repo-mcp mcp --pack %s%s", quotedSpec, rrFlag)
	queryCmd = fmt.Sprintf("treedb-repo-mcp query --pack %s%s \"<query>\"", quotedSpec, rrFlag)
	return mcpCmd, queryCmd
}

func checkLocalPackCache(cacheRoot string, dep depresolve.Dependency) (bool, string, string) {
	repo := dep.GitHubRepo
	tags := dep.CandidateTags
	if len(tags) == 0 {
		if strings.TrimSpace(dep.Version) != "" || strings.TrimSpace(dep.RawVersion) != "" {
			return false, "", ""
		}
		tags = []string{releasepack.DefaultReleaseTag}
	}
	for _, tag := range tags {
		target, err := releasepack.ParsePackTarget(repo, tag)
		if err != nil {
			continue
		}
		targetDir, err := releasepack.TargetCacheDir(cacheRoot, target)
		if err != nil {
			continue
		}
		// 1. Standard physical release pack cache hit.
		if ptr, err := releasepack.ReadCurrentPointer(targetDir); err == nil {
			genDir := filepath.Join(targetDir, ptr.GenerationDir)
			if _, valErr := releasepack.ValidateGenerationDir(genDir, ptr.ArchiveSHA256); valErr == nil {
				return true, tag, genDir
			}
		}
		// 2. Remote-range index-only cache hit (gen-remote-*).
		if entries, err := os.ReadDir(targetDir); err == nil {
			for _, ent := range entries {
				if !ent.IsDir() || !strings.HasPrefix(ent.Name(), "gen-remote-") {
					continue
				}
				genDir := filepath.Join(targetDir, ent.Name())
				if _, mErr := releasepack.ReadManifestFile(filepath.Join(genDir, releasepack.ManifestFileName)); mErr == nil {
					if fi, iErr := os.Stat(filepath.Join(genDir, "treedb", "index.db")); iErr == nil && fi.Mode().IsRegular() {
						return true, tag, genDir
					}
				}
			}
		}
	}
	return false, "", ""
}

func fetchResolvedDependency(ctx context.Context, dep depresolve.Dependency, cacheRoot, apiBase string, remoteRange bool) (releasepack.FetchResult, error) {
	tags := dep.CandidateTags
	if len(tags) == 0 {
		if strings.TrimSpace(dep.Version) != "" || strings.TrimSpace(dep.RawVersion) != "" {
			return releasepack.FetchResult{}, releasepack.ErrPackNotFound
		}
		tags = []string{releasepack.DefaultReleaseTag}
	}

	var lastErr error
	for _, tag := range tags {
		baseOpts := releasepack.FetchOptions{
			Repo:       dep.GitHubRepo,
			Tag:        tag,
			CacheDir:   cacheRoot,
			APIBaseURL: apiBase,
		}
		if remoteRange {
			rrRes, err := releasepack.FetchRemoteRange(ctx, releasepack.FetchRemoteRangeOptions{
				FetchOptions: baseOpts,
			})
			if err == nil {
				rrRes.CloseReaders()
				return rrRes.FetchResult, nil
			}
			lastErr = err
			if !errors.Is(err, releasepack.ErrPackNotFound) {
				return releasepack.FetchResult{}, err
			}
		} else {
			fRes, err := releasepack.Fetch(ctx, baseOpts)
			if err == nil {
				return fRes, nil
			}
			lastErr = err
			if !errors.Is(err, releasepack.ErrPackNotFound) {
				return releasepack.FetchResult{}, err
			}
		}
	}
	return releasepack.FetchResult{}, lastErr
}

func prependUniqueTag(existing []string, tag string) []string {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return existing
	}
	out := make([]string, 0, len(existing)+1)
	out = append(out, tag)
	for _, t := range existing {
		if t != tag {
			out = append(out, t)
		}
	}
	return out
}
