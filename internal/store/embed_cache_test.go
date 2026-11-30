package store

import (
	"testing"
)

func TestQueryEmbedCacheLRUAndIsolation(t *testing.T) {
	c := newQueryEmbedCache(2)

	c.Put("fp1", "alpha", []float32{1, 2})
	c.Put("fp1", "beta", []float32{3, 4})

	// Hit promotes "alpha" to MRU and returns a defensive copy.
	got, ok := c.Get("fp1", "alpha")
	if !ok || len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("Get(fp1, alpha) = %v, %v", got, ok)
	}
	got[0] = 999
	got2, ok := c.Get("fp1", "alpha")
	if !ok || got2[0] != 1 {
		t.Fatalf("cache was mutated by caller: got %v", got2)
	}

	// Fingerprint isolation: fp2 must not see fp1 entries.
	if _, ok := c.Get("fp2", "alpha"); ok {
		t.Fatalf("expected fingerprint isolation between fp1 and fp2")
	}

	// Inserting a 3rd entry evicts "beta" (LRU), retaining "alpha".
	c.Put("fp1", "gamma", []float32{5, 6})
	if _, ok := c.Get("fp1", "beta"); ok {
		t.Fatalf("expected beta to be evicted by LRU")
	}
	if _, ok := c.Get("fp1", "alpha"); !ok {
		t.Fatalf("expected alpha to remain in cache")
	}
	if _, ok := c.Get("fp1", "gamma"); !ok {
		t.Fatalf("expected gamma to be in cache")
	}
}
