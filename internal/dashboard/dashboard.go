package dashboard

import (
	"context"
	_ "embed"
	"encoding/csv"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/compress/gzip"

	"github.com/tree-db/treedb-repo-mcp/internal/alerts"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

//go:embed assets/favicon.svg
var dashboardFaviconSVG []byte

//go:embed assets/treedb-logo-light.svg
var dashboardLogoLightSVG []byte

//go:embed assets/treedb-logo-dark.svg
var dashboardLogoDarkSVG []byte

//go:embed fonts/SourceSansPro-Regular.otf
var fontSourceSansProRegular []byte

//go:embed fonts/SourceSansPro-Semibold.otf
var fontSourceSansProSemibold []byte

//go:embed fonts/SourceSansPro-Bold.otf
var fontSourceSansProBold []byte

const (
	defaultStorageHygieneCacheTTL           = 45 * time.Second
	defaultStorageHygieneScanTimeout        = 15 * time.Second
	defaultStorageHygieneRetryBackoff       = 15 * time.Second
	defaultStorageHygieneMinForceRefreshAge = telemetry.DefaultStorageHygieneMinForceRefreshAge
)

type hygieneScanTask struct {
	target     string
	databaseID string
	run        func(context.Context) telemetry.DBStorageHygiene
}

type storageHygieneCacheEntry struct {
	report     *telemetry.StorageHygieneReport
	gen        uint64
	computedAt time.Time
	expiresAt  time.Time
}

// Handler serves the embedded Owner Activity Dashboard (/dashboard) and JSON
// control/telemetry/coordination APIs (/api/dashboard, /api/turns, /api/events,
// /api/repos*, /api/memories*, /api/leases*, /api/messages*, /api/activity,
// /api/schema-health).
type Handler struct {
	md              *daemon.MultiDaemon
	standaloneMem   *memory.Service
	standaloneCoord *coord.Service
	traceStore      *traces.TraceStore
	traceScopeFn    func(*http.Request) *traces.SecurityContext

	hygieneRunner             telemetry.CoalescedHygieneRunner
	hygieneCache              atomic.Pointer[storageHygieneCacheEntry]
	hygieneGen                atomic.Uint64
	hygieneTTL                time.Duration
	hygieneScanTimeout        time.Duration
	hygieneRetryBackoff       time.Duration
	hygieneMinForceRefreshAge time.Duration
	hygieneRefreshCount       atomic.Int64 // observability & unit test counter
	hygieneAsyncRefreshing    atomic.Bool
	hygieneTasksHook          func([]hygieneScanTask) []hygieneScanTask

	slowHTTPThreshold    time.Duration
	slowHTTPThresholdSet bool
	beforeSSESubscribeFn func(cursor string)
	slowLogf             func(string, ...any)

	overviewCache overviewSWRStore
	tracesCache   tracesListCache
	webAppMux     atomic.Pointer[http.ServeMux]
	dashboardFS   fs.FS // nil defaults to embedded appFiles; overridden in tests

	alerts *alerts.Manager // nil without an [alerts] section
}

const defaultSlowHTTPThreshold = 500 * time.Millisecond

var (
	slowHTTPThresholdOnce sync.Once
	slowHTTPThresholdEnv  time.Duration
)

func defaultSlowHTTPThresholdFromEnv() time.Duration {
	slowHTTPThresholdOnce.Do(func() {
		slowHTTPThresholdEnv = parseSlowHTTPThresholdEnv("TREEDB_SLOW_HTTP_MS", defaultSlowHTTPThreshold)
	})
	return slowHTTPThresholdEnv
}

func parseSlowHTTPThresholdEnv(envKey string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(envKey))
	if raw == "" {
		return fallback
	}
	ms, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

func (h *Handler) effectiveSlowHTTPThreshold() time.Duration {
	if h == nil {
		return 0
	}
	if h.slowHTTPThresholdSet {
		return h.slowHTTPThreshold
	}
	return defaultSlowHTTPThresholdFromEnv()
}

func isSlowHTTPSkippedPath(path string) bool {
	switch path {
	case "/api/messages/stream", "/api/messages/wait", "/api/agents/stream":
		return true
	default:
		return strings.HasSuffix(path, "/stream")
	}
}

func (h *Handler) logSlowHTTP(method, path string, status int, elapsed time.Duration, batch bool) {
	thresh := h.effectiveSlowHTTPThreshold()
	if thresh <= 0 || elapsed < thresh {
		return
	}
	logf := h.slowLogf
	if logf == nil {
		logf = log.Printf
	}
	logf("[slow-http] method=%s path=%s status=%d elapsed_ms=%.1f batch=%t",
		method, path, status, float64(elapsed.Microseconds())/1000.0, batch)
}

type slowHTTPStatusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *slowHTTPStatusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *slowHTTPStatusWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *slowHTTPStatusWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *slowHTTPStatusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// New creates a dashboard HTTP handler backed by a multi-repo daemon.
func New(md *daemon.MultiDaemon) *Handler {
	return &Handler{
		md:                        md,
		hygieneTTL:                defaultStorageHygieneCacheTTL,
		hygieneScanTimeout:        defaultStorageHygieneScanTimeout,
		hygieneRetryBackoff:       defaultStorageHygieneRetryBackoff,
		hygieneMinForceRefreshAge: defaultStorageHygieneMinForceRefreshAge,
	}
}

// NewStandalone creates a dashboard HTTP handler backed by a standalone
// memory-serve instance (memory + coordination without mounted repos).
func NewStandalone(memSvc *memory.Service, coordSvc *coord.Service) *Handler {
	return &Handler{
		standaloneMem:             memSvc,
		standaloneCoord:           coordSvc,
		hygieneTTL:                defaultStorageHygieneCacheTTL,
		hygieneScanTimeout:        defaultStorageHygieneScanTimeout,
		hygieneRetryBackoff:       defaultStorageHygieneRetryBackoff,
		hygieneMinForceRefreshAge: defaultStorageHygieneMinForceRefreshAge,
	}
}

// SetTraceStore attaches an explicit TraceStore to the dashboard handler.
func (h *Handler) SetTraceStore(ts *traces.TraceStore) {
	if h == nil {
		return
	}
	h.traceStore = ts
}

// SetTraceScopeResolver configures an optional Stage 0 RLS SecurityContext
// resolver for /api/traces* HTTP requests. When nil, queries run unscoped.
func (h *Handler) SetTraceScopeResolver(fn func(*http.Request) *traces.SecurityContext) {
	if h == nil {
		return
	}
	h.traceScopeFn = fn
}

func (h *Handler) traceStoreRef() *traces.TraceStore {
	if h == nil {
		return nil
	}
	if h.traceStore != nil {
		return h.traceStore
	}
	if h.md != nil {
		if provider, ok := any(h.md).(interface{ TraceStore() *traces.TraceStore }); ok {
			return provider.TraceStore()
		}
	}
	return nil
}

func (h *Handler) traceScopeForRequest(r *http.Request) *traces.SecurityContext {
	if h == nil || h.traceScopeFn == nil {
		return nil
	}
	return h.traceScopeFn(r)
}

func (h *Handler) currentStorageHygieneGen() uint64 {
	if h == nil {
		return 0
	}
	gen := h.hygieneGen.Load()
	if h.md != nil {
		gen += h.md.StatusCacheGeneration()
	}
	return gen
}

func (h *Handler) invalidateStorageHygieneCache() {
	newGen := h.hygieneGen.Add(1)
	if h.md != nil {
		newGen += h.md.StatusCacheGeneration()
	}
	h.hygieneRunner.InvalidateBefore(newGen, func() {
		for {
			cur := h.hygieneCache.Load()
			if cur == nil || cur.gen >= newGen {
				return
			}
			if h.hygieneCache.CompareAndSwap(cur, nil) {
				return
			}
		}
	})
}

func (h *Handler) attachWatchdogTelemetry(rep *telemetry.StorageHygieneReport) {
	if rep == nil {
		return
	}
	if h != nil && h.md != nil {
		h.md.EnrichStorageHygieneReport(rep)
		return
	}
	telemetry.ApplyProcessResourceHealth(rep, telemetry.CurrentProcessResourceLimits(), rep.GeneratedAt)
}

// cachedStorageHygieneStaleWhileRevalidate returns the latest cached storage
// hygiene report immediately (never blocking /api/dashboard on slow DB scans
// while repos are actively indexing) and triggers at most one background
// refresh goroutine whenever the cache is cold or expired.
func (h *Handler) cachedStorageHygieneStaleWhileRevalidate() *telemetry.StorageHygieneReport {
	curGen := h.currentStorageHygieneGen()
	entry := h.hygieneCache.Load()
	if entry != nil && entry.gen == curGen && time.Now().Before(entry.expiresAt) {
		return entry.report
	}
	if h.hygieneAsyncRefreshing.CompareAndSwap(false, true) {
		go func() {
			defer h.hygieneAsyncRefreshing.Store(false)
			for attempt := 0; attempt < 2; attempt++ {
				startGen := h.currentStorageHygieneGen()
				_ = h.cachedStorageHygiene(context.Background(), false)
				if h.currentStorageHygieneGen() == startGen {
					return
				}
			}
		}()
	}
	if entry != nil && entry.report != nil {
		return entry.report
	}
	empty := telemetry.AggregateStorageHygiene()
	h.attachWatchdogTelemetry(empty)
	return empty
}

func (h *Handler) cachedStorageHygiene(ctx context.Context, forceRefresh bool) *telemetry.StorageHygieneReport {
	ttl := h.hygieneTTL
	if ttl <= 0 {
		ttl = defaultStorageHygieneCacheTTL
	}
	scanTimeout := h.hygieneScanTimeout
	if scanTimeout <= 0 {
		scanTimeout = defaultStorageHygieneScanTimeout
	}
	retryBackoff := h.hygieneRetryBackoff
	if retryBackoff <= 0 {
		retryBackoff = defaultStorageHygieneRetryBackoff
	}

	curGen := h.currentStorageHygieneGen()
	if !forceRefresh {
		if entry := h.hygieneCache.Load(); entry != nil && entry.report != nil && entry.gen == curGen && time.Now().Before(entry.expiresAt) {
			return entry.report
		}
	}

	minForceAge := h.hygieneMinForceRefreshAge
	if minForceAge <= 0 {
		minForceAge = -1
	}

	rep, err := h.hygieneRunner.Do(ctx, telemetry.CoalescedHygieneRequest{
		ForceRefresh:       forceRefresh,
		Generation:         curGen,
		CurrentGeneration:  h.currentStorageHygieneGen,
		ScanTimeout:        scanTimeout,
		MinForceRefreshAge: minForceAge,
		OnStore: func(report *telemetry.StorageHygieneReport, gen uint64, computedAt, expiresAt time.Time) {
			next := &storageHygieneCacheEntry{
				report:     report,
				gen:        gen,
				computedAt: computedAt,
				expiresAt:  expiresAt,
			}
			for {
				cur := h.hygieneCache.Load()
				if cur != nil && cur.gen > gen {
					return
				}
				if h.hygieneCache.CompareAndSwap(cur, next) {
					return
				}
			}
		},
	}, func(scanCtx context.Context) telemetry.CoalescedHygieneResult {
		return h.collectFleetStorageHygiene(scanCtx, scanTimeout, ttl, retryBackoff)
	})
	if err == nil && rep != nil {
		return rep
	}
	if rep != nil {
		return rep
	}
	if prev := h.hygieneCache.Load(); prev != nil && prev.report != nil {
		return prev.report
	}
	empty := telemetry.AggregateStorageHygiene()
	h.attachWatchdogTelemetry(empty)
	return empty
}

func (h *Handler) collectFleetStorageHygiene(
	scanCtx context.Context,
	scanTimeout, ttl, retryBackoff time.Duration,
) telemetry.CoalescedHygieneResult {
	prev := h.hygieneCache.Load()
	h.hygieneRefreshCount.Add(1)

	var tasks []hygieneScanTask
	if h.md != nil {
		if cs := h.md.ControlStore(); cs != nil {
			c := cs
			tasks = append(tasks, hygieneScanTask{
				target:     "control-db",
				databaseID: "aux:control-db",
				run: func(tctx context.Context) telemetry.DBStorageHygiene {
					db := c.InspectStorageHygiene(tctx)
					db.DatabaseID = "aux:control-db"
					return db
				},
			})
		}
		if ts := h.md.TraceStore(); ts != nil {
			t := ts
			tasks = append(tasks, hygieneScanTask{
				target:     "traces-db",
				databaseID: "aux:traces-db",
				run: func(tctx context.Context) telemetry.DBStorageHygiene {
					db := telemetry.InspectStorageHygieneSnapshot(tctx, "traces-db", t.InspectStorageHygiene(tctx))
					db.DatabaseID = "aux:traces-db"
					return db
				},
			})
		}
		if gs := h.md.GlobalStore(); gs != nil {
			g := gs
			tasks = append(tasks, hygieneScanTask{
				target:     "global-memory",
				databaseID: "aux:global-memory",
				run: func(tctx context.Context) telemetry.DBStorageHygiene {
					db := telemetry.InspectStoreStorageHygiene(tctx, "global-memory", g)
					db.DatabaseID = "aux:global-memory"
					return db
				},
			})
		}
		for _, mr := range h.md.Repos() {
			if mr == nil {
				continue
			}
			repoName := mr.Name
			repoID := "repo:" + repoName
			if st := mr.ActiveStore(); st != nil {
				s := st
				tasks = append(tasks, hygieneScanTask{
					target:     repoName,
					databaseID: repoID,
					run: func(tctx context.Context) telemetry.DBStorageHygiene {
						db := telemetry.InspectStoreStorageHygiene(tctx, repoName, s)
						db.DatabaseID = repoID
						return db
					},
				})
			} else {
				cfg := mr.ActiveConfig()
				if strings.TrimSpace(cfg.DataDir) != "" {
					dataDir := cfg.DataDir
					dbDir := cfg.DBDir()
					tasks = append(tasks, hygieneScanTask{
						target:     repoName,
						databaseID: repoID,
						run: func(tctx context.Context) telemetry.DBStorageHygiene {
							db := telemetry.InspectDirStorageHygieneContext(tctx, repoName, dataDir, dbDir)
							db.DatabaseID = repoID
							return db
						},
					})
				}
			}
		}
	}
	if h.hygieneTasksHook != nil {
		tasks = h.hygieneTasksHook(tasks)
	}

	var resultsMu sync.Mutex
	var perDBTimedOut atomic.Bool
	dbs := make([]telemetry.DBStorageHygiene, len(tasks))
	completed := make([]bool, len(tasks))
	if len(tasks) > 0 {
		// Isolate per-DB scan deadlines when the fleet budget is >= 2s so one
		// slow/syncing repository cannot starve the rest of the fleet into an
		// empty 0-byte report, while preserving tight timeout unit tests.
		perDBTimeout := scanTimeout
		if scanTimeout >= 2*time.Second {
			half := scanTimeout / 2
			if half < 8*time.Second {
				half = 8 * time.Second
			}
			if half < perDBTimeout {
				perDBTimeout = half
			}
		}
		workers := 4
		if len(tasks) < workers {
			workers = len(tasks)
		}
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(tasks) || scanCtx.Err() != nil {
						return
					}
					dbCtx, dbCancel := context.WithTimeout(scanCtx, perDBTimeout)
					res := tasks[idx].run(dbCtx)
					if errors.Is(dbCtx.Err(), context.DeadlineExceeded) {
						perDBTimedOut.Store(true)
					}
					dbCancel()
					resultsMu.Lock()
					dbs[idx] = res
					completed[idx] = true
					resultsMu.Unlock()
				}
			}()
		}
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-scanCtx.Done():
		}
	}

	resultsMu.Lock()
	completedCount := 0
	for _, ok := range completed {
		if ok {
			completedCount++
		}
	}
	snapshotDBs := append([]telemetry.DBStorageHygiene(nil), dbs...)
	snapshotCompleted := append([]bool(nil), completed...)
	resultsMu.Unlock()

	if scanCtx.Err() != nil {
		// If at least one DB finished before scanTimeout, preserve those live
		// results and fill any timed-out DB from the previous snapshot (or a
		// timed-out placeholder) so one blocked/syncing repo never blanks the
		// entire fleet report to 0 MB.
		if completedCount > 0 {
			prevByKey := make(map[string]telemetry.DBStorageHygiene)
			prevByTarget := make(map[string]telemetry.DBStorageHygiene)
			if prev != nil && prev.report != nil {
				for _, db := range prev.report.Databases {
					if key := telemetry.StorageHygieneStreakKey(db); key != "" {
						prevByKey[key] = db
					}
					if db.Target != "" {
						prevByTarget[db.Target] = db
					}
				}
			}
			merged := make([]telemetry.DBStorageHygiene, 0, len(tasks))
			for i, task := range tasks {
				if snapshotCompleted[i] && len(snapshotDBs[i].Errors) == 0 && snapshotDBs[i].Target != "" {
					merged = append(merged, snapshotDBs[i])
					continue
				}
				if task.databaseID != "" {
					if old, ok := prevByKey[task.databaseID]; ok {
						merged = append(merged, old)
						continue
					}
				} else if old, ok := prevByTarget[task.target]; ok {
					merged = append(merged, old)
					continue
				}
				if snapshotCompleted[i] && snapshotDBs[i].Target != "" {
					merged = append(merged, snapshotDBs[i])
					continue
				}
				merged = append(merged, telemetry.DBStorageHygiene{
					Target:     task.target,
					DatabaseID: task.databaseID,
					Errors:     []string{scanCtx.Err().Error()},
				})
			}
			partial := telemetry.AggregateStorageHygiene(merged...)
			h.attachWatchdogTelemetry(partial)
			return telemetry.CoalescedHygieneResult{
				Report:                   partial,
				TTL:                      retryBackoff,
				SkipForceRefreshCooldown: true,
			}
		}

		// Back off retries after a timed-out scan and preserve any previous
		// good snapshot measurements on a fresh clone with refreshed watchdog
		// telemetry so concurrent readers never race and recovered streaks clear.
		var fallback *telemetry.StorageHygieneReport
		if prev != nil && prev.report != nil {
			fallback = telemetry.AggregateStorageHygiene(prev.report.Databases...)
			if prev.report.GeneratedAt != "" {
				fallback.GeneratedAt = prev.report.GeneratedAt
			}
		} else {
			fallback = telemetry.AggregateStorageHygiene()
		}
		h.attachWatchdogTelemetry(fallback)
		return telemetry.CoalescedHygieneResult{
			Report:                   fallback,
			TTL:                      retryBackoff,
			SkipForceRefreshCooldown: true,
		}
	}

	rep := telemetry.AggregateStorageHygiene(snapshotDBs...)
	h.attachWatchdogTelemetry(rep)
	timedOutDB := perDBTimedOut.Load()
	if !timedOutDB {
		for _, db := range snapshotDBs {
			for _, e := range db.Errors {
				if strings.Contains(e, context.DeadlineExceeded.Error()) {
					timedOutDB = true
					break
				}
			}
			if timedOutDB {
				break
			}
		}
	}
	return telemetry.CoalescedHygieneResult{
		Report:                   rep,
		TTL:                      ttl,
		SkipForceRefreshCooldown: timedOutDB,
	}
}

func (h *Handler) coordService() *coord.Service {
	if h.standaloneCoord != nil {
		return h.standaloneCoord
	}
	if h.md != nil {
		if cs := h.md.ControlStore(); cs != nil {
			return cs.Coord()
		}
	}
	return nil
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		gz, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return gz
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	wroteHeader bool
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	g.Header().Del("Content-Length")
	g.Header().Set("Content-Encoding", "gzip")
	g.Header().Add("Vary", "Accept-Encoding")
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	return g.gz.Write(p)
}

func shouldGzipRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && !(r.Method == http.MethodPost && r.URL.Path == "/api/batch") {
		return false
	}
	switch r.URL.Path {
	case "/api/messages/stream", "/api/messages/wait", "/api/v2/stream":
		return false
	}
	if strings.HasSuffix(r.URL.Path, ".otf") || strings.HasSuffix(r.URL.Path, ".woff2") {
		return false
	}
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

func serveStaticAsset(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, body []byte) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(body)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	thresh := h.effectiveSlowHTTPThreshold()
	if thresh > 0 && !isSlowHTTPSkippedPath(r.URL.Path) {
		start := time.Now()
		sw := &slowHTTPStatusWriter{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			elapsed := time.Since(start)
			if elapsed >= thresh {
				h.logSlowHTTP(r.Method, r.URL.Path, sw.status, elapsed, false)
			}
		}()
		w = sw
	}
	if shouldGzipRequest(r) {
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w)
		gw := &gzipResponseWriter{ResponseWriter: w, gz: gz}
		defer func() {
			if gw.wroteHeader {
				_ = gz.Close()
			}
			gz.Reset(io.Discard)
			gzipWriterPool.Put(gz)
		}()
		w = gw
	}
	h.serveHTTPRoute(w, r)
}

// redirectToView sends a readable path such as /dashboard/traces to the page's
// query form, keeping any other query parameters.
func redirectToView(w http.ResponseWriter, r *http.Request, view, subview string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	q.Set("view", view)
	q.Del("subview")
	if subview != "" {
		q.Set("subview", subview)
	}
	http.Redirect(w, r, "/dashboard?"+q.Encode(), http.StatusFound)
}

func (h *Handler) serveHTTPRoute(w http.ResponseWriter, r *http.Request) {
	if wmux := h.webAppMux.Load(); wmux != nil && isWebAppPath(r.URL.Path) {
		wmux.ServeHTTP(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/dashboard/site/") {
		h.serveSiteFile(w, r, strings.TrimPrefix(r.URL.Path, "/dashboard/site/"))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/dashboard/dist/") {
		h.serveDistFile(w, r, strings.TrimPrefix(r.URL.Path, "/dashboard/dist/"))
		return
	}
	if strings.HasPrefix(r.URL.Path, "/dashboard/app/") {
		h.serveAppFile(w, r, strings.TrimPrefix(r.URL.Path, "/dashboard/app/"))
		return
	}
	switch r.URL.Path {
	case "/dashboard", "/dashboard/", "/dashboard/operations":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		page, ok := h.unifiedAppHTML()
		if !ok {
			serveUnbuiltDashboard(w)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(page)
	case "/dashboard/traces":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if _, ok := h.unifiedAppHTML(); !ok {
			serveUnbuiltDashboard(w)
			return
		}
		redirectToView(w, r, "telemetry", "traces")
	case "/dashboard/agents":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if _, ok := h.unifiedAppHTML(); !ok {
			serveUnbuiltDashboard(w)
			return
		}
		// Agents has two tabs of its own. A subview of another section is dropped.
		subview := r.URL.Query().Get("subview")
		if subview != "live" && subview != "checkpoints" {
			subview = ""
		}
		redirectToView(w, r, "agents", subview)
	case "/dashboard/outcomes.mjs":
		serveOutcomesFile(w, r)

	case "/favicon.svg":
		serveStaticAsset(w, r, "image/svg+xml", "public, max-age=3600", dashboardFaviconSVG)

	case "/dashboard/logo-light.svg":
		serveStaticAsset(w, r, "image/svg+xml", "public, max-age=3600", dashboardLogoLightSVG)

	case "/dashboard/logo-dark.svg":
		serveStaticAsset(w, r, "image/svg+xml", "public, max-age=3600", dashboardLogoDarkSVG)

	case "/dashboard/fonts/SourceSansPro-Regular.otf":
		serveStaticAsset(w, r, "font/otf", "public, max-age=86400", fontSourceSansProRegular)

	case "/dashboard/fonts/SourceSansPro-Semibold.otf":
		serveStaticAsset(w, r, "font/otf", "public, max-age=86400", fontSourceSansProSemibold)

	case "/dashboard/fonts/SourceSansPro-Bold.otf":
		serveStaticAsset(w, r, "font/otf", "public, max-age=86400", fontSourceSansProBold)

	case "/api/batch":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleBatch(w, r)

	case "/api/dashboard":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleDashboardJSON(w, r)

	case "/api/auto-reviews":
		h.handleAutoReviews(w, r)

	case "/api/auto-reviews/run":
		h.handleAutoReviewsRun(w, r)

	case "/api/auto-reviews/queue":
		h.handleAutoReviewsQueue(w, r)

	case "/api/auto-reviews/check-head":
		h.handleAutoReviewsCheckHead(w, r)

	case "/api/auto-reviews/queue/move-top":
		h.handleAutoReviewsQueueMoveTop(w, r)

	case "/api/auto-reviews/queue/priority":
		h.handleAutoReviewsQueuePriority(w, r)

	case "/api/auto-reviews/queue/cancel":
		h.handleAutoReviewsQueueCancel(w, r)

	case "/api/auto-reviews/queue/pause":
		h.handleAutoReviewsQueuePause(w, r)

	case "/api/auto-reviews/queue/resume":
		h.handleAutoReviewsQueueResume(w, r)

	case "/api/s3":
		h.handleS3Status(w, r)

	case "/api/s3/backup":
		h.handleS3Backup(w, r)

	case "/api/overview":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleOverview(w, r)

	case "/api/turns":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleTurns(w, r)

	case "/api/events":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleEvents(w, r)

	case "/api/sessions":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleToolCallSessions(w, r)

	case "/api/sessions/calls":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleSessionCalls(w, r)

	case "/api/repos":
		switch r.Method {
		case http.MethodPost:
			h.handleRegisterRepo(w, r)
		case http.MethodDelete:
			h.handleRemoveRepo(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case "/api/repos/pin":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handlePinRepo(w, r)

	case "/api/repos/sync":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleSyncRepo(w, r)

	case "/api/memories":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListMemories(w, r)

	case "/api/memories/retain":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleRetainMemory(w, r)

	case "/api/memories/verify":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleVerifyMemory(w, r)

	case "/api/memories/invalidate":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleInvalidateMemory(w, r)

	case "/api/memories/consolidate":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleConsolidateMemories(w, r)

	case "/api/memories/purge":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handlePurgeMemories(w, r)

	case "/api/activity-log":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleActivityLog(w, r)

	case "/api/leases":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListLeases(w, r)

	case "/api/leases/acquire":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleAcquireLease(w, r)

	case "/api/leases/override":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleOverrideLease(w, r)

	case "/api/leases/release":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleReleaseLease(w, r)

	case "/api/compute":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleGetCompute(w, r)

	case "/api/compute/hosts":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleRegisterComputeHost(w, r)

	case "/api/compute/hosts/status":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleSetComputeHostStatus(w, r)

	case "/api/compute/hosts/remove":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleRemoveComputeHost(w, r)

	case "/api/compute/pressure":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleReportComputePressure(w, r)

	case "/api/compute/leases/release":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleReleaseComputeLease(w, r)

	case "/api/compute/waitlist/cancel":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleCancelComputeWaiter(w, r)

	case "/api/messages":
		switch r.Method {
		case http.MethodGet:
			h.handleListMessages(w, r)
		case http.MethodPost:
			h.handleSendMessage(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case "/api/messages/ack":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleAckMessage(w, r)

	case "/api/messages/stream":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleMessageStream(w, r)

	case "/api/messages/wait":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleMessageWait(w, r)

	case "/api/agents":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListAgents(w, r)

	case "/api/agents/heartbeat":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleAgentHeartbeat(w, r)

	case "/api/agents/prune":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handlePruneAgents(w, r)

	case "/api/activity":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleActivity(w, r)

	case "/api/schema-health":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleSchemaHealth(w, r)

	case "/api/runs":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListRuns(w, r)

	case "/api/runs/rating":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleRateRun(w, r)

	case "/api/traces":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListTraces(w, r)

	case "/api/traces/find":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleFindTraceID(w, r)

	case "/api/traces/rollups":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleTraceRollups(w, r)

	case "/api/traces/timeseries":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleTraceTimeseries(w, r)

	case "/api/alerts":
		h.handleAlerts(w, r, "")

	case "/api/issues":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListIssues(w, r)

	default:
		if action, ok := strings.CutPrefix(r.URL.Path, "/api/alerts/"); ok {
			h.handleAlerts(w, r, action)
			return
		}
		if fingerprint, ok := strings.CutPrefix(r.URL.Path, "/api/issues/"); ok {
			h.handleIssue(w, r, fingerprint)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/traces/") {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			traceID := strings.TrimPrefix(r.URL.Path, "/api/traces/")
			if tid, spanID, ok := strings.Cut(traceID, "/spans/"); ok && tid != "" && spanID != "" &&
				!strings.Contains(tid, "/") && !strings.Contains(spanID, "/") {
				h.handleGetTraceSpan(w, r, tid, spanID)
				return
			}
			if traceID == "" || strings.Contains(traceID, "/") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid trace_id"})
				return
			}
			h.handleGetTraceTree(w, r, traceID)
			return
		}
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = jsoncodec.NewEncoder(w).Encode(v)
}

func writeJSONChecked(w http.ResponseWriter, status int, v any) bool {
	raw, err := jsoncodec.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"failed to encode response"}`))
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if _, err := w.Write(raw); err != nil {
		return false
	}
	if f, ok := w.(interface{ Flush() error }); ok {
		if err := f.Flush(); err != nil {
			return false
		}
	} else if fErr := http.NewResponseController(w).Flush(); fErr != nil && !errors.Is(fErr, http.ErrNotSupported) {
		return false
	}
	return true
}

func parseWindowParam(raw string) (string, time.Duration) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "15m":
		return "15m", 15 * time.Minute
	case "1h":
		return "1h", time.Hour
	case "7d":
		return "7d", 7 * 24 * time.Hour
	case "30d":
		return "30d", 30 * 24 * time.Hour
	case "all":
		return "all", 0
	default:
		return "24h", 24 * time.Hour
	}
}

func parseSinceMinutesParam(q string, now time.Time) int64 {
	if raw := strings.TrimSpace(q); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return now.Add(-time.Duration(n) * time.Minute).Unix()
		}
	}
	return 0
}

type leaseSummary struct {
	ActiveCount int `json:"active_count"`
	StaleCount  int `json:"stale_count"`
	OpenCount   int `json:"open_count"`
	TotalCount  int `json:"total_count"`
}

type messageSummary struct {
	TotalCount     int `json:"total_count"`
	BroadcastCount int `json:"broadcast_count"`
	UrgentCount    int `json:"urgent_count"`
	UnackedCount   int `json:"unacked_count"`
	DeliveredTotal int `json:"delivered_total"`
	AckedTotal     int `json:"acked_total"`
}

type ocrRuntimeStatus struct {
	State           string                      `json:"state"` // "running" or "sleeping"
	Model           string                      `json:"model,omitempty"`
	Preset          string                      `json:"preset,omitempty"`
	Backend         string                      `json:"backend,omitempty"`
	ServerMode      string                      `json:"server_mode,omitempty"`
	PID             int                         `json:"pid,omitempty"`
	WakeCount       int                         `json:"wake_count,omitempty"`
	IdleTTL         string                      `json:"idle_ttl,omitempty"`
	OCREnabledRepos int                         `json:"ocr_enabled_repos"`
	Instances       []localembed.InstanceStatus `json:"instances"`
}

func buildOCRRuntimeStatus(instances []localembed.InstanceStatus, repos []daemon.RepoSummary) ocrRuntimeStatus {
	out := ocrRuntimeStatus{
		State:      "sleeping",
		Preset:     localembed.LightOnOCR3Preset,
		Model:      "LightOnOCR-3-0.8B",
		ServerMode: localembed.ServerModeChat,
		Instances:  []localembed.InstanceStatus{},
	}
	for _, r := range repos {
		mode := strings.ToLower(strings.TrimSpace(r.PDFOCRMode))
		if r.IndexPDFs && mode != "" && mode != "off" {
			out.OCREnabledRepos++
		}
	}
	for _, inst := range instances {
		isOCR := strings.EqualFold(inst.ServerMode, localembed.ServerModeChat) ||
			strings.Contains(strings.ToLower(inst.Preset), "ocr") ||
			strings.Contains(strings.ToLower(inst.Model), "ocr")
		if !isOCR {
			continue
		}
		out.Instances = append(out.Instances, inst)
		// Prefer a running OCR instance as the headline state; otherwise populate from the first OCR instance.
		if len(out.Instances) == 1 || strings.EqualFold(inst.State, "running") {
			out.State = inst.State
			if out.State == "" {
				out.State = "sleeping"
			}
			if inst.Model != "" {
				out.Model = inst.Model
			}
			if inst.Preset != "" {
				out.Preset = inst.Preset
			}
			out.Backend = inst.Backend
			if inst.ServerMode != "" {
				out.ServerMode = inst.ServerMode
			}
			out.PID = inst.PID
			out.WakeCount = inst.WakeCount
			out.IdleTTL = inst.IdleTTL
		}
	}
	return out
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func summarizeLeases(all []coord.LeaseRecord) leaseSummary {
	var s leaseSummary
	s.TotalCount = len(all)
	for _, l := range all {
		switch l.State {
		case "active":
			s.ActiveCount++
			s.OpenCount++
		case "stale":
			s.StaleCount++
			s.OpenCount++
		}
	}
	return s
}

func summarizeMessages(msgs []coord.MessageRecord) messageSummary {
	var s messageSummary
	s.TotalCount = len(msgs)
	for _, m := range msgs {
		if m.Broadcast {
			s.BroadcastCount++
		}
		if m.Priority == "urgent" {
			s.UrgentCount++
		}
		if m.AckCount == 0 {
			s.UnackedCount++
		}
		s.DeliveredTotal += m.DeliveredCount
		s.AckedTotal += m.AckCount
	}
	return s
}

func filterLeasesByStatus(all []coord.LeaseRecord, status string, limit int) []coord.LeaseRecord {
	st := strings.ToLower(strings.TrimSpace(status))
	if st == "" {
		st = "open"
	}
	out := make([]coord.LeaseRecord, 0, min(len(all), limit))
	for _, l := range all {
		switch st {
		case "all":
		case "open":
			if l.State != "active" && l.State != "stale" {
				continue
			}
		default:
			if l.State != st {
				continue
			}
		}
		out = append(out, l)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (h *Handler) canonicalRepoFilter(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "global") {
		return "global"
	}
	if h != nil && h.md != nil {
		return h.md.CanonicalRepoName(trimmed)
	}
	return trimmed
}

func (h *Handler) handleDashboardJSON(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	q := r.URL.Query()
	repoFilter := h.canonicalRepoFilter(q.Get("repo"))
	windowLabel, windowDur := parseWindowParam(q.Get("window"))
	compact := strings.EqualFold(strings.TrimSpace(q.Get("compact")), "1") ||
		strings.EqualFold(strings.TrimSpace(q.Get("compact")), "true")

	mode := "multi-repo"
	overallHealth := "green"
	defaultRepo := ""
	allowRepoAdmin := false
	repoIdleTTL := ""
	repoIdleDays := 14.0
	repoCount := 0
	var totalDiskMiB float64
	var backfillQueue []string
	var repoSummaries any = []any{}

	var overview telemetry.DashboardOverview
	var sessions any = []any{}
	var teleSessions []telemetry.AgentSessionSummary
	var coordSessions []coord.SessionSummary
	var recentTurns any = []any{}
	var recentEvents any = []any{}

	// Fan out independent data legs concurrently (memories, leases+messages, telemetry+status).
	var wg sync.WaitGroup
	var memSummary *memorySummary
	if !compact || q.Get("memory") != "skip" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, summary := h.collectMemories(r.Context(), repoFilter, "", "", false, "", false, 100)
			memSummary = &summary
		}()
	}

	var leases []coord.LeaseRecord
	var lSum leaseSummary
	var recentMessages []coord.MessageRecord
	var mSum messageSummary
	if !compact {
		if coordSvc := h.coordService(); coordSvc != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				allLeases := coordSvc.ListLeases(r.Context(), coord.LeaseFilter{Repo: repoFilter, Status: "all", Limit: 200})
				lSum = summarizeLeases(allLeases)
				leases = filterLeasesByStatus(allLeases, "open", 100)
				var msgSince int64
				if windowDur > 0 {
					msgSince = now.Add(-windowDur).Unix()
				}
				recentMessages = coordSvc.ListMessages(r.Context(), coord.MessageListOptions{
					Repo:      repoFilter,
					SinceUnix: msgSince,
					Limit:     100,
				})
				mSum = summarizeMessages(recentMessages)
			}()
		}
	}

	if h.md != nil {
		var q24Map map[string]int
		sessionCount := 0
		if cs := h.md.ControlStore(); cs != nil {
			turnLimit, eventLimit := 80, 80
			if compact {
				// DashboardSnapshotFiltered defaults <=0 to 50; pass 1 to keep the
				// circular event tail buffer minimal when turns/events are omitted.
				turnLimit, eventLimit = 1, 1
			}
			ov, qMap, sess, turns, evs := cs.DashboardSnapshotFiltered(now, windowDur, repoFilter, turnLimit, eventLimit)
			overview = ov
			sessionCount = len(sess)
			if !compact {
				sessions = sess
				teleSessions = sess
				recentTurns = turns
				recentEvents = evs
			}
			if windowDur == 24*time.Hour && repoFilter == "" {
				q24Map = qMap
			}
		}
		// MultiStatusWithQueries24h and collectActiveAgents are independent once
		// DashboardSnapshotFiltered has produced teleSessions + q24Map.
		var st daemon.MultiStatusReport
		wg.Add(1)
		go func() {
			defer wg.Done()
			st = h.md.MultiStatusWithQueries24h(q24Map)
		}()
		var activeAgents []coord.AgentSummary
		var agentSummary coord.AgentListSummary
		if !compact {
			activeAgents, agentSummary = h.collectActiveAgents(r.Context(), now, windowDur, repoFilter, "", "", 100, teleSessions, coordSessions)
		}
		wg.Wait()

		reg := h.md.RegistryConfigSnapshot()
		ttl, _ := reg.EffectiveRepoIdleTTL()
		defaultRepo = st.DefaultRepo
		allowRepoAdmin = reg.AllowRepoAdmin
		repoIdleTTL = reg.RepoIdleTTL
		repoIdleDays = ttl.Hours() / 24.0
		overallHealth = st.OverallHealth
		repoCount = st.RepoCount
		backfillQueue = st.BackfillQueue
		repoSummaries = st.Summaries
		for _, s := range st.Summaries {
			totalDiskMiB += s.DiskMiB
		}
		if backfillQueue == nil {
			backfillQueue = []string{}
		}
		storageHistory := h.md.StorageHistory(30)
		if storageHistory == nil {
			storageHistory = []telemetry.StorageTrendSample{}
		}
		ocrRuntime := buildOCRRuntimeStatus(localembed.DefaultManager().Status(), st.Summaries)
		embedTelemetry := h.md.EmbeddingTelemetrySnapshot()
		if compact {
			writeJSON(w, http.StatusOK, map[string]any{
				"generated_at":        now.Format(time.RFC3339),
				"mode":                mode,
				"compact":             true,
				"active_repo":         repoFilter,
				"active_window":       windowLabel,
				"default_repo":        defaultRepo,
				"allow_repo_admin":    allowRepoAdmin,
				"repo_idle_ttl":       repoIdleTTL,
				"repo_idle_days":      repoIdleDays,
				"overall_health":      overallHealth,
				"repo_count":          repoCount,
				"total_disk_mib":      totalDiskMiB,
				"backfill_queue":      backfillQueue,
				"embedding_telemetry": embedTelemetry,
				"ocr_runtime":         ocrRuntime,
				"overview":            overview,
				"tool_descriptions":   mcpserver.ToolDescriptions(),
				"memory_summary":      memSummary,
				"repos":               repoSummaries,
				"session_count":       sessionCount,
				"storage_history":     storageHistory,
			})
			return
		}

		overview.ActiveAgents15m = agentSummary.ActiveTotalCount
		if agentSummary.TotalCount > overview.ActiveAgents24h {
			overview.ActiveAgents24h = agentSummary.TotalCount
		}
		if leases == nil {
			leases = []coord.LeaseRecord{}
		}
		if recentMessages == nil {
			recentMessages = []coord.MessageRecord{}
		}
		hygiene := h.cachedStorageHygieneStaleWhileRevalidate()
		writeJSON(w, http.StatusOK, map[string]any{
			"generated_at":        now.Format(time.RFC3339),
			"mode":                mode,
			"active_repo":         repoFilter,
			"active_window":       windowLabel,
			"default_repo":        defaultRepo,
			"allow_repo_admin":    allowRepoAdmin,
			"repo_idle_ttl":       repoIdleTTL,
			"repo_idle_days":      repoIdleDays,
			"overall_health":      overallHealth,
			"repo_count":          repoCount,
			"total_disk_mib":      totalDiskMiB,
			"backfill_queue":      backfillQueue,
			"embedding_telemetry": embedTelemetry,
			"ocr_runtime":         ocrRuntime,
			"overview":            overview,
			"tool_descriptions":   mcpserver.ToolDescriptions(),
			"agent_summary":       agentSummary,
			"active_agents":       activeAgents,
			"memory_summary":      memSummary,
			"lease_summary":       lSum,
			"leases":              leases,
			"messages_summary":    mSum,
			"recent_messages":     recentMessages,
			"auto_review":         h.autoReviewSummary(),
			"repos":               repoSummaries,
			"sessions":            sessions,
			"recent_turns":        recentTurns,
			"recent_events":       recentEvents,
			"storage_warnings":    hygiene.Warnings,
			"storage_hygiene":     hygiene,
			"storage_history":     storageHistory,
		})
		return
	}

	mode = "memory-serve"
	sessionCount := 0
	if coordSvc := h.coordService(); coordSvc != nil {
		sinceMin := int(windowDur.Minutes())
		csess, cturns := coordSvc.ListTurnsAndSessions(repoFilter, "", "", sinceMin, 80)
		sessionCount = len(csess)
		if !compact {
			sessions = csess
			coordSessions = csess
			recentTurns = cturns
		}
		overview.Turns24h = len(cturns)
		active15m := map[string]struct{}{}
		activeWin := map[string]struct{}{}
		cutoff15m := now.Add(-15 * time.Minute).Unix()
		for _, ss := range csess {
			activeWin[ss.AgentID] = struct{}{}
			if ss.LastSeenAt >= cutoff15m {
				active15m[ss.AgentID] = struct{}{}
			}
		}
		overview.ActiveAgents15m = len(active15m)
		overview.ActiveAgents24h = len(activeWin)
	}

	var activeAgents []coord.AgentSummary
	var agentSummary coord.AgentListSummary
	if !compact {
		activeAgents, agentSummary = h.collectActiveAgents(r.Context(), now, windowDur, repoFilter, "", "", 100, teleSessions, coordSessions)
	}
	wg.Wait()
	if backfillQueue == nil {
		backfillQueue = []string{}
	}
	ocrRuntime := buildOCRRuntimeStatus(localembed.DefaultManager().Status(), nil)
	if compact {
		writeJSON(w, http.StatusOK, map[string]any{
			"generated_at":        now.Format(time.RFC3339),
			"mode":                mode,
			"compact":             true,
			"active_repo":         repoFilter,
			"active_window":       windowLabel,
			"default_repo":        defaultRepo,
			"allow_repo_admin":    allowRepoAdmin,
			"repo_idle_ttl":       repoIdleTTL,
			"repo_idle_days":      repoIdleDays,
			"overall_health":      overallHealth,
			"repo_count":          repoCount,
			"total_disk_mib":      totalDiskMiB,
			"backfill_queue":      backfillQueue,
			"embedding_telemetry": daemon.EmptyEmbedTelemetrySnapshot(),
			"ocr_runtime":         ocrRuntime,
			"overview":            overview,
			"tool_descriptions":   mcpserver.ToolDescriptions(),
			"memory_summary":      memSummary,
			"repos":               repoSummaries,
			"session_count":       sessionCount,
			"storage_history":     []telemetry.StorageTrendSample{},
		})
		return
	}

	overview.ActiveAgents15m = agentSummary.ActiveTotalCount
	if agentSummary.TotalCount > overview.ActiveAgents24h {
		overview.ActiveAgents24h = agentSummary.TotalCount
	}
	if leases == nil {
		leases = []coord.LeaseRecord{}
	}
	if recentMessages == nil {
		recentMessages = []coord.MessageRecord{}
	}

	hygiene := h.cachedStorageHygieneStaleWhileRevalidate()
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":        now.Format(time.RFC3339),
		"mode":                mode,
		"active_repo":         repoFilter,
		"active_window":       windowLabel,
		"default_repo":        defaultRepo,
		"allow_repo_admin":    allowRepoAdmin,
		"repo_idle_ttl":       repoIdleTTL,
		"repo_idle_days":      repoIdleDays,
		"overall_health":      overallHealth,
		"repo_count":          repoCount,
		"total_disk_mib":      totalDiskMiB,
		"backfill_queue":      backfillQueue,
		"embedding_telemetry": daemon.EmptyEmbedTelemetrySnapshot(),
		"ocr_runtime":         ocrRuntime,
		"overview":            overview,
		"tool_descriptions":   mcpserver.ToolDescriptions(),
		"agent_summary":       agentSummary,
		"active_agents":       activeAgents,
		"memory_summary":      memSummary,
		"lease_summary":       lSum,
		"leases":              leases,
		"messages_summary":    mSum,
		"recent_messages":     recentMessages,
		"auto_review":         h.autoReviewSummary(),
		"repos":               repoSummaries,
		"sessions":            sessions,
		"recent_turns":        recentTurns,
		"recent_events":       recentEvents,
		"storage_warnings":    hygiene.Warnings,
		"storage_hygiene":     hygiene,
		"storage_history":     []telemetry.StorageTrendSample{},
	})
}

func isValidRepoSlugPart(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

// extractRepoFromTaskRef extracts an explicit owner/repo from a task_ref such as
// "owner/repo#123" or "https://github.com/owner/repo/issues/123".
func extractRepoFromTaskRef(taskRef string) string {
	trimmed := strings.TrimSpace(taskRef)
	if trimmed == "" {
		return ""
	}
	for _, tok := range strings.Fields(trimmed) {
		tok = strings.Trim(tok, "()[]<>,;\"'")
		if tok == "" {
			continue
		}
		low := strings.ToLower(tok)
		if idx := strings.Index(low, "github.com/"); idx >= 0 {
			rest := tok[idx+len("github.com/"):]
			parts := strings.Split(rest, "/")
			if len(parts) >= 2 && isValidRepoSlugPart(parts[0]) && isValidRepoSlugPart(parts[1]) {
				repo := strings.TrimSuffix(parts[1], ".git")
				if isValidRepoSlugPart(repo) {
					return parts[0] + "/" + repo
				}
			}
			continue
		}
		if hashIdx := strings.IndexByte(tok, '#'); hashIdx > 0 {
			prefix := tok[:hashIdx]
			if slashIdx := strings.IndexByte(prefix, '/'); slashIdx > 0 && strings.LastIndexByte(prefix, '/') == slashIdx {
				owner := prefix[:slashIdx]
				repo := prefix[slashIdx+1:]
				if isValidRepoSlugPart(owner) && isValidRepoSlugPart(repo) {
					return owner + "/" + repo
				}
			}
		}
	}
	return ""
}

func (h *Handler) buildTurnPresenceRepoMaps(ctx context.Context) (bySession map[string]string, byAgent map[string]string) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		return nil, nil
	}
	agents, _ := coordSvc.ListActiveAgents(ctx, coord.ActiveAgentsOptions{
		State:        "active_only",
		PresenceOnly: true,
		Limit:        500,
	})
	if len(agents) == 0 {
		return nil, nil
	}
	bySession = make(map[string]string, len(agents))
	agentRepos := make(map[string]map[string]struct{}, len(agents))
	addAgentRepo := func(id, canonRepo string) {
		low := strings.ToLower(strings.TrimSpace(id))
		if low == "" || canonRepo == "" {
			return
		}
		set := agentRepos[low]
		if set == nil {
			set = make(map[string]struct{}, 1)
			agentRepos[low] = set
		}
		set[canonRepo] = struct{}{}
	}
	for _, a := range agents {
		rawRepo := strings.TrimSpace(a.Repo)
		if rawRepo == "" {
			rawRepo = strings.TrimSpace(a.ActiveRepo)
		}
		if rawRepo == "" {
			continue
		}
		canonRepo := h.canonicalRepoFilter(rawRepo)
		if canonRepo == "" {
			continue
		}
		if sid := strings.ToLower(strings.TrimSpace(a.SessionID)); sid != "" {
			if _, exists := bySession[sid]; !exists {
				bySession[sid] = canonRepo
			}
		}
		addAgentRepo(a.AgentID, canonRepo)
		for _, alias := range a.AliasIDs {
			addAgentRepo(alias, canonRepo)
		}
	}
	byAgent = make(map[string]string, len(agentRepos))
	for aid, set := range agentRepos {
		if len(set) == 1 {
			for r := range set {
				byAgent[aid] = r
			}
		}
	}
	return bySession, byAgent
}

func (h *Handler) fillTelemetryTurnRepos(ctx context.Context, turns []telemetry.TurnRecord) {
	needPresence := false
	for i := range turns {
		if strings.TrimSpace(turns[i].Repo) != "" {
			continue
		}
		if extracted := extractRepoFromTaskRef(turns[i].TaskRef); extracted != "" {
			turns[i].Repo = h.canonicalRepoFilter(extracted)
			continue
		}
		needPresence = true
	}
	if !needPresence {
		return
	}
	bySession, byAgent := h.buildTurnPresenceRepoMaps(ctx)
	for i := range turns {
		if strings.TrimSpace(turns[i].Repo) != "" {
			continue
		}
		if sid := strings.ToLower(strings.TrimSpace(turns[i].SessionID)); sid != "" {
			if r := bySession[sid]; r != "" {
				turns[i].Repo = r
				continue
			}
		}
		if aid := strings.ToLower(strings.TrimSpace(turns[i].AgentID)); aid != "" {
			if r := byAgent[aid]; r != "" {
				turns[i].Repo = r
			}
		}
	}
}

func (h *Handler) fillCoordTurnRepos(ctx context.Context, turns []coord.TurnRecord) {
	needPresence := false
	for i := range turns {
		if strings.TrimSpace(turns[i].Repo) != "" {
			continue
		}
		if extracted := extractRepoFromTaskRef(turns[i].TaskRef); extracted != "" {
			turns[i].Repo = h.canonicalRepoFilter(extracted)
			continue
		}
		needPresence = true
	}
	if !needPresence {
		return
	}
	bySession, byAgent := h.buildTurnPresenceRepoMaps(ctx)
	for i := range turns {
		if strings.TrimSpace(turns[i].Repo) != "" {
			continue
		}
		if sid := strings.ToLower(strings.TrimSpace(turns[i].SessionID)); sid != "" {
			if r := bySession[sid]; r != "" {
				turns[i].Repo = r
				continue
			}
		}
		if aid := strings.ToLower(strings.TrimSpace(turns[i].AgentID)); aid != "" {
			if r := byAgent[aid]; r != "" {
				turns[i].Repo = r
			}
		}
	}
}

func (h *Handler) handleTurns(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	q := r.URL.Query()
	repoFilter := h.canonicalRepoFilter(q.Get("repo"))
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	sinceUnix := parseSinceMinutesParam(q.Get("since_minutes"), now)
	if sinceUnix == 0 && strings.TrimSpace(q.Get("window")) != "" {
		if _, dur := parseWindowParam(q.Get("window")); dur > 0 {
			sinceUnix = now.Add(-dur).Unix()
		}
	}

	if h.md != nil {
		cs := h.md.ControlStore()
		if cs == nil {
			writeJSON(w, http.StatusOK, map[string]any{"turns": []any{}})
			return
		}
		var turns []telemetry.TurnRecord
		if repoFilter == "" {
			var err error
			turns, err = cs.ListTurns(telemetry.TurnFilter{
				Repo:      "",
				AgentID:   q.Get("agent_id"),
				Status:    q.Get("status"),
				Query:     q.Get("q"),
				SinceUnix: sinceUnix,
				Limit:     limit,
			})
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			if turns == nil {
				turns = []telemetry.TurnRecord{}
			}
			h.fillTelemetryTurnRepos(r.Context(), turns)
		} else {
			// Query both repo-indexed turns directly (preserving older repo-scoped
			// turns beyond global limits) and bounded unfiltered recent candidates
			// (catching empty-stored-Repo turns whose fallback resolves to repoFilter).
			directTurns, err := cs.ListTurns(telemetry.TurnFilter{
				Repo:      repoFilter,
				AgentID:   q.Get("agent_id"),
				Status:    q.Get("status"),
				Query:     q.Get("q"),
				SinceUnix: sinceUnix,
				Limit:     limit,
			})
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			recentTurns, err := cs.ListTurns(telemetry.TurnFilter{
				Repo:      "",
				AgentID:   q.Get("agent_id"),
				Status:    q.Get("status"),
				Query:     q.Get("q"),
				SinceUnix: sinceUnix,
				Limit:     500,
			})
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			h.fillTelemetryTurnRepos(r.Context(), recentTurns)

			seen := make(map[string]struct{}, len(directTurns)+len(recentTurns))
			merged := make([]telemetry.TurnRecord, 0, len(directTurns))
			addTurn := func(t telemetry.TurnRecord) {
				key := t.ID
				if key == "" {
					key = strconv.FormatInt(t.CreatedAt, 10) + "|" + t.AgentID + "|" + t.SessionID
				}
				if _, dup := seen[key]; dup {
					return
				}
				seen[key] = struct{}{}
				merged = append(merged, t)
			}
			for _, t := range directTurns {
				addTurn(t)
			}
			for _, t := range recentTurns {
				if strings.EqualFold(h.canonicalRepoFilter(t.Repo), repoFilter) {
					addTurn(t)
				}
			}
			sort.Slice(merged, func(i, j int) bool {
				if merged[i].CreatedAt != merged[j].CreatedAt {
					return merged[i].CreatedAt > merged[j].CreatedAt
				}
				return merged[i].ID > merged[j].ID
			})
			if len(merged) > limit {
				merged = merged[:limit]
			}
			turns = merged
		}
		if strings.EqualFold(q.Get("format"), "csv") {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="treedb-turns.csv"`)
			cw := csv.NewWriter(w)
			_ = cw.Write([]string{"created_at_iso", "agent_id", "host", "session_id", "repo", "task_ref", "status", "summary", "next_action"})
			for _, t := range turns {
				_ = cw.Write([]string{t.CreatedAtISO, t.AgentID, t.Host, t.SessionID, t.Repo, t.TaskRef, t.Status, t.Summary, t.NextAction})
			}
			cw.Flush()
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turns": turns, "count": len(turns)})
		return
	}
	if coordSvc := h.coordService(); coordSvc != nil {
		sinceMin := 0
		if sinceUnix > 0 {
			sinceMin = int(now.Sub(time.Unix(sinceUnix, 0)).Minutes())
		}
		var turns []coord.TurnRecord
		if repoFilter == "" {
			_, turns = coordSvc.ListTurnsAndSessions(
				"",
				q.Get("agent_id"),
				q.Get("status"),
				sinceMin,
				limit,
			)
			if turns == nil {
				turns = []coord.TurnRecord{}
			}
			h.fillCoordTurnRepos(r.Context(), turns)
		} else {
			_, directTurns := coordSvc.ListTurnsAndSessions(
				repoFilter,
				q.Get("agent_id"),
				q.Get("status"),
				sinceMin,
				limit,
			)
			_, recentTurns := coordSvc.ListTurnsAndSessions(
				"",
				q.Get("agent_id"),
				q.Get("status"),
				sinceMin,
				200,
			)
			h.fillCoordTurnRepos(r.Context(), recentTurns)

			seen := make(map[string]struct{}, len(directTurns)+len(recentTurns))
			merged := make([]coord.TurnRecord, 0, len(directTurns))
			addTurn := func(t coord.TurnRecord) {
				key := t.ID
				if key == "" {
					key = strconv.FormatInt(t.CreatedAt, 10) + "|" + t.AgentID + "|" + t.SessionID
				}
				if _, dup := seen[key]; dup {
					return
				}
				seen[key] = struct{}{}
				merged = append(merged, t)
			}
			for _, t := range directTurns {
				addTurn(t)
			}
			for _, t := range recentTurns {
				if strings.EqualFold(h.canonicalRepoFilter(t.Repo), repoFilter) {
					addTurn(t)
				}
			}
			sort.Slice(merged, func(i, j int) bool {
				if merged[i].CreatedAt != merged[j].CreatedAt {
					return merged[i].CreatedAt > merged[j].CreatedAt
				}
				return merged[i].ID > merged[j].ID
			})
			if len(merged) > limit {
				merged = merged[:limit]
			}
			turns = merged
		}
		if strings.EqualFold(q.Get("format"), "csv") {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", `attachment; filename="treedb-turns.csv"`)
			cw := csv.NewWriter(w)
			_ = cw.Write([]string{"created_at_iso", "agent_id", "host", "session_id", "repo", "task_ref", "status", "summary", "next_action"})
			for _, t := range turns {
				_ = cw.Write([]string{t.CreatedAtISO, t.AgentID, t.Host, t.SessionID, t.Repo, t.TaskRef, t.Status, t.Summary, t.NextAction})
			}
			cw.Flush()
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turns": turns, "count": len(turns)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"turns": []any{}, "count": 0})
}

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []any{}, "count": 0})
		return
	}
	cs := h.md.ControlStore()
	if cs == nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []any{}, "count": 0})
		return
	}
	now := time.Now().UTC()
	q := r.URL.Query()
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	var minLat int64
	if raw := strings.TrimSpace(q.Get("min_latency_ms")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			minLat = n
		}
	}
	sinceUnix := parseSinceMinutesParam(q.Get("since_minutes"), now)
	if sinceUnix == 0 && strings.TrimSpace(q.Get("window")) != "" {
		if _, dur := parseWindowParam(q.Get("window")); dur > 0 {
			sinceUnix = now.Add(-dur).Unix()
		}
	}
	events, err := cs.ListEvents(telemetry.EventFilter{
		Tool:         q.Get("tool"),
		Repo:         q.Get("repo"),
		AgentID:      q.Get("agent_id"),
		SessionID:    q.Get("session_id"),
		ErrorType:    q.Get("error_type"),
		ClientName:   q.Get("client_name"),
		Model:        q.Get("model"),
		Query:        q.Get("q"),
		ErrorsOnly:   strings.EqualFold(q.Get("errors_only"), "true"),
		ZeroHitsOnly: strings.EqualFold(q.Get("zero_hits"), "true"),
		MinLatencyMs: minLat,
		SinceUnix:    sinceUnix,
		Limit:        limit,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if events == nil {
		events = []telemetry.EventRecord{}
	}
	if strings.EqualFold(q.Get("format"), "csv") {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="treedb-mcp-events.csv"`)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"created_at_iso", "tool", "repo", "agent_id", "session_id", "client_name", "harness", "model", "mode", "hits", "zero_hits", "latency_ms", "est_req_tokens", "est_resp_tokens", "is_error", "error_type", "query_preview", "error_msg"})
		for _, e := range events {
			repo := e.Repo
			if repo == "" && len(e.Repos) > 0 {
				repo = strings.Join(e.Repos, ";")
			}
			_ = cw.Write([]string{
				e.CreatedAtISO, e.Tool, repo, e.AgentID, e.SessionID,
				e.ClientName, e.Harness, e.Model, e.Mode,
				strconv.Itoa(e.Hits), strconv.FormatBool(e.ZeroHits),
				strconv.FormatInt(e.LatencyMs, 10),
				strconv.Itoa(e.EstReqTokens), strconv.Itoa(e.EstRespTokens),
				strconv.FormatBool(e.IsError), e.ErrorType,
				e.QueryPreview, e.ErrorMsg,
			})
		}
		cw.Flush()
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "count": len(events)})
}

func (h *Handler) handleToolCallSessions(w http.ResponseWriter, r *http.Request) {
	if h.md == nil || h.md.ControlStore() == nil {
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []any{}, "count": 0})
		return
	}
	now := time.Now().UTC()
	q := r.URL.Query()
	_, winDur := parseWindowParam(q.Get("window"))
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	sessions := h.md.ControlStore().ListToolCallSessions(now, winDur, telemetry.ToolCallSessionFilter{
		Repo:       q.Get("repo"),
		ClientName: q.Get("client"),
		Model:      q.Get("model"),
		AgentID:    q.Get("agent_id"),
		Query:      q.Get("q"),
		Limit:      limit,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": sessions,
		"count":    len(sessions),
	})
}

func (h *Handler) handleSessionCalls(w http.ResponseWriter, r *http.Request) {
	if h.md == nil || h.md.ControlStore() == nil {
		writeJSON(w, http.StatusOK, map[string]any{"calls": []any{}, "count": 0})
		return
	}
	q := r.URL.Query()
	sid := strings.TrimSpace(q.Get("session_id"))
	if sid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id query param is required"})
		return
	}
	limit := 200
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	calls, err := h.md.ControlStore().ListSessionCalls(sid, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sid,
		"calls":      calls,
		"count":      len(calls),
	})
}

func (h *Handler) handleRegisterRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req daemon.RegisterRepoRequest
	if err := daemon.DecodeRegisterRepoRequest(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Path) != "" && !isLoopbackRemoteAddr(r.RemoteAddr) {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "mounting local folder paths via HTTP is restricted to loopback clients (127.0.0.1 / ::1)",
		})
		return
	}
	if strings.TrimSpace(req.PDFOCRCmd) != "" || strings.EqualFold(strings.TrimSpace(req.PDFOCR), "cmd") {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "custom pdf_ocr_cmd is not permitted via HTTP registration",
		})
		return
	}
	if req.AddedBy == "" {
		req.AddedBy = "dashboard"
	}
	res, err := h.md.RegisterRepo(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	h.invalidateStorageHygieneCache()
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleRemoveRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repo query param is required"})
		return
	}
	force := strings.EqualFold(r.URL.Query().Get("force"), "true")
	deleteData := strings.EqualFold(r.URL.Query().Get("delete_data"), "true")
	if err := h.md.RemoveRepo(r.Context(), repo, force, deleteData); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	h.invalidateStorageHygieneCache()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": repo})
}

func (h *Handler) handlePinRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req struct {
		Repo   string
		Pinned bool
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "repo":
			req.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "pinned":
			req.Pinned, fErr = jsoncodec.Bool(val, dt)
		}
		return fErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := h.md.SetRepoPinned(req.Repo, req.Pinned); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repo": req.Repo, "pinned": req.Pinned})
}

func (h *Handler) handleSyncRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req struct {
		Repo string
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "repo" {
			var fErr error
			req.Repo, fErr = jsoncodec.String(val, dt, &scratch)
			return fErr
		}
		return nil
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	mr, err := h.md.GetRepo(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	res, err := mr.Daemon.TriggerSync(r.Context(), true, !mr.ActiveConfig().DisableGitHub, false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "result": res})
		return
	}
	h.invalidateStorageHygieneCache()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repo": mr.Name, "result": res})
}

type memorySummary struct {
	Total                 int `json:"total"`
	GlobalCount           int `json:"global_count"`
	StaleCount            int `json:"stale_count"`
	UnverifiedCount       int `json:"unverified_count"`
	VerifiedCount         int `json:"verified_count"`
	InjectionFlaggedCount int `json:"injection_flagged_count"`
	// Truncated means a store returned as many memories as it was asked for, so
	// there may be more and the counts above are minimums.
	Truncated bool `json:"truncated,omitempty"`
}

// memoryRecallPerStore caps how many memories one store returns to the dashboard.
const memoryRecallPerStore = 100

func (h *Handler) resolveMemoryService(repo string) (*memory.Service, string, error) {
	if h.md == nil {
		if h.standaloneMem != nil {
			return h.standaloneMem, "global", nil
		}
		return nil, "", http.ErrMissingFile
	}
	req := strings.TrimSpace(repo)
	if req == "" || strings.EqualFold(req, "global") {
		if gm := h.md.GlobalMemory(); gm != nil {
			return gm, "global", nil
		}
		return nil, "", http.ErrMissingFile
	}
	mr, err := h.md.GetRepo(req)
	if err != nil {
		return nil, "", err
	}
	memSvc := mr.ActiveMemory()
	if memSvc == nil {
		return nil, "", http.ErrMissingFile
	}
	return memSvc, mr.Name, nil
}

func (h *Handler) collectMemories(
	ctx context.Context,
	repoFilter, tierFilter, verFilter string,
	staleOnly bool,
	query string,
	includeInactive bool,
	limit int,
) ([]memory.MemoryView, memorySummary) {
	type target struct {
		name string
		svc  *memory.Service
	}
	var targets []target
	reqRepo := h.canonicalRepoFilter(repoFilter)
	if h.md == nil {
		if h.standaloneMem != nil && (reqRepo == "" || strings.EqualFold(reqRepo, "global")) {
			targets = append(targets, target{name: "global", svc: h.standaloneMem})
		}
	} else {
		if reqRepo == "" || strings.EqualFold(reqRepo, "global") {
			if gm := h.md.GlobalMemory(); gm != nil {
				targets = append(targets, target{name: "global", svc: gm})
			}
		}
		if !strings.EqualFold(reqRepo, "global") {
			for _, mr := range h.md.Repos() {
				if reqRepo != "" && !strings.EqualFold(mr.Name, reqRepo) {
					continue
				}
				if memSvc := mr.ActiveMemory(); memSvc != nil {
					targets = append(targets, target{name: mr.Name, svc: memSvc})
				}
			}
		}
	}

	results := make([][]memory.MemoryView, len(targets))
	partial := make([]bool, len(targets))
	opts := memory.RecallOptions{
		Query:              strings.TrimSpace(query),
		Mode:               "lexical",
		Tier:               strings.TrimSpace(tierFilter),
		VerificationStatus: strings.TrimSpace(verFilter),
		IncludeInactive:    includeInactive,
		ExcludeHandoffs:    strings.TrimSpace(tierFilter) == "",
		TopK:               memoryRecallPerStore,
	}
	if len(targets) <= 1 {
		for i, t := range targets {
			if rec, err := t.svc.Recall(ctx, opts); err == nil {
				results[i], partial[i] = rec.Memories, rec.TextWindowFull
			}
		}
	} else {
		var wg sync.WaitGroup
		wg.Add(len(targets))
		for i, t := range targets {
			i, t := i, t
			go func() {
				defer wg.Done()
				if rec, err := t.svc.Recall(ctx, opts); err == nil {
					results[i], partial[i] = rec.Memories, rec.TextWindowFull
				}
			}()
		}
		wg.Wait()
	}

	var all []memory.MemoryView
	var sum memorySummary
	for i, t := range targets {
		if partial[i] || len(results[i]) >= memoryRecallPerStore {
			sum.Truncated = true
		}
		for _, mv := range results[i] {
			mv.Repo = t.name
			sum.Total++
			if t.name == "global" {
				sum.GlobalCount++
			}
			if mv.StaleCodeWarning {
				sum.StaleCount++
			}
			if mv.VerificationStatus == "unverified" || mv.VerificationStatus == "" {
				sum.UnverifiedCount++
			} else {
				sum.VerifiedCount++
			}
			if mv.InjectionWarning {
				sum.InjectionFlaggedCount++
			}
			if staleOnly && !mv.StaleCodeWarning {
				continue
			}
			all = append(all, mv)
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].StaleCodeWarning != all[j].StaleCodeWarning {
			return all[i].StaleCodeWarning
		}
		return all[i].UpdatedAt > all[j].UpdatedAt
	})
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	if all == nil {
		all = []memory.MemoryView{}
	}
	return all, sum
}

func (h *Handler) handleListMemories(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	mems, sum := h.collectMemories(
		r.Context(),
		q.Get("repo"),
		q.Get("tier"),
		q.Get("verification"),
		strings.EqualFold(q.Get("stale_only"), "true"),
		q.Get("q"),
		strings.EqualFold(q.Get("include_inactive"), "true"),
		limit,
	)
	kindFilter := strings.ToLower(strings.TrimSpace(q.Get("kind")))
	if kindFilter != "" {
		filtered := make([]memory.MemoryView, 0, len(mems))
		for _, m := range mems {
			if strings.ToLower(m.Kind) == kindFilter {
				filtered = append(filtered, m)
			}
		}
		mems = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"memories": mems,
		"summary":  sum,
	})
}

func (h *Handler) handleRetainMemory(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req struct {
		Repo               string
		Namespace          string
		Kind               string
		Tier               string
		Title              string
		Body               string
		Tags               []string
		LinkedPaths        []string
		LinkedSymbols      []string
		VerificationStatus string
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "repo":
			req.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			req.Namespace, fErr = jsoncodec.String(val, dt, &scratch)
		case "kind":
			req.Kind, fErr = jsoncodec.String(val, dt, &scratch)
		case "tier":
			req.Tier, fErr = jsoncodec.String(val, dt, &scratch)
		case "title":
			req.Title, fErr = jsoncodec.String(val, dt, &scratch)
		case "body":
			req.Body, fErr = jsoncodec.String(val, dt, &scratch)
		case "tags":
			req.Tags, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_paths":
			req.LinkedPaths, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_symbols":
			req.LinkedSymbols, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "verification_status":
			req.VerificationStatus, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	svc, name, err := h.resolveMemoryService(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	ns := strings.TrimSpace(req.Namespace)
	if ns == "" && name == "global" {
		ns = "global"
	}
	ver := strings.TrimSpace(req.VerificationStatus)
	if ver == "" {
		ver = "owner_confirmed"
	}
	mv, err := svc.Retain(r.Context(), memory.RetainInput{
		Namespace:          ns,
		Kind:               req.Kind,
		Tier:               req.Tier,
		Title:              req.Title,
		Body:               req.Body,
		Tags:               req.Tags,
		LinkedPaths:        req.LinkedPaths,
		LinkedSymbols:      req.LinkedSymbols,
		VerificationStatus: ver,
		SourceAgentID:      "owner",
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	mv.Repo = name
	writeJSON(w, http.StatusOK, mv)
}

func (h *Handler) handleVerifyMemory(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req struct {
		Repo               string
		ID                 string
		VerificationStatus string
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "repo":
			req.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "id":
			req.ID, fErr = jsoncodec.String(val, dt, &scratch)
		case "verification_status":
			req.VerificationStatus, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.VerificationStatus) == "" {
		req.VerificationStatus = "owner_confirmed"
	}
	svc, name, err := h.resolveMemoryService(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	mv, err := svc.UpdateVerification(r.Context(), req.ID, req.VerificationStatus)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	mv.Repo = name
	writeJSON(w, http.StatusOK, mv)
}

func (h *Handler) handleInvalidateMemory(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req struct {
		Repo   string
		ID     string
		Reason string
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "repo":
			req.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "id":
			req.ID, fErr = jsoncodec.String(val, dt, &scratch)
		case "reason":
			req.Reason, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		req.Reason = "invalidated_via_dashboard"
	}
	svc, name, err := h.resolveMemoryService(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	mv, err := svc.Invalidate(r.Context(), memory.InvalidateInput{ID: req.ID, Reason: req.Reason})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	mv.Repo = name
	writeJSON(w, http.StatusOK, mv)
}

func (h *Handler) handleConsolidateMemories(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req struct {
		Repo   string
		DryRun bool
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "repo":
			req.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "dry_run":
			req.DryRun, fErr = jsoncodec.Bool(val, dt)
		}
		return fErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Repo) == "" {
		req.Repo = "global"
	}
	svc, name, err := h.resolveMemoryService(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	opts := memory.ConsolidateOptions{DryRun: req.DryRun}
	if h.md != nil {
		if cs := h.md.ControlStore(); cs != nil {
			filterRepo := name
			if filterRepo == "global" {
				filterRepo = ""
			}
			if turns, tErr := cs.ListTurns(telemetry.TurnFilter{Repo: filterRepo, Status: "done", Limit: 30}); tErr == nil {
				for _, t := range turns {
					opts.RecentTurns = append(opts.RecentTurns, memory.TurnCandidate{
						TurnID:       t.ID,
						AgentID:      t.AgentID,
						Repo:         t.Repo,
						TaskRef:      t.TaskRef,
						Branch:       t.Branch,
						Summary:      t.Summary,
						FilesTouched: t.FilesTouched,
						CreatedAt:    t.CreatedAtISO,
					})
				}
			}
		}
	}
	res, err := svc.Consolidate(r.Context(), opts)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Coordination APIs: Leases, Messages, Unified Activity & Schema Health ---

func (h *Handler) handleListLeases(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"leases":  []any{},
			"summary": leaseSummary{},
		})
		return
	}
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	if status == "" {
		status = "open"
	}
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	all := coordSvc.ListLeases(r.Context(), coord.LeaseFilter{
		Repo:    q.Get("repo"),
		AgentID: q.Get("agent_id"),
		Status:  "all",
		Query:   q.Get("q"),
		Limit:   500,
	})
	sum := summarizeLeases(all)
	items := filterLeasesByStatus(all, status, limit)
	if items == nil {
		items = []coord.LeaseRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"leases":  items,
		"summary": sum,
	})
}

func (h *Handler) handleAcquireLease(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.AcquireLeaseInput
	if err := coord.DecodeAcquireLeaseInput(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.AgentID) == "" {
		req.AgentID = "owner"
	}
	res, err := coordSvc.AcquireLease(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  res.Guidance,
			"result": res,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleOverrideLease(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.OverrideLeaseInput
	if err := coord.DecodeOverrideLeaseInput(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.AgentID) == "" {
		req.AgentID = "owner"
	}
	res, err := coordSvc.OverrideLease(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  res.Guidance,
			"result": res,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleReleaseLease(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.ReleaseLeaseInput
	if err := coord.DecodeReleaseLeaseInput(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	res, err := coordSvc.ReleaseLease(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  res.Guidance,
			"result": res,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func parseTruthyQueryParam(raw string) bool {
	v := strings.TrimSpace(raw)
	return strings.EqualFold(v, "true") || v == "1"
}

func (h *Handler) handleListMessages(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		includeTotal := true
		if raw := strings.TrimSpace(r.URL.Query().Get("include_total")); raw != "" {
			includeTotal = parseTruthyQueryParam(raw)
		}
		discoverRepos := parseTruthyQueryParam(r.URL.Query().Get("discover_repos"))
		resp := map[string]any{
			"messages": []any{},
			"summary":  messageSummary{},
			"offset":   0,
			"limit":    0,
			"has_more": false,
		}
		if includeTotal {
			resp["total"] = 0
		}
		if discoverRepos {
			resp["repo_samples"] = []any{}
			resp["repo_discovery_complete"] = true
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	now := time.Now().UTC()
	q := r.URL.Query()
	includeExpired := strings.EqualFold(q.Get("include_expired"), "true")
	sinceUnix := parseSinceMinutesParam(q.Get("since_minutes"), now)
	if sinceUnix == 0 && strings.TrimSpace(q.Get("window")) != "" {
		if _, dur := parseWindowParam(q.Get("window")); dur > 0 {
			sinceUnix = now.Add(-dur).Unix()
		}
	}
	agentID := strings.TrimSpace(q.Get("agent_id"))
	noRepo := parseTruthyQueryParam(q.Get("no_repo"))
	discoverRepos := parseTruthyQueryParam(q.Get("discover_repos"))
	var beforeCreatedAt int64
	if raw := strings.TrimSpace(q.Get("before_created_at")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "before_created_at must be a positive unix timestamp"})
			return
		}
		beforeCreatedAt = v
	}
	beforeID := strings.TrimSpace(q.Get("before_id"))
	if beforeID != "" && beforeCreatedAt <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "before_id requires before_created_at"})
		return
	}
	excludeRoot := parseTruthyQueryParam(q.Get("exclude_root"))
	repoParam := q.Get("repo")
	if noRepo && strings.TrimSpace(repoParam) != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repo and no_repo cannot both be specified"})
		return
	}
	if agentID != "" && strings.EqualFold(q.Get("inbox"), "true") {
		if noRepo {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no_repo is not supported with inbox=true"})
			return
		}
		if discoverRepos {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "discover_repos is not supported with inbox=true"})
			return
		}
		if beforeCreatedAt > 0 || excludeRoot {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "before_created_at and exclude_root are not supported with inbox=true"})
			return
		}
		limit := 100
		if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
				limit = n
			}
		}
		var unreadOnly *bool
		if raw := strings.TrimSpace(q.Get("unread_only")); raw != "" {
			v := strings.EqualFold(raw, "true")
			unreadOnly = &v
		}
		inbox, err := coordSvc.Inbox(r.Context(), coord.InboxOptions{
			AgentID:        agentID,
			SessionID:      strings.TrimSpace(q.Get("session_id")),
			Repo:           h.canonicalRepoFilter(repoParam),
			TaskRef:        q.Get("task_ref"),
			ThreadID:       q.Get("thread_id"),
			Priority:       q.Get("priority"),
			UnreadOnly:     unreadOnly,
			IncludeExpired: includeExpired,
			Limit:          limit,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		msgs := inbox.Messages
		if msgs == nil {
			msgs = []coord.MessageRecord{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"agent_id":     inbox.AgentID,
			"unread_count": inbox.UnreadCount,
			"messages":     msgs,
			"summary":      summarizeMessages(msgs),
		})
		return
	}

	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 200 {
				n = 200
			}
			limit = n
		}
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			offset = n
		}
	}
	threadID := strings.TrimSpace(q.Get("thread_id"))
	if excludeRoot && threadID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "exclude_root requires thread_id"})
		return
	}
	preserveRoot := threadID != ""
	if raw := strings.TrimSpace(q.Get("preserve_root")); raw != "" {
		preserveRoot = parseTruthyQueryParam(raw)
	}
	includeTotal := false
	strictIncludeTotal := false
	if raw := strings.TrimSpace(q.Get("include_total")); raw != "" {
		includeTotal = parseTruthyQueryParam(raw)
		strictIncludeTotal = includeTotal
	}
	listOpts := coord.MessageListOptions{
		AgentID:         agentID,
		Sender:          strings.TrimSpace(q.Get("sender")),
		Participant:     strings.TrimSpace(q.Get("participant")),
		BroadcastOnly:   parseTruthyQueryParam(q.Get("broadcast")),
		Repo:            repoParam,
		RepoEmptyOnly:   noRepo,
		TaskRef:         q.Get("task_ref"),
		ThreadID:        threadID,
		Priority:        q.Get("priority"),
		Query:           q.Get("q"),
		SinceUnix:       sinceUnix,
		IncludeExpired:  includeExpired,
		PreserveRoot:    preserveRoot,
		ExcludeRoot:     excludeRoot,
		BeforeCreatedAt: beforeCreatedAt,
		BeforeID:        beforeID,
		Offset:          offset,
		Limit:           limit,
	}
	if discoverRepos {
		if threadID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "thread_id is required when discover_repos=true"})
			return
		}
		if strings.TrimSpace(repoParam) != "" || noRepo {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "discover_repos cannot be combined with repo or no_repo"})
			return
		}
		if offset > 0 || beforeCreatedAt > 0 || excludeRoot {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "offset, exclude_root, and before_created_at are not supported with discover_repos=true"})
			return
		}
	}
	var (
		page coord.MessageListPage
		err  error
	)
	if discoverRepos {
		page, err = coordSvc.DiscoverThreadMessages(r.Context(), listOpts)
	} else if strictIncludeTotal {
		page, err = coordSvc.ListMessagesPage(r.Context(), listOpts)
	} else if includeTotal {
		page, err = coordSvc.ListMessagesPageBestEffort(r.Context(), listOpts)
	} else {
		page, err = coordSvc.ListMessagesFeed(r.Context(), listOpts)
	}
	if err != nil {
		switch {
		case errors.Is(err, coord.ErrDeepOffsetBudgetExceeded), errors.Is(err, coord.ErrInvalidThreadDiscovery):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		case errors.Is(err, context.DeadlineExceeded):
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": err.Error()})
		case errors.Is(err, context.Canceled):
			writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": err.Error()})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	msgs := page.Messages
	if msgs == nil {
		msgs = []coord.MessageRecord{}
	}
	resp := map[string]any{
		"messages": msgs,
		"summary":  summarizeMessages(msgs),
		"offset":   page.Offset,
		"limit":    page.Limit,
		"has_more": page.HasMore,
	}
	if discoverRepos {
		samples := page.RepoSamples
		if samples == nil {
			samples = []coord.MessageRecord{}
		}
		complete := page.RepoDiscoveryComplete != nil && *page.RepoDiscoveryComplete
		resp["repo_samples"] = samples
		resp["repo_discovery_complete"] = complete
		if includeTotal && complete {
			resp["total"] = page.Total
		}
	} else {
		if includeTotal {
			resp["total"] = page.Total
		}
		if page.HasMore && len(msgs) > 0 {
			// Emit a filter-preserving keyset continuation cursor from the oldest
			// non-root row on this page so callers can always advance past deep
			// offset budgets in a single pass (offset=0&before_created_at=...&before_id=...).
			// For root-preserving thread pagination, also emit next_exclude_root=true
			// (including on a limit=1 root-only first page without a timestamp cutoff)
			// so continuation pages never duplicate an older root or skip newer replies.
			emittedRoot := false
			foundNonRoot := false
			var (
				cursorCreatedAt int64
				cursorID        string
			)
			for i := len(msgs) - 1; i >= 0; i-- {
				if (preserveRoot || excludeRoot) && threadID != "" && strings.EqualFold(strings.TrimSpace(msgs[i].ID), threadID) {
					emittedRoot = true
					continue
				}
				if msgs[i].CreatedAt > 0 {
					cursorCreatedAt = msgs[i].CreatedAt
					cursorID = msgs[i].ID
					foundNonRoot = true
				}
				break
			}
			if foundNonRoot {
				resp["next_before_created_at"] = cursorCreatedAt
				resp["next_before_id"] = cursorID
				if (preserveRoot || excludeRoot) && threadID != "" {
					resp["next_exclude_root"] = true
				}
			} else if emittedRoot && preserveRoot && threadID != "" {
				resp["next_exclude_root"] = true
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.SendMessageInput
	if err := coord.DecodeSendMessageInput(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.FromAgentID) == "" {
		req.FromAgentID = "owner"
	}
	rec, err := coordSvc.SendMessage(r.Context(), req)
	if err != nil {
		var mismatch *coord.CanonicalRepoMismatchError
		if errors.As(err, &mismatch) {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":                   err.Error(),
				"code":                    "canonical_repo_mismatch",
				"expected_canonical_repo": mismatch.Expected,
				"actual_canonical_repo":   mismatch.Actual,
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleAckMessage(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.AckInput
	if err := coord.DecodeAckInput(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.AgentID) == "" {
		req.AgentID = "owner"
	}
	res, err := coordSvc.AckMessages(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleActivity(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	now := time.Now().UTC()
	q := r.URL.Query()
	repo := h.canonicalRepoFilter(q.Get("repo"))
	status := strings.TrimSpace(q.Get("status"))
	agentID := strings.TrimSpace(q.Get("agent_id"))
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	sinceMin := 0
	if raw := strings.TrimSpace(q.Get("since_minutes")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			sinceMin = n
		}
	}

	activeLeases := make([]coord.LeaseRecord, 0)
	staleLeases := make([]coord.LeaseRecord, 0)
	var recentMessages []coord.MessageRecord
	if coordSvc != nil {
		leaseStatus := "open"
		if strings.EqualFold(q.Get("include_stale"), "false") {
			leaseStatus = "active"
		}
		for _, l := range coordSvc.ListLeases(r.Context(), coord.LeaseFilter{Repo: repo, Status: leaseStatus, Limit: 100}) {
			if l.State == "active" {
				activeLeases = append(activeLeases, l)
			} else if l.State == "stale" {
				staleLeases = append(staleLeases, l)
			}
		}
		recentMessages = coordSvc.ListMessages(r.Context(), coord.MessageListOptions{
			AgentID: agentID,
			Repo:    repo,
			Limit:   30,
		})
	}
	if recentMessages == nil {
		recentMessages = []coord.MessageRecord{}
	}

	resp := map[string]any{
		"generated_at":    now.Format(time.RFC3339),
		"active_leases":   activeLeases,
		"stale_leases":    staleLeases,
		"recent_messages": recentMessages,
	}

	var winDur time.Duration
	if sinceMin > 0 {
		winDur = time.Duration(sinceMin) * time.Minute
	} else {
		winDur = 24 * time.Hour
	}
	var teleSessions []telemetry.AgentSessionSummary
	var coordSessions []coord.SessionSummary

	if h.md != nil && h.md.ControlStore() != nil {
		cs := h.md.ControlStore()
		sessions := cs.AgentSessionSummaries(now, winDur, repo)
		filteredSessions := make([]telemetry.AgentSessionSummary, 0)
		statusLow := strings.ToLower(status)
		for _, ss := range sessions {
			if statusLow != "" && strings.ToLower(ss.Status) != statusLow {
				continue
			}
			filteredSessions = append(filteredSessions, ss)
		}
		teleSessions = filteredSessions
		var sinceUnix int64
		if sinceMin > 0 {
			sinceUnix = now.Add(-time.Duration(sinceMin) * time.Minute).Unix()
		}
		turns, _ := cs.ListTurns(telemetry.TurnFilter{
			Repo:      repo,
			Status:    status,
			SinceUnix: sinceUnix,
			Limit:     limit,
		})
		if turns == nil {
			turns = []telemetry.TurnRecord{}
		}
		resp["sessions"] = filteredSessions
		resp["recent_turns"] = turns
	} else if coordSvc != nil {
		sessions, turns := coordSvc.ListTurnsAndSessions(repo, agentID, status, sinceMin, limit)
		coordSessions = sessions
		resp["sessions"] = sessions
		resp["recent_turns"] = turns
	} else {
		resp["sessions"] = []any{}
		resp["recent_turns"] = []any{}
	}
	activeAgents, agentSummary := h.collectActiveAgents(r.Context(), now, winDur, repo, q.Get("state"), q.Get("q"), 100, teleSessions, coordSessions)
	resp["active_agents"] = activeAgents
	resp["agent_summary"] = agentSummary

	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleSchemaHealth(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawHygiene := strings.TrimSpace(q.Get("storage_hygiene"))
	includeHygiene := rawHygiene == "" || (!strings.EqualFold(rawHygiene, "0") && !strings.EqualFold(rawHygiene, "false"))
	rawRefresh := strings.TrimSpace(q.Get("refresh"))
	forceRefresh := strings.EqualFold(rawRefresh, "1") || strings.EqualFold(rawRefresh, "true")

	var hygiene *telemetry.StorageHygieneReport
	if includeHygiene {
		if forceRefresh {
			hygiene = h.cachedStorageHygiene(r.Context(), true)
			if err := r.Context().Err(); err != nil {
				status := http.StatusRequestTimeout
				if errors.Is(err, context.DeadlineExceeded) {
					status = http.StatusGatewayTimeout
				}
				writeJSON(w, status, map[string]string{"error": err.Error()})
				return
			}
		} else {
			hygiene = h.cachedStorageHygieneStaleWhileRevalidate()
		}
	}

	var warnings []telemetry.StorageWarning
	if hygiene != nil {
		warnings = hygiene.Warnings
	}
	if h.md != nil && h.md.ControlStore() != nil {
		rep := h.md.ControlStore().SchemaHealth()
		rep.StorageWarnings = warnings
		rep.StorageHygiene = hygiene
		writeJSON(w, http.StatusOK, rep)
		return
	}
	rep := telemetry.SchemaHealthReport{
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		StorageWarnings: warnings,
		StorageHygiene:  hygiene,
	}
	if coordSvc := h.coordService(); coordSvc != nil {
		st := coordSvc.IndexStats()
		rep.IndexedQueries = st.IndexedQueries
		rep.FullScanQueries = st.FullScanQueries
		if total := st.IndexedQueries + st.FullScanQueries; total > 0 {
			rep.IndexHitRatePct = float64(st.IndexedQueries) * 100.0 / float64(total)
		}
		rep.BackfilledIndexes = st.BackfilledIndexes
		rep.Collections = coordSvc.InspectCollections()
	}
	writeJSON(w, http.StatusOK, rep)
}

func parseTraceTimestampParam(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
		if sec < 0 {
			return 0, strconv.ErrRange
		}
		return time.Unix(sec, 0).UTC().UnixNano(), nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC().UnixNano(), nil
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UTC().UnixNano(), nil
	}
	return 0, strconv.ErrSyntax
}

func parseTraceWindowParam(raw string) (string, time.Duration, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "24h", 24 * time.Hour, true
	}
	switch s {
	case "1h":
		return "1h", time.Hour, true
	case "24h":
		return "24h", 24 * time.Hour, true
	case "7d":
		return "7d", 7 * 24 * time.Hour, true
	case "30d":
		return "30d", 30 * 24 * time.Hour, true
	default:
		return "", 0, false
	}
}

func (h *Handler) handleListTraces(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sinceNs, err := parseTraceTimestampParam(q.Get("since"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid since parameter (expected unix seconds or RFC3339)"})
		return
	}
	untilNs, err := parseTraceTimestampParam(q.Get("until"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid until parameter (expected unix seconds or RFC3339)"})
		return
	}
	winLabel := ""
	var winDur time.Duration
	if winRaw := strings.TrimSpace(q.Get("window")); winRaw != "" {
		var ok bool
		winLabel, winDur, ok = parseTraceWindowParam(winRaw)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid window parameter (expected 1h|24h|7d|30d)"})
			return
		}
		if sinceNs == 0 {
			sinceNs = time.Now().UTC().Add(-winDur).UnixNano()
		} else {
			winLabel = ""
		}
	}
	if sinceNs > 0 && untilNs > 0 && sinceNs > untilNs {
		if winLabel != "" { // an old page that the window has moved past
			writeJSON(w, http.StatusOK, map[string]any{"enabled": h.traceStoreRef() != nil, "traces": []traces.TraceSummary{}, "total_traces": 0})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "since must be <= until"})
		return
	}

	limit := traces.DefaultTraceLimit
	if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
		n, err := strconv.Atoi(rawLim)
		if err != nil || n <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid limit parameter"})
			return
		}
		if n > traces.MaxTraceLimit {
			n = traces.MaxTraceLimit
		}
		limit = n
	}

	offset := 0
	if rawOff := strings.TrimSpace(q.Get("offset")); rawOff != "" {
		n, err := strconv.Atoi(rawOff)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid offset parameter"})
			return
		}
		offset = n
	}

	ts := h.traceStoreRef()
	if ts == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":       false,
			"traces":        []traces.TraceSummary{},
			"total_traces":  0,
			"scanned_spans": 0,
			"truncated":     false,
		})
		return
	}

	hideInternal := false
	if raw := strings.TrimSpace(q.Get("include_internal")); raw != "" {
		include, err := strconv.ParseBool(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid include_internal parameter (expected 0 or 1)"})
			return
		}
		hideInternal = !include
	}
	scope := h.traceScopeForRequest(r)
	listQuery := traces.ListTracesQuery{
		AgentID:   strings.TrimSpace(q.Get("agent_id")),
		SessionID: strings.TrimSpace(q.Get("session_id")),
		Repo:      h.canonicalRepoFilter(q.Get("repo")),
		Client:    strings.TrimSpace(q.Get("client")),
		Model:     strings.TrimSpace(q.Get("model")),
		ToolName:  strings.TrimSpace(q.Get("tool_name")),
		Status:    strings.TrimSpace(q.Get("status")),
		SinceNs:   sinceNs,
		UntilNs:   untilNs,
		Query:     strings.TrimSpace(q.Get("q")),
		Limit:     limit,
		Offset:    offset,
		Scope:     scope,

		HideInternal: hideInternal,
		AfterTraceID: strings.TrimSpace(q.Get("after")),
		Snippets:     true,
	}
	listQuery.AgentSessions = h.agentSessions(r, listQuery.AgentID, scope)
	cacheKey := makeTracesCacheKey(r.Context(), ts, listQuery, winLabel)
	payload, _, err := h.tracesCache.getOrLoad(r.Context(), cacheKey, func(loadCtx context.Context) ([]byte, error) {
		execQuery := listQuery
		if winLabel != "" && winDur > 0 {
			execQuery.SinceNs = time.Now().UTC().Add(-winDur).UnixNano()
		}
		res, lErr := ts.ListTraces(loadCtx, execQuery)
		if lErr != nil {
			return nil, lErr
		}
		body := map[string]any{
			"enabled":       true,
			"traces":        h.titleTraces(res.Traces, coordinationScope(loadCtx, scope)),
			"total_traces":  res.TotalTraces,
			"total_partial": res.TotalPartial,
			"scanned_spans": res.ScannedSpans,
			"truncated":     res.Truncated,
			"has_more":      res.HasMore,
			"search":        res.Search,
		}
		if res.OlderUntil != "" {
			body["older_until"] = res.OlderUntil
			if res.OlderAfter != "" {
				body["older_after"] = res.OlderAfter
			}
		}
		if res.ExecutionPath != "" {
			body["execution_path"] = res.ExecutionPath
		}
		return jsoncodec.Marshal(body)
	})
	if err != nil {
		h.logHTTPError(r, http.StatusInternalServerError, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (h *Handler) handleGetTraceTree(w http.ResponseWriter, r *http.Request, traceID string) {
	ts := h.traceStoreRef()
	if ts == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":  false,
			"trace_id": traceID,
			"roots":    []*traces.SpanNode{},
		})
		return
	}
	read := ts.GetTraceTree
	if r.URL.Query().Get("view") == "turns" {
		read = ts.GetTraceTurns
	}
	tree, found, err := read(r.Context(), traceID, h.traceScopeForRequest(r))
	if err != nil {
		h.logHTTPError(r, http.StatusInternalServerError, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !found || tree == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "trace not found"})
		return
	}
	if r.URL.Query().Get("payloads") == "0" {
		tree.OmitPayloads()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":             true,
		"trace_id":            tree.TraceID,
		"roots":               tree.Roots,
		"span_count":          tree.SpanCount,
		"start_ns":            tree.StartNs,
		"end_ns":              tree.EndNs,
		"duration_ms":         tree.DurationMs,
		"input_tokens":        tree.InputTokens,
		"output_tokens":       tree.OutputTokens,
		"reasoning_tokens":    tree.ReasoningTokens,
		"cache_read_tokens":   tree.CacheReadTokens,
		"cache_create_tokens": tree.CacheCreateTokens,
		"cost_usd":            tree.CostUSD,
		"cost_estimated":      tree.CostEstimated,
		"error_count":         tree.ErrorCount,
		"has_cycles":          tree.HasCycles,
	})
}

// handleGetTraceSpan returns one span with its payloads. A span outside the
// caller's scope gets the same 404 as one that does not exist.
func (h *Handler) handleGetTraceSpan(w http.ResponseWriter, r *http.Request, traceID, spanID string) {
	ts := h.traceStoreRef()
	if ts == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "trace_id": traceID})
		return
	}
	span, found, err := ts.GetSpanScoped(r.Context(), traceID, spanID, h.traceScopeForRequest(r))
	if err != nil {
		h.logHTTPError(r, http.StatusInternalServerError, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "span not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "trace_id": traceID, "span": span})
}

func (h *Handler) handleTraceRollups(w http.ResponseWriter, r *http.Request) {
	query, winLabel, ok := h.parseRollupQuery(w, r)
	if !ok {
		return
	}
	ts := h.traceStoreRef()
	if ts == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":             false,
			"window":              winLabel,
			"total_spans":         0,
			"total_traces":        0,
			"error_spans":         0,
			"input_tokens":        0,
			"output_tokens":       0,
			"reasoning_tokens":    0,
			"cache_read_tokens":   0,
			"cache_create_tokens": 0,
			"cache_hit_pct":       0,
			"cost_usd":            0,
			"p50_latency_ms":      0,
			"p95_latency_ms":      0,
			"latency_samples":     0,
			"top_errors":          []traces.ErrorGroup{},
			"truncated":           false,
		})
		return
	}

	query.AgentSessions = h.agentSessions(r, query.AgentID, query.Scope)
	roll, err := ts.ComputeRollups(r.Context(), query)
	if err != nil {
		h.logHTTPError(r, http.StatusInternalServerError, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	body := map[string]any{
		"enabled":             true,
		"window":              winLabel,
		"total_spans":         roll.TotalSpans,
		"total_traces":        roll.TotalTraces,
		"error_spans":         roll.ErrorSpans,
		"input_tokens":        roll.InputTokens,
		"output_tokens":       roll.OutputTokens,
		"reasoning_tokens":    roll.ReasoningTokens,
		"cache_read_tokens":   roll.CacheReadTokens,
		"cache_create_tokens": roll.CacheCreateTokens,
		"cache_hit_pct":       roll.CacheHitPct,
		"cost_usd":            roll.CostUSD,
		"p50_latency_ms":      roll.P50LatencyMs,
		"p95_latency_ms":      roll.P95LatencyMs,
		"latency_samples":     roll.LatencySamples,
		"top_errors":          roll.TopErrors,
		"truncated":           roll.Truncated,
		"columnar_agg_used":   roll.ColumnarAggUsed,
		"doc_fetches":         roll.DocFetches,
		"execution_path":      roll.ExecutionPath,
		"metric_paths":        roll.MetricPaths,
		"latency_error_pct":   roll.LatencyErrorPct,
		"covered_to":          roll.CoveredTo,
		"complete":            roll.Complete,
	}
	if roll.CostEstimated {
		body["cost_estimated"] = true
	}
	if roll.CoveredFrom != "" {
		body["covered_from"] = roll.CoveredFrom
	}
	writeJSON(w, http.StatusOK, body)
}

// parseRollupQuery reads the parameters that rollups and time series share. It
// answers a bad request itself and then returns ok=false.
func (h *Handler) parseRollupQuery(w http.ResponseWriter, r *http.Request) (query traces.RollupQuery, window string, ok bool) {
	q := r.URL.Query()
	fail := func(msg string) (traces.RollupQuery, string, bool) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return traces.RollupQuery{}, "", false
	}
	winLabel, winDur, ok := parseTraceWindowParam(q.Get("window"))
	if !ok {
		return fail("invalid window parameter (expected 1h|24h|7d|30d)")
	}
	sinceNs, err := parseTraceTimestampParam(q.Get("since"))
	if err != nil {
		return fail("invalid since parameter (expected unix seconds or RFC3339)")
	}
	untilNs, err := parseTraceTimestampParam(q.Get("until"))
	if err != nil {
		return fail("invalid until parameter (expected unix seconds or RFC3339)")
	}
	if sinceNs > 0 && untilNs > 0 && sinceNs > untilNs {
		return fail("since must be <= until")
	}
	return traces.RollupQuery{
		Window:    winDur,
		SinceNs:   sinceNs,
		UntilNs:   untilNs,
		Repo:      h.canonicalRepoFilter(q.Get("repo")),
		Client:    strings.TrimSpace(q.Get("client")),
		Model:     strings.TrimSpace(q.Get("model")),
		AgentID:   strings.TrimSpace(q.Get("agent_id")),
		SessionID: strings.TrimSpace(q.Get("session_id")),
		Scope:     h.traceScopeForRequest(r),
	}, winLabel, true
}

func (h *Handler) handleTraceTimeseries(w http.ResponseWriter, r *http.Request) {
	query, _, ok := h.parseRollupQuery(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	ts := h.traceStoreRef()
	if ts == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "step": q.Get("step"), "group_by": q.Get("group_by"), "series": []traces.TimeseriesSeries{}})
		return
	}
	res, err := ts.ComputeTimeseries(r.Context(), traces.TimeseriesQuery{RollupQuery: query, Step: q.Get("step"), GroupBy: q.Get("group_by"), TopBy: q.Get("top_by")})
	if errors.Is(err, traces.ErrInvalidQuery) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		h.logHTTPError(r, http.StatusInternalServerError, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Enabled bool `json:"enabled"`
		traces.Timeseries
	}{true, res})
}
