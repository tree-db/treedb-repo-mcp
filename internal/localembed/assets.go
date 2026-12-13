package localembed

import (
	"archive/tar"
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
	"time"

	"github.com/tree-db/compress/gzip"
)

const (
	// DefaultLlamaCppTag is the pinned official ggml-org/llama.cpp release tag
	// with verified SHA-256 digests across darwin/arm64 (Metal), darwin/amd64,
	// and linux/amd64.
	DefaultLlamaCppTag = "b12857"
)

type llamaAssetSpec struct {
	Filename string
	SHA256   string
}

var pinnedLlamaAssets = map[string]llamaAssetSpec{
	"darwin/arm64": {
		Filename: "llama-" + DefaultLlamaCppTag + "-bin-macos-arm64.tar.gz",
		SHA256:   "f0c8b4cf22c69aaad5690849a95a60c5eebb00e8b3b182b65536db2b377f76aa",
	},
	"darwin/amd64": {
		Filename: "llama-" + DefaultLlamaCppTag + "-bin-macos-x64.tar.gz",
		SHA256:   "04ac2a9fdf674e8f4c6524275406ad11ef1a4377489978e6e0979ba433edcb0b",
	},
	"linux/amd64": {
		Filename: "llama-" + DefaultLlamaCppTag + "-bin-ubuntu-x64.tar.gz",
		SHA256:   "11602d2702fae8b6ecb337f8b0e395079c4bb17f1b847bca65fc06706d9d8b71",
	},
	"linux/amd64-vulkan": {
		Filename: "llama-" + DefaultLlamaCppTag + "-bin-ubuntu-vulkan-x64.tar.gz",
		SHA256:   "0a074d1045ac336eb53abf3c7c984347bcd5fee96f897ab1033009360cbc0c50",
	},
	"linux/arm64-vulkan": {
		Filename: "llama-" + DefaultLlamaCppTag + "-bin-ubuntu-vulkan-arm64.tar.gz",
		SHA256:   "cf5f3dde6aaa90a821bcdefc0a8954253b27d688bad06943e589e55be405f6be",
	},
}

// hasLinuxVulkanGPU reports whether the current Linux host exposes a GPU
// device and Vulkan runtime so managed llama-server can use the lightweight
// prebuilt Vulkan GPU binary instead of falling back to CPU-only inference.
var hasLinuxVulkanGPUFunc = detectLinuxVulkanGPU

func hasLinuxVulkanGPU() bool {
	if strings.TrimSpace(os.Getenv("TREEDB_LLAMA_CPU_ONLY")) == "1" {
		return false
	}
	return hasLinuxVulkanGPUFunc()
}

func detectLinuxVulkanGPU() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	hasDevice := false
	if _, err := os.Stat("/dev/nvidia0"); err == nil {
		hasDevice = true
	} else if matches, _ := filepath.Glob("/dev/dri/renderD*"); len(matches) > 0 {
		hasDevice = true
	}
	if !hasDevice {
		return false
	}
	if _, err := exec.LookPath("vulkaninfo"); err == nil {
		return true
	}
	for _, lib := range []string{
		"/usr/lib/x86_64-linux-gnu/libvulkan.so.1",
		"/usr/lib/aarch64-linux-gnu/libvulkan.so.1",
		"/usr/lib64/libvulkan.so.1",
		"/usr/lib/libvulkan.so.1",
	} {
		if _, err := os.Stat(lib); err == nil {
			return true
		}
	}
	return false
}

// DefaultCacheDir returns the persistent cache directory for auto-provisioned
// llama-server binaries and GGUF embedding models.
func DefaultCacheDir() string {
	if env := strings.TrimSpace(os.Getenv("TREEDB_EMBED_CACHE_DIR")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "treedb-embed-models")
	}
	return filepath.Join(home, ".cache", "treedb-embed-models")
}

// EnsureLlamaServer resolves or auto-downloads the official llama-server binary
// (with Metal GPU support on darwin/arm64) into cacheDir.
func EnsureLlamaServer(ctx context.Context, cacheDir string) (string, error) {
	if override := strings.TrimSpace(os.Getenv("TREEDB_LLAMA_SERVER_BIN")); override != "" {
		if info, err := os.Stat(override); err == nil && !info.IsDir() {
			return override, nil
		}
		return "", fmt.Errorf("TREEDB_LLAMA_SERVER_BIN=%q not found", override)
	}
	if lp, err := exec.LookPath("llama-server"); err == nil && lp != "" {
		return lp, nil
	}
	if strings.TrimSpace(cacheDir) == "" {
		cacheDir = DefaultCacheDir()
	}
	tag := strings.TrimSpace(os.Getenv("TREEDB_LLAMA_CPP_TAG"))
	if tag == "" {
		tag = DefaultLlamaCppTag
	}
	plat := runtime.GOOS + "/" + runtime.GOARCH
	useVulkan := runtime.GOOS == "linux" && hasLinuxVulkanGPU()
	assetKey := plat
	dirSuffix := ""
	if useVulkan {
		if _, ok := pinnedLlamaAssets[plat+"-vulkan"]; ok || tag != DefaultLlamaCppTag {
			assetKey = plat + "-vulkan"
			dirSuffix = "-vulkan"
		}
	}
	destDir := filepath.Join(cacheDir, "llama-"+tag+dirSuffix)
	binPath := filepath.Join(destDir, "llama-server")
	if info, err := os.Stat(binPath); err == nil && !info.IsDir() {
		return binPath, nil
	}

	var assetName, wantSHA string
	if tag == DefaultLlamaCppTag {
		spec, ok := pinnedLlamaAssets[assetKey]
		if !ok {
			return "", fmt.Errorf("no prebuilt llama.cpp binary for %s (install llama-server on PATH or set TREEDB_LLAMA_SERVER_BIN)", assetKey)
		}
		assetName = spec.Filename
		wantSHA = spec.SHA256
	} else {
		switch assetKey {
		case "darwin/arm64":
			assetName = "llama-" + tag + "-bin-macos-arm64.tar.gz"
		case "darwin/amd64":
			assetName = "llama-" + tag + "-bin-macos-x64.tar.gz"
		case "linux/amd64":
			assetName = "llama-" + tag + "-bin-ubuntu-x64.tar.gz"
		case "linux/amd64-vulkan":
			assetName = "llama-" + tag + "-bin-ubuntu-vulkan-x64.tar.gz"
		case "linux/arm64-vulkan":
			assetName = "llama-" + tag + "-bin-ubuntu-vulkan-arm64.tar.gz"
		default:
			return "", fmt.Errorf("no prebuilt llama.cpp binary for %s", assetKey)
		}
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return "", fmt.Errorf("create embed cache dir: %w", err)
	}

	url := fmt.Sprintf("https://github.com/ggml-org/llama.cpp/releases/download/%s/%s", tag, assetName)
	tmpFile, err := os.CreateTemp(cacheDir, "llama-*.tar.gz.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp tarball: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	fmt.Fprintf(os.Stderr, "[localembed] downloading llama.cpp %s (%s)...\n", tag, plat)
	gotSHA, err := downloadFileWithSHA256(ctx, url, tmpPath)
	if err != nil {
		return "", fmt.Errorf("download llama.cpp %s: %w", assetName, err)
	}
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		return "", fmt.Errorf("SHA-256 mismatch for %s: got %s want %s", assetName, gotSHA, wantSHA)
	}

	stageDir, err := os.MkdirTemp(cacheDir, "llama-extract-*")
	if err != nil {
		return "", fmt.Errorf("create extract staging dir: %w", err)
	}
	defer os.RemoveAll(stageDir)

	if err := extractTarGzStripTop(tmpPath, stageDir); err != nil {
		return "", fmt.Errorf("extract %s: %w", assetName, err)
	}
	stagedBin := filepath.Join(stageDir, "llama-server")
	if _, err := os.Stat(stagedBin); err != nil {
		return "", fmt.Errorf("extracted archive %s missing llama-server: %w", assetName, err)
	}
	_ = os.Chmod(stagedBin, 0o755)

	// Atomically move staged directory into destDir (tolerant of concurrent provisioners).
	if err := os.Rename(stageDir, destDir); err != nil {
		if _, statErr := os.Stat(binPath); statErr == nil {
			return binPath, nil
		}
		return "", fmt.Errorf("install llama-server into %s: %w", destDir, err)
	}
	fmt.Fprintf(os.Stderr, "[localembed] installed llama-server %s (%s)\n", tag, plat)
	return binPath, nil
}

// EnsureModel resolves or downloads a GGUF model from HuggingFace into
// <cacheDir>/gguf/<artifactFile>.
func EnsureModel(ctx context.Context, cacheDir, hfRepo, artifactFile, expectedSHA256 string) (string, error) {
	return EnsureArtifact(ctx, cacheDir, hfRepo, artifactFile, "", expectedSHA256)
}

// EnsureArtifact resolves or downloads a GGUF model or multimodal projector
// artifact into <cacheDir>/gguf/<basename>. If artifactFile is an absolute path,
// it is validated in place without downloading. If explicitURL is non-empty it
// is used as the download URL; otherwise the HuggingFace resolve URL is built
// from hfRepo and artifactFile.
func EnsureArtifact(ctx context.Context, cacheDir, hfRepo, artifactFile, explicitURL, expectedSHA256 string) (string, error) {
	if strings.TrimSpace(artifactFile) == "" {
		return "", errors.New("localembed: empty model artifact filename")
	}
	// Allow explicit local file path as artifactFile.
	if filepath.IsAbs(artifactFile) {
		if info, err := os.Stat(artifactFile); err == nil && !info.IsDir() {
			return artifactFile, nil
		}
		return "", fmt.Errorf("localembed: model file %q not found", artifactFile)
	}
	if strings.TrimSpace(cacheDir) == "" {
		cacheDir = DefaultCacheDir()
	}
	ggufDir := filepath.Join(cacheDir, "gguf")
	if err := os.MkdirAll(ggufDir, 0o755); err != nil {
		return "", fmt.Errorf("create gguf cache dir: %w", err)
	}
	dst := filepath.Join(ggufDir, filepath.Base(artifactFile))
	if info, err := os.Stat(dst); err == nil && !info.IsDir() && info.Size() > 0 {
		return dst, nil
	}

	url := strings.TrimSpace(explicitURL)
	if url == "" {
		if strings.TrimSpace(hfRepo) == "" {
			return "", fmt.Errorf("localembed: model %q not found in %s and no hf_repo configured", artifactFile, ggufDir)
		}
		url = fmt.Sprintf("https://huggingface.co/%s/resolve/main/%s", strings.Trim(hfRepo, "/"), strings.TrimPrefix(artifactFile, "/"))
	}
	tmpFile, err := os.CreateTemp(ggufDir, "model-*.gguf.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp model file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	srcLabel := hfRepo
	if srcLabel == "" {
		srcLabel = url
	}
	fmt.Fprintf(os.Stderr, "[localembed] downloading %s from %s...\n", artifactFile, srcLabel)
	gotSHA, err := downloadFileWithSHA256(ctx, url, tmpPath)
	if err != nil {
		return "", fmt.Errorf("download model %s/%s: %w", srcLabel, artifactFile, err)
	}
	if expectedSHA256 != "" && !strings.EqualFold(gotSHA, expectedSHA256) {
		return "", fmt.Errorf("SHA-256 mismatch for %s: got %s want %s", artifactFile, gotSHA, expectedSHA256)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		if info, statErr := os.Stat(dst); statErr == nil && info.Size() > 0 {
			return dst, nil
		}
		return "", fmt.Errorf("install model %s: %w", dst, err)
	}
	fmt.Fprintf(os.Stderr, "[localembed] cached model %s\n", dst)
	return dst, nil
}

func downloadFileWithSHA256(ctx context.Context, url, dstPath string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "treedb-repo-mcp/localembed")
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

// extractTarGzStripTop safely extracts a tar.gz archive stripping the first
// path component, rejecting path traversal ("..") and unsafe symlink targets.
func extractTarGzStripTop(tarballPath, destDir string) error {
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
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
			return fmt.Errorf("unsafe tar entry path: %q", hdr.Name)
		}
		parts := strings.SplitN(name, "/", 2)
		if len(parts) < 2 || parts[1] == "" {
			continue
		}
		rel := filepath.Clean(parts[1])
		if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return fmt.Errorf("unsafe stripped tar entry path: %q", hdr.Name)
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
