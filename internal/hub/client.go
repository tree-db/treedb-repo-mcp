package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/depresolve"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
)

var (
	// ErrPackageNotFound indicates no matching package exists in the catalog.
	ErrPackageNotFound = errors.New("hub: package not found in catalog")

	// ErrMirrorDisallowed indicates a package matched a community_mirror entry
	// while upstreamOnly mode was requested.
	ErrMirrorDisallowed = errors.New("hub: community_mirror entry disallowed in upstream-only mode")
)

// Client fetches and caches federated hub catalogs over HTTP(S) or local files.
type Client struct {
	HTTPClient *http.Client
	UserAgent  string
}

// FetchResult describes the outcome of fetching a federated hub catalog.
type FetchResult struct {
	Catalog     Catalog
	ETag        string
	NotModified bool
	FromCache   bool
	Source      string
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (c *Client) userAgent() string {
	if c != nil && strings.TrimSpace(c.UserAgent) != "" {
		return strings.TrimSpace(c.UserAgent)
	}
	return "treedb-repo-mcp-hub-client/1"
}

// FetchCatalog fetches and validates a hub catalog from registryURL (HTTP/HTTPS,
// file:// URL, or local filesystem path). For HTTP(S) URLs, when cacheDir is
// non-empty, ETag / If-None-Match conditional requests are used so 304 Not
// Modified responses return the cached catalog without re-downloading.
func (c *Client) FetchCatalog(ctx context.Context, registryURL, cacheDir string) (FetchResult, error) {
	rawURL := strings.TrimSpace(registryURL)
	if rawURL == "" {
		rawURL = DefaultRegistryURL
	}

	if localPath, isLocal, err := parseLocalRegistryPath(rawURL); err != nil {
		return FetchResult{}, err
	} else if isLocal {
		return fetchLocalCatalog(localPath, rawURL)
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return FetchResult{}, fmt.Errorf("hub: invalid registry URL %q: %w", rawURL, err)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return FetchResult{}, fmt.Errorf("hub: unsupported registry URL scheme %q", u.Scheme)
	}

	var cacheJSONPath, cacheETagPath, cachedETag string
	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir != "" {
		sum := sha256.Sum256([]byte(rawURL))
		key := hex.EncodeToString(sum[:16])
		cacheJSONPath = filepath.Join(cacheDir, key+".json")
		cacheETagPath = filepath.Join(cacheDir, key+".etag")
		if etagRaw, err := os.ReadFile(cacheETagPath); err == nil {
			if _, statErr := os.Stat(cacheJSONPath); statErr == nil {
				cachedETag = strings.TrimSpace(string(etagRaw))
			}
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return FetchResult{}, fmt.Errorf("hub: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent())
	if cachedETag != "" {
		req.Header.Set("If-None-Match", cachedETag)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return FetchResult{}, fmt.Errorf("hub: fetch %s: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		if cacheJSONPath == "" {
			return FetchResult{}, fmt.Errorf("hub: received 304 Not Modified for %s without local cache", rawURL)
		}
		raw, err := readLimitedFile(cacheJSONPath, MaxRegistryBytes)
		if err != nil {
			return FetchResult{}, fmt.Errorf("hub: read cached catalog %s: %w", cacheJSONPath, err)
		}
		cat, err := DecodeCatalog(raw)
		if err != nil {
			return FetchResult{}, fmt.Errorf("hub: decode cached catalog %s: %w", cacheJSONPath, err)
		}
		etag := strings.TrimSpace(resp.Header.Get("ETag"))
		if etag == "" {
			etag = cachedETag
		}
		return FetchResult{
			Catalog:     cat,
			ETag:        etag,
			NotModified: true,
			FromCache:   true,
			Source:      rawURL,
		}, nil
	}

	if resp.StatusCode != http.StatusOK {
		return FetchResult{}, fmt.Errorf("hub: fetch %s: HTTP %d", rawURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxRegistryBytes+1))
	if err != nil {
		return FetchResult{}, fmt.Errorf("hub: read response from %s: %w", rawURL, err)
	}
	if int64(len(body)) > MaxRegistryBytes {
		return FetchResult{}, fmt.Errorf("hub: catalog response from %s exceeds max size %d bytes", rawURL, MaxRegistryBytes)
	}

	cat, err := DecodeCatalog(body)
	if err != nil {
		return FetchResult{}, fmt.Errorf("hub: decode catalog from %s: %w", rawURL, err)
	}

	respETag := strings.TrimSpace(resp.Header.Get("ETag"))
	if cacheDir != "" {
		if err := os.MkdirAll(cacheDir, 0o755); err == nil {
			_ = writeFileAtomic(cacheJSONPath, body, 0o644)
			if respETag != "" {
				_ = writeFileAtomic(cacheETagPath, []byte(respETag+"\n"), 0o644)
			}
		}
	}

	return FetchResult{
		Catalog:     cat,
		ETag:        respETag,
		NotModified: false,
		FromCache:   false,
		Source:      rawURL,
	}, nil
}

func parseLocalRegistryPath(raw string) (string, bool, error) {
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return "", false, nil
	}
	if strings.HasPrefix(lower, "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", false, fmt.Errorf("hub: invalid file URL %q: %w", raw, err)
		}
		p := u.Path
		if u.Host != "" && u.Host != "localhost" {
			p = "//" + u.Host + p
		}
		if p == "" {
			return "", false, fmt.Errorf("hub: empty path in file URL %q", raw)
		}
		return filepath.FromSlash(p), true, nil
	}
	return raw, true, nil
}

func fetchLocalCatalog(localPath, source string) (FetchResult, error) {
	raw, err := readLimitedFile(localPath, MaxRegistryBytes)
	if err != nil {
		return FetchResult{}, fmt.Errorf("hub: read local catalog %q: %w", localPath, err)
	}
	cat, err := DecodeCatalog(raw)
	if err != nil {
		return FetchResult{}, fmt.Errorf("hub: decode local catalog %q: %w", localPath, err)
	}
	return FetchResult{
		Catalog:   cat,
		FromCache: true,
		Source:    source,
	}, nil
}

func readLimitedFile(path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > maxBytes {
		return nil, fmt.Errorf("file %s exceeds max size %d bytes", path, maxBytes)
	}
	return os.ReadFile(path)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".hub-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// ResolvePackage resolves an ecosystem package and version against catalog,
// returning the release-hosting GitHub repository, release tag, and provenance.
//
// For community_mirror entries, the tag is mapped to "<owner>--<repo>--<tag>".
// When upstreamOnly is true, community_mirror entries are rejected with
// ErrMirrorDisallowed.
func ResolvePackage(catalog Catalog, ecosystem, name, version string, upstreamOnly bool) (string, string, Provenance, error) {
	normEco, err := depresolve.NormalizeEcosystem(ecosystem)
	if err != nil || normEco == "" {
		return "", "", Provenance{}, fmt.Errorf("hub: invalid ecosystem %q", ecosystem)
	}
	targetName := strings.TrimSpace(name)
	if targetName == "" {
		return "", "", Provenance{}, errors.New("hub: empty package name")
	}

	var matchedEntry *RegistryEntry
	var matchedPkg *PackageMapping
	for i := range catalog.Entries {
		ent := &catalog.Entries[i]
		for j := range ent.Packages {
			pkg := &ent.Packages[j]
			if pkg.Ecosystem != normEco {
				continue
			}
			if packageNameMatches(normEco, pkg.Name, targetName) {
				matchedEntry = ent
				matchedPkg = pkg
				break
			}
		}
		if matchedEntry != nil {
			break
		}
	}
	if matchedEntry == nil || matchedPkg == nil {
		return "", "", Provenance{}, fmt.Errorf("%w: %s:%s", ErrPackageNotFound, normEco, targetName)
	}

	if upstreamOnly && matchedEntry.Provenance.Mode == ProvenanceModeCommunityMirror {
		return "", "", matchedEntry.Provenance, fmt.Errorf("%w: %s:%s (%s)", ErrMirrorDisallowed, normEco, targetName, matchedEntry.Repo)
	}

	tag := renderPackageTag(*matchedEntry, *matchedPkg, version)
	if matchedEntry.Provenance.Mode == ProvenanceModeCommunityMirror {
		owner, repo, ok := strings.Cut(matchedEntry.Repo, "/")
		if !ok {
			return "", "", matchedEntry.Provenance, fmt.Errorf("hub: invalid entry repo %q", matchedEntry.Repo)
		}
		tag = owner + "--" + repo + "--" + tag
	}

	if err := depresolve.ValidateTag(tag); err != nil {
		return "", "", matchedEntry.Provenance, fmt.Errorf("hub: resolved invalid tag %q: %w", tag, err)
	}

	return matchedEntry.Provenance.SourceRepo, tag, matchedEntry.Provenance, nil
}

func packageNameMatches(ecosystem, entryName, queryName string) bool {
	if entryName == queryName {
		return true
	}
	if ecosystem == depresolve.EcosystemPyPI {
		return normalizePyPIName(entryName) == normalizePyPIName(queryName)
	}
	return strings.EqualFold(entryName, queryName)
}

func normalizePyPIName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	b.Grow(len(s))
	prevSep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' || c == '_' || c == '.' {
			if !prevSep {
				b.WriteByte('-')
				prevSep = true
			}
			continue
		}
		b.WriteByte(c)
		prevSep = false
	}
	return b.String()
}

func renderPackageTag(entry RegistryEntry, pkg PackageMapping, version string) string {
	v := strings.TrimSpace(version)
	if v == "" {
		if strings.TrimSpace(entry.PackTag) != "" {
			return strings.TrimSpace(entry.PackTag)
		}
		return releasepack.DefaultReleaseTag
	}
	tmpl := strings.TrimSpace(pkg.TagTemplate)
	if tmpl == "" {
		tmpl = "v{version}"
	}
	if strings.Contains(tmpl, "{version}") {
		// Avoid producing "vv1.2.3" when template is "v{version}" and version is "v1.2.3".
		cleanV := v
		if strings.HasPrefix(tmpl, "v{version}") || strings.HasPrefix(tmpl, "V{version}") {
			cleanV = strings.TrimPrefix(strings.TrimPrefix(cleanV, "v"), "V")
		}
		return strings.ReplaceAll(tmpl, "{version}", cleanV)
	}
	return tmpl
}
