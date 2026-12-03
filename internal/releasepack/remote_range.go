package releasepack

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/snissn/compress/zstd"
	treedb "github.com/snissn/gomap/TreeDB"
	backenddb "github.com/snissn/gomap/TreeDB/db"
)

// FetchRemoteRangeOptions configures opening a release pack over HTTP Range
// requests (downloading ONLY index.db + small metadata locally and streaming
// leaf_vlog/*.log + value_vlog/*.log blocks on demand).
type FetchRemoteRangeOptions struct {
	FetchOptions
	// BlockSize overrides DefaultRangeBlockBytes (128 KiB).
	BlockSize int64
	// CacheBytes overrides DefaultRangeCacheBytes (64 MiB total across all segments).
	CacheBytes int64
	// DiskCacheBytes bounds the persistent local disk block cache under
	// <genDir>/.range-blocks (<= 0 disables; CLI defaults to DefaultRangeDiskCacheBytes = 256 MiB).
	DiskCacheBytes int64
}

// FetchRemoteRangeResult returns a locally cached index-only pack directory
// rebound for remote segments alongside live HTTP Range io.ReaderAt handles.
type FetchRemoteRangeResult struct {
	FetchResult
	LocalBytesDownloaded int64
	RemoteSegmentBytes   int64
	RemoteSegments       []treedb.RemoteValueLogSegment
	RemoteColumnAssets   []treedb.RemoteColumnAsset
	RangeReaders         []*HTTPRangeReaderAt
	SharedBlockCache     *SharedRangeBlockCache
	DiskBlockCache       *DiskRangeBlockCache
}

// CloseReaders closes all HTTP Range readers in r.
func (r *FetchRemoteRangeResult) CloseReaders() {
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

// AggregateRangeStats returns summed HTTP Range telemetry across all segments.
func (r *FetchRemoteRangeResult) AggregateRangeStats() HTTPRangeStats {
	var total HTTPRangeStats
	if r == nil {
		return total
	}
	for _, rr := range r.RangeReaders {
		if rr == nil {
			continue
		}
		st := rr.Stats()
		total.Requests += st.Requests
		total.BytesFetched += st.BytesFetched
		total.CacheHits += st.CacheHits
		total.DiskCacheHits += st.DiskCacheHits
		total.CacheMisses += st.CacheMisses
		total.RedirectRefreshes += st.RedirectRefreshes
	}
	return total
}

// IsHTTPPackURL reports whether spec is a direct http:// or https:// base URL
// (e.g. an S3, R2, GCS, or generic static HTTP prefix containing
// treedb-index-manifest.json and treedb/...).
func IsHTTPPackURL(spec string) bool {
	s := strings.ToLower(strings.TrimSpace(spec))
	return strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")
}

// FetchRemoteRange fetches only the small index.db + metadata files of a
// physical TreeDB release pack (from either a direct HTTP/S3/R2 base URL OR a
// GitHub Release published with EmitRemoteLayout), rebinds the durable root
// snapshot layout for remote paths, and wires every leaf_vlog/*.log and
// value_vlog/*.log segment to an HTTPRangeReaderAt sharing a single bounded
// block cache.
func FetchRemoteRange(ctx context.Context, opts FetchRemoteRangeOptions) (FetchRemoteRangeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FetchRemoteRangeResult{}, err
	}
	spec := strings.TrimSpace(opts.Spec)
	if spec == "" {
		spec = strings.TrimSpace(opts.Repo)
	}
	if IsHTTPPackURL(spec) {
		return fetchRemoteRangeFromHTTPBase(ctx, spec, opts)
	}
	return fetchRemoteRangeFromGitHubRelease(ctx, spec, opts)
}

func directHTTPPackTarget(parsed *url.URL) PackTarget {
	hostSlug := strings.ToLower(strings.TrimSpace(parsed.Host))
	var b strings.Builder
	for i := 0; i < len(hostSlug); i++ {
		c := hostSlug[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	host := b.String()
	if host == "" {
		host = "host"
	}
	h := sha256.Sum256([]byte(strings.TrimRight(parsed.String(), "/")))
	tag := "http-" + hex.EncodeToString(h[:8])
	return PackTarget{
		Owner:      "_http",
		Name:       host,
		Repo:       "_http/" + host,
		Tag:        tag,
		CacheKey:   "_http/" + host,
		EscapedTag: tag,
	}
}

func newDirectHTTPClient(baseClient *http.Client, trustedOrigin *url.URL) *http.Client {
	if baseClient != nil {
		cp := *baseClient
		cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("releasepack: too many redirects")
			}
			if err := validateAssetRedirectURL(req.URL, trustedOrigin); err != nil {
				return err
			}
			if !sameOriginURL(req.URL, trustedOrigin) {
				req.Header.Del("Authorization")
			}
			return nil
		}
		return &cp
	}
	return &http.Client{
		Timeout: defaultRangeRequestTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("releasepack: too many redirects")
			}
			if err := validateAssetRedirectURL(req.URL, trustedOrigin); err != nil {
				return err
			}
			if !sameOriginURL(req.URL, trustedOrigin) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

func fetchRemoteRangeFromHTTPBase(ctx context.Context, rawBase string, opts FetchRemoteRangeOptions) (FetchRemoteRangeResult, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawBase))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: invalid HTTP pack URL %q", rawBase)
	}
	baseURL := strings.TrimRight(parsed.String(), "/")
	origin := parsed.Scheme + "://" + parsed.Host
	trustedOrigin, err := validateTrustedAPIBase(origin)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	// Never read GITHUB_TOKEN / GH_TOKEN from the environment for arbitrary
	// direct HTTP / S3 / R2 hosts; only honor an explicitly supplied opts.Token.
	token := strings.TrimSpace(opts.Token)
	client := newDirectHTTPClient(opts.HTTPClient, trustedOrigin)
	manifestURL := baseURL + "/" + ManifestFileName

	manifestRaw, _, _, err := fetchManifestAsset(ctx, client, origin, manifestURL, token, "")
	if err != nil {
		return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: fetch manifest from %s: %w", manifestURL, err)
	}
	m, err := parseAndValidateFetchedManifest(manifestRaw)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	if err := checkEmbedFingerprint(m, opts.ExpectedEmbedFingerprint, opts.AllowFingerprintMismatch); err != nil {
		return FetchRemoteRangeResult{}, err
	}

	var localEntries []FileEntry
	var remoteEntries []FileEntry
	var localBytes, remoteBytes int64
	for _, fe := range m.Files {
		if IsRemoteRangePath(fe.Path) {
			remoteEntries = append(remoteEntries, fe)
			remoteBytes += fe.Bytes
		} else {
			localEntries = append(localEntries, fe)
			localBytes += fe.Bytes
		}
	}
	if len(remoteEntries) == 0 {
		return FetchRemoteRangeResult{}, errors.New("releasepack: manifest has no remote value_vlog/leaf_vlog/column_assets entries")
	}

	limit := opts.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxFetchBytes
	}
	if !opts.Yes && localBytes > limit {
		return FetchRemoteRangeResult{}, fmt.Errorf("%w: local index/metadata bytes %d exceeds max_bytes %d", ErrSizeLimitExceeded, localBytes, limit)
	}

	target := directHTTPPackTarget(parsed)
	cacheRoot := ResolveCacheDir(opts.CacheDir)
	targetDir, err := TargetCacheDir(cacheRoot, target)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	unlock, err := acquireTargetLock(ctx, targetLockPath(cacheRoot, target))
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	defer unlock()

	genKey := remoteRangeCacheKey(baseURL, m)
	genDir := filepath.Join(targetDir, "gen-remote-"+genKey)
	remotePaths := make(map[string]struct{}, len(remoteEntries))
	for _, re := range remoteEntries {
		remotePaths[strings.TrimPrefix(re.Path, "treedb/")] = struct{}{}
	}

	cacheHit := false
	if isRemoteRangeCacheIntact(genDir, m, localEntries) {
		cacheHit = true
	} else {
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: create remote cache root: %w", err)
		}
		tmpDir, err := os.MkdirTemp(targetDir, ".remote-range-stage-*")
		if err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: create remote stage dir: %w", err)
		}
		cleanupTmp := true
		defer func() {
			if cleanupTmp {
				_ = os.RemoveAll(tmpDir)
			}
		}()

		for _, le := range localEntries {
			dstPath, err := safeJoinUnder(tmpDir, le.Path)
			if err != nil {
				return FetchRemoteRangeResult{}, err
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return FetchRemoteRangeResult{}, err
			}
			fileURL := baseURL + "/" + strings.TrimLeft(le.Path, "/")
			if err := downloadAssetToFile(ctx, client, origin, fileURL, token, dstPath, le.Bytes); err != nil {
				return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: download %s: %w", le.Path, err)
			}
			if err := verifyFileSizeAndSHA256(dstPath, le.Bytes, le.SHA256); err != nil {
				return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: verify %s: %w", le.Path, err)
			}
		}
		_ = os.MkdirAll(filepath.Join(tmpDir, "treedb", "leaf_vlog"), 0o755)
		_ = os.MkdirAll(filepath.Join(tmpDir, "treedb", "value_vlog"), 0o755)

		if err := backenddb.RebindDurableRootSnapshotLayoutWithRemotePathsV1(ctx, filepath.Join(tmpDir, "treedb"), "", remotePaths); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: rebind remote snapshot layout: %w", err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, ManifestFileName), manifestRaw, 0o644); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: write cached manifest: %w", err)
		}
		if err := os.Rename(tmpDir, genDir); err != nil {
			if isRemoteRangeCacheIntact(genDir, m, localEntries) {
				cacheHit = true
			} else {
				// Under target lock: replace a corrupted/partial non-intact generation dir.
				_ = os.RemoveAll(genDir)
				if retryErr := os.Rename(tmpDir, genDir); retryErr != nil {
					return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: install remote cache dir: %w", retryErr)
				}
				cleanupTmp = false
			}
		} else {
			cleanupTmp = false
		}
	}

	var relPin func()
	if opts.PinGeneration {
		var pinErr error
		relPin, pinErr = PinGeneration(genDir)
		if pinErr != nil {
			return FetchRemoteRangeResult{}, pinErr
		}
	}

	sharedCache := NewSharedRangeBlockCache(opts.CacheBytes)
	diskCache := NewDiskRangeBlockCache(filepath.Join(genDir, rangeDiskBlocksDirName), opts.DiskCacheBytes)
	remoteSegs := make([]treedb.RemoteValueLogSegment, 0, len(remoteEntries))
	var remoteColAssets []treedb.RemoteColumnAsset
	readers := make([]*HTTPRangeReaderAt, 0, len(remoteEntries))
	for _, re := range remoteEntries {
		segURL := baseURL + "/" + strings.TrimLeft(re.Path, "/")
		rr, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
			URL:          segURL,
			Size:         re.Bytes,
			BlockSize:    opts.BlockSize,
			SharedCache:  sharedCache,
			DiskCache:    diskCache,
			DiskCacheKey: re.Path + "\x00" + strings.ToLower(strings.TrimSpace(re.SHA256)),
			Token:        token,
			APIBaseURL:   origin,
			HTTPClient:   client,
		})
		if err != nil {
			for _, prev := range readers {
				_ = prev.Close()
			}
			if relPin != nil {
				relPin()
			}
			return FetchRemoteRangeResult{}, err
		}
		readers = append(readers, rr)
		relPath := strings.TrimPrefix(re.Path, "treedb/")
		if IsRemoteColumnAssetPath(re.Path) {
			remoteColAssets = append(remoteColAssets, treedb.RemoteColumnAsset{
				Path:   relPath,
				Size:   re.Bytes,
				Reader: rr,
				Closer: rr,
			})
		} else {
			remoteSegs = append(remoteSegs, treedb.RemoteValueLogSegment{
				Path:   relPath,
				Size:   re.Bytes,
				Reader: rr,
				Closer: rr,
			})
		}
	}

	res := FetchRemoteRangeResult{
		FetchResult: FetchResult{
			Repo:          strings.TrimSpace(m.Repo),
			Tag:           strings.TrimSpace(m.Tag),
			IndexedSHA:    strings.TrimSpace(m.IndexedSHA),
			ArchiveSHA256: strings.ToLower(strings.TrimSpace(m.ArchiveSHA256)),
			PackDir:       genDir,
			CacheHit:      cacheHit,
			ArchiveBytes:  localBytes,
			UnpackedBytes: m.UnpackedBytes,
			Manifest:      m,
			ReleasePin:    relPin,
		},
		LocalBytesDownloaded: localBytes,
		RemoteSegmentBytes:   remoteBytes,
		RemoteSegments:       remoteSegs,
		RemoteColumnAssets:   remoteColAssets,
		RangeReaders:         readers,
		SharedBlockCache:     sharedCache,
		DiskBlockCache:       diskCache,
	}
	return res, nil
}

func fetchRemoteRangeFromGitHubRelease(ctx context.Context, spec string, opts FetchRemoteRangeOptions) (FetchRemoteRangeResult, error) {
	target, err := ParsePackTarget(spec, opts.Tag)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	client, apiBase, token, err := resolveFetchHTTP(opts.FetchOptions)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}

	rel, err := fetchGitHubRelease(ctx, client, apiBase, target, token)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	manifestURL := rel.assetURL(ManifestFileName, token)
	if manifestURL == "" {
		return FetchRemoteRangeResult{}, fmt.Errorf("%w: %s@%s missing %s", ErrPackNotFound, target.Repo, target.Tag, ManifestFileName)
	}
	manifestRaw, _, _, err := fetchManifestAsset(ctx, client, apiBase, manifestURL, token, "")
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	m, err := parseAndValidateFetchedManifest(manifestRaw)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	if !manifestMatchesTarget(m, target) {
		return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: manifest repo/tag (%s@%s) does not match requested target %s@%s", m.Repo, m.Tag, target.Repo, target.Tag)
	}
	if err := checkEmbedFingerprint(m, opts.ExpectedEmbedFingerprint, opts.AllowFingerprintMismatch); err != nil {
		return FetchRemoteRangeResult{}, err
	}
	if strings.TrimSpace(m.RemoteIndexArchiveName) == "" || len(m.RemoteSegments) == 0 {
		return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: %s@%s was not published with remote-range assets (missing remote_index_archive_name / remote_segments); republish with --emit-remote-layout / publish-remote-range: true", target.Repo, target.Tag)
	}
	if err := ValidateArchiveBaseName(m.RemoteIndexArchiveName); err != nil {
		return FetchRemoteRangeResult{}, err
	}

	metaAssetURL := rel.assetURL(m.RemoteIndexArchiveName, token)
	if metaAssetURL == "" {
		return FetchRemoteRangeResult{}, fmt.Errorf("%w: %s@%s missing remote index archive %q", ErrPackNotFound, target.Repo, target.Tag, m.RemoteIndexArchiveName)
	}

	limit := opts.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxFetchBytes
	}
	if !opts.Yes && m.RemoteIndexArchiveBytes > limit {
		return FetchRemoteRangeResult{}, fmt.Errorf("%w: remote_index_archive_bytes %d exceeds max_bytes %d", ErrSizeLimitExceeded, m.RemoteIndexArchiveBytes, limit)
	}

	var localEntries []FileEntry
	var localBytes int64
	remoteSet := make(map[string]struct{}, len(m.RemoteSegments))
	remotePaths := make(map[string]struct{}, len(m.RemoteSegments))
	var remoteBytes int64
	for _, seg := range m.RemoteSegments {
		remoteSet[seg.Path] = struct{}{}
		remotePaths[strings.TrimPrefix(seg.Path, "treedb/")] = struct{}{}
		remoteBytes += seg.Bytes
	}
	for _, fe := range m.Files {
		if _, ok := remoteSet[fe.Path]; !ok {
			localEntries = append(localEntries, fe)
			localBytes += fe.Bytes
		}
	}
	if !opts.Yes && localBytes > limit {
		return FetchRemoteRangeResult{}, fmt.Errorf("%w: unpacked local metadata bytes %d exceeds max_bytes %d", ErrSizeLimitExceeded, localBytes, limit)
	}

	cacheRoot := ResolveCacheDir(opts.CacheDir)
	targetDir, err := TargetCacheDir(cacheRoot, target)
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	unlock, err := acquireTargetLock(ctx, targetLockPath(cacheRoot, target))
	if err != nil {
		return FetchRemoteRangeResult{}, err
	}
	defer unlock()

	genKey := remoteRangeCacheKey(target.Repo+"@"+target.Tag, m)
	genDir := filepath.Join(targetDir, "gen-remote-"+genKey)

	cacheHit := false
	if isRemoteRangeCacheIntact(genDir, m, localEntries) {
		cacheHit = true
	} else {
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: create remote cache root: %w", err)
		}
		tmpDir, err := os.MkdirTemp(targetDir, ".remote-gh-stage-*")
		if err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: create remote stage dir: %w", err)
		}
		cleanupTmp := true
		defer func() {
			if cleanupTmp {
				_ = os.RemoveAll(tmpDir)
			}
		}()

		tmpMetaArchive := filepath.Join(tmpDir, ".meta.tar.zst")
		if err := downloadAssetToFile(ctx, client, apiBase, metaAssetURL, token, tmpMetaArchive, m.RemoteIndexArchiveBytes); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: download %s: %w", m.RemoteIndexArchiveName, err)
		}
		if err := verifyFileSizeAndSHA256(tmpMetaArchive, m.RemoteIndexArchiveBytes, m.RemoteIndexArchiveSHA256); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: verify %s: %w", m.RemoteIndexArchiveName, err)
		}
		if err := extractTarZstFiles(ctx, tmpMetaArchive, tmpDir, localEntries); err != nil {
			return FetchRemoteRangeResult{}, err
		}
		_ = os.Remove(tmpMetaArchive)
		_ = os.MkdirAll(filepath.Join(tmpDir, "treedb", "leaf_vlog"), 0o755)
		_ = os.MkdirAll(filepath.Join(tmpDir, "treedb", "value_vlog"), 0o755)

		if err := backenddb.RebindDurableRootSnapshotLayoutWithRemotePathsV1(ctx, filepath.Join(tmpDir, "treedb"), "", remotePaths); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: rebind remote snapshot layout: %w", err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, ManifestFileName), manifestRaw, 0o644); err != nil {
			return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: write cached manifest: %w", err)
		}
		if err := os.Rename(tmpDir, genDir); err != nil {
			if isRemoteRangeCacheIntact(genDir, m, localEntries) {
				cacheHit = true
			} else {
				// Under target lock: replace a corrupted/partial non-intact generation dir.
				_ = os.RemoveAll(genDir)
				if retryErr := os.Rename(tmpDir, genDir); retryErr != nil {
					return FetchRemoteRangeResult{}, fmt.Errorf("releasepack: install remote cache dir: %w", retryErr)
				}
				cleanupTmp = false
			}
		} else {
			cleanupTmp = false
		}
	}

	var relPin func()
	if opts.PinGeneration {
		var pinErr error
		relPin, pinErr = PinGeneration(genDir)
		if pinErr != nil {
			return FetchRemoteRangeResult{}, pinErr
		}
	}

	sharedCache := NewSharedRangeBlockCache(opts.CacheBytes)
	diskCache := NewDiskRangeBlockCache(filepath.Join(genDir, rangeDiskBlocksDirName), opts.DiskCacheBytes)
	remoteSegs := make([]treedb.RemoteValueLogSegment, 0, len(m.RemoteSegments))
	var remoteColAssets []treedb.RemoteColumnAsset
	readers := make([]*HTTPRangeReaderAt, 0, len(m.RemoteSegments))
	for _, seg := range m.RemoteSegments {
		segURL := rel.assetURL(seg.AssetName, token)
		if segURL == "" {
			for _, prev := range readers {
				_ = prev.Close()
			}
			if relPin != nil {
				relPin()
			}
			return FetchRemoteRangeResult{}, fmt.Errorf("%w: %s@%s missing remote segment asset %q", ErrPackNotFound, target.Repo, target.Tag, seg.AssetName)
		}
		rr, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
			URL:          segURL,
			Size:         seg.Bytes,
			BlockSize:    opts.BlockSize,
			SharedCache:  sharedCache,
			DiskCache:    diskCache,
			DiskCacheKey: seg.Path + "\x00" + strings.ToLower(strings.TrimSpace(seg.SHA256)),
			Token:        token,
			APIBaseURL:   apiBase,
			HTTPClient:   client,
		})
		if err != nil {
			for _, prev := range readers {
				_ = prev.Close()
			}
			if relPin != nil {
				relPin()
			}
			return FetchRemoteRangeResult{}, err
		}
		readers = append(readers, rr)
		relPath := strings.TrimPrefix(seg.Path, "treedb/")
		if IsRemoteColumnAssetPath(seg.Path) {
			remoteColAssets = append(remoteColAssets, treedb.RemoteColumnAsset{
				Path:   relPath,
				Size:   seg.Bytes,
				Reader: rr,
				Closer: rr,
			})
		} else {
			remoteSegs = append(remoteSegs, treedb.RemoteValueLogSegment{
				Path:   relPath,
				Size:   seg.Bytes,
				Reader: rr,
				Closer: rr,
			})
		}
	}

	res := FetchRemoteRangeResult{
		FetchResult: FetchResult{
			Repo:          target.Repo,
			Tag:           target.Tag,
			IndexedSHA:    strings.TrimSpace(m.IndexedSHA),
			ArchiveSHA256: strings.ToLower(strings.TrimSpace(m.RemoteIndexArchiveSHA256)),
			PackDir:       genDir,
			CacheHit:      cacheHit,
			ArchiveBytes:  m.RemoteIndexArchiveBytes,
			UnpackedBytes: m.UnpackedBytes,
			Manifest:      m,
			ReleasePin:    relPin,
		},
		LocalBytesDownloaded: m.RemoteIndexArchiveBytes,
		RemoteSegmentBytes:   remoteBytes,
		RemoteSegments:       remoteSegs,
		RemoteColumnAssets:   remoteColAssets,
		RangeReaders:         readers,
		SharedBlockCache:     sharedCache,
		DiskBlockCache:       diskCache,
	}
	return res, nil
}

func remoteRangeCacheKey(source string, m Manifest) string {
	h := sha256.New()
	_, _ = io.WriteString(h, source)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strings.TrimSpace(m.ArchiveSHA256))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strings.TrimSpace(m.RemoteIndexArchiveSHA256))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strings.TrimSpace(m.IndexedSHA))
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func isRemoteRangeCacheIntact(genDir string, want Manifest, localEntries []FileEntry) bool {
	got, err := ReadManifestFile(filepath.Join(genDir, ManifestFileName))
	if err != nil {
		return false
	}
	if strings.TrimSpace(got.ArchiveSHA256) != strings.TrimSpace(want.ArchiveSHA256) ||
		strings.TrimSpace(got.RemoteIndexArchiveSHA256) != strings.TrimSpace(want.RemoteIndexArchiveSHA256) ||
		strings.TrimSpace(got.IndexedSHA) != strings.TrimSpace(want.IndexedSHA) {
		return false
	}
	for _, le := range localEntries {
		p, err := safeJoinUnder(genDir, le.Path)
		if err != nil {
			return false
		}
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			return false
		}
		if le.Path == "treedb/index.db" && fi.Size() < le.Bytes {
			return false
		}
	}
	return true
}

func verifyFileSizeAndSHA256(filePath string, expectedBytes int64, expectedSHA string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if expectedBytes >= 0 && n != expectedBytes {
		return fmt.Errorf("size mismatch: got %d, want %d", n, expectedBytes)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(expectedSHA))
	if wantSHA != "" {
		gotSHA := hex.EncodeToString(h.Sum(nil))
		if gotSHA != wantSHA {
			return fmt.Errorf("sha256 mismatch: got %s, want %s", gotSHA, wantSHA)
		}
	}
	return nil
}

func extractTarZstFiles(ctx context.Context, archivePath, dstDir string, expectedFiles []FileEntry) error {
	wantByPath := make(map[string]FileEntry, len(expectedFiles))
	for _, fe := range expectedFiles {
		wantByPath[fe.Path] = fe
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return fmt.Errorf("releasepack: open zstd reader: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	seen := make(map[string]bool, len(expectedFiles))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("releasepack: read remote index tar: %w", err)
		}
		cleaned := path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/"))
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("releasepack: unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
		fe, ok := wantByPath[cleaned]
		if !ok {
			return fmt.Errorf("releasepack: unexpected file %q in remote index archive", cleaned)
		}
		dstPath, err := safeJoinUnder(dstDir, cleaned)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(tr, fe.Bytes+1))
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != fe.Bytes {
			return fmt.Errorf("releasepack: extracted %q size %d != expected %d", cleaned, n, fe.Bytes)
		}
		if fe.SHA256 != "" && hex.EncodeToString(h.Sum(nil)) != strings.ToLower(strings.TrimSpace(fe.SHA256)) {
			return fmt.Errorf("releasepack: extracted %q sha256 mismatch", cleaned)
		}
		seen[cleaned] = true
	}
	for p := range wantByPath {
		if !seen[p] {
			return fmt.Errorf("releasepack: remote index archive missing expected file %q", p)
		}
	}
	return nil
}
