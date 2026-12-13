package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

type fakeFailoverEmbedder struct {
	mu      sync.Mutex
	id      float32
	dims    int
	maxCtx  int
	calls   int
	closed  bool
	err     error
	onEmbed func(ctx context.Context, texts [][]byte) ([][]float32, error)
}

func (f *fakeFailoverEmbedder) Dimensions() int       { return f.dims }
func (f *fakeFailoverEmbedder) MaxContextTokens() int { return f.maxCtx }
func (f *fakeFailoverEmbedder) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeFailoverEmbedder) setErr(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func (f *fakeFailoverEmbedder) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeFailoverEmbedder) EmbedBatch(ctx context.Context, texts [][]byte) ([][]float32, error) {
	f.mu.Lock()
	f.calls++
	err := f.err
	fn := f.onEmbed
	id := f.id
	dims := f.dims
	f.mu.Unlock()

	if fn != nil {
		return fn(ctx, texts)
	}
	if err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, dims)
		v[0] = id
		out[i] = v
	}
	return out, nil
}

func TestPriorityFailover_PrimaryHealthyNeverCallsSecondary(t *testing.T) {
	ep0 := &fakeFailoverEmbedder{id: 1, dims: 4, maxCtx: 4096}
	ep1 := &fakeFailoverEmbedder{id: 2, dims: 4, maxCtx: 2048}

	now := time.Unix(1000, 0)
	state := newFailoverState(2, 30*time.Second, func() time.Time { return now }, func(string, ...any) {})
	emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
		{url: "http://primary/v1", emb: ep0},
		{url: "http://secondary/v1", emb: ep1},
	}, state)

	if emb.Name() != "openai_compat" {
		t.Fatalf("Name() = %q, want openai_compat", emb.Name())
	}
	if emb.Dimensions() != 4 {
		t.Fatalf("Dimensions() = %d, want 4", emb.Dimensions())
	}
	if emb.MaxContextTokens() != 2048 {
		t.Fatalf("MaxContextTokens() = %d, want conservative min 2048", emb.MaxContextTokens())
	}

	for i := 0; i < 5; i++ {
		vec, err := emb.Embed(context.Background(), []byte("hello"))
		if err != nil {
			t.Fatalf("Embed #%d: %v", i, err)
		}
		if vec[0] != 1 {
			t.Fatalf("expected primary vector (1), got %v", vec)
		}
	}
	if ep0.callCount() != 5 || ep1.callCount() != 0 {
		t.Fatalf("calls = (%d, %d), want (5, 0)", ep0.callCount(), ep1.callCount())
	}
	if err := emb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !ep0.closed || !ep1.closed {
		t.Fatalf("expected Close to close all endpoints: ep0=%v ep1=%v", ep0.closed, ep1.closed)
	}
}

func TestPriorityFailover_CooldownAndAutomaticPromotion(t *testing.T) {
	ep0 := &fakeFailoverEmbedder{id: 1, dims: 4}
	ep1 := &fakeFailoverEmbedder{id: 2, dims: 4}

	var mu sync.Mutex
	now := time.Unix(1000, 0)
	var logs []string
	state := newFailoverState(2, 30*time.Second,
		func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		func(format string, args ...any) {
			mu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			mu.Unlock()
		},
	)
	ingestEmb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
		{url: "http://primary/v1", emb: ep0},
		{url: "http://secondary/v1", emb: ep1},
	}, state)
	queryEmb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
		{url: "http://primary/v1", emb: ep0},
		{url: "http://secondary/v1", emb: ep1},
	}, state)

	// Primary fails with HTTP 503 -> immediate failover to secondary.
	ep0.setErr(errors.New("openai_compat: HTTP 503 Service Unavailable"))
	vecs, err := ingestEmb.EmbedBatch(context.Background(), [][]byte{[]byte("a")})
	if err != nil {
		t.Fatalf("EmbedBatch failover: %v", err)
	}
	if vecs[0][0] != 2 {
		t.Fatalf("expected secondary vector (2), got %v", vecs[0])
	}
	if ep0.callCount() != 1 || ep1.callCount() != 1 {
		t.Fatalf("after first failover calls = (%d, %d), want (1, 1)", ep0.callCount(), ep1.callCount())
	}

	// During cooldown, both ingest and query paths skip primary immediately!
	mu.Lock()
	now = now.Add(10 * time.Second)
	mu.Unlock()
	vec, err := queryEmb.Embed(context.Background(), []byte("q"))
	if err != nil {
		t.Fatalf("queryEmb during cooldown: %v", err)
	}
	if vec[0] != 2 {
		t.Fatalf("expected secondary vector (2) during cooldown, got %v", vec)
	}
	if ep0.callCount() != 1 || ep1.callCount() != 2 {
		t.Fatalf("during cooldown calls = (%d, %d), want (1, 2)", ep0.callCount(), ep1.callCount())
	}

	// Primary comes back healthy; after cooldown expires, traffic promotes back to #0.
	ep0.setErr(nil)
	mu.Lock()
	now = now.Add(25 * time.Second) // total 35s > 30s cooldown
	mu.Unlock()

	vecs, err = ingestEmb.EmbedBatch(context.Background(), [][]byte{[]byte("b")})
	if err != nil {
		t.Fatalf("EmbedBatch after cooldown: %v", err)
	}
	if vecs[0][0] != 1 {
		t.Fatalf("expected automatic promotion back to primary (1), got %v", vecs[0])
	}
	if ep0.callCount() != 2 || ep1.callCount() != 2 {
		t.Fatalf("after promotion calls = (%d, %d), want (2, 2)", ep0.callCount(), ep1.callCount())
	}

	mu.Lock()
	logJoined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(logJoined, "switched to priority #1") || !strings.Contains(logJoined, "promoted back to priority #0") {
		t.Fatalf("expected switch + promotion logs, got:\n%s", logJoined)
	}
}

func TestPriorityFailover_NonFailoverErrorsDoNotSwitch(t *testing.T) {
	nonFailoverErrs := []struct {
		name string
		err  error
	}{
		{"http_400", errors.New("openai_compat: HTTP 400 Bad Request")},
		{"http_401", errors.New("openai_compat: HTTP 401 Unauthorized")},
		{"http_403", errors.New("openai_compat: HTTP 403 Forbidden")},
		{"http_404", errors.New("openai_compat: HTTP 404 Not Found")},
		{"http_413", errors.New("openai_compat: HTTP 413 Payload Too Large")},
		{"http_422", errors.New("openai_compat: HTTP 422 Unprocessable Entity")},
		{"llama_500_oversized", errors.New(`openai_compat: HTTP 500 {"error":{"code":500,"message":"input (1200 tokens) is too large to process. increase the physical batch size (current batch size: 512)"}}`)},
		{"context_length", errors.New("openai_compat: maximum context length exceeded")},
	}

	for _, tc := range nonFailoverErrs {
		t.Run(tc.name, func(t *testing.T) {
			ep0 := &fakeFailoverEmbedder{id: 1, dims: 4, err: tc.err}
			ep1 := &fakeFailoverEmbedder{id: 2, dims: 4}
			state := newFailoverState(2, 30*time.Second, nil, func(string, ...any) {})
			emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
				{url: "http://primary/v1", emb: ep0},
				{url: "http://secondary/v1", emb: ep1},
			}, state)

			_, err := emb.EmbedBatch(context.Background(), [][]byte{[]byte("oversized")})
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if ep0.callCount() != 1 || ep1.callCount() != 0 {
				t.Fatalf("%s must NOT fail over: calls = (%d, %d), want (1, 0)", tc.name, ep0.callCount(), ep1.callCount())
			}
			if emb.isInCooldown(0) {
				t.Fatalf("%s must NOT put primary into cooldown", tc.name)
			}
		})
	}
}

func TestPriorityFailover_CallerContextCancelDoesNotTripCooldown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ep0 := &fakeFailoverEmbedder{
		id:   1,
		dims: 4,
		onEmbed: func(c context.Context, _ [][]byte) ([][]float32, error) {
			cancel()
			return nil, c.Err()
		},
	}
	ep1 := &fakeFailoverEmbedder{id: 2, dims: 4}
	state := newFailoverState(2, 30*time.Second, nil, func(string, ...any) {})
	emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
		{url: "http://primary/v1", emb: ep0},
		{url: "http://secondary/v1", emb: ep1},
	}, state)

	_, err := emb.EmbedBatch(ctx, [][]byte{[]byte("hello")})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if ep0.callCount() != 1 || ep1.callCount() != 0 {
		t.Fatalf("canceled call must NOT fail over: calls = (%d, %d)", ep0.callCount(), ep1.callCount())
	}
	if emb.isInCooldown(0) {
		t.Fatalf("canceled call must NOT put primary in cooldown")
	}
}

func TestPriorityFailover_AllEndpointsDownAndEarlyRecovery(t *testing.T) {
	ep0 := &fakeFailoverEmbedder{id: 1, dims: 4, err: fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED)}
	ep1 := &fakeFailoverEmbedder{id: 2, dims: 4, err: errors.New("openai_compat: HTTP 502 Bad Gateway")}

	now := time.Unix(2000, 0)
	state := newFailoverState(2, 30*time.Second, func() time.Time { return now }, func(string, ...any) {})
	emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
		{url: "http://primary/v1", emb: ep0},
		{url: "http://secondary/v1", emb: ep1},
	}, state)

	// Both fail in Pass 1 -> both enter cooldown.
	_, err := emb.EmbedBatch(context.Background(), [][]byte{[]byte("x")})
	if err == nil || !strings.Contains(err.Error(), "all 2 endpoints failed") {
		t.Fatalf("expected all endpoints failed error, got %v", err)
	}
	if ep0.callCount() != 1 || ep1.callCount() != 1 {
		t.Fatalf("calls = (%d, %d), want (1, 1)", ep0.callCount(), ep1.callCount())
	}

	// Still inside cooldown (t+5s), secondary recovers -> Pass 2 probes in priority order (#0 fails, #1 succeeds!).
	now = now.Add(5 * time.Second)
	ep1.setErr(nil)
	vecs, err := emb.EmbedBatch(context.Background(), [][]byte{[]byte("y")})
	if err != nil {
		t.Fatalf("Pass 2 recovery via secondary failed: %v", err)
	}
	if vecs[0][0] != 2 {
		t.Fatalf("expected secondary vector (2), got %v", vecs[0])
	}
	if ep0.callCount() != 2 || ep1.callCount() != 2 {
		t.Fatalf("after Pass 2 secondary recovery calls = (%d, %d), want (2, 2)", ep0.callCount(), ep1.callCount())
	}

	// Now secondary goes down too while primary recovered early -> Pass 2 probes primary and succeeds!
	ep0.setErr(nil)
	ep1.setErr(io.ErrUnexpectedEOF)
	vecs, err = emb.EmbedBatch(context.Background(), [][]byte{[]byte("z")})
	if err != nil {
		t.Fatalf("Pass 2 early recovery via primary failed: %v", err)
	}
	if vecs[0][0] != 1 {
		t.Fatalf("expected primary vector (1), got %v", vecs[0])
	}
}

func TestPriorityFailover_ConcurrentEmbedAndEmbedBatchRace(t *testing.T) {
	var ep0Down atomic.Bool
	ep0 := &fakeFailoverEmbedder{
		id:   1,
		dims: 4,
		onEmbed: func(_ context.Context, texts [][]byte) ([][]float32, error) {
			if ep0Down.Load() {
				return nil, errors.New("openai_compat: HTTP 503 Service Unavailable")
			}
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0, 0, 0}
			}
			return out, nil
		},
	}
	ep1 := &fakeFailoverEmbedder{id: 2, dims: 4}

	state := newFailoverState(2, 2*time.Millisecond, nil, func(string, ...any) {})
	emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
		{url: "http://primary/v1", emb: ep0},
		{url: "http://secondary/v1", emb: ep1},
	}, state)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if i%7 == 0 {
					ep0Down.Store(id%2 == 0)
				}
				if i%2 == 0 {
					vec, err := emb.Embed(context.Background(), []byte("single"))
					if err != nil || len(vec) != 4 {
						t.Errorf("Embed failed: vec=%v err=%v", vec, err)
						return
					}
				} else {
					vecs, err := emb.EmbedBatch(context.Background(), [][]byte{[]byte("a"), []byte("b")})
					if err != nil || len(vecs) != 2 {
						t.Errorf("EmbedBatch failed: vecs=%v err=%v", vecs, err)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestStoreOpen_MultiBaseURLFailoverAndOversizedBisection(t *testing.T) {
	var primaryDown atomic.Bool
	var primaryHits, secondaryHits atomic.Int32

	makeServer := func(id float32, hits *atomic.Int32, down *atomic.Bool, maxBytes int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if down != nil && down.Load() {
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Input []string `json:"input"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if maxBytes > 0 {
				for _, in := range req.Input {
					if len(in) > maxBytes {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = fmt.Fprintf(w, `{"error":{"code":500,"message":"input (%d tokens) is too large to process. increase the physical batch size (current batch size: %d)"}}`,
							len(in), maxBytes)
						return
					}
				}
			}
			type row struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			}
			rows := make([]row, len(req.Input))
			for i := range req.Input {
				rows[i] = row{Index: i, Embedding: []float32{id, 0, 0, 0}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
		}))
	}

	srvPrimary := makeServer(1, &primaryHits, &primaryDown, 500)
	defer srvPrimary.Close()
	srvSecondary := makeServer(2, &secondaryHits, nil, 500)
	defer srvSecondary.Close()

	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:         "openai_compat",
		Dimensions:       4,
		BaseURLs:         []string{srvPrimary.URL + "/v1", srvSecondary.URL + "/v1"},
		FailoverCooldown: "10s",
		Model:            "test-embed",
		MaxContextTokens: 4096,
	}

	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// 1. Oversized input on primary must bisect on primary and NEVER fail over to secondary.
	oversized := []byte(strings.Repeat("a", 800))
	vecs, err := st.EmbedTexts(context.Background(), [][]byte{[]byte("ok"), oversized})
	if err != nil {
		t.Fatalf("EmbedTexts oversized: %v", err)
	}
	if len(vecs) != 2 || vecs[0][0] != 1 || vecs[1][0] != 1 {
		t.Fatalf("expected primary vectors after bisection, got %v", vecs)
	}
	if secondaryHits.Load() != 0 {
		t.Fatalf("oversized input must not hit secondary, got %d secondary hits", secondaryHits.Load())
	}

	// 2. Primary returns 503 -> EmbedTexts fails over to secondary, and shared failoverState
	// routes EmbedQuery directly to secondary without hitting primary again.
	primaryDown.Store(true)
	beforePrimary := primaryHits.Load()
	vecs, err = st.EmbedTexts(context.Background(), [][]byte{[]byte("after-outage")})
	if err != nil {
		t.Fatalf("EmbedTexts failover: %v", err)
	}
	if vecs[0][0] != 2 {
		t.Fatalf("expected secondary vector (2), got %v", vecs[0])
	}
	afterFailoverPrimary := primaryHits.Load()
	if afterFailoverPrimary <= beforePrimary || secondaryHits.Load() != 1 {
		t.Fatalf("unexpected hit counts after failover: primary=%d (before=%d) secondary=%d",
			afterFailoverPrimary, beforePrimary, secondaryHits.Load())
	}

	qVec, err := st.EmbedQuery(context.Background(), "unique-failover-query-"+t.Name())
	if err != nil {
		t.Fatalf("EmbedQuery during primary cooldown: %v", err)
	}
	if qVec[0] != 2 {
		t.Fatalf("expected query vector from secondary (2), got %v", qVec)
	}
	if primaryHits.Load() != afterFailoverPrimary || secondaryHits.Load() != 2 {
		t.Fatalf("query path should have skipped primary during shared cooldown; primary hits=%d (want %d) secondary hits=%d (want 2)",
			primaryHits.Load(), afterFailoverPrimary, secondaryHits.Load())
	}
}

func TestPriorityFailover_ExponentialBackoffAndReset(t *testing.T) {
	ep0 := &fakeFailoverEmbedder{id: 1, dims: 4, err: errors.New("openai_compat: HTTP 503 Service Unavailable")}
	ep1 := &fakeFailoverEmbedder{id: 2, dims: 4}

	var mu sync.Mutex
	now := time.Unix(10000, 0)
	state := newFailoverState(2, 30*time.Second, func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}, func(string, ...any) {})
	emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
		{url: "http://primary/v1", emb: ep0},
		{url: "http://secondary/v1", emb: ep1},
	}, state)

	// Expected backoff sequence: 30s -> 60s -> 120s -> 240s -> 300s (5m cap) -> 300s.
	wantBackoffs := []time.Duration{
		30 * time.Second,
		60 * time.Second,
		120 * time.Second,
		240 * time.Second,
		300 * time.Second,
		300 * time.Second,
	}
	for i, want := range wantBackoffs {
		vecs, err := emb.EmbedBatch(context.Background(), [][]byte{[]byte("x")})
		if err != nil {
			t.Fatalf("fail #%d EmbedBatch: %v", i+1, err)
		}
		if vecs[0][0] != 2 {
			t.Fatalf("fail #%d expected secondary (2), got %v", i+1, vecs[0])
		}
		// 1 second before cooldown expires -> still in cooldown.
		mu.Lock()
		now = now.Add(want - time.Second)
		mu.Unlock()
		if !emb.isInCooldown(0) {
			t.Fatalf("fail #%d: expected primary still in cooldown at +%v (want %v)", i+1, want-time.Second, want)
		}
		// Advance the remaining 1 second -> cooldown expired.
		mu.Lock()
		now = now.Add(time.Second)
		mu.Unlock()
		if emb.isInCooldown(0) {
			t.Fatalf("fail #%d: expected primary cooldown to expire at +%v", i+1, want)
		}
	}

	// Recovery resets consecutiveFails -> next failure starts back at 30s.
	ep0.setErr(nil)
	vecs, err := emb.EmbedBatch(context.Background(), [][]byte{[]byte("recovered")})
	if err != nil || vecs[0][0] != 1 {
		t.Fatalf("recovery EmbedBatch: vecs=%v err=%v", vecs, err)
	}

	ep0.setErr(errors.New("openai_compat: HTTP 503 Service Unavailable"))
	vecs, err = emb.EmbedBatch(context.Background(), [][]byte{[]byte("fail-after-reset")})
	if err != nil || vecs[0][0] != 2 {
		t.Fatalf("post-reset fail EmbedBatch: vecs=%v err=%v", vecs, err)
	}
	mu.Lock()
	now = now.Add(29 * time.Second)
	mu.Unlock()
	if !emb.isInCooldown(0) {
		t.Fatalf("after reset: expected primary still in cooldown at +29s")
	}
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	if emb.isInCooldown(0) {
		t.Fatalf("after reset: expected primary cooldown to expire at +30s")
	}
}

func TestPriorityFailover_ProbeTimeoutFailsOverFast(t *testing.T) {
	t.Run("recovery_probe_on_previously_failed_primary", func(t *testing.T) {
		var hangPrimary atomic.Bool
		ep0 := &fakeFailoverEmbedder{
			id:   1,
			dims: 4,
			onEmbed: func(ctx context.Context, _ [][]byte) ([][]float32, error) {
				if hangPrimary.Load() {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, errors.New("openai_compat: HTTP 503 Service Unavailable")
			},
		}
		ep1 := &fakeFailoverEmbedder{id: 2, dims: 4}

		var mu sync.Mutex
		now := time.Unix(20000, 0)
		state := newFailoverState(2, 30*time.Second, func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}, func(string, ...any) {})
		state.probeTimeout = 50 * time.Millisecond

		emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
			{url: "http://primary/v1", emb: ep0},
			{url: "http://secondary/v1", emb: ep1},
		}, state)

		// First failure puts primary into cooldown with consecutiveFails=1.
		vecs, err := emb.EmbedBatch(context.Background(), [][]byte{[]byte("a")})
		if err != nil || vecs[0][0] != 2 {
			t.Fatalf("initial failover: vecs=%v err=%v", vecs, err)
		}

		// Cooldown expires and primary now hangs indefinitely until ctx.Done().
		hangPrimary.Store(true)
		mu.Lock()
		now = now.Add(31 * time.Second)
		mu.Unlock()

		start := time.Now()
		vecs, err = emb.EmbedBatch(context.Background(), [][]byte{[]byte("b")})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("recovery probe EmbedBatch failed: %v", err)
		}
		if vecs[0][0] != 2 {
			t.Fatalf("expected failover to secondary (2), got %v", vecs[0])
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("recovery probe took %v, want fast failover near probeTimeout (50ms)", elapsed)
		}
		if !emb.isInCooldown(0) {
			t.Fatalf("expected hanging primary to re-enter cooldown")
		}
	})

	t.Run("single_query_embed_non_last_endpoint_bounded", func(t *testing.T) {
		ep0 := &fakeFailoverEmbedder{
			id:   1,
			dims: 4,
			onEmbed: func(ctx context.Context, _ [][]byte) ([][]float32, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		ep1 := &fakeFailoverEmbedder{id: 2, dims: 4}

		state := newFailoverState(2, 30*time.Second, nil, func(string, ...any) {})
		state.probeTimeout = 50 * time.Millisecond
		emb := newPriorityFailoverEmbedder("openai_compat", 4, []failoverEndpoint{
			{url: "http://primary/v1", emb: ep0},
			{url: "http://secondary/v1", emb: ep1},
		}, state)

		start := time.Now()
		vec, err := emb.Embed(context.Background(), []byte("query"))
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("single-query Embed failed: %v", err)
		}
		if vec[0] != 2 {
			t.Fatalf("expected failover to secondary (2), got %v", vec)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("single-query Embed took %v, want fast failover near probeTimeout (50ms)", elapsed)
		}
	})
}
