package releasepack

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
	// DefaultRangeDiskCacheBytes is the default persistent local disk block cache budget (256 MiB).
	DefaultRangeDiskCacheBytes int64 = 256 << 20
	// DefaultRangeMaxConcurrency is the default maximum concurrent HTTP Range block fetches per reader.
	DefaultRangeMaxConcurrency = 8
	// MinRangeBlockBytes is the minimum allowed HTTP Range block size (4 KiB).
	MinRangeBlockBytes int64 = 4 << 10
	// MaxRangeBlockBytes is the maximum allowed HTTP Range block size (4 MiB).
	MaxRangeBlockBytes int64 = 4 << 20

	defaultRangeRequestTimeout = 30 * time.Second
	rangeDiskBlocksDirName     = ".range-blocks"
	rangePrefetchBlocks        = 2
)

var nextRangeReaderID atomic.Uint64

// HTTPRangeStats captures thread-safe byte and request telemetry for an
// HTTPRangeReaderAt.
type HTTPRangeStats struct {
	Requests          int64 `json:"requests"`
	BytesFetched      int64 `json:"bytes_fetched"`
	CacheHits         int64 `json:"cache_hits"`
	DiskCacheHits     int64 `json:"disk_cache_hits"`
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

const (
	rangeDiskCacheLockFileName = ".cache.lock"
	diskBlockTrailerBytes      = 4
)

var diskBlockCRC32CTable = crc32.MakeTable(crc32.Castagnoli)

func verifyDiskBlockChecksum(raw []byte, expectedLen int) bool {
	if len(raw) != expectedLen+diskBlockTrailerBytes {
		return false
	}
	want := binary.LittleEndian.Uint32(raw[expectedLen:])
	got := crc32.Checksum(raw[:expectedLen], diskBlockCRC32CTable)
	return got == want
}

// DiskRangeBlockCache is a thread-safe, cross-instance and cross-process
// strictly bounded persistent local disk block cache layered beneath
// SharedRangeBlockCache. Immutable aligned blocks are stored atomically at
// <dir>/<segIDHash>/<blockIdx>.blk with a 4-byte CRC32C trailer and evicted by
// oldest mtime under a shared directory lock whenever total on-disk .blk bytes
// exceed maxBytes.
type DiskRangeBlockCache struct {
	dir      string
	maxBytes int64
}

// NewDiskRangeBlockCache creates a persistent disk block cache under dir
// bounded by maxBytes. Passing an empty dir or maxBytes <= 0 disables the disk
// cache and returns nil. If dir already exists on disk, the configured byte
// budget is enforced immediately under the directory lock so reopening a warm
// cache with a smaller limit evicts excess blocks right away.
func NewDiskRangeBlockCache(dir string, maxBytes int64) *DiskRangeBlockCache {
	dir = strings.TrimSpace(dir)
	if dir == "" || maxBytes <= 0 {
		return nil
	}
	c := &DiskRangeBlockCache{
		dir:      filepath.Clean(dir),
		maxBytes: maxBytes,
	}
	if _, err := os.Stat(c.dir); err == nil {
		if unlock, lockErr := c.lockDir(context.Background()); lockErr == nil {
			c.evictLocked("")
			unlock()
		}
	}
	return c
}

func (c *DiskRangeBlockCache) lockDir(ctx context.Context) (func(), error) {
	return acquireTargetLock(ctx, filepath.Join(c.dir, rangeDiskCacheLockFileName))
}

// Dir returns the root directory of the disk block cache.
func (c *DiskRangeBlockCache) Dir() string {
	if c == nil {
		return ""
	}
	return c.dir
}

// MaxBytes returns the configured byte budget of the disk block cache.
func (c *DiskRangeBlockCache) MaxBytes() int64 {
	if c == nil {
		return 0
	}
	return c.maxBytes
}

// Bytes returns the current total size in bytes of all .blk files on disk.
func (c *DiskRangeBlockCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	if _, err := os.Stat(c.dir); err != nil {
		return 0
	}
	unlock, err := c.lockDir(context.Background())
	if err != nil {
		return c.scanBytesLocked()
	}
	defer unlock()
	return c.scanBytesLocked()
}

func (c *DiskRangeBlockCache) blockPath(segHash string, blockIdx int64) string {
	return filepath.Join(c.dir, segHash, strconv.FormatInt(blockIdx, 10)+".blk")
}

// Get reads a cached aligned block from disk, verifying both its length and
// CRC32C checksum. Corrupted or truncated files are removed and treated as a miss.
func (c *DiskRangeBlockCache) Get(segHash string, blockIdx int64, expectedLen int) ([]byte, bool) {
	return c.GetContext(context.Background(), segHash, blockIdx, expectedLen)
}

// GetContext reads a cached aligned block from disk, verifying both its length
// and CRC32C checksum while observing ctx cancellation if corrupt-block cleanup
// needs to acquire the directory lock.
func (c *DiskRangeBlockCache) GetContext(ctx context.Context, segHash string, blockIdx int64, expectedLen int) ([]byte, bool) {
	if c == nil || segHash == "" || blockIdx < 0 || expectedLen <= 0 {
		return nil, false
	}
	p := c.blockPath(segHash, blockIdx)
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	if !verifyDiskBlockChecksum(raw, expectedLen) {
		if unlock, lockErr := c.lockDir(ctx); lockErr == nil {
			if cur, readErr := os.ReadFile(p); readErr == nil && !verifyDiskBlockChecksum(cur, expectedLen) {
				_ = os.Remove(p)
			}
			unlock()
		}
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return raw[:expectedLen], true
}

// Put atomically persists an aligned block with a CRC32C trailer to disk (temp
// file + rename) and enforces the configured byte budget across all handles and
// processes sharing the cache directory.
func (c *DiskRangeBlockCache) Put(segHash string, blockIdx int64, data []byte) error {
	return c.PutContext(context.Background(), segHash, blockIdx, data)
}

// PutContext atomically persists an aligned block with a CRC32C trailer to disk
// while observing ctx cancellation when acquiring the shared directory lock.
func (c *DiskRangeBlockCache) PutContext(ctx context.Context, segHash string, blockIdx int64, data []byte) error {
	if c == nil || segHash == "" || blockIdx < 0 || len(data) == 0 || int64(len(data)+diskBlockTrailerBytes) > c.maxBytes {
		return nil
	}
	unlock, err := c.lockDir(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	segDir := filepath.Join(c.dir, segHash)
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		return err
	}
	finalPath := c.blockPath(segHash, blockIdx)

	var trailer [diskBlockTrailerBytes]byte
	binary.LittleEndian.PutUint32(trailer[:], crc32.Checksum(data, diskBlockCRC32CTable))

	tmp, err := os.CreateTemp(segDir, ".blk-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(trailer[:]); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	c.evictLocked(finalPath)
	return nil
}

type diskBlockFile struct {
	path    string
	size    int64
	modTime time.Time
}

func (c *DiskRangeBlockCache) scanBytesLocked() int64 {
	var total int64
	_ = filepath.WalkDir(c.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".blk") {
			return nil
		}
		if fi, infoErr := d.Info(); infoErr == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func (c *DiskRangeBlockCache) evictLocked(keepPath string) {
	var files []diskBlockFile
	var total int64
	_ = filepath.WalkDir(c.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".blk") {
			return nil
		}
		fi, infoErr := d.Info()
		if infoErr != nil || !fi.Mode().IsRegular() {
			return nil
		}
		sz := fi.Size()
		total += sz
		files = append(files, diskBlockFile{
			path:    p,
			size:    sz,
			modTime: fi.ModTime(),
		})
		return nil
	})
	if total <= c.maxBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.Before(files[j].modTime)
		}
		return files[i].path < files[j].path
	})
	for _, f := range files {
		if total <= c.maxBytes {
			break
		}
		if f.path == keepPath {
			continue
		}
		if err := os.Remove(f.path); err == nil || errors.Is(err, os.ErrNotExist) {
			total -= f.size
		}
	}
}

func diskCacheSegHash(segKey string, size, blockSize int64) string {
	h := sha256.New()
	_, _ = io.WriteString(h, segKey)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strconv.FormatInt(size, 10))
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, strconv.FormatInt(blockSize, 10))
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// HTTPRangeReaderOptions configures a block-cached HTTP Range io.ReaderAt.
type HTTPRangeReaderOptions struct {
	URL            string
	Size           int64
	BlockSize      int64
	MaxCacheBytes  int64
	SharedCache    *SharedRangeBlockCache
	DiskCache      *DiskRangeBlockCache
	DiskCacheKey   string
	MaxConcurrency int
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
	id             uint64
	sourceURL      string
	size           int64
	blockSize      int64
	maxConcurrency int
	token          string
	apiBase        string
	trustedBase    *url.URL
	noRedirHTTP    *http.Client
	baseCtx        context.Context
	closeCtx       context.Context
	closeCancel    context.CancelFunc
	cache          *SharedRangeBlockCache
	diskCache      *DiskRangeBlockCache
	diskSegHash    string
	fetchSem       chan struct{}
	prefetchWG     sync.WaitGroup

	mu            sync.Mutex
	closed        bool
	resolvedURL   string
	inflight      map[int64]*rangeBlockFlight
	lastMissBlock int64

	requests          atomic.Int64
	bytesFetched      atomic.Int64
	cacheHits         atomic.Int64
	diskCacheHits     atomic.Int64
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
	closeCtx, closeCancel := context.WithCancel(baseCtx)
	maxConc := opts.MaxConcurrency
	if maxConc <= 0 {
		maxConc = DefaultRangeMaxConcurrency
	}
	segKey := strings.TrimSpace(opts.DiskCacheKey)
	if segKey == "" {
		segKey = rawURL
	}
	return &HTTPRangeReaderAt{
		id:             nextRangeReaderID.Add(1),
		sourceURL:      rawURL,
		size:           opts.Size,
		blockSize:      blockSize,
		maxConcurrency: maxConc,
		token:          strings.TrimSpace(opts.Token),
		apiBase:        apiBase,
		trustedBase:    trustedBase,
		noRedirHTTP:    &noRedir,
		baseCtx:        baseCtx,
		closeCtx:       closeCtx,
		closeCancel:    closeCancel,
		cache:          cache,
		diskCache:      opts.DiskCache,
		diskSegHash:    diskCacheSegHash(segKey, opts.Size, blockSize),
		fetchSem:       make(chan struct{}, maxConc),
		inflight:       make(map[int64]*rangeBlockFlight),
		lastMissBlock:  -2,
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
		DiskCacheHits:     r.diskCacheHits.Load(),
		CacheMisses:       r.cacheMisses.Load(),
		RedirectRefreshes: r.redirectRefreshes.Load(),
	}
}

// Close releases cached blocks belonging to this reader, cancels and drains
// background prefetch goroutines, and marks the reader closed.
func (r *HTTPRangeReaderAt) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	r.resolvedURL = ""
	r.mu.Unlock()
	if r.closeCancel != nil {
		r.closeCancel()
	}
	r.prefetchWG.Wait()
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

	firstBlock := off / r.blockSize
	lastBlock := (off + want - 1) / r.blockSize
	if firstBlock == lastBlock {
		blk, err := r.getBlock(firstBlock, true)
		if err != nil {
			return 0, err
		}
		inBlockOff := off % r.blockSize
		if inBlockOff >= int64(len(blk)) {
			return 0, io.ErrUnexpectedEOF
		}
		n := copy(p[:want], blk[inBlockOff:])
		if int64(n) < want {
			return n, io.ErrUnexpectedEOF
		}
		if eofAfter {
			return n, io.EOF
		}
		return n, nil
	}

	numBlocks := int(lastBlock - firstBlock + 1)
	blocks := make([][]byte, numBlocks)
	errs := make([]error, numBlocks)
	var missing []int
	for i := 0; i < numBlocks; i++ {
		blkIdx := firstBlock + int64(i)
		data, closed, ok := r.tryGetCachedRAM(blkIdx)
		if closed {
			return 0, errors.New("releasepack: HTTP range reader closed")
		}
		if ok {
			blocks[i] = data
		} else {
			missing = append(missing, i)
		}
	}

	if len(missing) == 1 {
		blkIdx := firstBlock + int64(missing[0])
		blocks[missing[0]], errs[missing[0]] = r.getBlock(blkIdx, true)
	} else if len(missing) > 1 {
		shouldPrefetch := false
		r.mu.Lock()
		if !r.closed {
			if r.lastMissBlock >= 0 && firstBlock == r.lastMissBlock+1 {
				shouldPrefetch = true
			}
			r.lastMissBlock = lastBlock
		}
		r.mu.Unlock()
		if shouldPrefetch {
			r.schedulePrefetch(lastBlock+1, rangePrefetchBlocks)
		}

		workers := r.maxConcurrency
		if len(missing) < workers {
			workers = len(missing)
		}
		var nextPos atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for {
					pos := int(nextPos.Add(1) - 1)
					if pos >= len(missing) {
						return
					}
					idx := missing[pos]
					blkIdx := firstBlock + int64(idx)
					blocks[idx], errs[idx] = r.getBlock(blkIdx, false)
				}
			}()
		}
		wg.Wait()
	}

	var copied int64
	for i := 0; i < numBlocks && copied < want; i++ {
		if errs[i] != nil {
			return int(copied), errs[i]
		}
		blk := blocks[i]
		inBlockOff := (off + copied) % r.blockSize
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

func (r *HTTPRangeReaderAt) tryGetCachedRAM(blockIdx int64) ([]byte, bool, bool) {
	key := rangeCacheKey{readerID: r.id, blockIdx: blockIdx}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, true, false
	}
	if data, ok := r.cache.get(key); ok {
		r.mu.Unlock()
		r.cacheHits.Add(1)
		return data, false, true
	}
	r.mu.Unlock()
	return nil, false, false
}

func (r *HTTPRangeReaderAt) blockExpectedLen(blockIdx int64) int {
	start := blockIdx * r.blockSize
	if start < 0 || start >= r.size {
		return 0
	}
	end := start + r.blockSize - 1
	if end >= r.size {
		end = r.size - 1
	}
	return int(end - start + 1)
}

func (r *HTTPRangeReaderAt) acquireFetchSlot(ctx context.Context) bool {
	select {
	case r.fetchSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *HTTPRangeReaderAt) releaseFetchSlot() {
	<-r.fetchSem
}

func (r *HTTPRangeReaderAt) schedulePrefetch(startBlock int64, count int) {
	if r == nil || count <= 0 || r.size <= 0 {
		return
	}
	totalBlocks := (r.size + r.blockSize - 1) / r.blockSize
	for i := 0; i < count; i++ {
		target := startBlock + int64(i)
		if target < 0 || target >= totalBlocks {
			break
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return
		}
		key := rangeCacheKey{readerID: r.id, blockIdx: target}
		if _, ok := r.cache.get(key); ok {
			r.mu.Unlock()
			continue
		}
		if _, ok := r.inflight[target]; ok {
			r.mu.Unlock()
			continue
		}
		r.prefetchWG.Add(1)
		r.mu.Unlock()

		go func(blk int64) {
			defer r.prefetchWG.Done()
			_, _ = r.getBlock(blk, false)
		}(target)
	}
}

func (r *HTTPRangeReaderAt) getBlock(blockIdx int64, allowPrefetch bool) ([]byte, error) {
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

	shouldPrefetch := false
	if allowPrefetch {
		if r.lastMissBlock >= 0 && blockIdx == r.lastMissBlock+1 {
			shouldPrefetch = true
		}
		r.lastMissBlock = blockIdx
	}
	r.mu.Unlock()

	if shouldPrefetch {
		r.schedulePrefetch(blockIdx+1, rangePrefetchBlocks)
	}

	var data []byte
	var err error
	diskHit := false
	if r.diskCache != nil {
		if expectedLen := r.blockExpectedLen(blockIdx); expectedLen > 0 {
			if cached, ok := r.diskCache.GetContext(r.closeCtx, r.diskSegHash, blockIdx, expectedLen); ok {
				data = cached
				diskHit = true
				r.diskCacheHits.Add(1)
			}
		}
	}

	if !diskHit {
		r.cacheMisses.Add(1)
		if !r.acquireFetchSlot(r.closeCtx) {
			err = errors.New("releasepack: HTTP range reader closed")
		} else {
			data, err = r.fetchBlock(blockIdx)
			r.releaseFetchSlot()
			if err == nil && r.diskCache != nil {
				_ = r.diskCache.PutContext(r.closeCtx, r.diskSegHash, blockIdx, data)
			}
		}
	}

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
		ctx, cancel := context.WithTimeout(r.closeCtx, defaultRangeRequestTimeout)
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
