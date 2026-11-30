package store

import (
	"container/list"
	"sync"
)

const defaultQueryEmbedCacheCap = 512

type queryEmbedEntry struct {
	key string
	vec []float32
}

// queryEmbedCache is a bounded thread-safe LRU cache of query embeddings keyed
// by (embedding_fingerprint, query_text). Returning cloned slices prevents
// callers from mutating cached vectors.
type queryEmbedCache struct {
	mu      sync.Mutex
	cap     int
	ll      *list.List
	entries map[string]*list.Element
}

var defaultQueryEmbedCache = newQueryEmbedCache(defaultQueryEmbedCacheCap)

func newQueryEmbedCache(capacity int) *queryEmbedCache {
	if capacity <= 0 {
		capacity = defaultQueryEmbedCacheCap
	}
	return &queryEmbedCache{
		cap:     capacity,
		ll:      list.New(),
		entries: make(map[string]*list.Element, capacity),
	}
}

func queryEmbedCacheKey(fingerprint, text string) string {
	return fingerprint + "\x00" + text
}

func (c *queryEmbedCache) Get(fingerprint, text string) ([]float32, bool) {
	if c == nil || fingerprint == "" {
		return nil, false
	}
	key := queryEmbedCacheKey(fingerprint, text)
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(elem)
	src := elem.Value.(*queryEmbedEntry).vec
	out := make([]float32, len(src))
	copy(out, src)
	return out, true
}

func (c *queryEmbedCache) Put(fingerprint, text string, vec []float32) {
	if c == nil || fingerprint == "" || len(vec) == 0 {
		return
	}
	key := queryEmbedCacheKey(fingerprint, text)
	cloned := make([]float32, len(vec))
	copy(cloned, vec)

	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value.(*queryEmbedEntry).vec = cloned
		c.ll.MoveToFront(elem)
		return
	}
	elem := c.ll.PushFront(&queryEmbedEntry{key: key, vec: cloned})
	c.entries[key] = elem
	for c.ll.Len() > c.cap {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		c.ll.Remove(oldest)
		delete(c.entries, oldest.Value.(*queryEmbedEntry).key)
	}
}
