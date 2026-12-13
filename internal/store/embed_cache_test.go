package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

type spyBatchEmbedder struct {
	mu           sync.Mutex
	calls        [][]string
	err          error
	shortReturn  bool
	dims         int
	vectorForKey func(string) []float32
	onEmbed      func(ctx context.Context, batch []string) ([][]float32, error)
}

func (e *spyBatchEmbedder) Dimensions() int { return e.dims }

func (e *spyBatchEmbedder) EmbedBatch(ctx context.Context, texts [][]byte) ([][]float32, error) {
	batch := make([]string, len(texts))
	for i, b := range texts {
		batch[i] = string(b)
	}
	e.mu.Lock()
	e.calls = append(e.calls, batch)
	onEmbed := e.onEmbed
	err := e.err
	shortReturn := e.shortReturn
	vecFn := e.vectorForKey
	e.mu.Unlock()

	if onEmbed != nil {
		return onEmbed(ctx, batch)
	}
	if err != nil {
		return nil, err
	}
	if shortReturn && len(texts) > 0 {
		return make([][]float32, len(texts)-1), nil
	}
	out := make([][]float32, len(texts))
	for i, s := range batch {
		out[i] = vecFn(s)
	}
	return out, nil
}

func (e *spyBatchEmbedder) snapshotCalls() [][]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]string, len(e.calls))
	for i, c := range e.calls {
		cp := make([]string, len(c))
		copy(cp, c)
		out[i] = cp
	}
	return out
}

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

func TestStoreEmbedQueryBatchCacheSplitDedupAndZeroRPCWarm(t *testing.T) {
	ctx := context.Background()

	// Unconfigured store fails cleanly.
	emptyStore := &Store{}
	if _, err := emptyStore.EmbedQueryBatch(ctx, []string{"alpha"}); err == nil {
		t.Fatalf("expected error on store without queryEmbedder")
	}

	vecMap := map[string][]float32{
		"alpha": {1, 0, 0},
		"beta":  {0, 1, 0},
		"gamma": {0, 0, 1},
		"delta": {0.5, 0.5, 0},
	}
	spy := &spyBatchEmbedder{
		dims: 3,
		vectorForKey: func(k string) []float32 {
			v := vecMap[k]
			cp := make([]float32, len(v))
			copy(cp, v)
			return cp
		},
	}
	st := &Store{
		cfg: config.Config{
			Embedding: config.EmbeddingConfig{
				Provider:   "test_embed_query_batch",
				Model:      t.Name(),
				Dimensions: 3,
			},
		},
		queryEmbedder: spy,
	}

	// Empty batch is a no-op with zero RPCs.
	if vecs, err := st.EmbedQueryBatch(ctx, nil); err != nil || vecs != nil {
		t.Fatalf("EmbedQueryBatch(nil) = %v, %v; want nil, nil", vecs, err)
	}
	if calls := spy.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("expected 0 RPCs on empty batch, got %v", calls)
	}

	// Pre-warm "alpha" via EmbedQuery.
	vAlpha, err := st.EmbedQuery(ctx, "alpha")
	if err != nil {
		t.Fatalf("EmbedQuery(alpha): %v", err)
	}
	if len(vAlpha) != 3 || vAlpha[0] != 1 {
		t.Fatalf("unexpected alpha vec: %v", vAlpha)
	}

	// Mixed hits, misses, and duplicates should produce exactly ONE EmbedBatch RPC
	// containing only the 3 unique misses: beta, gamma, delta.
	batch := []string{"alpha", "beta", "gamma", "beta", "alpha", "delta"}
	vecs, err := st.EmbedQueryBatch(ctx, batch)
	if err != nil {
		t.Fatalf("EmbedQueryBatch: %v", err)
	}
	if len(vecs) != len(batch) {
		t.Fatalf("len(vecs) = %d, want %d", len(vecs), len(batch))
	}
	for i, key := range batch {
		want := vecMap[key]
		if len(vecs[i]) != len(want) {
			t.Fatalf("vecs[%d] (%s) len = %d, want %d", i, key, len(vecs[i]), len(want))
		}
		for d := range want {
			if vecs[i][d] != want[d] {
				t.Fatalf("vecs[%d][%d] (%s) = %v, want %v", i, d, key, vecs[i][d], want[d])
			}
		}
	}

	calls := spy.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 total RPCs (1 pre-warm + 1 batch), got %d: %v", len(calls), calls)
	}
	wantMissBatch := []string{"beta", "gamma", "delta"}
	if len(calls[1]) != len(wantMissBatch) {
		t.Fatalf("batch RPC texts = %v, want %v", calls[1], wantMissBatch)
	}
	for i := range wantMissBatch {
		if calls[1][i] != wantMissBatch[i] {
			t.Fatalf("batch RPC text[%d] = %q, want %q", i, calls[1][i], wantMissBatch[i])
		}
	}

	// Mutating one duplicate slot must not mutate the other duplicate slot or the cache.
	vecs[1][1] = 42
	if vecs[3][1] != 1 {
		t.Fatalf("duplicate batch slots shared backing slice: vecs[3]=%v", vecs[3])
	}

	// Second identical call must make ZERO RPCs and avoid acquiring the query-embedder slot.
	release, err := st.acquireQueryEmbedSlot(ctx)
	if err != nil {
		t.Fatalf("acquireQueryEmbedSlot: %v", err)
	}
	vecs2, err := st.EmbedQueryBatch(ctx, batch)
	release()
	if err != nil {
		t.Fatalf("warm EmbedQueryBatch: %v", err)
	}
	if len(vecs2) != len(batch) || vecs2[1][1] != 1 || vecs2[5][0] != 0.5 {
		t.Fatalf("unexpected warm batch result: %v", vecs2)
	}
	if calls2 := spy.snapshotCalls(); len(calls2) != 2 {
		t.Fatalf("expected zero additional RPCs on warm batch, got %d total calls", len(calls2))
	}

	// Embedder error and vector count mismatch propagate cleanly.
	spy.mu.Lock()
	spy.err = errors.New("embed backend down")
	spy.mu.Unlock()
	if _, err := st.EmbedQueryBatch(ctx, []string{"uncached-err"}); err == nil {
		t.Fatalf("expected error from failing embedder")
	}
	spy.mu.Lock()
	spy.err = nil
	spy.shortReturn = true
	spy.mu.Unlock()
	if _, err := st.EmbedQueryBatch(ctx, []string{"uncached-short"}); err == nil {
		t.Fatalf("expected error from short vector return")
	}
}

func TestStoreEmbedQueryBatchRespectsContextWhileSlotHeld(t *testing.T) {
	entered := make(chan struct{}, 1)
	releaseEmbed := make(chan struct{})

	spy := &spyBatchEmbedder{
		dims: 3,
		onEmbed: func(ctx context.Context, batch []string) ([][]float32, error) {
			if len(batch) == 1 && batch[0] == "slow-inflight" {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-releaseEmbed:
					return [][]float32{{1, 0, 0}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			out := make([][]float32, len(batch))
			for i := range batch {
				out[i] = []float32{0, 1, 0}
			}
			return out, nil
		},
	}
	st := &Store{
		cfg: config.Config{
			Embedding: config.EmbeddingConfig{
				Provider:   "test_embed_slot_ctx",
				Model:      t.Name(),
				Dimensions: 3,
			},
		},
		queryEmbedder: spy,
	}

	// Pre-warm one cached entry to verify warm hits bypass the occupied slot.
	if _, err := st.EmbedQuery(context.Background(), "warm-cached"); err != nil {
		t.Fatalf("pre-warm EmbedQuery: %v", err)
	}

	// Occupy the query-embedder slot with a slow in-flight EmbedQuery.
	slowCtx, slowCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer slowCancel()
	doneSlow := make(chan error, 1)
	go func() {
		_, err := st.EmbedQuery(slowCtx, "slow-inflight")
		doneSlow <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow EmbedQuery to enter embedder")
	}

	// Warm all-hit EmbedQueryBatch succeeds immediately even while slot is held.
	warmVecs, err := st.EmbedQueryBatch(context.Background(), []string{"warm-cached"})
	if err != nil || len(warmVecs) != 1 || warmVecs[0][1] != 1 {
		t.Fatalf("warm EmbedQueryBatch while slot held: vecs=%v err=%v", warmVecs, err)
	}

	// Uncached EmbedQueryBatch with a short deadline must fail promptly with
	// context.DeadlineExceeded instead of blocking behind the slow RPC.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer shortCancel()
	start := time.Now()
	_, err = st.EmbedQueryBatch(shortCtx, []string{"uncached-waiting"})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EmbedQueryBatch err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("EmbedQueryBatch blocked behind slow EmbedQuery for %v", elapsed)
	}

	// Same for uncached EmbedQuery with a short deadline.
	shortCtx2, shortCancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer shortCancel2()
	start2 := time.Now()
	_, err = st.EmbedQuery(shortCtx2, "uncached-waiting-single")
	elapsed2 := time.Since(start2)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EmbedQuery err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed2 > 600*time.Millisecond {
		t.Fatalf("EmbedQuery blocked behind slow EmbedQuery for %v", elapsed2)
	}

	close(releaseEmbed)
	if err := <-doneSlow; err != nil {
		t.Fatalf("slow EmbedQuery failed after release: %v", err)
	}
}

func TestStoreEmbedQueryRejectsEmptyOrMismatchedDimVectorsWithoutPoisoningCache(t *testing.T) {
	ctx := context.Background()
	var mode string
	spy := &spyBatchEmbedder{
		dims: 3,
		onEmbed: func(_ context.Context, batch []string) ([][]float32, error) {
			out := make([][]float32, len(batch))
			for i := range batch {
				switch mode {
				case "empty":
					out[i] = nil
				case "wrong_dim":
					out[i] = []float32{1, 2}
				case "mixed_bad":
					if i == 0 {
						out[i] = []float32{1, 0, 0}
					} else {
						out[i] = []float32{1, 2}
					}
				default:
					out[i] = []float32{1, 0, 0}
				}
			}
			return out, nil
		},
	}
	st := &Store{
		cfg: config.Config{
			Embedding: config.EmbeddingConfig{
				Provider:   "test_embed_validate_dims",
				Model:      t.Name(),
				Dimensions: 3,
			},
		},
		queryEmbedder: spy,
	}
	fp := st.cfg.Embedding.Fingerprint()

	// 1. Empty vector rejected for EmbedQuery and EmbedQueryBatch.
	mode = "empty"
	if _, err := st.EmbedQuery(ctx, "k-empty"); err == nil {
		t.Fatalf("expected error on empty vector from EmbedQuery")
	}
	if _, ok := defaultQueryEmbedCache.Get(fp, "k-empty"); ok {
		t.Fatalf("empty vector poisoned cache for k-empty")
	}
	if _, err := st.EmbedQueryBatch(ctx, []string{"k-empty-batch"}); err == nil {
		t.Fatalf("expected error on empty vector from EmbedQueryBatch")
	}
	if _, ok := defaultQueryEmbedCache.Get(fp, "k-empty-batch"); ok {
		t.Fatalf("empty vector poisoned cache for k-empty-batch")
	}

	// 2. Mismatched dimension rejected for EmbedQuery and EmbedQueryBatch (atomic across batch).
	mode = "wrong_dim"
	if _, err := st.EmbedQuery(ctx, "k-dim"); err == nil {
		t.Fatalf("expected error on mismatched dim from EmbedQuery")
	}
	if _, ok := defaultQueryEmbedCache.Get(fp, "k-dim"); ok {
		t.Fatalf("mismatched dim poisoned cache for k-dim")
	}
	mode = "mixed_bad"
	if _, err := st.EmbedQueryBatch(ctx, []string{"k-good-0", "k-bad-1"}); err == nil {
		t.Fatalf("expected error on mixed batch with bad dim at index 1")
	}
	if _, ok := defaultQueryEmbedCache.Get(fp, "k-good-0"); ok {
		t.Fatalf("failed batch partially populated cache for k-good-0")
	}
	if _, ok := defaultQueryEmbedCache.Get(fp, "k-bad-1"); ok {
		t.Fatalf("failed batch poisoned cache for k-bad-1")
	}

	// 3. Subsequent valid vectors succeed and populate cache.
	mode = "ok"
	v, err := st.EmbedQuery(ctx, "k-dim")
	if err != nil || len(v) != 3 {
		t.Fatalf("expected valid EmbedQuery after recovery, got vec=%v err=%v", v, err)
	}
	vecs, err := st.EmbedQueryBatch(ctx, []string{"k-good-0", "k-bad-1"})
	if err != nil || len(vecs) != 2 || len(vecs[0]) != 3 || len(vecs[1]) != 3 {
		t.Fatalf("expected valid EmbedQueryBatch after recovery, got vecs=%v err=%v", vecs, err)
	}
}
