package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/snissn/gomap/TreeDB/collections/embedding"

	"github.com/snissn/treedb-repo-mcp/internal/config"
)

type failoverEndpoint struct {
	url string
	emb embedding.Embedder
}

const (
	defaultFailoverMaxCooldown  = 5 * time.Minute
	defaultFailoverProbeTimeout = 5 * time.Second
)

type failoverState struct {
	mu               sync.Mutex
	cooldownUntil    []time.Time
	consecutiveFails []int
	activeIdx        int
	cooldown         time.Duration
	maxCooldown      time.Duration
	probeTimeout     time.Duration
	now              func() time.Time
	logf             func(string, ...any)
}

func newFailoverState(n int, cooldown time.Duration, now func() time.Time, logf func(string, ...any)) *failoverState {
	if cooldown < 0 {
		cooldown = config.DefaultEmbedFailoverCooldown
	}
	maxCooldown := defaultFailoverMaxCooldown
	if cooldown > maxCooldown {
		maxCooldown = cooldown
	}
	if now == nil {
		now = time.Now
	}
	if logf == nil {
		logf = log.Printf
	}
	return &failoverState{
		cooldownUntil:    make([]time.Time, n),
		consecutiveFails: make([]int, n),
		activeIdx:        0,
		cooldown:         cooldown,
		maxCooldown:      maxCooldown,
		probeTimeout:     defaultFailoverProbeTimeout,
		now:              now,
		logf:             logf,
	}
}

type priorityFailoverEmbedder struct {
	provider  string
	dims      int
	endpoints []failoverEndpoint
	state     *failoverState
}

var (
	_ embedding.Embedder              = (*priorityFailoverEmbedder)(nil)
	_ embedding.ContextWindowReporter = (*priorityFailoverEmbedder)(nil)
	_ io.Closer                       = (*priorityFailoverEmbedder)(nil)
)

func newPriorityFailoverEmbedder(provider string, dims int, endpoints []failoverEndpoint, state *failoverState) *priorityFailoverEmbedder {
	if state == nil {
		state = newFailoverState(len(endpoints), config.DefaultEmbedFailoverCooldown, nil, nil)
	}
	if dims <= 0 && len(endpoints) > 0 && endpoints[0].emb != nil {
		dims = endpoints[0].emb.Dimensions()
	}
	return &priorityFailoverEmbedder{
		provider:  strings.TrimSpace(provider),
		dims:      dims,
		endpoints: endpoints,
		state:     state,
	}
}

func (e *priorityFailoverEmbedder) Name() string {
	if e.provider != "" {
		return e.provider
	}
	return "priority_failover"
}

func (e *priorityFailoverEmbedder) Dimensions() int {
	if e.dims > 0 {
		return e.dims
	}
	if len(e.endpoints) > 0 && e.endpoints[0].emb != nil {
		return e.endpoints[0].emb.Dimensions()
	}
	return 0
}

func (e *priorityFailoverEmbedder) MaxContextTokens() int {
	minTokens := 0
	for _, ep := range e.endpoints {
		rep, ok := ep.emb.(embedding.ContextWindowReporter)
		if !ok {
			continue
		}
		if limit := rep.MaxContextTokens(); limit > 0 && (minTokens == 0 || limit < minTokens) {
			minTokens = limit
		}
	}
	return minTokens
}

func (e *priorityFailoverEmbedder) Close() error {
	var errs []error
	for _, ep := range e.endpoints {
		if c, ok := ep.emb.(io.Closer); ok {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (e *priorityFailoverEmbedder) Embed(ctx context.Context, text []byte) ([]float32, error) {
	vecs, err := e.embedBatch(ctx, [][]byte{text}, true)
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("embed failover: expected 1 vector, got %d", len(vecs))
	}
	return vecs[0], nil
}

func (e *priorityFailoverEmbedder) isInCooldown(idx int) bool {
	e.state.mu.Lock()
	defer e.state.mu.Unlock()
	if idx < 0 || idx >= len(e.state.cooldownUntil) {
		return false
	}
	until := e.state.cooldownUntil[idx]
	if until.IsZero() {
		return false
	}
	return e.state.now().Before(until)
}

func (e *priorityFailoverEmbedder) markHealthy(idx int) {
	e.state.mu.Lock()
	prev := e.state.activeIdx
	if idx >= 0 && idx < len(e.state.cooldownUntil) {
		e.state.cooldownUntil[idx] = time.Time{}
		e.state.consecutiveFails[idx] = 0
	}
	changed := prev != idx
	if changed {
		e.state.activeIdx = idx
	}
	logf := e.state.logf
	e.state.mu.Unlock()

	if changed && logf != nil {
		prevURL := ""
		if prev >= 0 && prev < len(e.endpoints) {
			prevURL = e.endpoints[prev].url
		}
		curURL := ""
		if idx >= 0 && idx < len(e.endpoints) {
			curURL = e.endpoints[idx].url
		}
		if idx < prev {
			logf("treedb-repo-mcp: embed failover promoted back to priority #%d (%s) from #%d (%s)", idx, curURL, prev, prevURL)
		} else {
			logf("treedb-repo-mcp: embed failover switched to priority #%d (%s) from #%d (%s)", idx, curURL, prev, prevURL)
		}
	}
}

func (e *priorityFailoverEmbedder) markFailed(idx int, err error) {
	e.state.mu.Lock()
	var backoff time.Duration
	var fails int
	if idx >= 0 && idx < len(e.state.cooldownUntil) {
		e.state.consecutiveFails[idx]++
		fails = e.state.consecutiveFails[idx]
		if e.state.cooldown > 0 {
			shift := fails - 1
			if shift > 4 {
				shift = 4
			}
			backoff = e.state.cooldown << shift
			maxCD := e.state.maxCooldown
			if maxCD < e.state.cooldown {
				maxCD = e.state.cooldown
			}
			if backoff > maxCD || backoff <= 0 {
				backoff = maxCD
			}
			e.state.cooldownUntil[idx] = e.state.now().Add(backoff)
		} else {
			e.state.cooldownUntil[idx] = time.Time{}
		}
	}
	logf := e.state.logf
	e.state.mu.Unlock()

	if logf != nil && idx >= 0 && idx < len(e.endpoints) {
		logf("treedb-repo-mcp: embed endpoint #%d (%s) failed (%v, consecutive=%d); cooling down for %s", idx, e.endpoints[idx].url, err, fails, backoff)
	}
}

func (e *priorityFailoverEmbedder) probeTimeoutFor(idx int, singleQuery bool) time.Duration {
	e.state.mu.Lock()
	pt := e.state.probeTimeout
	hasPriorFails := idx >= 0 && idx < len(e.state.consecutiveFails) && e.state.consecutiveFails[idx] > 0
	e.state.mu.Unlock()
	if pt <= 0 {
		return 0
	}
	isNonLast := idx < len(e.endpoints)-1
	if hasPriorFails || (singleQuery && isNonLast) {
		return pt
	}
	return 0
}

func (e *priorityFailoverEmbedder) EmbedBatch(ctx context.Context, texts [][]byte) ([][]float32, error) {
	return e.embedBatch(ctx, texts, false)
}

func (e *priorityFailoverEmbedder) embedBatch(ctx context.Context, texts [][]byte, singleQuery bool) ([][]float32, error) {
	if len(e.endpoints) == 0 {
		return nil, errors.New("embed failover: no endpoints configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	tried := make([]bool, len(e.endpoints))
	var failures []string

	tryEndpoint := func(i int) ([][]float32, bool, error) {
		tried[i] = true
		callCtx := ctx
		var cancel context.CancelFunc
		if pt := e.probeTimeoutFor(i, singleQuery); pt > 0 {
			if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > pt {
				callCtx, cancel = context.WithTimeout(ctx, pt)
			}
		}
		vecs, err := e.endpoints[i].emb.EmbedBatch(callCtx, texts)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			e.markHealthy(i)
			return vecs, true, nil
		}
		// Never trip cooldown or fail over on caller cancellation/deadline.
		if ctx.Err() != nil {
			return nil, true, err
		}
		// Never fail over on client/input/oversized errors (preserves bisection).
		if !isEmbedFailoverError(err) {
			return nil, true, err
		}
		e.markFailed(i, err)
		failures = append(failures, fmt.Sprintf("#%d(%s): %v", i, e.endpoints[i].url, err))
		return nil, false, nil
	}

	// Pass 1: try healthy (non-cooldown) endpoints in strict priority order.
	for i := range e.endpoints {
		if e.isInCooldown(i) {
			continue
		}
		if vecs, done, err := tryEndpoint(i); done {
			return vecs, err
		}
	}

	// Pass 2: fallback probe for any endpoints skipped due to cooldown so recovery
	// is immediate if all endpoints were in cooldown or the active fallback also died.
	for i := range e.endpoints {
		if tried[i] {
			continue
		}
		if vecs, done, err := tryEndpoint(i); done {
			return vecs, err
		}
	}

	return nil, fmt.Errorf("embed failover: all %d endpoints failed (%s)", len(e.endpoints), strings.Join(failures, "; "))
}

// isEmbedFailoverError reports whether err is a transient transport or server
// availability error that should trigger failover to the next priority endpoint.
// Oversized-input, client 4xx (except 429), auth, and cancellation errors return
// false so callers fail closed or run Store.EmbedTexts bisection.
func isEmbedFailoverError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	// Check oversized-input errors FIRST: llama-server returns HTTP 500 for inputs
	// exceeding physical batch size or context length, and those must flow to
	// Store.EmbedTexts bisection rather than tripping failover.
	if isOversizedEmbedError(err) {
		return false
	}

	msg := strings.ToLower(err.Error())
	for _, nonFailover := range []string{
		"http 400", "status 400", "400 bad request",
		"http 401", "status 401", "401 unauthorized",
		"http 403", "status 403", "403 forbidden",
		"http 404", "status 404", "404 not found",
		"http 413", "status 413", "413 payload too large", "413 request entity too large",
		"http 422", "status 422", "422 unprocessable",
		"invalid_request_error",
		"invalid input",
		"context length",
	} {
		if strings.Contains(msg, nonFailover) {
			return false
		}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}

	for _, marker := range []string{
		"http 429", "status 429", "429 too many requests", "too many requests",
		"http 500", "status 500", "500 internal server error",
		"http 502", "status 502", "502 bad gateway", "bad gateway",
		"http 503", "status 503", "503 service unavailable", "service unavailable",
		"http 504", "status 504", "504 gateway timeout", "gateway timeout",
		"connection refused",
		"connection reset",
		"broken pipe",
		"no such host",
		"i/o timeout",
		"client.timeout",
		"unexpected eof",
		"server closed idle connection",
		"tls handshake timeout",
		"dial tcp",
		"dial unix",
		"temporarily unavailable",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func buildStoreEmbedders(cfg config.EmbeddingConfig) (embedding.Embedder, embedding.Embedder, error) {
	provider := strings.TrimSpace(cfg.Provider)
	urls := cfg.EffectiveBaseURLs()
	if len(urls) <= 1 || provider == "hashing" || provider == "managed_llama" {
		embCfg := embedding.Config{
			Provider:   cfg.Provider,
			Dimensions: cfg.Dimensions,
			Options:    cfg.OptionsMap(),
		}
		emb, err := embedding.DefaultRegistry().Create(embCfg)
		if err != nil {
			return nil, nil, fmt.Errorf("create embedder %q: %w", cfg.Provider, err)
		}
		qEmb, err := embedding.DefaultRegistry().Create(embCfg)
		if err != nil {
			if c, ok := emb.(io.Closer); ok {
				_ = c.Close()
			}
			return nil, nil, fmt.Errorf("create query embedder %q: %w", cfg.Provider, err)
		}
		return emb, qEmb, nil
	}

	state := newFailoverState(len(urls), cfg.EffectiveFailoverCooldown(), nil, nil)
	ingestEndpoints := make([]failoverEndpoint, 0, len(urls))
	queryEndpoints := make([]failoverEndpoint, 0, len(urls))
	cleanup := func() {
		for _, ep := range ingestEndpoints {
			if c, ok := ep.emb.(io.Closer); ok {
				_ = c.Close()
			}
		}
		for _, ep := range queryEndpoints {
			if c, ok := ep.emb.(io.Closer); ok {
				_ = c.Close()
			}
		}
	}
	for _, u := range urls {
		embCfg := embedding.Config{
			Provider:   cfg.Provider,
			Dimensions: cfg.Dimensions,
			Options:    cfg.OptionsMapForBaseURL(u),
		}
		emb, err := embedding.DefaultRegistry().Create(embCfg)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("create embedder %q (%s): %w", cfg.Provider, u, err)
		}
		ingestEndpoints = append(ingestEndpoints, failoverEndpoint{url: u, emb: emb})

		qEmb, err := embedding.DefaultRegistry().Create(embCfg)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("create query embedder %q (%s): %w", cfg.Provider, u, err)
		}
		queryEndpoints = append(queryEndpoints, failoverEndpoint{url: u, emb: qEmb})
	}
	return newPriorityFailoverEmbedder(provider, cfg.Dimensions, ingestEndpoints, state),
		newPriorityFailoverEmbedder(provider, cfg.Dimensions, queryEndpoints, state),
		nil
}
