package extract

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/compress/gzip"
)

const (
	// DefaultLiteParseTag is the pinned official run-llama/liteparse crates
	// release tag bundling both the `lit` CLI binary and `libpdfium`.
	// Always use `crates-*` tarballs (never `node-*`, which omit libpdfium).
	DefaultLiteParseTag = "crates-v2.21.5"

	defaultLiteParseReleaseBaseURL = "https://github.com/run-llama/liteparse/releases/download"
	litVersionProbeTimeout         = 5 * time.Second
)

type liteParseAssetSpec struct {
	Filename string
	SHA256   string
}

// Pinned SHA-256 digests from run-llama/liteparse release crates-v2.21.5.
var pinnedLiteParseAssets = map[string]liteParseAssetSpec{
	"darwin/arm64": {
		Filename: "lit-darwin-arm64.tar.gz",
		SHA256:   "7b0f3524a0030acb78b228032803d9da27c34523127523db658bba5b3cff914c",
	},
	"darwin/amd64": {
		Filename: "lit-darwin-x64.tar.gz",
		SHA256:   "909dc478add5e391e76198e26c0598ddb3b1735876283b89993a9cfa55d05a36",
	},
	"linux/arm64": {
		Filename: "lit-linux-arm64.tar.gz",
		SHA256:   "aac266bb6c49c1335b7a6879df57107d298b189725fead485c59eebde6c2d11f",
	},
	"linux/amd64": {
		Filename: "lit-linux-x64.tar.gz",
		SHA256:   "9074e90cb4381343da1c6099a4676f55875ccbebd4b0264240a63b59d207c010",
	},
}

// LiteParseResolveOptions configures how ResolveLiteParseBinary locates or
// provisions the LiteParse `lit` CLI binary.
type LiteParseResolveOptions struct {
	ExplicitBin             string
	CacheDir                string
	Tag                     string
	BaseURL                 string
	ExpectedSHA256          string
	DisableAutoDownload     bool
	AllowAutoDownloadInTest bool
	SkipPATH                bool
}

// DefaultToolsCacheDir returns the persistent private cache directory for
// auto-provisioned CLI helper tools (such as LiteParse `lit` + bundled `libpdfium`).
// Never falls back to a shared world-writable temp directory such as `/tmp`.
func DefaultToolsCacheDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("TREEDB_TOOLS_CACHE_DIR")); env != "" {
		return env, nil
	}
	if env := strings.TrimSpace(os.Getenv("TREEDB_LIT_CACHE_DIR")); env != "" {
		return env, nil
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".cache", "treedb-repo-mcp", "tools"), nil
	}
	if cacheBase, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cacheBase) != "" {
		return filepath.Join(cacheBase, "treedb-repo-mcp", "tools"), nil
	}
	return "", errors.New("cannot determine private tools cache dir: set CacheDir, TREEDB_TOOLS_CACHE_DIR, TREEDB_LIT_CACHE_DIR, or HOME")
}

// EnsureLiteParseBinary resolves or auto-downloads the pinned LiteParse `lit`
// binary using the standard resolution order:
//  1. TREEDB_LIT_BIN environment variable
//  2. Cached ~/.cache/treedb-repo-mcp/tools/lit-<tag>/lit
//  3. $PATH lookup ONLY if `lit --version` / `--help` proves it is LiteParse (NOT LLVM `lit`)
//  4. Auto-download pinned `crates-*` tarball with SHA-256 verification when online
func EnsureLiteParseBinary(ctx context.Context, cacheDir string) (string, error) {
	return ResolveLiteParseBinary(ctx, LiteParseResolveOptions{CacheDir: cacheDir})
}

// ResolveLiteParseBinary resolves the LiteParse `lit` binary according to the
// strict precedence order: explicit/TREEDB_LIT_BIN -> cached tools dir ->
// verified $PATH -> optional SHA-256-verified `crates-*` tarball download.
func ResolveLiteParseBinary(ctx context.Context, opts LiteParseResolveOptions) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// 1. Explicit path or TREEDB_LIT_BIN env override.
	explicit := strings.TrimSpace(opts.ExplicitBin)
	fromEnv := false
	if explicit == "" {
		explicit = strings.TrimSpace(os.Getenv("TREEDB_LIT_BIN"))
		fromEnv = explicit != ""
	}
	if explicit != "" {
		info, err := os.Stat(explicit)
		if err != nil || info.IsDir() {
			if fromEnv {
				return "", fmt.Errorf("TREEDB_LIT_BIN=%q not found", explicit)
			}
			return "", fmt.Errorf("lit binary %q not found", explicit)
		}
		if _, ok := VerifyLiteParseBinary(ctx, explicit); !ok {
			if fromEnv {
				return "", fmt.Errorf("TREEDB_LIT_BIN=%q is not a LiteParse lit binary (refusing non-LiteParse / LLVM lit)", explicit)
			}
			return "", fmt.Errorf("binary %q is not a LiteParse lit binary", explicit)
		}
		return explicit, nil
	}

	tag := strings.TrimSpace(opts.Tag)
	if tag == "" {
		tag = strings.TrimSpace(os.Getenv("TREEDB_LIT_TAG"))
	}
	if tag == "" {
		tag = DefaultLiteParseTag
	}
	if strings.HasPrefix(strings.ToLower(tag), "node-") {
		return "", fmt.Errorf("invalid LiteParse tag %q: node-* tarballs omit libpdfium; use crates-* releases only", tag)
	}
	if !isValidLiteParseTag(tag) {
		return "", fmt.Errorf("invalid LiteParse tag %q: expected crates-[A-Za-z0-9._-]+ without path separators or '..'", tag)
	}

	cacheDir := strings.TrimSpace(opts.CacheDir)
	var cacheDirErr error
	if cacheDir == "" {
		cacheDir, cacheDirErr = DefaultToolsCacheDir()
	}

	// 2. Cached ~/.cache/treedb-repo-mcp/tools/lit-<tag>/lit when a private cache dir is available.
	var destDir, cachedBin string
	if cacheDir != "" {
		destDir = filepath.Join(cacheDir, "lit-"+tag)
		cachedBin = filepath.Join(destDir, "lit")
		if info, err := os.Stat(cachedBin); err == nil && !info.IsDir() {
			if _, ok := VerifyLiteParseBinary(ctx, cachedBin); ok {
				return cachedBin, nil
			}
		}
	}

	// 3. $PATH lookup ONLY if verified as LiteParse (never LLVM lit!).
	if !opts.SkipPATH {
		if lp, err := exec.LookPath("lit"); err == nil && lp != "" {
			if _, ok := VerifyLiteParseBinary(ctx, lp); ok {
				return lp, nil
			}
		}
	}

	// 4. Auto-download pinned crates-* release tarball when allowed.
	if opts.DisableAutoDownload || isLiteParseAutoDownloadDisabled(opts.AllowAutoDownloadInTest) {
		return "", ErrExtractorUnavailable
	}
	if cacheDir == "" {
		if cacheDirErr != nil {
			return "", cacheDirErr
		}
		return "", errors.New("cannot auto-download LiteParse without a private cache dir: set CacheDir, TREEDB_TOOLS_CACHE_DIR, TREEDB_LIT_CACHE_DIR, or HOME")
	}
	return downloadLiteParseTarball(ctx, cacheDir, destDir, cachedBin, tag, opts.BaseURL, opts.ExpectedSHA256)
}

func isLiteParseAutoDownloadDisabled(allowInTest bool) bool {
	if env := strings.TrimSpace(os.Getenv("TREEDB_LIT_OFFLINE")); env == "1" || strings.EqualFold(env, "true") {
		return true
	}
	if env := strings.TrimSpace(os.Getenv("TREEDB_LIT_AUTO_DOWNLOAD")); env == "0" || strings.EqualFold(env, "false") {
		return true
	}
	if testing.Testing() && !allowInTest {
		return true
	}
	return false
}

type litVerifyCacheEntry struct {
	mtime   int64
	size    int64
	version string
	ok      bool
}

var (
	litVerifyCacheMu sync.RWMutex
	litVerifyCache   = make(map[string]litVerifyCacheEntry)
)

// VerifyLiteParseBinary checks whether binPath is the run-llama/liteparse `lit`
// CLI rather than an unrelated tool such as LLVM's Integrated Tester (`/usr/local/bin/lit`).
// Completed probe results are cached by (path, mtime, size) to avoid repeated subprocess probes;
// canceled or timed-out probes are NOT cached so transient cancellations cannot poison later probes.
func VerifyLiteParseBinary(ctx context.Context, binPath string) (string, bool) {
	if ctx != nil && ctx.Err() != nil {
		return "", false
	}
	info, err := os.Stat(binPath)
	if err != nil || info.IsDir() {
		return "", false
	}
	mtime := info.ModTime().UnixNano()
	size := info.Size()

	litVerifyCacheMu.RLock()
	if cached, found := litVerifyCache[binPath]; found && cached.mtime == mtime && cached.size == size {
		litVerifyCacheMu.RUnlock()
		return cached.version, cached.ok
	}
	litVerifyCacheMu.RUnlock()

	ver, ok, cacheable := probeLiteParseBinary(ctx, binPath)
	if !cacheable {
		return ver, ok
	}

	litVerifyCacheMu.Lock()
	if len(litVerifyCache) > 64 {
		clear(litVerifyCache)
	}
	litVerifyCache[binPath] = litVerifyCacheEntry{
		mtime:   mtime,
		size:    size,
		version: ver,
		ok:      ok,
	}
	litVerifyCacheMu.Unlock()
	return ver, ok
}

func probeLiteParseBinary(ctx context.Context, binPath string) (ver string, ok bool, cacheable bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", false, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, litVersionProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, binPath, "--version")
	cmd.Env = liteParseCmdEnv(binPath)
	raw, err := cmd.CombinedOutput()
	if ctx.Err() != nil || probeCtx.Err() != nil {
		return "", false, false
	}
	if err != nil {
		return "", false, true
	}
	out := strings.TrimSpace(string(raw))
	if out == "" {
		return "", false, true
	}
	lower := strings.ToLower(out)
	// Reject LLVM lit explicitly.
	if strings.Contains(lower, "llvm") || strings.Contains(lower, "integrated tester") {
		return "", false, true
	}
	firstLine := firstNonEmptyTrimmedLine(out)
	// Fast accept when --version explicitly identifies LiteParse.
	if strings.Contains(lower, "liteparse") {
		return firstLine, true, true
	}
	// Real `lit` from crates-v2.21.5 prints `lit 2.21.5` (which collides in
	// format with LLVM `lit 18.1.8`). Disambiguate using `lit --help`.
	if !strings.HasPrefix(lower, "lit ") && lower != "lit" {
		return "", false, true
	}

	helpCtx, helpCancel := context.WithTimeout(ctx, litVersionProbeTimeout)
	defer helpCancel()
	helpCmd := exec.CommandContext(helpCtx, binPath, "--help")
	helpCmd.Env = liteParseCmdEnv(binPath)
	helpRaw, helpErr := helpCmd.CombinedOutput()
	if ctx.Err() != nil || helpCtx.Err() != nil {
		return "", false, false
	}
	if helpErr != nil && len(helpRaw) == 0 {
		return "", false, true
	}
	helpLower := strings.ToLower(string(helpRaw))
	if strings.Contains(helpLower, "llvm") || strings.Contains(helpLower, "integrated tester") || strings.Contains(helpLower, "test suites") {
		return "", false, true
	}
	if strings.Contains(helpLower, "is-complex") ||
		strings.Contains(helpLower, "liteparse") ||
		strings.Contains(helpLower, "document parsing") ||
		(strings.Contains(helpLower, "screenshot") && strings.Contains(helpLower, "parse")) {
		return firstLine, true, true
	}
	return "", false, true
}

func firstNonEmptyTrimmedLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

func liteParseAssetForPlatform(tag, plat string) (assetName, sha string, err error) {
	if tag == DefaultLiteParseTag {
		spec, ok := pinnedLiteParseAssets[plat]
		if !ok {
			return "", "", fmt.Errorf("no prebuilt LiteParse binary for %s (install lit on PATH or set TREEDB_LIT_BIN)", plat)
		}
		return spec.Filename, spec.SHA256, nil
	}
	switch plat {
	case "darwin/arm64":
		return "lit-darwin-arm64.tar.gz", "", nil
	case "darwin/amd64":
		return "lit-darwin-x64.tar.gz", "", nil
	case "linux/arm64":
		return "lit-linux-arm64.tar.gz", "", nil
	case "linux/amd64":
		return "lit-linux-x64.tar.gz", "", nil
	default:
		return "", "", fmt.Errorf("no prebuilt LiteParse binary for %s", plat)
	}
}

func isValidLiteParseTag(tag string) bool {
	if !strings.HasPrefix(tag, "crates-") || len(tag) <= len("crates-") || len(tag) > 64 {
		return false
	}
	if strings.Contains(tag, "..") || strings.ContainsAny(tag, `/\`) {
		return false
	}
	for i := len("crates-"); i < len(tag); i++ {
		c := tag[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func downloadLiteParseTarball(ctx context.Context, cacheDir, destDir, binPath, tag, baseURL, overrideSHA string) (string, error) {
	plat := runtime.GOOS + "/" + runtime.GOARCH
	assetName, wantSHA, err := liteParseAssetForPlatform(tag, plat)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(overrideSHA) != "" {
		wantSHA = strings.TrimSpace(overrideSHA)
	} else if wantSHA == "" {
		wantSHA = strings.TrimSpace(os.Getenv("TREEDB_LIT_SHA256"))
	}
	if wantSHA == "" {
		return "", fmt.Errorf("refusing unverified auto-download for LiteParse tag %q (%s): no pinned SHA-256 digest (set TREEDB_LIT_SHA256 or TREEDB_LIT_BIN)", tag, plat)
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultLiteParseReleaseBaseURL
	}
	url := fmt.Sprintf("%s/%s/%s", strings.TrimRight(baseURL, "/"), tag, assetName)

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("create tools cache dir: %w", err)
	}

	tmpFile, err := os.CreateTemp(cacheDir, "lit-*.tar.gz.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp tarball: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	fmt.Fprintf(os.Stderr, "[extract] downloading LiteParse %s (%s)...\n", tag, plat)
	gotSHA, err := downloadFileWithSHA256(ctx, url, tmpPath)
	if err != nil {
		return "", fmt.Errorf("download LiteParse %s: %w", assetName, err)
	}
	if !strings.EqualFold(gotSHA, wantSHA) {
		return "", fmt.Errorf("SHA-256 mismatch for %s: got %s want %s", assetName, gotSHA, wantSHA)
	}

	stageDir, err := os.MkdirTemp(cacheDir, "lit-extract-*")
	if err != nil {
		return "", fmt.Errorf("create extract staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	if err := extractLiteParseTarGz(tmpPath, stageDir); err != nil {
		return "", fmt.Errorf("extract %s: %w", assetName, err)
	}
	stagedBin := filepath.Join(stageDir, "lit")
	if _, err := os.Stat(stagedBin); err != nil {
		return "", fmt.Errorf("extracted archive %s missing lit binary: %w", assetName, err)
	}
	_ = os.Chmod(stagedBin, 0o755)

	// Atomically move staged directory into destDir (tolerant of concurrent
	// provisioners, and self-healing if an earlier destDir is corrupt).
	if err := os.Rename(stageDir, destDir); err != nil {
		if _, ok := VerifyLiteParseBinary(ctx, binPath); ok {
			return binPath, nil
		}
		_ = os.RemoveAll(destDir)
		if retryErr := os.Rename(stageDir, destDir); retryErr != nil {
			if _, ok := VerifyLiteParseBinary(ctx, binPath); ok {
				return binPath, nil
			}
			return "", fmt.Errorf("install LiteParse into %s: %w", destDir, retryErr)
		}
	}
	fmt.Fprintf(os.Stderr, "[extract] installed LiteParse %s (%s)\n", tag, plat)
	return binPath, nil
}

func downloadFileWithSHA256(ctx context.Context, url, dstPath string) (string, error) {
	client := &http.Client{Timeout: 10 * time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "treedb-repo-mcp/extract")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractLiteParseTarGz safely extracts a LiteParse crates-* tar.gz archive
// (which nests files under `lit-<os>-<arch>/`), stripping a single common top
// directory component when present, rejecting path traversal ("..") and unsafe
// symlinks, and preserving bundled `libpdfium.so`/`libpdfium.dylib` next to `lit`.
func extractLiteParseTarGz(tarballPath, destDir string) error {
	f, err := os.Open(tarballPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	cleanDest := filepath.Clean(destDir)
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.ToSlash(strings.TrimPrefix(hdr.Name, "./"))
		name = strings.TrimSuffix(name, "/")
		if name == "" || name == "." {
			continue
		}
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
			return fmt.Errorf("unsafe tar entry path: %q", hdr.Name)
		}
		// Strip single top-level directory (`lit-darwin-arm64/lit` -> `lit`)
		// while also tolerating flat archives (`lit`, `libpdfium.dylib`).
		relStr := name
		if parts := strings.SplitN(name, "/", 2); len(parts) == 2 {
			if parts[1] == "" {
				continue
			}
			relStr = parts[1]
		} else if hdr.Typeflag == tar.TypeDir {
			continue
		}
		rel := filepath.Clean(relStr)
		if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("unsafe tar entry path: %q", hdr.Name)
		}
		target := filepath.Join(cleanDest, rel)
		if !strings.HasPrefix(target, cleanDest+string(filepath.Separator)) {
			return fmt.Errorf("tar entry escapes destination: %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o755
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			linkTarget := hdr.Linkname
			if filepath.IsAbs(linkTarget) || strings.Contains(linkTarget, "..") {
				return fmt.Errorf("unsafe tar symlink %q -> %q", hdr.Name, linkTarget)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(linkTarget, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// liteParseCmdEnv ensures the directory holding `lit` (and its sibling
// `libpdfium.so` / `libpdfium.dylib`) is visible to the dynamic linker.
func liteParseCmdEnv(litBin string) []string {
	dir := filepath.Dir(litBin)
	var envKey, libName string
	switch runtime.GOOS {
	case "linux":
		envKey = "LD_LIBRARY_PATH"
		libName = "libpdfium.so"
	case "darwin":
		envKey = "DYLD_LIBRARY_PATH"
		libName = "libpdfium.dylib"
	default:
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, libName)); err != nil {
		return nil
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+1)
	prefix := envKey + "="
	found := false
	cleanDir := filepath.Clean(dir)
	for _, kv := range base {
		if strings.HasPrefix(kv, prefix) {
			existing := strings.TrimPrefix(kv, prefix)
			if existing == "" {
				out = append(out, prefix+dir)
			} else if !pathListContainsDir(existing, cleanDir) {
				out = append(out, prefix+dir+string(os.PathListSeparator)+existing)
			} else {
				out = append(out, kv)
			}
			found = true
			continue
		}
		out = append(out, kv)
	}
	if !found {
		out = append(out, prefix+dir)
	}
	return out
}

func pathListContainsDir(list, cleanDir string) bool {
	for _, elem := range filepath.SplitList(list) {
		if elem != "" && filepath.Clean(elem) == cleanDir {
			return true
		}
	}
	return false
}

// isJSONArrayBytes reports whether trimmed b starts with '['.
func isJSONArrayBytes(b []byte) bool {
	trimmed := bytes.TrimSpace(b)
	return len(trimmed) > 0 && trimmed[0] == '['
}
