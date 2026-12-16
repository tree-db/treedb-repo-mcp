package releasepack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DefaultReleaseTag is the rolling GitHub Release tag used when no explicit tag is specified.
	DefaultReleaseTag = "treedb-index-latest"
	// DefaultMaxFetchBytes is the default pre-download size guardrail (512 MiB).
	DefaultMaxFetchBytes int64 = 512 << 20
	// DefaultCacheBudgetBytes is the default cache prune budget (4 GiB).
	DefaultCacheBudgetBytes int64 = 4 << 30
	// CurrentPointerFileName is the atomic generation pointer inside each per-target cache directory.
	CurrentPointerFileName = ".current.json"

	maxCurrentPointerReadBytes int64 = 1 << 20
)

// PackTarget identifies a validated GitHub repository and release tag plus its
// collision-free, filesystem-safe cache directory keys.
type PackTarget struct {
	Owner      string
	Name       string
	Repo       string // "<owner>/<name>"
	Tag        string // e.g. "treedb-index-latest" or "sub/v1.2.3"
	CacheKey   string // "<lower(owner)>__<lower(name)>"
	EscapedTag string // safe single path segment for Tag
}

// CurrentPointer is atomically written to .current.json inside each per-target
// cache directory so live mmap readers never race with POSIX directory swaps.
type CurrentPointer struct {
	GenerationDir  string `json:"generation_dir"`
	ArchiveSHA256  string `json:"archive_sha256"`
	IndexedSHA     string `json:"indexed_sha,omitempty"`
	ManifestETag   string `json:"manifest_etag,omitempty"`
	Tag            string `json:"tag"`
	Repo           string `json:"repo"`
	ArchiveBytes   int64  `json:"archive_bytes,omitempty"`
	UnpackedBytes  int64  `json:"unpacked_bytes,omitempty"`
	LastAccessedAt string `json:"last_accessed_at"`
}

// CacheEntry describes one cached physical release-pack generation on disk.
type CacheEntry struct {
	Repo           string `json:"repo"`
	Tag            string `json:"tag"`
	TargetDir      string `json:"target_dir"`
	GenerationDir  string `json:"generation_dir"`
	PackDir        string `json:"pack_dir"`
	ArchiveSHA256  string `json:"archive_sha256,omitempty"`
	IndexedSHA     string `json:"indexed_sha,omitempty"`
	Bytes          int64  `json:"bytes"`
	Active         bool   `json:"active"`
	LastAccessedAt string `json:"last_accessed_at,omitempty"`
}

// CachePruneResult summarizes a cache prune run.
type CachePruneResult struct {
	CacheDir       string       `json:"cache_dir"`
	BudgetBytes    int64        `json:"budget_bytes"`
	BytesBefore    int64        `json:"bytes_before"`
	BytesAfter     int64        `json:"bytes_after"`
	BytesReclaimed int64        `json:"bytes_reclaimed"`
	Removed        []CacheEntry `json:"removed"`
	Kept           []CacheEntry `json:"kept"`
}

// ParsePackTarget validates and parses "<owner>/<repo>" or "<owner>/<repo>@<tag>",
// applying tagOverride when non-empty (or DefaultReleaseTag when omitted).
// Submodule tags containing "/" (for example "sub/v1.2.3") are supported;
// invalid slugs and path traversal sequences are rejected fail-closed.
func ParsePackTarget(spec, tagOverride string) (PackTarget, error) {
	rawSpec := strings.TrimSpace(spec)
	if rawSpec == "" {
		return PackTarget{}, errors.New("releasepack: pack target spec is required (expected <owner>/<repo>[@<tag>])")
	}
	repoPart := rawSpec
	tagPart := ""
	if idx := strings.IndexByte(rawSpec, '@'); idx >= 0 {
		repoPart = rawSpec[:idx]
		tagPart = rawSpec[idx+1:]
		if strings.TrimSpace(tagPart) == "" {
			return PackTarget{}, fmt.Errorf("releasepack: empty tag in pack spec %q", spec)
		}
	}

	if override := strings.TrimSpace(tagOverride); override != "" {
		tagPart = override
	}
	if tagPart == "" {
		tagPart = DefaultReleaseTag
	}

	owner, name, err := parseOwnerRepo(repoPart)
	if err != nil {
		return PackTarget{}, err
	}
	if err := validateReleaseTag(tagPart); err != nil {
		return PackTarget{}, err
	}
	escapedTag, err := EscapeCacheTag(tagPart)
	if err != nil {
		return PackTarget{}, err
	}

	return PackTarget{
		Owner:      owner,
		Name:       name,
		Repo:       owner + "/" + name,
		Tag:        tagPart,
		CacheKey:   strings.ToLower(owner) + "__" + strings.ToLower(name),
		EscapedTag: escapedTag,
	}, nil
}

func parseOwnerRepo(repo string) (string, string, error) {
	if repo == "" || strings.TrimSpace(repo) != repo {
		return "", "", fmt.Errorf("releasepack: invalid repo %q (expected <owner>/<repo>)", repo)
	}
	if strings.Count(repo, "/") != 1 {
		return "", "", fmt.Errorf("releasepack: invalid repo %q (expected <owner>/<repo>)", repo)
	}
	owner, name, _ := strings.Cut(repo, "/")
	if err := validateRepoSlugPart("owner", owner); err != nil {
		return "", "", err
	}
	if err := validateRepoSlugPart("repo", name); err != nil {
		return "", "", err
	}
	return owner, name, nil
}

func validateRepoSlugPart(label, s string) error {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return fmt.Errorf("releasepack: invalid %s %q", label, s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-'
		if !ok {
			return fmt.Errorf("releasepack: invalid character in %s %q", label, s)
		}
	}
	return nil
}

func validateReleaseTag(tag string) error {
	if tag == "" || strings.TrimSpace(tag) != tag {
		return fmt.Errorf("releasepack: invalid release tag %q", tag)
	}
	if strings.HasPrefix(tag, "/") || strings.HasSuffix(tag, "/") {
		return fmt.Errorf("releasepack: invalid release tag %q (leading/trailing slash)", tag)
	}
	if strings.Contains(tag, "..") || strings.Contains(tag, "//") {
		return fmt.Errorf("releasepack: unsafe release tag %q", tag)
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		if c == 0 || c == '\\' || c == '?' || c == '#' || c <= 0x20 || c == 0x7f {
			return fmt.Errorf("releasepack: unsafe character in release tag %q", tag)
		}
	}
	for _, seg := range strings.Split(tag, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("releasepack: unsafe segment in release tag %q", tag)
		}
	}
	return nil
}

// EscapeCacheTag encodes a validated GitHub release tag (including submodule tags
// containing "/") into a collision-free single filesystem path component that
// stays unambiguous even on case-insensitive volumes (macOS/Windows) by emitting
// only lowercase ASCII characters and lowercase percent-escapes (%xx).
func EscapeCacheTag(tag string) (string, error) {
	if err := validateReleaseTag(tag); err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(len(tag) + 8)
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		isLowerSafe := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || (c == '.' && i > 0)
		if isLowerSafe {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02x", c)
		}
	}
	escaped := b.String()
	if err := ValidateArchiveBaseName(escaped); err != nil {
		return "", fmt.Errorf("releasepack: escape tag %q: %w", tag, err)
	}
	return escaped, nil
}

// TargetCacheDir resolves the immutable generation cache root for target under
// cacheRoot, verifying containment fail-closed.
func TargetCacheDir(cacheRoot string, target PackTarget) (string, error) {
	root := ResolveCacheDir(cacheRoot)
	rel := target.CacheKey + "/" + target.EscapedTag
	return safeJoinUnder(root, rel)
}

// ResolveCacheDir normalizes cacheDir or returns config.DefaultPackCacheDir().
func ResolveCacheDir(cacheDir string) string {
	dir := strings.TrimSpace(cacheDir)
	if dir == "" {
		dir = config.DefaultPackCacheDir()
	}
	return filepath.Clean(config.ExpandHomePath(dir))
}

func targetLockPath(cacheRoot string, target PackTarget) string {
	return targetLockPathForParts(cacheRoot, target.CacheKey, target.EscapedTag)
}

func targetLockPathForParts(cacheRoot, cacheKey, escapedTag string) string {
	sum := sha256.Sum256([]byte(cacheKey + "\x00" + escapedTag))
	return filepath.Join(cacheRoot, ".locks", cacheKey+"-"+hex.EncodeToString(sum[:8])+".lock")
}

func targetLockPathFromTargetDir(targetDir string) string {
	clean := filepath.Clean(targetDir)
	escapedTag := filepath.Base(clean)
	repoDir := filepath.Dir(clean)
	cacheKey := filepath.Base(repoDir)
	cacheRoot := filepath.Dir(repoDir)
	return targetLockPathForParts(cacheRoot, cacheKey, escapedTag)
}

// ReadCurrentPointer reads and strictly decodes <targetDir>/.current.json using
// github.com/buger/jsonparser via internal/jsoncodec.
func ReadCurrentPointer(targetDir string) (CurrentPointer, error) {
	p := filepath.Join(targetDir, CurrentPointerFileName)
	f, err := os.Open(p)
	if err != nil {
		return CurrentPointer{}, err
	}
	defer f.Close()

	raw, err := io.ReadAll(io.LimitReader(f, maxCurrentPointerReadBytes+1))
	if err != nil {
		return CurrentPointer{}, fmt.Errorf("releasepack: read %s: %w", CurrentPointerFileName, err)
	}
	if int64(len(raw)) > maxCurrentPointerReadBytes {
		return CurrentPointer{}, fmt.Errorf("releasepack: %s exceeds size limit", CurrentPointerFileName)
	}
	return parseCurrentPointerJSON(raw)
}

func parseCurrentPointerJSON(raw []byte) (CurrentPointer, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return CurrentPointer{}, errors.New("releasepack: invalid .current.json object")
	}
	var ptr CurrentPointer
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "generation_dir":
			ptr.GenerationDir, fErr = jsoncodec.String(val, dt, &scratch)
		case "archive_sha256":
			ptr.ArchiveSHA256, fErr = jsoncodec.String(val, dt, &scratch)
		case "indexed_sha":
			ptr.IndexedSHA, fErr = jsoncodec.String(val, dt, &scratch)
		case "manifest_etag":
			ptr.ManifestETag, fErr = jsoncodec.String(val, dt, &scratch)
		case "tag":
			ptr.Tag, fErr = jsoncodec.String(val, dt, &scratch)
		case "repo":
			ptr.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "archive_bytes":
			ptr.ArchiveBytes, fErr = jsoncodec.Int64(val, dt)
		case "unpacked_bytes":
			ptr.UnpackedBytes, fErr = jsoncodec.Int64(val, dt)
		case "last_accessed_at":
			ptr.LastAccessedAt, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	})
	if err != nil {
		return CurrentPointer{}, fmt.Errorf("releasepack: decode %s: %w", CurrentPointerFileName, err)
	}
	if err := validateGenerationDirName(ptr.GenerationDir); err != nil {
		return CurrentPointer{}, err
	}
	return ptr, nil
}

// WriteCurrentPointer atomically writes <targetDir>/.current.json via temp file + rename.
func WriteCurrentPointer(targetDir string, ptr CurrentPointer) error {
	if err := validateGenerationDirName(ptr.GenerationDir); err != nil {
		return err
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("releasepack: create target dir: %w", err)
	}
	raw, err := jsoncodec.MarshalIndent(ptr, "", "  ")
	if err != nil {
		return fmt.Errorf("releasepack: encode %s: %w", CurrentPointerFileName, err)
	}
	raw = append(raw, '\n')
	return writeFileAtomic(filepath.Join(targetDir, CurrentPointerFileName), raw, 0o644)
}

func validateGenerationDirName(name string) error {
	if !strings.HasPrefix(name, "gen-") || len(name) <= len("gen-") {
		return fmt.Errorf("releasepack: invalid generation_dir %q", name)
	}
	if err := ValidateArchiveBaseName(name); err != nil {
		return fmt.Errorf("releasepack: invalid generation_dir %q: %w", name, err)
	}
	return nil
}

func generationDirNameForSHA(archiveSHA256 string) (string, error) {
	sha := strings.ToLower(strings.TrimSpace(archiveSHA256))
	if !isSHA256Hex(sha) {
		return "", fmt.Errorf("releasepack: invalid archive_sha256 %q", archiveSHA256)
	}
	return "gen-" + sha[:16], nil
}

// ValidateGenerationDir checks that genDir contains an intact physical TreeDB
// index (treedb/index.db), a valid treedb-index-manifest.json matching
// expectedArchiveSHA (when non-empty), and every regular file declared in
// manifest.Files with intact non-truncated sizes.
func ValidateGenerationDir(genDir, expectedArchiveSHA string) (Manifest, error) {
	dbDir := filepath.Join(genDir, "treedb")
	indexPath := filepath.Join(dbDir, "index.db")
	fi, err := os.Lstat(indexPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("releasepack: missing %q: %w", indexPath, err)
	}
	if !fi.Mode().IsRegular() {
		return Manifest{}, fmt.Errorf("releasepack: %q is not a regular file", indexPath)
	}
	if fi.Size() <= 0 {
		return Manifest{}, fmt.Errorf("releasepack: %q is empty", indexPath)
	}
	m, err := ReadManifestFile(filepath.Join(genDir, ManifestFileName))
	if err != nil {
		return Manifest{}, err
	}
	if err := validateOuterManifest(m); err != nil {
		return Manifest{}, err
	}
	if len(m.Files) == 0 {
		return Manifest{}, errors.New("releasepack: cached generation manifest has empty files list")
	}
	for _, mf := range m.Files {
		fp, joinErr := safeJoinUnder(genDir, mf.Path)
		if joinErr != nil {
			return Manifest{}, fmt.Errorf("releasepack: invalid manifest file path %q: %w", mf.Path, joinErr)
		}
		stat, statErr := os.Lstat(fp)
		if statErr != nil {
			return Manifest{}, fmt.Errorf("releasepack: missing installed file %q: %w", mf.Path, statErr)
		}
		if !stat.Mode().IsRegular() {
			return Manifest{}, fmt.Errorf("releasepack: installed file %q is not a regular file", mf.Path)
		}
		if mf.Path == "treedb/index.db" {
			// RebindDurableRootSnapshotLayoutWithContextV1 updates durable-root
			// metadata inside index.db after extraction, which may preserve or
			// grow its page count, so require non-empty and >= manifest size.
			if stat.Size() <= 0 || stat.Size() < mf.Bytes {
				return Manifest{}, fmt.Errorf("releasepack: installed file %q truncated (got %d, want >= %d)", mf.Path, stat.Size(), mf.Bytes)
			}
		} else if mf.Path == "treedb/format.json" {
			// RebindDurableRootSnapshotLayoutWithContextV1 rewrites store_id in
			// format.json after extraction, which may change its JSON byte length
			// by a few bytes depending on the decimal width of the new uint64.
			if stat.Size() <= 0 || stat.Size() > 1<<20 {
				return Manifest{}, fmt.Errorf("releasepack: installed file %q has invalid size %d", mf.Path, stat.Size())
			}
			raw, readErr := os.ReadFile(fp)
			if readErr != nil || !jsoncodec.Valid(raw) {
				return Manifest{}, fmt.Errorf("releasepack: installed file %q is not valid JSON", mf.Path)
			}
		} else if stat.Size() != mf.Bytes {
			return Manifest{}, fmt.Errorf("releasepack: installed file %q size mismatch (got %d, want %d)", mf.Path, stat.Size(), mf.Bytes)
		}
	}
	if want := strings.ToLower(strings.TrimSpace(expectedArchiveSHA)); want != "" {
		if !strings.EqualFold(m.ArchiveSHA256, want) {
			return Manifest{}, fmt.Errorf("releasepack: cached generation archive_sha256 mismatch: got %s want %s", m.ArchiveSHA256, want)
		}
	}
	return m, nil
}

// PruneTargetSuperseded removes all inactive gen-* directories inside targetDir
// except keepGen and the active generation recorded in .current.json. It acquires
// the same per-target lock used by Fetch so pruning never races with generation
// promotion before .current.json is written.
func PruneTargetSuperseded(targetDir, keepGen string) error {
	targetClean := filepath.Clean(strings.TrimSpace(targetDir))
	if targetClean == "" || targetClean == "." {
		return nil
	}
	unlock, err := acquireTargetLock(context.Background(), targetLockPathFromTargetDir(targetClean))
	if err != nil {
		return err
	}
	defer unlock()

	keepClean := strings.TrimSpace(keepGen)
	activeGen := keepClean
	if ptr, ptrErr := ReadCurrentPointer(targetClean); ptrErr == nil {
		if ptr.GenerationDir != "" {
			activeGen = ptr.GenerationDir
		}
	} else if !errors.Is(ptrErr, os.ErrNotExist) {
		return fmt.Errorf("releasepack: read active pointer before prune in %q: %w", targetClean, ptrErr)
	}
	entries, err := os.ReadDir(targetClean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var firstErr error
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "gen-") {
			continue
		}
		if e.Name() == keepClean || e.Name() == activeGen {
			continue
		}
		genPath := filepath.Join(targetClean, e.Name())
		if isGenerationPinned(genPath) {
			continue
		}
		if err := os.RemoveAll(genPath); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// CacheList enumerates all cached physical release-pack generations under cacheDir.
func CacheList(cacheDir string) ([]CacheEntry, error) {
	root := ResolveCacheDir(cacheDir)
	repoDirs, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []CacheEntry{}, nil
		}
		return nil, fmt.Errorf("releasepack: list cache dir %q: %w", root, err)
	}

	out := make([]CacheEntry, 0)
	for _, repoEnt := range repoDirs {
		if !repoEnt.IsDir() || strings.HasPrefix(repoEnt.Name(), ".") {
			continue
		}
		repoPath := filepath.Join(root, repoEnt.Name())
		tagDirs, err := os.ReadDir(repoPath)
		if err != nil {
			continue
		}
		for _, tagEnt := range tagDirs {
			if !tagEnt.IsDir() || strings.HasPrefix(tagEnt.Name(), ".") {
				continue
			}
			targetDir := filepath.Join(repoPath, tagEnt.Name())
			ptr, hasPtr := CurrentPointer{}, false
			if p, err := ReadCurrentPointer(targetDir); err == nil {
				ptr = p
				hasPtr = true
			}
			genDirs, err := os.ReadDir(targetDir)
			if err != nil {
				continue
			}
			for _, genEnt := range genDirs {
				if !genEnt.IsDir() || !strings.HasPrefix(genEnt.Name(), "gen-") {
					continue
				}
				genPath := filepath.Join(targetDir, genEnt.Name())
				bytesUsed := dirDiskBytes(genPath)
				active := hasPtr && ptr.GenerationDir == genEnt.Name()

				entry := CacheEntry{
					Repo:          strings.Replace(repoEnt.Name(), "__", "/", 1),
					Tag:           unescapeTagBestEffort(tagEnt.Name()),
					TargetDir:     targetDir,
					GenerationDir: genEnt.Name(),
					PackDir:       genPath,
					Bytes:         bytesUsed,
					Active:        active,
				}
				if hasPtr {
					if ptr.Repo != "" {
						entry.Repo = ptr.Repo
					}
					if ptr.Tag != "" {
						entry.Tag = ptr.Tag
					}
					if active {
						entry.ArchiveSHA256 = ptr.ArchiveSHA256
						entry.IndexedSHA = ptr.IndexedSHA
						entry.LastAccessedAt = ptr.LastAccessedAt
					}
				}
				if m, mErr := ReadManifestFile(filepath.Join(genPath, ManifestFileName)); mErr == nil {
					if entry.ArchiveSHA256 == "" {
						entry.ArchiveSHA256 = m.ArchiveSHA256
					}
					if entry.IndexedSHA == "" {
						entry.IndexedSHA = m.IndexedSHA
					}
					if entry.Repo == "" && m.Repo != "" {
						entry.Repo = m.Repo
					}
					if entry.Tag == "" && m.Tag != "" {
						entry.Tag = m.Tag
					}
				}
				if entry.LastAccessedAt == "" {
					if info, sErr := genEnt.Info(); sErr == nil {
						entry.LastAccessedAt = info.ModTime().UTC().Format(time.RFC3339Nano)
					}
				}
				out = append(out, entry)
			}
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		if out[i].Tag != out[j].Tag {
			return out[i].Tag < out[j].Tag
		}
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		return out[i].GenerationDir < out[j].GenerationDir
	})
	return out, nil
}

// CachePrune evicts superseded generations first and then oldest-accessed active
// targets until total cached bytes <= budgetBytes.
func CachePrune(cacheDir string, budgetBytes int64) (CachePruneResult, error) {
	root := ResolveCacheDir(cacheDir)
	if budgetBytes < 0 {
		budgetBytes = 0
	}
	entries, err := CacheList(root)
	if err != nil {
		return CachePruneResult{}, err
	}

	var totalBefore int64
	var inactive []CacheEntry
	var active []CacheEntry
	for _, e := range entries {
		totalBefore += e.Bytes
		if e.Active {
			active = append(active, e)
		} else {
			inactive = append(inactive, e)
		}
	}

	sortByOldestAccess := func(list []CacheEntry) {
		sort.Slice(list, func(i, j int) bool {
			ti := parseAccessTime(list[i].LastAccessedAt)
			tj := parseAccessTime(list[j].LastAccessedAt)
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return list[i].PackDir < list[j].PackDir
		})
	}
	sortByOldestAccess(inactive)
	sortByOldestAccess(active)

	totalCur := totalBefore
	removed := make([]CacheEntry, 0)
	kept := make([]CacheEntry, 0, len(entries))

	// Phase 1: Always evict superseded (inactive) generations first, serialized
	// per target with Fetch so concurrently promoted generations are never deleted.
	for _, e := range inactive {
		unlock, err := acquireTargetLock(context.Background(), targetLockPathFromTargetDir(e.TargetDir))
		if err != nil {
			return CachePruneResult{}, err
		}
		ptr, ptrErr := ReadCurrentPointer(e.TargetDir)
		if ptrErr != nil && !errors.Is(ptrErr, os.ErrNotExist) {
			unlock()
			return CachePruneResult{}, fmt.Errorf("releasepack: read active pointer before prune in %q: %w", e.TargetDir, ptrErr)
		}
		if ptrErr == nil && ptr.GenerationDir == e.GenerationDir {
			unlock()
			kept = append(kept, e)
			continue
		}
		if isGenerationPinned(e.PackDir) {
			unlock()
			kept = append(kept, e)
			continue
		}
		rmErr := os.RemoveAll(e.PackDir)
		if rmErr == nil {
			cleanupEmptyTargetDirs(root, e.TargetDir)
		}
		unlock()
		if rmErr != nil {
			return CachePruneResult{}, fmt.Errorf("releasepack: remove superseded generation %q: %w", e.PackDir, rmErr)
		}
		totalCur -= e.Bytes
		removed = append(removed, e)
	}

	// Phase 2: Evict oldest-accessed active targets until totalCur <= budgetBytes.
	for _, e := range active {
		if totalCur <= budgetBytes {
			kept = append(kept, e)
			continue
		}
		unlock, err := acquireTargetLock(context.Background(), targetLockPathFromTargetDir(e.TargetDir))
		if err != nil {
			return CachePruneResult{}, err
		}
		if isGenerationPinned(e.PackDir) {
			unlock()
			kept = append(kept, e)
			continue
		}
		ptr, ptrErr := ReadCurrentPointer(e.TargetDir)
		// Only remove .current.json when it still points to this exact generation
		// (removing the pointer first avoids any dangling-pointer window).
		if ptrErr == nil && ptr.GenerationDir == e.GenerationDir {
			_ = os.Remove(filepath.Join(e.TargetDir, CurrentPointerFileName))
		}
		rmErr := os.RemoveAll(e.PackDir)
		if rmErr == nil {
			cleanupEmptyTargetDirs(root, e.TargetDir)
		}
		unlock()
		if rmErr != nil {
			return CachePruneResult{}, fmt.Errorf("releasepack: remove active generation %q: %w", e.PackDir, rmErr)
		}
		totalCur -= e.Bytes
		removed = append(removed, e)
	}

	if totalCur < 0 {
		totalCur = 0
	}
	return CachePruneResult{
		CacheDir:       root,
		BudgetBytes:    budgetBytes,
		BytesBefore:    totalBefore,
		BytesAfter:     totalCur,
		BytesReclaimed: totalBefore - totalCur,
		Removed:        removed,
		Kept:           kept,
	}, nil
}

func cleanupEmptyTargetDirs(cacheRoot, targetDir string) {
	// Only remove targetDir (and its parent repoDir) if empty (no remaining gen-* dirs).
	if targetDir == "" || targetDir == cacheRoot {
		return
	}
	if ents, err := os.ReadDir(targetDir); err == nil && len(ents) == 0 {
		_ = os.Remove(targetDir)
		repoDir := filepath.Dir(targetDir)
		if repoDir != cacheRoot {
			if rents, err := os.ReadDir(repoDir); err == nil && len(rents) == 0 {
				_ = os.Remove(repoDir)
			}
		}
	}
}

func parseAccessTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func unescapeTagBestEffort(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}

func dirDiskBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, sErr := d.Info(); sErr == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func safeJoinUnder(baseDir, relSlash string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", errors.New("releasepack: base directory is required")
	}
	if strings.TrimSpace(relSlash) == "" || strings.ContainsRune(relSlash, 0) || strings.Contains(relSlash, "\\") {
		return "", fmt.Errorf("releasepack: unsafe relative path %q", relSlash)
	}
	if strings.HasPrefix(relSlash, "/") {
		return "", fmt.Errorf("releasepack: absolute path %q not allowed", relSlash)
	}
	for _, seg := range strings.Split(relSlash, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("releasepack: path traversal segment in %q", relSlash)
		}
	}
	cleanBase := filepath.Clean(baseDir)
	joined := filepath.Join(cleanBase, filepath.FromSlash(relSlash))
	rel, err := filepath.Rel(cleanBase, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("releasepack: path %q escapes %q", relSlash, cleanBase)
	}
	return joined, nil
}

func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".treedb-atomic-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
