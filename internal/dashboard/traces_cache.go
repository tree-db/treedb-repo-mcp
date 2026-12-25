package dashboard

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const (
	tracesCacheTTL        = 4 * time.Second
	maxTracesCacheEntries = 64
	maxTracesInFlight     = 16
	tracesFlightTimeout   = 15 * time.Second
)

type batchContextKey struct{}

func withBatchSubRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, batchContextKey{}, true)
}

func isBatchSubRequest(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(batchContextKey{}).(bool)
	return v
}

// sanitizeQueryForLog strips sensitive search query text (q) from raw URL
// query strings before writing error logs.
func sanitizeQueryForLog(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "<unparseable>"
	}
	if vals.Has("q") {
		vals.Set("q", "[redacted]")
	}
	return vals.Encode()
}

func (h *Handler) logHTTPError(r *http.Request, status int, err error) {
	if status < http.StatusInternalServerError || r == nil {
		return
	}
	logf := h.slowLogf
	if logf == nil {
		logf = log.Printf
	}
	batch := isBatchSubRequest(r.Context())
	q := sanitizeQueryForLog(r.URL.RawQuery)
	if q != "" {
		logf("[http-error] method=%s path=%s status=%d batch=%t query=%q err=%v",
			r.Method, r.URL.Path, status, batch, q, err)
		return
	}
	logf("[http-error] method=%s path=%s status=%d batch=%t err=%v",
		r.Method, r.URL.Path, status, batch, err)
}

// tracesCacheKey uniquely identifies a GET /api/traces response including the
// full RLS SecurityContext so cached responses never leak across tenants,
// allowed repos, ACL groups, or payload redaction levels.
type tracesCacheKey struct {
	storePtr *traces.TraceStore

	agentID       string
	sessionID     string
	repo          string
	client        string
	model         string
	toolName      string
	status        string
	window        string
	sinceNs       int64
	untilNs       int64
	query         string
	limit         int
	offset        int
	hideInternal  bool
	afterTraceID  string
	agentSessions string

	hasScope       bool
	rawHasTenant   bool
	rawHasRepos    bool
	rawHasACLs     bool
	tenantID       string
	allowedRepos   string
	aclGroups      string
	redactPayloads bool

	hasPrincipal         bool
	principalAllowBypass bool
	principalTenantID    string
	principalHasACLs     bool
	principalACLGroups   string
}

func encodeScopeList(in []string) string {
	if len(in) == 0 {
		return ""
	}
	norm := make([]string, 0, len(in))
	for _, s := range in {
		if low := strings.ToLower(strings.TrimSpace(s)); low != "" {
			norm = append(norm, low)
		}
	}
	if len(norm) == 0 {
		return ""
	}
	slices.Sort(norm)
	norm = slices.Compact(norm)
	var b strings.Builder
	for _, s := range norm {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte(';')
	}
	return b.String()
}

func makeTracesCacheKey(ctx context.Context, store *traces.TraceStore, req traces.ListTracesQuery, winLabel string) tracesCacheKey {
	sinceNs := req.SinceNs
	if winLabel != "" {
		// Relative window timestamps advance every nanosecond; key on winLabel so
		// repeated dashboard polls hit the short-TTL cache.
		sinceNs = 0
	}
	k := tracesCacheKey{
		storePtr:      store,
		agentID:       req.AgentID,
		agentSessions: strings.Join(req.AgentSessions, "\n"),
		sessionID:     req.SessionID,
		repo:          req.Repo,
		client:        req.Client,
		model:         req.Model,
		toolName:      req.ToolName,
		status:        req.Status,
		window:        winLabel,
		sinceNs:       sinceNs,
		untilNs:       req.UntilNs,
		query:         req.Query,
		limit:         req.Limit,
		offset:        req.Offset,
		hideInternal:  req.HideInternal,
		afterTraceID:  req.AfterTraceID,
	}
	if req.Scope != nil {
		k.hasScope = true
		// Preserve raw presence checks used by titleTraces for title/session-metadata eligibility.
		k.rawHasTenant = req.Scope.TenantID != ""
		k.rawHasRepos = len(req.Scope.AllowedRepos) > 0
		k.rawHasACLs = len(req.Scope.ACLGroups) > 0
		k.tenantID = strings.TrimSpace(req.Scope.TenantID)
		k.allowedRepos = encodeScopeList(req.Scope.AllowedRepos)
		k.aclGroups = encodeScopeList(req.Scope.ACLGroups)
		k.redactPayloads = req.Scope.RedactPayloads
	}
	if p, ok := collections.PrincipalFromContext(ctx); ok {
		k.hasPrincipal = true
		k.principalAllowBypass = p.AllowBypass
		k.principalTenantID = p.TenantID
		k.principalHasACLs = len(p.ACLGroups) > 0
		k.principalACLGroups = encodeScopeList(p.ACLGroups)
	}
	return k
}

type tracesCacheEntry struct {
	payload   []byte
	cachedAt  time.Time
	expiresAt time.Time
}

type tracesFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	payload []byte
	err     error
}

// tracesListCache is a bounded, short-TTL singleflight cache for GET /api/traces.
// Errors are never cached, and shared loads are canceled when the last caller leaves.
type tracesListCache struct {
	mu      sync.Mutex
	entries map[tracesCacheKey]tracesCacheEntry
	flights map[tracesCacheKey]*tracesFlight
	nowFn   func() time.Time // optional test hook
}

func (c *tracesListCache) now() time.Time {
	c.mu.Lock()
	fn := c.nowFn
	c.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now().UTC()
}

func (c *tracesListCache) getOrLoad(ctx context.Context, key tracesCacheKey, fn func(context.Context) ([]byte, error)) ([]byte, bool, error) {
	now := c.now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		if now.Before(e.expiresAt) {
			c.mu.Unlock()
			return e.payload, true, nil
		}
		delete(c.entries, key)
	}
	fl, joined := c.flights[key]
	if !joined {
		// Cap distinct concurrent fills; when saturated, run directly under the caller's ctx.
		if len(c.flights) >= maxTracesInFlight {
			c.mu.Unlock()
			payload, err := fn(ctx)
			return payload, false, err
		}
		if c.flights == nil {
			c.flights = make(map[tracesCacheKey]*tracesFlight)
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tracesFlightTimeout)
		fl = &tracesFlight{
			done:    make(chan struct{}),
			cancel:  cancel,
			waiters: 1,
		}
		c.flights[key] = fl
		c.mu.Unlock()

		go func() {
			defer func() {
				cancel()
				if r := recover(); r != nil {
					fl.err = fmt.Errorf("traces cache load panic: %v", r)
					c.mu.Lock()
					if c.flights[key] == fl {
						delete(c.flights, key)
					}
					c.mu.Unlock()
					close(fl.done)
				}
			}()
			payload, err := fn(loadCtx)
			fl.payload = payload
			fl.err = err
			c.mu.Lock()
			if c.flights[key] == fl {
				delete(c.flights, key)
				if err == nil && len(payload) > 0 && loadCtx.Err() == nil {
					c.putLocked(key, payload, c.nowLocked())
				}
			}
			c.mu.Unlock()
			close(fl.done)
		}()
	} else {
		fl.waiters++
		c.mu.Unlock()
	}

	select {
	case <-fl.done:
		return fl.payload, joined, fl.err
	case <-ctx.Done():
		c.mu.Lock()
		fl.waiters--
		if fl.waiters == 0 && c.flights[key] == fl {
			delete(c.flights, key)
			fl.cancel()
		}
		c.mu.Unlock()
		return nil, false, ctx.Err()
	}
}

func (c *tracesListCache) clear() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func (c *tracesListCache) nowLocked() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now().UTC()
}

func (c *tracesListCache) putLocked(key tracesCacheKey, payload []byte, now time.Time) {
	if c.entries == nil {
		c.entries = make(map[tracesCacheKey]tracesCacheEntry, maxTracesCacheEntries)
	}
	// First prune expired entries.
	for k, v := range c.entries {
		if !now.Before(v.expiresAt) {
			delete(c.entries, k)
		}
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxTracesCacheEntries {
		var oldestKey tracesCacheKey
		var oldestTime time.Time
		first := true
		for k, v := range c.entries {
			if first || v.cachedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.cachedAt
				first = false
			}
		}
		if !first {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = tracesCacheEntry{
		payload:   payload,
		cachedAt:  now,
		expiresAt: now.Add(tracesCacheTTL),
	}
}
