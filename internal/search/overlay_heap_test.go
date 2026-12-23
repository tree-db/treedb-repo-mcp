package search

import (
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"treedb.dev/collections"
)

func TestAnalyzeTermFreqs_SinkParity(t *testing.T) {
	spec := store.TextAnalyzerSpec{Analyzer: collections.TextAnalyzerCode}
	text := "func buildOverlayFile(cfg config.Config) { return cfg.MaxFileBytes + cfg.MaxFileBytes }"
	got := analyzeTermFreqs(spec, text)

	toks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, text)
	if err != nil {
		t.Fatalf("AnalyzeTextWithOptions: %v", err)
	}
	want := make(map[string]int)
	for _, tok := range toks {
		if tok.Term != "" {
			want[tok.Term]++
		}
	}
	if len(got) != len(want) {
		t.Fatalf("len(got)=%d want=%d (got=%v want=%v)", len(got), len(want), got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("term %q: got=%d want=%d", k, got[k], v)
		}
	}
}

func TestCommitOverlayCache_ByteBudgetTTLAndStaleBase(t *testing.T) {
	now := time.Unix(1000, 0)
	c := newCommitOverlayCache(16)
	c.now = func() time.Time { return now }
	c.maxBytes = 2000
	c.ttl = 5 * time.Minute

	makeOverlay := func(bodyLen int) *commitOverlay {
		return &commitOverlay{
			Files: map[string]*overlayFile{
				"a.go": {
					Status: "indexed",
					Chunks: []overlayChunk{{Body: strings.Repeat("x", bodyLen)}},
				},
			},
		}
	}

	k1 := overlayKey{repoDir: "/r", baseSHA: "base1", targetSHA: "t1"}
	k2 := overlayKey{repoDir: "/r", baseSHA: "base1", targetSHA: "t2"}
	c.put(k1, makeOverlay(900))
	c.put(k2, makeOverlay(900))
	if _, ok := c.get(k1); ok {
		t.Fatal("expected k1 evicted when byte budget exceeded even below maxCap")
	}
	if _, ok := c.get(k2); !ok {
		t.Fatal("expected k2 retained")
	}

	// Single entry exceeding maxBytes must not be admitted or evict k2.
	kHuge := overlayKey{repoDir: "/r", baseSHA: "base1", targetSHA: "huge"}
	c.put(kHuge, makeOverlay(5000))
	if _, ok := c.get(kHuge); ok {
		t.Fatal("expected oversized entry rejected from cache")
	}
	if _, ok := c.get(k2); !ok {
		t.Fatal("expected k2 retained after rejecting oversized entry")
	}

	// Advancing baseSHA prunes superseded entries for that repo only.
	kOther := overlayKey{repoDir: "/other", baseSHA: "base1", targetSHA: "t3"}
	c.put(kOther, makeOverlay(100))
	c.pruneStaleBase("/r", "base2", time.Time{})
	if _, ok := c.get(k2); ok {
		t.Fatal("expected k2 pruned when repo baseSHA advanced")
	}
	if _, ok := c.get(kOther); !ok {
		t.Fatal("expected unrelated repo entry retained")
	}

	// TTL expiry evicts idle entries.
	now = now.Add(6 * time.Minute)
	if _, ok := c.get(kOther); ok {
		t.Fatal("expected kOther evicted after TTL")
	}

	// Timer-driven TTL reclamation releases idle entries without another get/put.
	cReal := newCommitOverlayCache(16)
	cReal.ttl = 25 * time.Millisecond
	kIdle := overlayKey{repoDir: "/idle", baseSHA: "b1", targetSHA: "t1"}
	cReal.put(kIdle, makeOverlay(100))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		cReal.mu.Lock()
		n := len(cReal.entries)
		cReal.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cReal.mu.Lock()
	rem := len(cReal.entries)
	cReal.mu.Unlock()
	if rem != 0 {
		t.Fatalf("expected background TTL timer to reclaim idle overlay, still have %d entries", rem)
	}
}

func TestCommitOverlayCache_AccountsOKFMetadataWithoutChunks(t *testing.T) {
	c := newCommitOverlayCache(16)
	c.maxBytes = 2000

	makeMetaOnlyOverlay := func(tagBytes int) *commitOverlay {
		return &commitOverlay{
			Files: map[string]*overlayFile{
				"docs/concept.md": {
					Path:            "docs/concept.md",
					Status:          "indexed",
					OKFParsed:       true,
					OKFBundle:       strings.Repeat("b", 128),
					OKFType:         "concept",
					OKFStatus:       "active",
					OKFTrust:        "high",
					OKFSupersededBy: strings.Repeat("s", 128),
					OKFTags:         []string{strings.Repeat("t", tagBytes), "second-tag"},
				},
			},
		}
	}

	kSmall := overlayKey{repoDir: "/r", baseSHA: "b1", targetSHA: "t1"}
	c.put(kSmall, makeMetaOnlyOverlay(400))
	if _, ok := c.get(kSmall); !ok {
		t.Fatal("expected small metadata-only overlay admitted")
	}

	// Metadata-heavy overlay with zero chunks exceeding maxBytes must be rejected.
	kOversize := overlayKey{repoDir: "/r", baseSHA: "b1", targetSHA: "t2"}
	c.put(kOversize, makeMetaOnlyOverlay(2500))
	if _, ok := c.get(kOversize); ok {
		t.Fatal("expected metadata-heavy chunkless overlay exceeding maxBytes to be rejected")
	}

	// Second metadata-only overlay that pushes total over maxBytes must evict kSmall.
	kEvictor := overlayKey{repoDir: "/r", baseSHA: "b1", targetSHA: "t3"}
	c.put(kEvictor, makeMetaOnlyOverlay(900))
	if _, ok := c.get(kSmall); ok {
		t.Fatal("expected kSmall evicted when OKF metadata bytes exceeded maxBytes")
	}
	if _, ok := c.get(kEvictor); !ok {
		t.Fatal("expected kEvictor retained")
	}
}
