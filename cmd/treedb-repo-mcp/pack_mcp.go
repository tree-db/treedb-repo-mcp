package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	treedb "treedb.dev"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type packFlags struct {
	pack                string
	cacheDir            string
	apiBase             string
	maxBytes            int64
	yes                 bool
	offline             bool
	remoteRange         bool
	rangeBlockBytes     int64
	rangeCacheBytes     int64
	rangeDiskCacheBytes int64
}

func bindPackFlags(fs *flag.FlagSet, pf *packFlags) {
	fs.StringVar(&pf.pack, "pack", "", "Serve or query a physical TreeDB release pack in repo-less read-only mode (<local-dir>, <owner>/<repo>[@<tag>], or https://... base URL)")
	fs.StringVar(&pf.cacheDir, "cache-dir", envString("TREEDB_MCP_PACK_CACHE_DIR", config.DefaultPackCacheDir()), "Pack cache root directory for --pack remote fetches")
	fs.StringVar(&pf.apiBase, "api-base", os.Getenv("TREEDB_MCP_RELEASEPACK_API_BASE"), "Optional GitHub API base URL override for --pack remote fetches")
	fs.Int64Var(&pf.maxBytes, "max-bytes", releasepack.DefaultMaxFetchBytes, "Pre-download size guardrail in bytes for --pack remote fetches (default: 512 MiB)")
	fs.BoolVar(&pf.yes, "yes", false, "Bypass --max-bytes guardrail when fetching remote --pack")
	fs.BoolVar(&pf.offline, "offline", false, "Serve remote --pack from local cache only; never make network requests")
	fs.BoolVar(&pf.remoteRange, "remote-range", false, "Download only index.db + metadata locally and read value_vlog/leaf_vlog on demand via HTTP Range requests (auto-enabled for http(s):// --pack URLs)")
	fs.Int64Var(&pf.rangeBlockBytes, "range-block-bytes", releasepack.DefaultRangeBlockBytes, "Aligned HTTP Range fetch block size in bytes for --remote-range (default: 128 KiB)")
	fs.Int64Var(&pf.rangeCacheBytes, "range-cache-bytes", releasepack.DefaultRangeCacheBytes, "Total in-memory HTTP Range block cache budget in bytes for --remote-range (default: 64 MiB)")
	fs.Int64Var(&pf.rangeDiskCacheBytes, "range-disk-cache-bytes", releasepack.DefaultRangeDiskCacheBytes, "Persistent local disk HTTP Range block cache budget in bytes under <genDir>/.range-blocks for --remote-range (default: 256 MiB, 0 disables)")
}

func collectExplicitFlags(fs *flag.FlagSet) map[string]bool {
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})
	return explicit
}

func validatePackFlagExclusion(explicit map[string]bool) error {
	var conflicts []string
	if explicit["repo"] {
		conflicts = append(conflicts, "--repo")
	}
	if explicit["dir"] {
		conflicts = append(conflicts, "--dir")
	}
	if explicit["data-dir"] {
		conflicts = append(conflicts, "--data-dir")
	}
	if explicit["config"] {
		conflicts = append(conflicts, "--config")
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("--pack cannot be combined with %s", strings.Join(conflicts, ", "))
	}
	return nil
}

// buildExplicitPackEmbeddingConfig builds an EmbeddingConfig strictly from
// explicitly passed --embed-* CLI flags, ignoring ambient TREEDB_MCP_EMBED_*
// environment variables so lexical release packs open cleanly even when a
// user's shell exports embedding settings.
func buildExplicitPackEmbeddingConfig(cf commonFlags, explicit map[string]bool) (config.EmbeddingConfig, error) {
	hasAny := explicit["embed-preset"] ||
		explicit["embed-provider"] ||
		explicit["embed-managed"] ||
		explicit["embed-dims"] ||
		explicit["embed-url"] ||
		explicit["embed-model"] ||
		explicit["embed-api-key-env"] ||
		explicit["embed-query-prefix"]
	if !hasAny {
		return config.EmbeddingConfig{}, nil
	}

	var emb config.EmbeddingConfig
	emb.Normalize = true
	if explicit["embed-preset"] {
		emb.Preset = strings.TrimSpace(cf.embedPreset)
	}
	if explicit["embed-provider"] {
		emb.Provider = strings.TrimSpace(cf.embedProvider)
	}
	if explicit["embed-managed"] {
		emb.Managed = cf.embedManaged
		if emb.Preset == "" && emb.Managed && emb.Provider == "" {
			emb.Preset = config.DefaultEmbedPreset
		}
	}
	if explicit["embed-idle-ttl"] {
		emb.IdleTTL = strings.TrimSpace(cf.embedIdleTTL)
	}
	if explicit["embed-dims"] {
		emb.Dimensions = cf.embedDims
	}
	if explicit["embed-url"] {
		emb.BaseURL = strings.TrimSpace(cf.embedURL)
	}
	if explicit["embed-model"] {
		emb.Model = strings.TrimSpace(cf.embedModel)
	}
	if explicit["embed-api-key-env"] {
		emb.APIKeyEnv = strings.TrimSpace(cf.embedAPIEnv)
	}
	if explicit["embed-batch-size"] {
		emb.BatchSize = cf.embedBatch
	}
	if explicit["embed-normalize"] {
		emb.Normalize = cf.embedNorm
	}
	if explicit["embed-send-dims"] {
		emb.SendDimensions = cf.embedSendDims
	}
	if explicit["embed-encoding-format"] {
		emb.EncodingFormat = strings.TrimSpace(cf.embedEncodingFormat)
	}
	if explicit["embed-vector-mode"] {
		emb.VectorMode = strings.TrimSpace(cf.embedVectorMode)
	}
	if explicit["embed-max-tokens"] {
		emb.MaxContextTokens = cf.embedMaxTokens
	}
	if explicit["embed-query-prefix"] {
		emb.QueryPrefix = cf.embedQueryPrefix
	}

	if emb.Preset != "" {
		if err := config.ApplyEmbedPreset(&emb, emb.Preset); err != nil {
			return config.EmbeddingConfig{}, err
		}
	}
	if err := emb.Validate(); err != nil {
		return config.EmbeddingConfig{}, err
	}
	return emb, nil
}

type resolvedPackSource struct {
	DataDir            string
	Repo               string
	SourceKind         string
	Tag                string
	ArchiveSHA256      string
	IndexedSHA         string
	IsRemote           bool
	RemoteRange        bool
	FetchOpts          releasepack.FetchOptions
	RangeFetchOpts     releasepack.FetchRemoteRangeOptions
	RemoteSegments     []treedb.RemoteValueLogSegment
	RemoteColumnAssets []treedb.RemoteColumnAsset
	RangeReaders       []*releasepack.HTTPRangeReaderAt
	PackSource         string
	ReleasePin         func()
}

func (r *resolvedPackSource) CloseRangeReaders() {
	if r == nil {
		return
	}
	for _, rr := range r.RangeReaders {
		if rr != nil {
			_ = rr.Close()
		}
	}
	r.RangeReaders = nil
	r.RemoteSegments = nil
	r.RemoteColumnAssets = nil
}

func (r *resolvedPackSource) Release() {
	if r == nil || r.ReleasePin == nil {
		return
	}
	rel := r.ReleasePin
	r.ReleasePin = nil
	rel()
}

func looksLikeLocalPackPath(spec string) bool {
	s := strings.TrimSpace(spec)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../") ||
		strings.HasPrefix(s, "~") ||
		s == "." || s == ".." ||
		strings.ContainsRune(s, '\\') {
		return true
	}
	expanded := config.ExpandHomePath(s)
	if fi, err := os.Stat(expanded); err == nil && fi.IsDir() {
		return true
	}
	return false
}

func resolvePackSource(ctx context.Context, pf packFlags, embedCfg config.EmbeddingConfig) (resolvedPackSource, error) {
	spec := strings.TrimSpace(pf.pack)
	if spec == "" {
		return resolvedPackSource{}, errors.New("--pack value is empty")
	}

	if looksLikeLocalPackPath(spec) {
		expanded := config.ExpandHomePath(spec)
		absDir, err := filepath.Abs(expanded)
		if err != nil {
			return resolvedPackSource{}, fmt.Errorf("resolve local pack dir %q: %w", spec, err)
		}
		indexPath := filepath.Join(absDir, "treedb", "index.db")
		fi, err := os.Stat(indexPath)
		if err != nil || !fi.Mode().IsRegular() {
			return resolvedPackSource{}, fmt.Errorf("local pack dir %q missing treedb/index.db", absDir)
		}
		res := resolvedPackSource{
			DataDir:    absDir,
			IsRemote:   false,
			PackSource: absDir,
		}
		if m, mErr := releasepack.ReadManifestFile(filepath.Join(absDir, releasepack.ManifestFileName)); mErr == nil {
			res.Repo = strings.TrimSpace(m.Repo)
			res.SourceKind = strings.TrimSpace(m.SourceKind)
			res.Tag = strings.TrimSpace(m.Tag)
			res.ArchiveSHA256 = strings.TrimSpace(m.ArchiveSHA256)
			res.IndexedSHA = strings.TrimSpace(m.IndexedSHA)
		}
		return res, nil
	}

	if releasepack.IsHTTPPackURL(spec) || pf.remoteRange {
		if pf.offline {
			return resolvedPackSource{}, errors.New("--remote-range / HTTP URL --pack cannot be combined with --offline")
		}
		if !releasepack.IsHTTPPackURL(spec) {
			if _, err := releasepack.ParsePackTarget(spec, ""); err != nil {
				return resolvedPackSource{}, fmt.Errorf("invalid --pack %q (expected existing local pack directory, <owner>/<repo>[@<tag>], or http(s):// base URL): %w", spec, err)
			}
		}
		rangeOpts := releasepack.FetchRemoteRangeOptions{
			FetchOptions: releasepack.FetchOptions{
				Spec:                     spec,
				CacheDir:                 strings.TrimSpace(pf.cacheDir),
				MaxBytes:                 pf.maxBytes,
				Yes:                      pf.yes,
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
		ExpectedEmbedding:        &embedCfg,
				APIBaseURL:               strings.TrimSpace(pf.apiBase),
				PinGeneration:            true,
			},
			BlockSize:      pf.rangeBlockBytes,
			CacheBytes:     pf.rangeCacheBytes,
			DiskCacheBytes: pf.rangeDiskCacheBytes,
		}
		fRes, err := releasepack.FetchRemoteRange(ctx, rangeOpts)
		if err != nil {
			return resolvedPackSource{}, err
		}
		packSrc := spec
		if !releasepack.IsHTTPPackURL(spec) && fRes.Repo != "" {
			packSrc = fRes.Repo + "@" + fRes.Tag
		}
		return resolvedPackSource{
			DataDir:            fRes.PackDir,
			Repo:               fRes.Repo,
			SourceKind:         strings.TrimSpace(fRes.Manifest.SourceKind),
			Tag:                fRes.Tag,
			ArchiveSHA256:      fRes.ArchiveSHA256,
			IndexedSHA:         fRes.IndexedSHA,
			IsRemote:           true,
			RemoteRange:        true,
			FetchOpts:          rangeOpts.FetchOptions,
			RangeFetchOpts:     rangeOpts,
			RemoteSegments:     fRes.RemoteSegments,
			RemoteColumnAssets: fRes.RemoteColumnAssets,
			RangeReaders:       fRes.RangeReaders,
			PackSource:         packSrc,
			ReleasePin:         fRes.ReleasePin,
		}, nil
	}

	if _, err := releasepack.ParsePackTarget(spec, ""); err != nil {
		return resolvedPackSource{}, fmt.Errorf("invalid --pack %q (expected existing local pack directory, <owner>/<repo>[@<tag>], or http(s):// base URL): %w", spec, err)
	}

	fetchOpts := releasepack.FetchOptions{
		Spec:                     spec,
		CacheDir:                 strings.TrimSpace(pf.cacheDir),
		MaxBytes:                 pf.maxBytes,
		Yes:                      pf.yes,
		Offline:                  pf.offline,
		ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
		ExpectedEmbedding:        &embedCfg,
		APIBaseURL:               strings.TrimSpace(pf.apiBase),
		PinGeneration:            true,
	}
	fRes, err := releasepack.Fetch(ctx, fetchOpts)
	if err != nil {
		return resolvedPackSource{}, err
	}
	return resolvedPackSource{
		DataDir:       fRes.PackDir,
		Repo:          fRes.Repo,
		SourceKind:    strings.TrimSpace(fRes.Manifest.SourceKind),
		Tag:           fRes.Tag,
		ArchiveSHA256: fRes.ArchiveSHA256,
		IndexedSHA:    fRes.IndexedSHA,
		IsRemote:      true,
		FetchOpts:     fetchOpts,
		PackSource:    fRes.Repo + "@" + fRes.Tag,
		ReleasePin:    fRes.ReleasePin,
	}, nil
}

func buildReadOnlyPackConfigFromResolved(r resolvedPackSource, embedCfg config.EmbeddingConfig) config.Config {
	cfg := config.ReadOnlyPackConfig(r.DataDir, r.Repo, r.Tag)
	cfg.SourceKind = strings.TrimSpace(r.SourceKind)
	cfg.PackSource = r.PackSource
	cfg.Embedding = embedCfg
	return cfg
}

func openResolvedPackStore(r resolvedPackSource, embedCfg config.EmbeddingConfig) (*store.Store, error) {
	cfg := buildReadOnlyPackConfigFromResolved(r, embedCfg)
	if len(r.RemoteSegments) > 0 || len(r.RemoteColumnAssets) > 0 {
		return store.OpenReadOnlyWithRemoteAssets(cfg, r.RemoteSegments, r.RemoteColumnAssets)
	}
	return store.Open(cfg, true)
}

type packSyncController struct {
	mu                sync.Mutex
	statusMu          sync.RWMutex
	cachedStatus      daemon.StatusReport
	isRemote          bool
	remoteRange       bool
	fetchOpts         releasepack.FetchOptions
	rangeFetchOpts    releasepack.FetchRemoteRangeOptions
	embedCfg          config.EmbeddingConfig
	packSource        string
	currentArchiveSHA string
	currentIndexedSHA string
	currentPackTag    string
	currentGenDir     string
	targetDir         string
	currentPin        func()
	srv               *mcpserver.Server
	stderr            io.Writer
}

func newPackSyncController(resolved resolvedPackSource, embedCfg config.EmbeddingConfig, initialStore *store.Store, stderr io.Writer) *packSyncController {
	return &packSyncController{
		cachedStatus:      daemon.BuildStatusReport(initialStore, nil),
		isRemote:          resolved.IsRemote,
		remoteRange:       resolved.RemoteRange,
		fetchOpts:         resolved.FetchOpts,
		rangeFetchOpts:    resolved.RangeFetchOpts,
		embedCfg:          embedCfg,
		packSource:        resolved.PackSource,
		currentArchiveSHA: resolved.ArchiveSHA256,
		currentIndexedSHA: resolved.IndexedSHA,
		currentPackTag:    resolved.Tag,
		currentGenDir:     filepath.Base(resolved.DataDir),
		targetDir:         filepath.Dir(resolved.DataDir),
		currentPin:        resolved.ReleasePin,
		stderr:            stderr,
	}
}

func (c *packSyncController) releaseCurrentPin() {
	c.mu.Lock()
	rel := c.currentPin
	c.currentPin = nil
	c.mu.Unlock()
	if rel != nil {
		rel()
	}
}

func (c *packSyncController) Status() daemon.StatusReport {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.cachedStatus
}

func (c *packSyncController) healthSnapshot() (packSource, packTag, indexedSHA string) {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.packSource, c.currentPackTag, c.currentIndexedSHA
}

func (c *packSyncController) TriggerSync(ctx context.Context, doRepo, doGitHub, doMaintain bool) (daemon.SyncResult, error) {
	_, _, _ = doRepo, doGitHub, doMaintain
	if !c.isRemote {
		return daemon.SyncResult{}, errors.New("sync_now is unavailable for static local --pack directories (read-only)")
	}
	_, res, err := c.RefreshNow(ctx)
	if err != nil {
		return daemon.SyncResult{Errors: []string{err.Error()}}, err
	}
	return daemon.SyncResult{
		Repo: &ingest.RepoSyncStats{
			HeadSHA: res.IndexedSHA,
		},
	}, nil
}

func (c *packSyncController) RefreshNow(ctx context.Context) (bool, releasepack.FetchResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.isRemote {
		return false, releasepack.FetchResult{}, errors.New("refresh is unavailable for static local --pack directories")
	}
	if c.fetchOpts.Offline {
		return false, releasepack.FetchResult{}, errors.New("refresh is unavailable in --offline mode")
	}

	var res releasepack.FetchResult
	var remoteSegs []treedb.RemoteValueLogSegment
	var remoteColAssets []treedb.RemoteColumnAsset
	var closeReaders func()
	if c.remoteRange {
		ropts := c.rangeFetchOpts
		ropts.Refresh = true
		ropts.PinGeneration = true
		rres, err := releasepack.FetchRemoteRange(ctx, ropts)
		if err != nil {
			return false, releasepack.FetchResult{}, err
		}
		res = rres.FetchResult
		remoteSegs = rres.RemoteSegments
		remoteColAssets = rres.RemoteColumnAssets
		closeReaders = rres.CloseReaders
	} else {
		opts := c.fetchOpts
		opts.Refresh = true
		opts.PinGeneration = true
		var err error
		res, err = releasepack.Fetch(ctx, opts)
		if err != nil {
			return false, releasepack.FetchResult{}, err
		}
	}
	newPin := res.ReleasePin
	res.ReleasePin = nil

	newGenDir := filepath.Base(res.PackDir)
	newTargetDir := filepath.Dir(res.PackDir)
	if strings.EqualFold(res.ArchiveSHA256, c.currentArchiveSHA) && newGenDir == c.currentGenDir && newTargetDir == c.targetDir {
		if closeReaders != nil {
			closeReaders()
		}
		if newPin != nil {
			newPin()
		}
		return false, res, nil
	}

	newCfg := config.ReadOnlyPackConfig(res.PackDir, res.Repo, res.Tag)
	newCfg.SourceKind = strings.TrimSpace(res.Manifest.SourceKind)
	newCfg.PackSource = c.packSource
	newCfg.Embedding = c.embedCfg
	var newStore *store.Store
	var err error
	if len(remoteSegs) > 0 || len(remoteColAssets) > 0 {
		newStore, err = store.OpenReadOnlyWithRemoteAssets(newCfg, remoteSegs, remoteColAssets)
	} else {
		newStore, err = store.Open(newCfg, true)
	}
	if err != nil {
		if closeReaders != nil {
			closeReaders()
		}
		if newPin != nil {
			newPin()
		}
		return false, res, fmt.Errorf("open refreshed pack store: %w", err)
	}
	newStatus := daemon.BuildStatusReport(newStore, nil)

	swapErr := c.srv.SwapStore(newStore)

	c.statusMu.Lock()
	c.cachedStatus = newStatus
	c.currentIndexedSHA = res.IndexedSHA
	c.currentPackTag = res.Tag
	c.statusMu.Unlock()

	oldPin := c.currentPin
	c.currentPin = newPin
	c.currentArchiveSHA = res.ArchiveSHA256
	c.currentGenDir = newGenDir
	c.targetDir = newTargetDir

	// Release the previous generation pin only AFTER SwapStore has drained active
	// tool calls and closed the previous store, and BEFORE pruning superseded
	// generations so this process's old generation can be reclaimed while any
	// other live consumer's pin still protects its generation.
	if oldPin != nil {
		oldPin()
	}

	if c.stderr != nil {
		fmt.Fprintf(c.stderr, "[pack-mcp] hot-swapped %s -> gen=%s sha=%s\n", c.packSource, newGenDir, res.IndexedSHA)
	}

	_ = releasepack.PruneTargetSuperseded(newTargetDir, newGenDir)
	return true, res, swapErr
}

type syncStderrWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncStderrWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func runPackMCPWithIO(
	ctx context.Context,
	pf packFlags,
	cf commonFlags,
	explicit map[string]bool,
	refreshInterval time.Duration,
	profile string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	onListen func(addr string),
) error {
	if stderr != nil {
		stderr = &syncStderrWriter{w: stderr}
	}
	if err := validatePackFlagExclusion(explicit); err != nil {
		return err
	}
	embedCfg, err := buildExplicitPackEmbeddingConfig(cf, explicit)
	if err != nil {
		return err
	}
	resolved, err := resolvePackSource(ctx, pf, embedCfg)
	if err != nil {
		return err
	}

	st, err := openResolvedPackStore(resolved, embedCfg)
	if err != nil {
		resolved.CloseRangeReaders()
		resolved.Release()
		return err
	}

	ctrl := newPackSyncController(resolved, embedCfg, st, stderr)
	srv := mcpserver.New(st, ctrl)
	ctrl.srv = srv
	if err := srv.SetProfile(profile); err != nil {
		_ = st.Close()
		resolved.CloseRangeReaders()
		resolved.Release()
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	if refreshInterval > 0 && resolved.IsRemote && !pf.offline {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			ticker := time.NewTicker(refreshInterval)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					if _, _, rErr := ctrl.RefreshNow(runCtx); rErr != nil && !errors.Is(rErr, context.Canceled) {
						if stderr != nil {
							fmt.Fprintf(stderr, "[pack-mcp] refresh %s error: %v\n", resolved.PackSource, rErr)
						}
					}
				}
			}
		}()
	}

	defer func() {
		cancel()
		bgWG.Wait()
		if active := srv.Store(); active != nil {
			_ = active.Close()
		}
		ctrl.releaseCurrentPin()
	}()

	addr := strings.TrimSpace(cf.httpAddr)
	if addr == "" {
		return srv.ServeStdio(runCtx, stdin, stdout)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", addr, err)
	}
	boundAddr := ln.Addr().String()
	if stderr != nil {
		fmt.Fprintf(stderr, "[pack-mcp] listening on http://%s/mcp (health: /health, pack=%s)\n", boundAddr, resolved.PackSource)
	}
	if onListen != nil {
		onListen(boundAddr)
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", srv)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		packSrc, packTag, indexedSHA := ctrl.healthSnapshot()
		w.Header().Set("Content-Type", "application/json")
		_ = jsoncodec.NewEncoder(w).Encode(map[string]any{
			"ok":          true,
			"mode":        "pack-mcp",
			"version":     mcpserver.ServerVersion,
			"pack":        packSrc,
			"pack_tag":    packTag,
			"indexed_sha": indexedSHA,
		})
	})

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-runCtx.Done():
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			_ = httpSrv.Close()
		}
		return nil
	case err := <-errCh:
		return err
	}
}
