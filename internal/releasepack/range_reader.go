package releasepack

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultRangeBlockBytes is the default aligned HTTP Range block size (128 KiB).
	DefaultRangeBlockBytes int64 = 128 << 10
	// DefaultRangeCacheBytes is the default per-pack total in-memory block cache budget (64 MiB).
	DefaultRangeCacheBytes int64 = 64 << 20
	// MinRangeBlockBytes is the minimum allowed HTTP Range block size (4 KiB).
	MinRangeBlockBytes int64 = 4 << 10
	// MaxRangeBlockBytes is the maximum allowed HTTP Range block size (4 MiB).
	MaxRangeBlockBytes int64 = 4 << 20

	defaultRangeRequestTimeout = 30 * time.Second
)

var nextRangeReaderID atomic.Uint64

// HTTPRangeStats captures thread-safe byte and request telemetry for an
// HTTPRangeReaderAt.
type HTTPRangeStats struct {
	Requests          int64 `json:"requests"`
	BytesFetched      int64 `json:"bytes_fetched"`
	CacheHits         int64 `json:"cache_hits"`
	CacheMisses       int64 `json:"cache_misses"`
	RedirectRefreshes int64 `json:"redirect_refreshes"`
}

type rangeCacheKey struct {
	readerID uint64
	blockIdx int64
}

type rangeCacheEntry struct {
	key  rangeCacheKey
	data []byte
}

// SharedRangeBlockCache is a thread-safe, strictly bounded LRU block cache
// shared across all remote segments of a release pack so total cached block
// bytes never exceed maxBytes regardless of segment count.
type SharedRangeBlockCache struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	lru      *list.List
	entries  map[rangeCacheKey]*list.Element
}

// NewSharedRangeBlockCache creates a shared LRU block cache bounded by maxBytes.
func NewSharedRangeBlockCache(maxBytes int64) *SharedRangeBlockCache {
	if maxBytes <= 0 {
		maxBytes = DefaultRangeCacheBytes
	}
	return &SharedRangeBlockCache{
		maxBytes: maxBytes,
		lru:      list.New(),
		entries:  make(map[rangeCacheKey]*list.Element),
	}
}

// Bytes returns the current total cached bytes across all segments.
func (c *SharedRangeBlockCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curBytes
}

func (c *SharedRangeBlockCache) get(key rangeCacheKey) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.lru.MoveToFront(elem)
		return elem.Value.(*rangeCacheEntry).data, true
	}
	return nil, false
}

func (c *SharedRangeBlockCache) put(key rangeCacheKey, data []byte) {
	if c == nil || int64(len(data)) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.lru.MoveToFront(elem)
		return
	}
	for c.curBytes+int64(len(data)) > c.maxBytes && c.lru.Len() > 0 {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*rangeCacheEntry)
		c.lru.Remove(back)
		delete(c.entries, old.key)
		c.curBytes -= int64(len(old.data))
	}
	if c.curBytes+int64(len(data)) > c.maxBytes {
		return
	}
	entry := &rangeCacheEntry{key: key, data: data}
	elem := c.lru.PushFront(entry)
	c.entries[key] = elem
	c.curBytes += int64(len(data))
}

func (c *SharedRangeBlockCache) evictReader(readerID uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, elem := range c.entries {
		if k.readerID == readerID {
			old := elem.Value.(*rangeCacheEntry)
			c.lru.Remove(elem)
			delete(c.entries, k)
			c.curBytes -= int64(len(old.data))
		}
	}
}

// HTTPRangeReaderOptions configures a block-cached HTTP Range io.ReaderAt.
type HTTPRangeReaderOptions struct {
	URL           string
	Size          int64
	BlockSize     int64
	MaxCacheBytes int64
	SharedCache   *SharedRangeBlockCache
	// Token is an optional explicit bearer token; it is ONLY attached to
	// requests matching APIBaseURL's exact origin (never read from env here and
	// never leaked across redirects).
	Token      string
	APIBaseURL string
	HTTPClient *http.Client
	RequestCtx context.Context
}

type rangeBlockFlight struct {
	done chan struct{}
	data []byte
	err  error
}

// HTTPRangeReaderAt serves immutable random-access reads over HTTP using
// aligned Range requests, a bounded LRU block cache, single-flight per-block
// deduplication, and automatic 302 redirect URL caching + expiry refresh (so
// GitHub Releases signed CDN URLs avoid a redirect round-trip per miss while
// transparently re-resolving on 401/403/410).
type HTTPRangeReaderAt struct {
	id          uint64
	sourceURL   string
	size        int64
	blockSize   int64
	token       string
	apiBase     string
	trustedBase *url.URL
	noRedirHTTP *http.Client
	baseCtx     context.Context
	cache       *SharedRangeBlockCache

	mu          sync.Mutex
	closed      bool
	resolvedURL string
	inflight    map[int64]*rangeBlockFlight

	requests          atomic.Int64
	bytesFetched      atomic.Int64
	cacheHits         atomic.Int64
	cacheMisses       atomic.Int64
	redirectRefreshes atomic.Int64
}

// NewHTTPRangeReaderAt constructs a read-only block-cached HTTP Range reader
// for an immutable remote object of known byte length.
func NewHTTPRangeReaderAt(opts HTTPRangeReaderOptions) (*HTTPRangeReaderAt, error) {
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		return nil, errors.New("releasepack: empty URL for HTTP range reader")
	}
	parsedSource, err := url.Parse(rawURL)
	if err != nil || parsedSource.Host == "" || (parsedSource.Scheme != "http" && parsedSource.Scheme != "https") {
		return nil, fmt.Errorf("releasepack: invalid URL %q for HTTP range reader", rawURL)
	}
	if opts.Size < 0 {
		return nil, fmt.Errorf("releasepack: negative size %d for HTTP range reader", opts.Size)
	}
	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = DefaultRangeBlockBytes
	}
	if blockSize < MinRangeBlockBytes {
		blockSize = MinRangeBlockBytes
	}
	if blockSize > MaxRangeBlockBytes {
		blockSize = MaxRangeBlockBytes
	}

	cache := opts.SharedCache
	if cache == nil {
		maxCache := opts.MaxCacheBytes
		if maxCache <= 0 {
			maxCache = DefaultRangeCacheBytes
		}
		cache = NewSharedRangeBlockCache(maxCache)
	}

	apiBase := strings.TrimSpace(opts.APIBaseURL)
	var trustedBase *url.URL
	if apiBase != "" {
		trustedBase, err = validateTrustedAPIBase(apiBase)
		if err != nil {
			return nil, err
		}
	} else {
		// Default redirect trust boundary to the source URL's own origin (no
		// ambient GitHub API origin or environment token fallback).
		origin := parsedSource.Scheme + "://" + parsedSource.Host
		trustedBase, err = validateTrustedAPIBase(origin)
		if err != nil {
			return nil, err
		}
		apiBase = origin
	}

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultRangeRequestTimeout}
	}
	// Clone client with CheckRedirect disabled so we can explicitly validate and
	// cache 302 signed CDN URLs without leaking Authorization headers.
	noRedir := *client
	noRedir.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	baseCtx := opts.RequestCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	return &HTTPRangeReaderAt{
		id:          nextRangeReaderID.Add(1),
		sourceURL:   rawURL,
		size:        opts.Size,
		blockSize:   blockSize,
		token:       strings.TrimSpace(opts.Token),
		apiBase:     apiBase,
		trustedBase: trustedBase,
		noRedirHTTP: &noRedir,
		baseCtx:     baseCtx,
		cache:       cache,
		inflight:    make(map[int64]*rangeBlockFlight),
	}, nil
}

// Size returns the immutable remote object length in bytes.
func (r *HTTPRangeReaderAt) Size() int64 {
	if r == nil {
		return 0
	}
	return r.size
}

// Stats returns a point-in-time snapshot of HTTP Range fetch and cache metrics.
func (r *HTTPRangeReaderAt) Stats() HTTPRangeStats {
	if r == nil {
		return HTTPRangeStats{}
	}
	return HTTPRangeStats{
		Requests:          r.requests.Load(),
		BytesFetched:      r.bytesFetched.Load(),
		CacheHits:         r.cacheHits.Load(),
		CacheMisses:       r.cacheMisses.Load(),
		RedirectRefreshes: r.redirectRefreshes.Load(),
	}
}

// Close releases cached blocks belonging to this reader and marks it closed.
func (r *HTTPRangeReaderAt) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	r.resolvedURL = ""
	r.mu.Unlock()
	r.cache.evictReader(r.id)
	return nil
}

// ReadAt implements io.ReaderAt over aligned HTTP Range blocks.
func (r *HTTPRangeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if r == nil {
		return 0, errors.New("releasepack: nil HTTP range reader")
	}
	if off < 0 {
		return 0, errors.New("releasepack: negative offset in HTTP range ReadAt")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.size {
		return 0, io.EOF
	}

	want := int64(len(p))
	eofAfter := false
	if off+want > r.size {
		want = r.size - off
		eofAfter = true
	}

	var copied int64
	for copied < want {
		curOff := off + copied
		blockIdx := curOff / r.blockSize
		inBlockOff := curOff % r.blockSize

		blk, err := r.getBlock(blockIdx)
		if err != nil {
			return int(copied), err
		}
		if inBlockOff >= int64(len(blk)) {
			return int(copied), io.ErrUnexpectedEOF
		}
		n := copy(p[copied:want], blk[inBlockOff:])
		if n == 0 {
			return int(copied), io.ErrUnexpectedEOF
		}
		copied += int64(n)
	}
	if eofAfter {
		return int(copied), io.EOF
	}
	return int(copied), nil
}

func (r *HTTPRangeReaderAt) getBlock(blockIdx int64) ([]byte, error) {
	key := rangeCacheKey{readerID: r.id, blockIdx: blockIdx}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, errors.New("releasepack: HTTP range reader closed")
	}
	if data, ok := r.cache.get(key); ok {
		r.mu.Unlock()
		r.cacheHits.Add(1)
		return data, nil
	}
	if flight, ok := r.inflight[blockIdx]; ok {
		r.mu.Unlock()
		<-flight.done
		return flight.data, flight.err
	}
	flight := &rangeBlockFlight{done: make(chan struct{})}
	r.inflight[blockIdx] = flight
	r.mu.Unlock()

	r.cacheMisses.Add(1)
	data, err := r.fetchBlock(blockIdx)

	r.mu.Lock()
	delete(r.inflight, blockIdx)
	if err == nil && !r.closed {
		r.cache.put(key, data)
	}
	flight.data = data
	flight.err = err
	close(flight.done)
	r.mu.Unlock()

	return data, err
}

func (r *HTTPRangeReaderAt) fetchBlock(blockIdx int64) ([]byte, error) {
	start := blockIdx * r.blockSize
	end := start + r.blockSize - 1
	if end >= r.size {
		end = r.size - 1
	}
	expectedLen := int(end - start + 1)
	if expectedLen <= 0 {
		return nil, io.EOF
	}

	r.mu.Lock()
	cachedURL := r.resolvedURL
	r.mu.Unlock()

	if cachedURL != "" {
		data, status, err := r.doRangeFetch(cachedURL, start, end, expectedLen, false)
		if err == nil {
			return data, nil
		}
		// Signed CDN URLs (GitHub Releases / presigned S3) expire with 401/403/410;
		// clear the cached redirect URL and re-resolve once from sourceURL.
		if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusGone {
			r.mu.Lock()
			if r.resolvedURL == cachedURL {
				r.resolvedURL = ""
			}
			r.mu.Unlock()
			r.redirectRefreshes.Add(1)
		} else {
			return nil, err
		}
	}

	data, _, err := r.doRangeFetch(r.sourceURL, start, end, expectedLen, true)
	return data, err
}

func (r *HTTPRangeReaderAt) doRangeFetch(targetURL string, start, end int64, expectedLen int, allowRedirect bool) ([]byte, int, error) {
	curURL := targetURL
	for hops := 0; hops < 6; hops++ {
		ctx, cancel := context.WithTimeout(r.baseCtx, defaultRangeRequestTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, curURL, nil)
		if err != nil {
			cancel()
			return nil, 0, fmt.Errorf("releasepack: build range request: %w", err)
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("User-Agent", "treedb-repo-mcp")
		if r.token != "" {
			attachAuth, authErr := shouldAttachBearerToken(curURL, r.apiBase)
			if authErr != nil {
				cancel()
				return nil, 0, authErr
			}
			if attachAuth {
				req.Header.Set("Authorization", "Bearer "+r.token)
			}
		}

		r.requests.Add(1)
		resp, err := r.noRedirHTTP.Do(req)
		if err != nil {
			cancel()
			return nil, 0, fmt.Errorf("releasepack: HTTP range GET %s [%d-%d]: %w", curURL, start, end, err)
		}

		if isRedirectStatus(resp.StatusCode) && allowRedirect {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			cancel()
			if loc == "" {
				return nil, resp.StatusCode, fmt.Errorf("releasepack: HTTP %d redirect without Location header", resp.StatusCode)
			}
			nextURL, err := req.URL.Parse(loc)
			if err != nil {
				return nil, resp.StatusCode, fmt.Errorf("releasepack: parse redirect URL: %w", err)
			}
			if err := validateAssetRedirectURL(nextURL, r.trustedBase); err != nil {
				return nil, resp.StatusCode, err
			}
			curURL = nextURL.String()
			r.mu.Lock()
			if !r.closed {
				r.resolvedURL = curURL
			}
			r.mu.Unlock()
			continue
		}

		switch resp.StatusCode {
		case http.StatusPartialContent:
			buf := make([]byte, expectedLen)
			n, readErr := io.ReadFull(resp.Body, buf)
			_ = resp.Body.Close()
			cancel()
			r.bytesFetched.Add(int64(n))
			if readErr != nil {
				return nil, resp.StatusCode, fmt.Errorf("releasepack: short 206 range body [%d-%d] (got %d, want %d): %w", start, end, n, expectedLen, readErr)
			}
			return buf, resp.StatusCode, nil

		case http.StatusOK:
			// Server ignored Range header (e.g. tiny file or static host without
			// Range support). Only allow this safely when the whole object is small
			// enough to slice within a bounded cap; otherwise fail closed instead of
			// silently downloading a multi-hundred-MB segment!
			if r.size > r.blockSize*4 {
				_ = resp.Body.Close()
				cancel()
				return nil, resp.StatusCode, fmt.Errorf("releasepack: server returned HTTP 200 instead of 206 Partial Content for %d-byte remote segment", r.size)
			}
			full, readErr := io.ReadAll(io.LimitReader(resp.Body, r.size+1))
			_ = resp.Body.Close()
			cancel()
			r.bytesFetched.Add(int64(len(full)))
			if readErr != nil {
				return nil, resp.StatusCode, fmt.Errorf("releasepack: read 200 fallback body: %w", readErr)
			}
			if int64(len(full)) < end+1 {
				return nil, resp.StatusCode, io.ErrUnexpectedEOF
			}
			out := make([]byte, expectedLen)
			copy(out, full[start:end+1])
			return out, resp.StatusCode, nil

		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			cancel()
			return nil, resp.StatusCode, fmt.Errorf("releasepack: HTTP %d for range [%d-%d] on %s", resp.StatusCode, start, end, curURL)
		}
	}
	return nil, 0, errors.New("releasepack: too many redirects during HTTP range request")
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}
