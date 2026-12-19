package releasepack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

var (
	// ErrPackNotFound is returned when either the GitHub Release returns 404 or
	// the treedb-index-manifest.json (or archive) asset is absent from that release.
	ErrPackNotFound = errors.New("releasepack: release pack not found")
	// ErrFingerprintMismatch is returned when ExpectedEmbedFingerprint is non-empty,
	// AllowFingerprintMismatch is false, and the pack's embed_fingerprint differs.
	ErrFingerprintMismatch = errors.New("releasepack: embedding fingerprint mismatch")
	// ErrSizeLimitExceeded is returned before downloading the archive when
	// archive_bytes or unpacked_bytes exceeds MaxBytes and Yes is false.
	ErrSizeLimitExceeded = errors.New("releasepack: pack exceeds max-bytes limit")
	// ErrOfflineCacheMiss is returned in Offline mode when the requested pack is
	// not present and intact in the local cache.
	ErrOfflineCacheMiss = errors.New("releasepack: pack not cached (offline mode)")
)

// FetchOptions configures fetching and verifying a physical TreeDB release pack
// from GitHub Releases into the local immutable generation cache (or directly
// into a destination data dir via FetchIntoDir).
type FetchOptions struct {
	// Spec is "<owner>/<repo>" or "<owner>/<repo>@<tag>".
	Spec string
	// Repo optionally supplies "<owner>/<repo>" when Spec is empty.
	Repo string
	// Tag optionally overrides the tag from Spec (defaults to DefaultReleaseTag).
	Tag string
	// CacheDir overrides config.DefaultPackCacheDir() when non-empty.
	CacheDir string
	// MaxBytes caps pre-download archive_bytes and unpacked_bytes (defaults to DefaultMaxFetchBytes = 512 MiB).
	MaxBytes int64
	// Yes bypasses the MaxBytes pre-download guardrail.
	Yes bool
	// Refresh forces a remote manifest re-check even for versioned (non-latest) tags.
	Refresh bool
	// Offline serves from local cache only and never makes network requests.
	Offline bool
	// ExpectedEmbedFingerprint, if non-empty and !AllowFingerprintMismatch, must match manifest.EmbedFingerprint.
	ExpectedEmbedFingerprint string
	// ExpectedEmbedding, when non-nil and its Fingerprint() matches ExpectedEmbedFingerprint,
	// allows verified legacy v1 fingerprints via ExpectedEmbedding.MatchesFingerprint.
	ExpectedEmbedding *config.EmbeddingConfig
	// AllowFingerprintMismatch allows fetching a pack whose embedding fingerprint differs.
	AllowFingerprintMismatch bool
	// Token is an optional GitHub token (falls back to GITHUB_TOKEN / GH_TOKEN).
	Token string
	// APIBaseURL overrides "https://api.github.com" (falls back to TREEDB_MCP_RELEASEPACK_API_BASE).
	APIBaseURL string
	// HTTPClient optionally overrides the HTTP client used for GitHub API & asset downloads.
	HTTPClient *http.Client
	// PinGeneration, when true, acquires a shared cross-process pin lease on the
	// returned cache generation before releasing the per-target lock. Callers MUST
	// invoke FetchResult.ReleasePin() once they close the opened store.
	PinGeneration bool
}

// FetchResult summarizes a fetched or cached physical release pack.
type FetchResult struct {
	Repo          string   `json:"repo"`
	Tag           string   `json:"tag"`
	IndexedSHA    string   `json:"indexed_sha,omitempty"`
	ArchiveSHA256 string   `json:"archive_sha256"`
	PackDir       string   `json:"pack_dir"`
	CacheHit      bool     `json:"cache_hit"`
	ArchiveBytes  int64    `json:"archive_bytes"`
	UnpackedBytes int64    `json:"unpacked_bytes"`
	Manifest      Manifest `json:"manifest"`
	// ReleasePin releases the shared generation lease acquired when
	// FetchOptions.PinGeneration is true (nil when unpinned).
	ReleasePin func() `json:"-"`
}

type ghReleaseAsset struct {
	Name               string
	URL                string
	BrowserDownloadURL string
}

type ghReleasePayload struct {
	TagName string
	Assets  []ghReleaseAsset
}

func (r ghReleasePayload) assetURL(name, token string) string {
	for _, a := range r.Assets {
		if a.Name == name {
			if token != "" && a.URL != "" {
				return a.URL
			}
			if a.BrowserDownloadURL != "" {
				return a.BrowserDownloadURL
			}
			return a.URL
		}
	}
	return ""
}

// Fetch downloads (when needed), verifies, and installs a physical TreeDB
// release pack into the immutable generation cache under opts.CacheDir.
func Fetch(ctx context.Context, opts FetchOptions) (FetchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}

	spec := strings.TrimSpace(opts.Spec)
	if spec == "" {
		spec = strings.TrimSpace(opts.Repo)
	}
	target, err := ParsePackTarget(spec, opts.Tag)
	if err != nil {
		return FetchResult{}, err
	}

	cacheRoot := ResolveCacheDir(opts.CacheDir)
	targetDir, err := TargetCacheDir(cacheRoot, target)
	if err != nil {
		return FetchResult{}, err
	}

	unlock, err := acquireTargetLock(ctx, targetLockPath(cacheRoot, target))
	if err != nil {
		return FetchResult{}, err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()

	finish := func(genDir string, cacheHit bool, m Manifest) (FetchResult, error) {
		res := buildFetchResult(target, genDir, cacheHit, m)
		if opts.PinGeneration {
			relPin, pinErr := PinGeneration(genDir)
			if pinErr != nil {
				return FetchResult{}, pinErr
			}
			res.ReleasePin = relPin
		}
		return res, nil
	}

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)

	var (
		cachedOK       bool
		cachedPtr      CurrentPointer
		cachedManifest Manifest
		cachedGenDir   string
	)
	if ptr, err := ReadCurrentPointer(targetDir); err == nil {
		if genDir, joinErr := safeJoinUnder(targetDir, ptr.GenerationDir); joinErr == nil {
			if m, valErr := ValidateGenerationDir(genDir, ptr.ArchiveSHA256); valErr == nil && manifestMatchesTarget(m, target) {
				cachedOK = true
				cachedPtr = ptr
				cachedManifest = m
				cachedGenDir = genDir
			}
		}
	}

	// Offline mode: never make network requests.
	if opts.Offline {
		if !cachedOK {
			return FetchResult{}, fmt.Errorf("%w: %s@%s", ErrOfflineCacheMiss, target.Repo, target.Tag)
		}
		if err := checkEmbedFingerprint(cachedManifest, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
			return FetchResult{}, err
		}
		cachedPtr.LastAccessedAt = nowStr
		_ = WriteCurrentPointer(targetDir, cachedPtr)
		return finish(cachedGenDir, true, cachedManifest)
	}

	// Versioned tags (non-latest) with !Refresh return immediately with 0 HTTP requests.
	if target.Tag != DefaultReleaseTag && !opts.Refresh && cachedOK {
		if err := checkEmbedFingerprint(cachedManifest, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
			return FetchResult{}, err
		}
		cachedPtr.LastAccessedAt = nowStr
		_ = WriteCurrentPointer(targetDir, cachedPtr)
		return finish(cachedGenDir, true, cachedManifest)
	}

	client, apiBase, token, err := resolveFetchHTTP(opts)
	if err != nil {
		return FetchResult{}, err
	}

	rel, resolvedTarget, fellBack, err := fetchGitHubReleaseWithVPrefixFallback(ctx, client, apiBase, target, token)
	if err != nil {
		return FetchResult{}, err
	}
	if fellBack {
		target = resolvedTarget
		newTargetDir, dirErr := TargetCacheDir(cacheRoot, target)
		if dirErr != nil {
			return FetchResult{}, dirErr
		}
		unlock()
		unlock = nil
		newUnlock, lockErr := acquireTargetLock(ctx, targetLockPath(cacheRoot, target))
		if lockErr != nil {
			return FetchResult{}, lockErr
		}
		unlock = newUnlock
		targetDir = newTargetDir

		cachedOK = false
		cachedPtr = CurrentPointer{}
		cachedManifest = Manifest{}
		cachedGenDir = ""
		if ptr, ptrErr := ReadCurrentPointer(targetDir); ptrErr == nil {
			if genDir, joinErr := safeJoinUnder(targetDir, ptr.GenerationDir); joinErr == nil {
				if m, valErr := ValidateGenerationDir(genDir, ptr.ArchiveSHA256); valErr == nil && manifestMatchesTarget(m, target) {
					cachedOK = true
					cachedPtr = ptr
					cachedManifest = m
					cachedGenDir = genDir
				}
			}
		}
		if target.Tag != DefaultReleaseTag && !opts.Refresh && cachedOK {
			if err := checkEmbedFingerprint(cachedManifest, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
				return FetchResult{}, err
			}
			cachedPtr.LastAccessedAt = nowStr
			_ = WriteCurrentPointer(targetDir, cachedPtr)
			return finish(cachedGenDir, true, cachedManifest)
		}
	}

	ifNoneMatch := ""
	if cachedOK {
		ifNoneMatch = strings.TrimSpace(cachedPtr.ManifestETag)
	}
	discovered, err := discoverReleaseManifest(ctx, client, apiBase, target, rel, token, ifNoneMatch)
	if err != nil {
		return FetchResult{}, err
	}
	rel = discovered.release
	manifestRaw, newETag, notModified := discovered.raw, discovered.etag, discovered.notModified
	if notModified && cachedOK {
		if err := checkEmbedFingerprint(cachedManifest, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
			return FetchResult{}, err
		}
		cachedPtr.LastAccessedAt = nowStr
		_ = WriteCurrentPointer(targetDir, cachedPtr)
		return finish(cachedGenDir, true, cachedManifest)
	}

	outerManifest, err := parseAndValidateFetchedManifest(manifestRaw)
	if err != nil {
		return FetchResult{}, err
	}
	if !manifestMatchesTarget(outerManifest, target) {
		return FetchResult{}, fmt.Errorf("releasepack: remote manifest target mismatch: got %s@%s, want %s@%s", outerManifest.Repo, outerManifest.Tag, target.Repo, target.Tag)
	}
	if err := checkEmbedFingerprint(outerManifest, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
		return FetchResult{}, err
	}

	// Rolling tag / refresh hit when archive_sha256 AND verified pack metadata match the cached generation: 0 archive GETs.
	if cachedOK && strings.EqualFold(cachedPtr.ArchiveSHA256, outerManifest.ArchiveSHA256) && manifestsMatchMetadata(outerManifest, cachedManifest) {
		cachedPtr.LastAccessedAt = nowStr
		if newETag != "" {
			cachedPtr.ManifestETag = newETag
		}
		cachedPtr.IndexedSHA = cachedManifest.IndexedSHA
		_ = WriteCurrentPointer(targetDir, cachedPtr)
		return finish(cachedGenDir, true, cachedManifest)
	}

	// Enforce size guardrail BEFORE issuing archive download GET.
	maxUnpacked, err := checkFetchSizeGuardrail(outerManifest, opts.MaxBytes, opts.Yes)
	if err != nil {
		return FetchResult{}, err
	}

	genName, err := generationDirNameForSHA(outerManifest.ArchiveSHA256)
	if err != nil {
		return FetchResult{}, err
	}
	genDir, err := safeJoinUnder(targetDir, genName)
	if err != nil {
		return FetchResult{}, err
	}

	// If this exact immutable generation already exists intact with matching
	// verified metadata (for example, rollback to a previously cached commit),
	// promote .current.json with 0 archive GETs.
	if existingM, valErr := ValidateGenerationDir(genDir, outerManifest.ArchiveSHA256); valErr == nil && manifestsMatchMetadata(outerManifest, existingM) {
		ptr := CurrentPointer{
			GenerationDir:  genName,
			ArchiveSHA256:  strings.ToLower(existingM.ArchiveSHA256),
			IndexedSHA:     existingM.IndexedSHA,
			ManifestETag:   newETag,
			Tag:            target.Tag,
			Repo:           target.Repo,
			ArchiveBytes:   existingM.ArchiveBytes,
			UnpackedBytes:  existingM.UnpackedBytes,
			LastAccessedAt: nowStr,
		}
		if err := WriteCurrentPointer(targetDir, ptr); err != nil {
			return FetchResult{}, err
		}
		return finish(genDir, true, existingM)
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return FetchResult{}, fmt.Errorf("releasepack: create target cache dir: %w", err)
	}

	// Stage download & verified extraction inside targetDir (same filesystem for atomic rename).
	stageDir, err := os.MkdirTemp(targetDir, ".staging-*")
	if err != nil {
		return FetchResult{}, fmt.Errorf("releasepack: create staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	extractDir := filepath.Join(stageDir, "extract")
	if err := downloadAndExtractVerified(ctx, client, apiBase, rel, token, target, outerManifest, stageDir, extractDir, maxUnpacked); err != nil {
		return FetchResult{}, err
	}

	// Atomically promote staging extract dir into immutable gen-<sha16>/.
	if err := os.Rename(extractDir, genDir); err != nil {
		// If an intact genDir already exists, reuse it; if it is corrupt or
		// incomplete, move it aside under the per-target lock and promote the
		// verified replacement so the cache self-heals.
		if existingM, valErr := ValidateGenerationDir(genDir, outerManifest.ArchiveSHA256); valErr != nil || !manifestsMatchMetadata(outerManifest, existingM) {
			brokenPath := filepath.Join(targetDir, fmt.Sprintf(".broken-%s-%d", genName, time.Now().UnixNano()))
			if mvErr := os.Rename(genDir, brokenPath); mvErr == nil {
				_ = os.RemoveAll(brokenPath)
			} else {
				_ = os.RemoveAll(genDir)
			}
			if retryErr := os.Rename(extractDir, genDir); retryErr != nil {
				return FetchResult{}, fmt.Errorf("releasepack: promote generation %q: %w", genName, retryErr)
			}
		}
	}

	ptr := CurrentPointer{
		GenerationDir:  genName,
		ArchiveSHA256:  strings.ToLower(outerManifest.ArchiveSHA256),
		IndexedSHA:     outerManifest.IndexedSHA,
		ManifestETag:   newETag,
		Tag:            target.Tag,
		Repo:           target.Repo,
		ArchiveBytes:   outerManifest.ArchiveBytes,
		UnpackedBytes:  outerManifest.UnpackedBytes,
		LastAccessedAt: nowStr,
	}
	if err := WriteCurrentPointer(targetDir, ptr); err != nil {
		return FetchResult{}, err
	}

	return finish(genDir, false, outerManifest)
}

// FetchIntoDir fetches and verifies a physical TreeDB release pack into a
// same-filesystem staging directory and installs treedb/ and
// treedb-index-manifest.json directly into destDataDir.
func FetchIntoDir(ctx context.Context, opts FetchOptions, destDataDir string) (FetchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}

	destClean := strings.TrimSpace(destDataDir)
	if destClean == "" {
		return FetchResult{}, errors.New("releasepack: destDataDir is required")
	}
	destClean = filepath.Clean(destClean)
	absDest, err := filepath.Abs(destClean)
	if err != nil {
		return FetchResult{}, fmt.Errorf("releasepack: resolve destDataDir %q: %w", destClean, err)
	}

	spec := strings.TrimSpace(opts.Spec)
	if spec == "" {
		spec = strings.TrimSpace(opts.Repo)
	}
	target, err := ParsePackTarget(spec, opts.Tag)
	if err != nil {
		return FetchResult{}, err
	}

	// Serialize direct installs by destination directory across goroutines and
	// processes so two concurrent FetchIntoDir calls targeting the same directory
	// can never interleave treedb/ and treedb-index-manifest.json updates.
	unlockDest, err := acquireTargetLock(ctx, destInstallLockPath(absDest))
	if err != nil {
		return FetchResult{}, err
	}
	defer unlockDest()

	existingM, hasExisting := Manifest{}, false
	if m, valErr := ValidateGenerationDir(destClean, ""); valErr == nil {
		existingM = m
		hasExisting = true
	}
	existingMatchesTarget := hasExisting && manifestMatchesTarget(existingM, target)

	if opts.Offline {
		if !existingMatchesTarget {
			return FetchResult{}, fmt.Errorf("%w: %s@%s into %q", ErrOfflineCacheMiss, target.Repo, target.Tag, destClean)
		}
		if err := checkEmbedFingerprint(existingM, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
			return FetchResult{}, err
		}
		return buildFetchResult(target, destClean, true, existingM), nil
	}

	if target.Tag != DefaultReleaseTag && !opts.Refresh && existingMatchesTarget {
		if err := checkEmbedFingerprint(existingM, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
			return FetchResult{}, err
		}
		return buildFetchResult(target, destClean, true, existingM), nil
	}

	client, apiBase, token, err := resolveFetchHTTP(opts)
	if err != nil {
		return FetchResult{}, err
	}
	rel, resolvedTarget, fellBack, err := fetchGitHubReleaseWithVPrefixFallback(ctx, client, apiBase, target, token)
	if err != nil {
		return FetchResult{}, err
	}
	if fellBack {
		target = resolvedTarget
		existingMatchesTarget = hasExisting && manifestMatchesTarget(existingM, target)
		if target.Tag != DefaultReleaseTag && !opts.Refresh && existingMatchesTarget {
			if err := checkEmbedFingerprint(existingM, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
				return FetchResult{}, err
			}
			return buildFetchResult(target, destClean, true, existingM), nil
		}
	}

	discovered, err := discoverReleaseManifest(ctx, client, apiBase, target, rel, token, "")
	if err != nil {
		return FetchResult{}, err
	}
	rel = discovered.release
	manifestRaw := discovered.raw

	outerManifest, err := parseAndValidateFetchedManifest(manifestRaw)
	if err != nil {
		return FetchResult{}, err
	}
	if !manifestMatchesTarget(outerManifest, target) {
		return FetchResult{}, fmt.Errorf("releasepack: remote manifest target mismatch: got %s@%s, want %s@%s", outerManifest.Repo, outerManifest.Tag, target.Repo, target.Tag)
	}
	if err := checkEmbedFingerprint(outerManifest, opts.ExpectedEmbedFingerprint, opts.ExpectedEmbedding, opts.AllowFingerprintMismatch); err != nil {
		return FetchResult{}, err
	}

	if existingMatchesTarget && strings.EqualFold(existingM.ArchiveSHA256, outerManifest.ArchiveSHA256) && manifestsMatchMetadata(outerManifest, existingM) {
		return buildFetchResult(target, destClean, true, existingM), nil
	}

	maxUnpacked, err := checkFetchSizeGuardrail(outerManifest, opts.MaxBytes, opts.Yes)
	if err != nil {
		return FetchResult{}, err
	}

	if err := os.MkdirAll(destClean, 0o755); err != nil {
		return FetchResult{}, fmt.Errorf("releasepack: create dest dir %q: %w", destClean, err)
	}

	dstDB := filepath.Join(destClean, "treedb")
	// Coordinate with TreeDB's own LOCK/INIT.LOCK BEFORE downloading or moving
	// dstDB aside so we fail closed if a daemon/writer currently has the
	// destination database open (and hold the lock across swap on Unix).
	releaseDestDBLock, err := acquireDestDBLock(dstDB)
	if err != nil {
		return FetchResult{}, err
	}
	defer releaseDestDBLock()

	stageDir, err := os.MkdirTemp(destClean, ".treedb-fetch-stage-*")
	if err != nil {
		return FetchResult{}, fmt.Errorf("releasepack: create staging dir: %w", err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	extractDir := filepath.Join(stageDir, "extract")
	if err := downloadAndExtractVerified(ctx, client, apiBase, rel, token, target, outerManifest, stageDir, extractDir, maxUnpacked); err != nil {
		return FetchResult{}, err
	}

	// Prepare manifest bytes BEFORE replacing treedb/ so encoding cannot fail
	// mid-commit.
	outerBytes, err := EncodeManifestJSON(outerManifest)
	if err != nil {
		return FetchResult{}, err
	}

	srcDB := filepath.Join(extractDir, "treedb")
	backupDB := filepath.Join(stageDir, "prev-treedb")
	hadPrevDB := false
	if _, statErr := os.Stat(dstDB); statErr == nil {
		if err := os.Rename(dstDB, backupDB); err != nil {
			return FetchResult{}, fmt.Errorf("releasepack: move existing treedb aside: %w", err)
		}
		hadPrevDB = true
	}
	rollbackDB := func() {
		if !hadPrevDB {
			_ = os.RemoveAll(dstDB)
			return
		}
		_ = os.RemoveAll(dstDB)
		if rbErr := os.Rename(backupDB, dstDB); rbErr != nil {
			// Retain stageDir containing backupDB so the previous DB is not lost.
			cleanupStage = false
		}
	}
	if err := os.Rename(srcDB, dstDB); err != nil {
		rollbackDB()
		return FetchResult{}, fmt.Errorf("releasepack: install treedb into %q: %w", destClean, err)
	}

	if err := writeFileAtomic(filepath.Join(destClean, ManifestFileName), outerBytes, 0o644); err != nil {
		rollbackDB()
		return FetchResult{}, fmt.Errorf("releasepack: write installed manifest: %w", err)
	}

	return buildFetchResult(target, destClean, false, outerManifest), nil
}

func downloadAndExtractVerified(
	ctx context.Context,
	client *http.Client,
	apiBase string,
	rel ghReleasePayload,
	token string,
	target PackTarget,
	outerManifest Manifest,
	stageDir string,
	extractDir string,
	maxUnpacked int64,
) error {
	archiveURL := rel.assetURL(outerManifest.ArchiveName, token)
	if archiveURL == "" {
		return fmt.Errorf("%w: archive asset %s missing from release %s@%s", ErrPackNotFound, outerManifest.ArchiveName, target.Repo, target.Tag)
	}

	checksumPath := ""
	// Prefer the generation-specific checksum sidecar (<archive>.sha256) so
	// rolling release updates never race with an in-flight reader fetching an
	// older manifest while the shared treedb-index.sha256 pointer updates.
	csURL := rel.assetURL(outerManifest.ArchiveName+".sha256", token)
	if csURL == "" {
		csURL = rel.assetURL(ChecksumFileName, token)
	}
	if csURL != "" {
		csRaw, err := downloadAssetBytes(ctx, client, apiBase, csURL, token, maxChecksumReadBytes)
		if err != nil {
			return fmt.Errorf("releasepack: download checksum sidecar: %w", err)
		}
		checksumPath = filepath.Join(stageDir, ChecksumFileName)
		if err := os.WriteFile(checksumPath, csRaw, 0o644); err != nil {
			return fmt.Errorf("releasepack: write staged checksum: %w", err)
		}
		if err := VerifyChecksumFile(checksumPath, outerManifest.ArchiveName, outerManifest.ArchiveSHA256); err != nil {
			return err
		}
	}

	tmpArchive := filepath.Join(stageDir, outerManifest.ArchiveName)
	maxArchiveDownload := outerManifest.ArchiveBytes
	if maxArchiveDownload <= 0 {
		maxArchiveDownload = DefaultMaxFetchBytes
	}
	if err := downloadAssetToFile(ctx, client, apiBase, archiveURL, token, tmpArchive, maxArchiveDownload); err != nil {
		return fmt.Errorf("releasepack: download archive %s: %w", outerManifest.ArchiveName, err)
	}

	if _, err := ExtractVerified(ctx, ExtractOptions{
		ArchivePath:      tmpArchive,
		DestDir:          extractDir,
		ExpectedManifest: &outerManifest,
		ChecksumPath:     checksumPath,
		MaxUnpackedBytes: maxUnpacked,
	}); err != nil {
		return err
	}

	// Write the verified outer manifest (including archive_sha256 & archive_bytes)
	// into the extracted directory so cached generations carry full provenance.
	outerBytes, err := EncodeManifestJSON(outerManifest)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(extractDir, ManifestFileName), outerBytes, 0o644); err != nil {
		return fmt.Errorf("releasepack: write outer manifest into generation: %w", err)
	}
	return nil
}

func resolveFetchHTTP(opts FetchOptions) (*http.Client, string, string, error) {
	apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = strings.TrimRight(strings.TrimSpace(os.Getenv("TREEDB_MCP_RELEASEPACK_API_BASE")), "/")
	}
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	baseURL, err := validateTrustedAPIBase(apiBase)
	if err != nil {
		return nil, "", "", err
	}
	baseClient := opts.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 5 * time.Minute}
	}
	clientCopy := *baseClient
	prevCheckRedirect := baseClient.CheckRedirect
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := validateAssetRedirectURL(req.URL, baseURL); err != nil {
			return err
		}
		if !sameOriginURL(req.URL, baseURL) {
			req.Header.Del("Authorization")
		}
		if prevCheckRedirect != nil {
			return prevCheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}

	token := strings.TrimSpace(opts.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
		if token == "" {
			token = strings.TrimSpace(os.Getenv("GH_TOKEN"))
		}
	}
	return &clientCopy, apiBase, token, nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func validateTrustedAPIBase(apiBase string) (*url.URL, error) {
	u, err := url.Parse(apiBase)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("releasepack: invalid API base URL %q", apiBase)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return u, nil
	}
	if scheme == "http" && isLoopbackHost(u.Hostname()) {
		return u, nil
	}
	return nil, fmt.Errorf("releasepack: API base URL %q must use https (or loopback http for tests)", apiBase)
}

func sameOriginURL(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func validateAssetRedirectURL(targetURL, trustedAPIBase *url.URL) error {
	if targetURL == nil || targetURL.Host == "" {
		return errors.New("releasepack: invalid empty asset URL")
	}
	scheme := strings.ToLower(targetURL.Scheme)
	if scheme == "https" {
		return nil
	}
	if scheme == "http" && isLoopbackHost(targetURL.Hostname()) && trustedAPIBase != nil && strings.EqualFold(trustedAPIBase.Scheme, "http") && isLoopbackHost(trustedAPIBase.Hostname()) {
		return nil
	}
	return fmt.Errorf("releasepack: refusing non-HTTPS asset URL %q", targetURL.String())
}

func shouldAttachBearerToken(rawURL, apiBase string) (bool, error) {
	baseURL, err := validateTrustedAPIBase(apiBase)
	if err != nil {
		return false, err
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false, fmt.Errorf("releasepack: invalid asset URL %q: %w", rawURL, err)
	}
	if err := validateAssetRedirectURL(u, baseURL); err != nil {
		return false, err
	}
	return sameOriginURL(u, baseURL), nil
}

func destInstallLockPath(absDest string) string {
	sum := sha256.Sum256([]byte(absDest))
	return filepath.Join(filepath.Dir(absDest), ".treedb-pack-into-"+hex.EncodeToString(sum[:8])+".lock")
}

// toggleVPrefixTag toggles a leading "v" on an explicit version tag (or on the
// final segment of a submodule version tag such as "sub/1.2.3" <-> "sub/v1.2.3").
// Non-version tags and DefaultReleaseTag return ("", false).
func toggleVPrefixTag(tag string) (string, bool) {
	t := strings.TrimSpace(tag)
	if t == "" || t == DefaultReleaseTag {
		return "", false
	}
	prefix := ""
	seg := t
	if idx := strings.LastIndexByte(t, '/'); idx >= 0 {
		prefix = t[:idx+1]
		seg = t[idx+1:]
	}
	if len(seg) >= 2 && seg[0] == 'v' && seg[1] >= '0' && seg[1] <= '9' {
		return prefix + seg[1:], true
	}
	if len(seg) >= 1 && seg[0] >= '0' && seg[0] <= '9' {
		return prefix + "v" + seg, true
	}
	return "", false
}

// fetchGitHubReleaseWithVPrefixFallback fetches the GitHub Release for target.
// If an explicit version tag (not DefaultReleaseTag) returns HTTP 404
// (ErrPackNotFound), it retries ONCE with the toggled v-prefix tag
// (e.g. "1.2.3" <-> "v1.2.3") and returns the updated PackTarget so manifest
// validation and cache receipts stay consistent. Non-404 errors (403, 500,
// transport errors, checksum/verification failures) never trigger fallback.
func fetchGitHubReleaseWithVPrefixFallback(ctx context.Context, client *http.Client, apiBase string, target PackTarget, token string) (ghReleasePayload, PackTarget, bool, error) {
	rel, err := fetchGitHubRelease(ctx, client, apiBase, target, token)
	if err == nil {
		return rel, target, false, nil
	}
	if !errors.Is(err, ErrPackNotFound) {
		return ghReleasePayload{}, target, false, err
	}
	altTag, ok := toggleVPrefixTag(target.Tag)
	if !ok {
		return ghReleasePayload{}, target, false, err
	}
	altTarget, parseErr := ParsePackTarget(target.Repo, altTag)
	if parseErr != nil {
		return ghReleasePayload{}, target, false, err
	}
	altRel, altErr := fetchGitHubRelease(ctx, client, apiBase, altTarget, token)
	if altErr != nil {
		if errors.Is(altErr, ErrPackNotFound) {
			return ghReleasePayload{}, target, false, err
		}
		return ghReleasePayload{}, target, false, altErr
	}
	return altRel, altTarget, true, nil
}

func fetchGitHubRelease(ctx context.Context, client *http.Client, apiBase string, target PackTarget, token string) (ghReleasePayload, error) {
	relURL := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s",
		apiBase,
		url.PathEscape(target.Owner),
		url.PathEscape(target.Name),
		url.PathEscape(target.Tag),
	)
	attachAuth, err := shouldAttachBearerToken(relURL, apiBase)
	if err != nil {
		return ghReleasePayload{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, relURL, nil)
	if err != nil {
		return ghReleasePayload{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" && attachAuth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ghReleasePayload{}, fmt.Errorf("releasepack: fetch release metadata: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return ghReleasePayload{}, fmt.Errorf("%w: release %s@%s", ErrPackNotFound, target.Repo, target.Tag)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return ghReleasePayload{}, fmt.Errorf("releasepack: github release API status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := jsoncodec.ReadAllAndTrim(resp.Body, 8<<20)
	if err != nil {
		return ghReleasePayload{}, fmt.Errorf("releasepack: read release metadata: %w", err)
	}
	return decodeGHReleasePayload(body)
}

func decodeGHReleasePayload(raw []byte) (ghReleasePayload, error) {
	var out ghReleasePayload
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "tag_name":
			s, err := jsoncodec.String(val, dt, &scratch)
			if err != nil {
				return err
			}
			out.TagName = s
		case "assets":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected assets array, got %s", dt)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return nil
				}
				var a ghReleaseAsset
				var starter bool
				if err := jsoncodec.DecodeObject(elem, func(ak, av []byte, adt jsonparser.ValueType) error {
					var aErr error
					switch string(ak) {
					case "name":
						a.Name, aErr = jsoncodec.String(av, adt, &scratch)
					case "state":
						starter = adt == jsonparser.String && string(av) == "starter"
					case "url":
						a.URL, aErr = jsoncodec.String(av, adt, &scratch)
					case "browser_download_url":
						a.BrowserDownloadURL, aErr = jsoncodec.String(av, adt, &scratch)
					}
					return aErr
				}); err != nil {
					return err
				}
				// A failed upload can leave a visible, unusable asset slot.
				if !starter {
					out.Assets = append(out.Assets, a)
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return ghReleasePayload{}, fmt.Errorf("releasepack: decode release JSON: %w", err)
	}
	return out, nil
}

func fetchManifestAsset(ctx context.Context, client *http.Client, apiBase, assetURL, token, ifNoneMatch string) ([]byte, string, bool, error) {
	attachAuth, err := shouldAttachBearerToken(assetURL, apiBase)
	if err != nil {
		return nil, "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" && attachAuth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", false, fmt.Errorf("releasepack: download manifest: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, "", false, fmt.Errorf("%w: manifest asset returned HTTP 404", ErrPackNotFound)
	}
	if resp.StatusCode == http.StatusNotModified {
		return nil, strings.TrimSpace(resp.Header.Get("ETag")), true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", false, fmt.Errorf("releasepack: download manifest HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestReadBytes+1))
	if err != nil {
		return nil, "", false, fmt.Errorf("releasepack: read manifest body: %w", err)
	}
	if int64(len(raw)) > maxManifestReadBytes {
		return nil, "", false, fmt.Errorf("releasepack: remote manifest exceeds %d bytes limit", maxManifestReadBytes)
	}
	return raw, strings.TrimSpace(resp.Header.Get("ETag")), false, nil
}

func downloadAssetBytes(ctx context.Context, client *http.Client, apiBase, assetURL, token string, maxBytes int64) ([]byte, error) {
	attachAuth, err := shouldAttachBearerToken(assetURL, apiBase)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" && attachAuth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, assetURL)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("asset exceeds %d bytes limit", maxBytes)
	}
	return raw, nil
}

type httpStatusError struct {
	StatusCode int
	URL        string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d from %s", e.StatusCode, e.URL)
}

func downloadAssetToFile(ctx context.Context, client *http.Client, apiBase, assetURL, token, dstPath string, expectedMaxBytes int64) error {
	attachAuth, err := shouldAttachBearerToken(assetURL, apiBase)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" && attachAuth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &httpStatusError{StatusCode: resp.StatusCode, URL: assetURL}
	}

	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	var src io.Reader = resp.Body
	if expectedMaxBytes > 0 {
		src = io.LimitReader(resp.Body, expectedMaxBytes+1)
	}
	n, copyErr := io.Copy(f, src)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return closeErr
	}
	if expectedMaxBytes > 0 && n > expectedMaxBytes {
		_ = os.Remove(dstPath)
		return fmt.Errorf("archive download exceeded declared size %d bytes", expectedMaxBytes)
	}
	return nil
}

func parseAndValidateFetchedManifest(raw []byte) (Manifest, error) {
	m, err := ParseManifestJSON(raw)
	if err != nil {
		return Manifest{}, err
	}
	if err := validateOuterManifest(m); err != nil {
		return Manifest{}, err
	}
	if m.SchemaVersion != store.SchemaVersion {
		return Manifest{}, fmt.Errorf("releasepack: unsupported schema_version %d (want %d)", m.SchemaVersion, store.SchemaVersion)
	}
	return m, nil
}

func checkEmbedFingerprint(m Manifest, expectedFP string, expectedCfg *config.EmbeddingConfig, allowMismatch bool) error {
	want := strings.TrimSpace(expectedFP)
	if want == "" || allowMismatch {
		return nil
	}
	got := strings.TrimSpace(m.EmbedFingerprint)
	if got == want {
		return nil
	}
	if expectedCfg != nil && expectedCfg.Enabled() && expectedCfg.Fingerprint() == want && expectedCfg.MatchesFingerprint(got) {
		return nil
	}
	return fmt.Errorf("%w: pack has %q, expected %q", ErrFingerprintMismatch, got, want)
}

func manifestMatchesTarget(m Manifest, target PackTarget) bool {
	return strings.EqualFold(strings.TrimSpace(m.Repo), strings.TrimSpace(target.Repo)) &&
		strings.TrimSpace(m.Tag) == strings.TrimSpace(target.Tag)
}

func manifestsMatchMetadata(outer, installed Manifest) bool {
	if verifyManifestParity(outer, installed) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(outer.ArchiveSHA256), strings.TrimSpace(installed.ArchiveSHA256)) &&
		outer.ArchiveBytes == installed.ArchiveBytes &&
		outer.UnpackedBytes == installed.UnpackedBytes
}

func addManifestExtractHeadroom(base int64) int64 {
	if base <= 0 {
		return DefaultMaxUnpackedBytes
	}
	if base > math.MaxInt64-maxManifestReadBytes {
		return math.MaxInt64
	}
	return base + maxManifestReadBytes
}

func checkFetchSizeGuardrail(m Manifest, maxBytes int64, bypass bool) (int64, error) {
	if bypass {
		unpackedCap := DefaultMaxUnpackedBytes
		if m.UnpackedBytes > unpackedCap {
			unpackedCap = m.UnpackedBytes
		}
		return addManifestExtractHeadroom(unpackedCap), nil
	}
	limit := maxBytes
	if limit <= 0 {
		limit = DefaultMaxFetchBytes
	}
	if m.ArchiveBytes > limit {
		return 0, fmt.Errorf("%w: archive_bytes %d exceeds max_bytes %d (pass --max-bytes or --yes to override)", ErrSizeLimitExceeded, m.ArchiveBytes, limit)
	}
	if m.UnpackedBytes > limit {
		return 0, fmt.Errorf("%w: unpacked_bytes %d exceeds max_bytes %d (pass --max-bytes or --yes to override)", ErrSizeLimitExceeded, m.UnpackedBytes, limit)
	}
	return addManifestExtractHeadroom(limit), nil
}

func buildFetchResult(target PackTarget, packDir string, cacheHit bool, m Manifest) FetchResult {
	return FetchResult{
		Repo:          target.Repo,
		Tag:           target.Tag,
		IndexedSHA:    m.IndexedSHA,
		ArchiveSHA256: strings.ToLower(strings.TrimSpace(m.ArchiveSHA256)),
		PackDir:       packDir,
		CacheHit:      cacheHit,
		ArchiveBytes:  m.ArchiveBytes,
		UnpackedBytes: m.UnpackedBytes,
		Manifest:      m,
	}
}
