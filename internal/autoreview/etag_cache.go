package autoreview

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
)

const (
	defaultETagCacheMaxEntries    = 512
	defaultETagCacheMaxEntryBytes = 2 << 20 // 2 MiB per cached response body
)

type etagEntry struct {
	key  string
	etag string
	link string
	body []byte
}

// ETagCache is a bounded, concurrency-safe LRU cache mapping (auth-scope, URL)
// to (ETag, response body) so GitHub REST GET requests can send If-None-Match
// and serve 304 Not Modified responses at zero GitHub REST rate-limit cost.
type ETagCache struct {
	mu            sync.Mutex
	maxEntries    int
	maxEntryBytes int
	entries       map[string]*list.Element
	lru           *list.List
}

// NewETagCache constructs a bounded ETagCache with sensible defaults when
// maxEntries or maxEntryBytes are <= 0.
func NewETagCache(maxEntries, maxEntryBytes int) *ETagCache {
	if maxEntries <= 0 {
		maxEntries = defaultETagCacheMaxEntries
	}
	if maxEntryBytes <= 0 {
		maxEntryBytes = defaultETagCacheMaxEntryBytes
	}
	return &ETagCache{
		maxEntries:    maxEntries,
		maxEntryBytes: maxEntryBytes,
		entries:       make(map[string]*list.Element, 64),
		lru:           list.New(),
	}
}

func etagCacheKey(token, rawURL string) string {
	tok := strings.TrimSpace(token)
	scope := "anon"
	if tok != "" {
		sum := sha256.Sum256([]byte(tok))
		scope = hex.EncodeToString(sum[:8])
	}
	return scope + "|" + rawURL
}

// Get returns the cached ETag and a defensive copy of the cached response body.
func (c *ETagCache) Get(token, rawURL string) (string, []byte, bool) {
	etag, _, body, ok := c.GetWithLink(token, rawURL)
	return etag, body, ok
}

// GetWithLink returns the cached ETag, Link pagination header, and a defensive
// copy of the cached response body for (token, rawURL).
func (c *ETagCache) GetWithLink(token, rawURL string) (string, string, []byte, bool) {
	if c == nil || rawURL == "" {
		return "", "", nil, false
	}
	key := etagCacheKey(token, rawURL)
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return "", "", nil, false
	}
	c.lru.MoveToFront(elem)
	ent := elem.Value.(*etagEntry)
	copied := make([]byte, len(ent.body))
	copy(copied, ent.body)
	return ent.etag, ent.link, copied, true
}

// Put stores (etag, body) for (token, rawURL).
func (c *ETagCache) Put(token, rawURL, etag string, body []byte) {
	c.PutWithLink(token, rawURL, etag, "", body)
}

// PutWithLink stores (etag, link, body) for (token, rawURL) if etag is non-empty
// and body fits within maxEntryBytes, evicting the LRU entry when full.
func (c *ETagCache) PutWithLink(token, rawURL, etag, link string, body []byte) {
	if c == nil || rawURL == "" {
		return
	}
	etag = strings.TrimSpace(etag)
	link = strings.TrimSpace(link)
	if etag == "" || len(body) > c.maxEntryBytes {
		return
	}
	copied := make([]byte, len(body))
	copy(copied, body)
	key := etagCacheKey(token, rawURL)

	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		ent := elem.Value.(*etagEntry)
		ent.etag = etag
		ent.link = link
		ent.body = copied
		c.lru.MoveToFront(elem)
		return
	}
	for c.lru.Len() >= c.maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*etagEntry)
		delete(c.entries, old.key)
		c.lru.Remove(back)
	}
	elem := c.lru.PushFront(&etagEntry{key: key, etag: etag, link: link, body: copied})
	c.entries[key] = elem
}
