package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	randv2 "math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	ColAgentTurns = "agent_turns"
	ColMCPEvents  = "mcp_events"
	ColRepoUsage  = "repo_usage"
)

// TurnInput is the payload for register_turn.
type TurnInput struct {
	AgentID      string   `json:"agent_id"`
	SessionID    string   `json:"session_id"`
	Host         string   `json:"host,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	TaskRef      string   `json:"task_ref,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	Status       string   `json:"status,omitempty"` // working | blocked | done | failed | idle
	Summary      string   `json:"summary,omitempty"`
	Lane         string   `json:"lane,omitempty"`
	CurrentWork  string   `json:"current_work,omitempty"`
	WorkSummary  string   `json:"work_summary,omitempty"`
	NextSteps    []string `json:"next_steps,omitempty"`
	NextStepsSet bool     `json:"-"`
	ToolsUsed    []string `json:"tools_used,omitempty"`
	FilesTouched []string `json:"files_touched,omitempty"`
	NextAction   string   `json:"next_action,omitempty"`
}

// TurnRecord is a persisted agent turn in control.db.
type TurnRecord struct {
	ID           string   `json:"id"`
	AgentID      string   `json:"agent_id"`
	SessionID    string   `json:"session_id"`
	Host         string   `json:"host,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	TaskRef      string   `json:"task_ref,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	Status       string   `json:"status"`
	Summary      string   `json:"summary"`
	Lane         string   `json:"lane,omitempty"`
	CurrentWork  string   `json:"current_work,omitempty"`
	WorkSummary  string   `json:"work_summary,omitempty"`
	NextSteps    []string `json:"next_steps,omitempty"`
	ToolsUsed    []string `json:"tools_used,omitempty"`
	FilesTouched []string `json:"files_touched,omitempty"`
	NextAction   string   `json:"next_action,omitempty"`
	CreatedAt    int64    `json:"created_at"` // unix seconds
	CreatedAtISO string   `json:"created_at_iso"`
}

// EventInput captures passive telemetry for one MCP tool invocation.
type EventInput struct {
	Tool               string   `json:"tool"`
	Repo               string   `json:"repo,omitempty"`
	Repos              []string `json:"repos,omitempty"`
	AgentID            string   `json:"agent_id,omitempty"`
	SessionID          string   `json:"session_id,omitempty"`
	TransportSessionID string   `json:"transport_session_id,omitempty"`
	Host               string   `json:"host,omitempty"`
	ClientName         string   `json:"client_name,omitempty"`
	ClientVersion      string   `json:"client_version,omitempty"`
	Harness            string   `json:"harness,omitempty"`
	UserAgent          string   `json:"user_agent,omitempty"`
	Model              string   `json:"model,omitempty"`
	Mode               string   `json:"mode,omitempty"`
	QueryPreview       string   `json:"query_preview,omitempty"`
	ArgsSanitized      string   `json:"args_sanitized,omitempty"`
	ResponsePreview    string   `json:"response_preview,omitempty"`
	RequestBytes       int      `json:"request_bytes,omitempty"`
	ResponseBytes      int      `json:"response_bytes,omitempty"`
	EstReqTokens       int      `json:"est_req_tokens,omitempty"`
	EstRespTokens      int      `json:"est_resp_tokens,omitempty"`
	LatencyMs          int64    `json:"latency_ms"`
	Hits               int      `json:"hits,omitempty"`
	ZeroHits           bool     `json:"zero_hits,omitempty"`
	Truncated          bool     `json:"truncated,omitempty"`
	FallbackNote       string   `json:"fallback_note,omitempty"`
	IsError            bool     `json:"is_error,omitempty"`
	ErrorType          string   `json:"error_type,omitempty"`
	ErrorMsg           string   `json:"error_msg,omitempty"`
}

// EventRecord is a persisted MCP tool call event.
type EventRecord struct {
	ID                 string   `json:"id"`
	Tool               string   `json:"tool"`
	Repo               string   `json:"repo,omitempty"`
	Repos              []string `json:"repos,omitempty"`
	AgentID            string   `json:"agent_id,omitempty"`
	SessionID          string   `json:"session_id,omitempty"`
	TransportSessionID string   `json:"transport_session_id,omitempty"`
	Host               string   `json:"host,omitempty"`
	ClientName         string   `json:"client_name,omitempty"`
	ClientVersion      string   `json:"client_version,omitempty"`
	Harness            string   `json:"harness,omitempty"`
	UserAgent          string   `json:"user_agent,omitempty"`
	Model              string   `json:"model,omitempty"`
	Mode               string   `json:"mode,omitempty"`
	QueryPreview       string   `json:"query_preview,omitempty"`
	ArgsSanitized      string   `json:"args_sanitized,omitempty"`
	ResponsePreview    string   `json:"response_preview,omitempty"`
	RequestBytes       int      `json:"request_bytes,omitempty"`
	ResponseBytes      int      `json:"response_bytes,omitempty"`
	EstReqTokens       int      `json:"est_req_tokens,omitempty"`
	EstRespTokens      int      `json:"est_resp_tokens,omitempty"`
	LatencyMs          int64    `json:"latency_ms"`
	Hits               int      `json:"hits,omitempty"`
	ZeroHits           bool     `json:"zero_hits,omitempty"`
	Truncated          bool     `json:"truncated,omitempty"`
	FallbackNote       string   `json:"fallback_note,omitempty"`
	IsError            bool     `json:"is_error,omitempty"`
	ErrorType          string   `json:"error_type,omitempty"`
	ErrorMsg           string   `json:"error_msg,omitempty"`
	CreatedAt          int64    `json:"created_at"`
	CreatedAtISO       string   `json:"created_at_iso"`
}

// EventFilter filters ListEvents queries for evaluation and debugging.
type EventFilter struct {
	Tool         string
	Repo         string
	AgentID      string
	SessionID    string
	ErrorType    string
	ClientName   string
	Model        string
	Query        string
	ErrorsOnly   bool
	ZeroHitsOnly bool
	MinLatencyMs int64
	SinceUnix    int64
	Limit        int
}

// RepoUsage tracks durable last-used and query counts per repository.
type RepoUsage struct {
	Repo         string `json:"repo"`
	LastUsedAt   int64  `json:"last_used_at"`
	TotalQueries int64  `json:"total_queries"`
	LastAgentID  string `json:"last_agent_id,omitempty"`
	LastTool     string `json:"last_tool,omitempty"`
	UpdatedAt    int64  `json:"updated_at"`
}

// TurnFilter filters ListTurns queries.
type TurnFilter struct {
	Repo      string
	AgentID   string
	Status    string
	Query     string
	SinceUnix int64
	Limit     int
}

// AgentSessionSummary summarizes one active or recent agent session.
type AgentSessionSummary struct {
	AgentID      string `json:"agent_id"`
	SessionID    string `json:"session_id"`
	Host         string `json:"host,omitempty"`
	Repo         string `json:"repo,omitempty"`
	TaskRef      string `json:"task_ref,omitempty"`
	Status       string `json:"status"`
	Summary      string `json:"summary,omitempty"`
	NextAction   string `json:"next_action,omitempty"`
	LastSeenAt   int64  `json:"last_seen_at"`
	LastSeenISO  string `json:"last_seen_iso"`
	TurnCount    int    `json:"turn_count"`
	MCPCallCount int    `json:"mcp_call_count"`
}

// DashboardOverview aggregates top-level fleet KPIs.
type DashboardOverview struct {
	ActiveAgents15m    int             `json:"active_agents_15m"`
	ActiveAgents24h    int             `json:"active_agents_24h"`
	Turns24h           int             `json:"turns_24h"`
	Queries24h         int             `json:"queries_24h"`
	Errors24h          int             `json:"errors_24h"`
	ErrorRatePct24h    float64         `json:"error_rate_pct_24h"`
	ZeroHitQueries24h  int             `json:"zero_hit_queries_24h"`
	FallbackQueries24h int             `json:"fallback_queries_24h"`
	P50LatencyMs24h    int64           `json:"p50_latency_ms_24h"`
	P95LatencyMs24h    int64           `json:"p95_latency_ms_24h"`
	TotalReqTokens24h  int64           `json:"total_req_tokens_24h"`
	TotalRespTokens24h int64           `json:"total_resp_tokens_24h"`
	ToolCounts24h      map[string]int  `json:"tool_counts_24h"`
	ToolBreakdown      []ToolMetrics   `json:"tool_breakdown,omitempty"`
	FailureGroups      []FailureGroup  `json:"failure_groups,omitempty"`
	ClientBreakdown    []ClientMetrics `json:"client_breakdown,omitempty"`
	ModelBreakdown     []ModelMetrics  `json:"model_breakdown,omitempty"`
}

// ControlStore stores agent turns, passive MCP events, and per-repo usage in a
// dedicated TreeDB database (control.db).
type ControlStore struct {
	dir        string
	backend    *backenddb.DB
	closeDB    func() error
	dbStats    func() map[string]string
	manager    *collections.CollectionManager
	durableLog bool

	turnsCol  *collections.Collection
	eventsCol *collections.Collection
	usageCol  *collections.Collection
	trendsCol *collections.Collection
	coord     *coord.Service

	mu                  sync.RWMutex // RLock for all active operations; Lock ONLY for Close()
	writeMu             sync.RWMutex // writer-only gate (NEVER taken by dashboard readers): RLock for mutations, Lock for syncDurable conflict escalation / MaintainTextIndexes
	eventsMu            sync.RWMutex // narrow per-collection lock for mcp_events reads vs mutations
	turnsMu             sync.RWMutex // narrow per-collection lock for agent_turns reads vs mutations
	usageMu             sync.RWMutex // narrow per-collection lock for repo_usage reads vs mutations
	trendsMu            sync.RWMutex // narrow per-collection lock for storage_trends reads vs mutations
	compactMu           sync.Mutex   // serializes explicit CompactIfNeeded / MaintainTextIndexes (lock order: compactMu -> mu -> writeMu -> collectionMu -> syncMu)
	syncMu              sync.Mutex   // serializes FlushAll + Checkpoint without holding mu.Lock()
	closed              bool
	closeSyncErr        error // non-nil if Close failed to flush/checkpoint before shutting down
	idxStats            telemetryIndexStats
	turnsCount          atomic.Int64
	eventsCount         atomic.Int64
	usageCount          atomic.Int64
	trendsCount         atomic.Int64
	leafPackUnsupported atomic.Bool
	// compactStorageFn replaces manager.CompactStorage in tests; nil otherwise.
	compactStorageFn    func(context.Context, collections.CompactStorageOptions) (collections.CompactStorageStats, error)
	repoCanonicalizer   atomic.Pointer[func(string) string]
	repoAliasesResolver atomic.Pointer[func(string) []string]
}

// OpenControlStore opens or creates the TreeDB control store at dir.
func OpenControlStore(dir string) (*ControlStore, error) {
	return OpenControlStoreWithNotify(dir, nil)
}

// OpenControlStoreWithNotify opens or creates the TreeDB control store at dir
// and optionally delivers asynchronous TreeDB background errors to notifyError.
func OpenControlStoreWithNotify(dir string, notifyError func(error)) (*ControlStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("telemetry: control_db_dir is required")
	}
	dbDir := filepath.Join(dir, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return nil, fmt.Errorf("telemetry: create dir: %w", err)
	}
	persisted, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile(dbDir)
	if err != nil {
		return nil, fmt.Errorf("telemetry: load durability profile %q: %w", dbDir, err)
	}
	profile := treedb.ProfileCommandWALDurable
	if hasPersisted && string(persisted) == string(treedb.ProfileNoWALFast) {
		profile = treedb.ProfileNoWALFast
	}
	opts := buildControlStoreTreeDBOptionsForProfile(profile, dbDir)
	if notifyError != nil {
		opts.NotifyError = func(err error) {
			if err != nil {
				notifyError(err)
			}
		}
	}

	backend, closeFn, statsFn, err := treedb.OpenBackendWithCachedLeafLogStats(opts)
	if err != nil {
		return nil, fmt.Errorf("telemetry: open treedb %q: %w", dbDir, err)
	}
	mgr := collections.NewCollectionManager(backend)
	cs := &ControlStore{
		dir:        dir,
		backend:    backend,
		closeDB:    closeFn,
		dbStats:    statsFn,
		manager:    mgr,
		durableLog: profile == treedb.ProfileCommandWALDurable,
	}
	if err := cs.ensureCollections(); err != nil {
		_ = cs.Close()
		return nil, err
	}
	coordSvc, err := coord.OpenOnManager(mgr, cs.SyncDurable, false)
	if err != nil {
		_ = cs.Close()
		return nil, err
	}
	coordSvc.SetWriteFence(&cs.writeMu)
	coordSvc.SetExclusiveWriteLocker(func() func() {
		cs.writeMu.Lock()
		return cs.writeMu.Unlock
	})
	cs.coord = coordSvc
	return cs, nil
}

func buildControlStoreTreeDBOptions(dbDir string) treedb.Options {
	return buildControlStoreTreeDBOptionsForProfile(treedb.ProfileCommandWALDurable, dbDir)
}

func buildControlStoreTreeDBOptionsForProfile(profile treedb.Profile, dbDir string) treedb.Options {
	opts := treedb.OptionsForSemantic(profile, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	// Bound per-DB read caches for ~200 MiB control-db to a 32 MiB combined
	// ceiling (16 MiB leaf pages + 16 MiB grouped value-log frames) instead of
	// TreeDB's 384 MiB semantic default.
	opts.LeafPageReadCacheEntries = 4096
	opts.ValueLog.GroupedFrameCacheEntries = 512
	opts.ValueLog.GroupedFrameCacheMaxBytes = 16 << 20
	return opts
}

// Coord returns the shared agent messaging, lease, and coordination service backed by control.db.
func (c *ControlStore) Coord() *coord.Service {
	if c == nil {
		return nil
	}
	return c.coord
}

// CollectionManager returns the underlying TreeDB CollectionManager for control.db
// so sibling control-plane stores (such as auto-review state) can attach without
// opening a second read-write handle on control.db.
func (c *ControlStore) CollectionManager() *collections.CollectionManager {
	if c == nil {
		return nil
	}
	return c.manager
}

// WriteMutex returns ControlStore's writer-only RWMutex fence so attached
// control-plane collections acquire RLock around mutations while CompactIfNeeded
// holds Lock (matching coord.Service.SetWriteFence). Callers MUST release RLock
// before invoking SyncDurable.
func (c *ControlStore) WriteMutex() *sync.RWMutex {
	if c == nil {
		return nil
	}
	return &c.writeMu
}

// SetRepoCanonicalizer registers a thread-safe repository canonicalizer on
// ControlStore and propagates it to the embedded coord.Service if present.
func (c *ControlStore) SetRepoCanonicalizer(fn func(string) string) {
	if c == nil {
		return
	}
	if fn == nil {
		c.repoCanonicalizer.Store(nil)
	} else {
		c.repoCanonicalizer.Store(&fn)
	}
	if c.coord != nil {
		c.coord.SetRepoCanonicalizer(fn)
	}
}

// SetRepoAliasesResolver registers a thread-safe repository alias resolver on
// ControlStore and propagates it to the embedded coord.Service if present.
func (c *ControlStore) SetRepoAliasesResolver(fn func(string) []string) {
	if c == nil {
		return
	}
	if fn == nil {
		c.repoAliasesResolver.Store(nil)
	} else {
		c.repoAliasesResolver.Store(&fn)
	}
	if c.coord != nil {
		c.coord.SetRepoAliasesResolver(fn)
	}
}

func (c *ControlStore) canonicalizeRepo(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if c != nil {
		if fnPtr := c.repoCanonicalizer.Load(); fnPtr != nil && *fnPtr != nil {
			if canon := strings.TrimSpace((*fnPtr)(trimmed)); canon != "" {
				return canon
			}
		}
	}
	return trimmed
}

func (c *ControlStore) repoAliases(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	canon := c.canonicalizeRepo(trimmed)
	seen := make(map[string]struct{}, 4)
	out := make([]string, 0, 4)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	add(canon)
	add(trimmed)
	if c != nil {
		if fnPtr := c.repoAliasesResolver.Load(); fnPtr != nil && *fnPtr != nil {
			for _, a := range (*fnPtr)(canon) {
				add(a)
			}
			if !strings.EqualFold(trimmed, canon) {
				for _, a := range (*fnPtr)(trimmed) {
					add(a)
				}
			}
		}
	}
	return out
}

func (c *ControlStore) repoMatchKeys(raw string) []string {
	aliases := c.repoAliases(raw)
	if len(aliases) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(aliases))
	out := make([]string, 0, len(aliases))
	for _, a := range aliases {
		low := strings.ToLower(strings.TrimSpace(a))
		if low == "" {
			continue
		}
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, low)
	}
	return out
}

func (c *ControlStore) repoMatchesKeys(recordRepo string, matchKeys []string) bool {
	if len(matchKeys) == 0 {
		return true
	}
	recLow := strings.ToLower(strings.TrimSpace(recordRepo))
	if recLow == "" {
		return false
	}
	for _, k := range matchKeys {
		if recLow == k {
			return true
		}
	}
	if canonLow := strings.ToLower(c.canonicalizeRepo(recordRepo)); canonLow != "" && canonLow != recLow {
		for _, k := range matchKeys {
			if canonLow == k {
				return true
			}
		}
	}
	return false
}

func (c *ControlStore) canonicalizeReposSlice(in []string, maxItems, maxRunes int) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), maxItems))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		t := trimRunes(c.canonicalizeRepo(s), maxRunes)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, t)
		if len(out) >= maxItems {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (c *ControlStore) eventMatchesRepoKeys(rec EventRecord, wantKeys []string) bool {
	if c.repoMatchesKeys(rec.Repo, wantKeys) {
		return true
	}
	for _, r := range rec.Repos {
		if c.repoMatchesKeys(r, wantKeys) {
			return true
		}
	}
	return false
}

func (c *ControlStore) overviewDocMatchesRepoKeys(rec eventOverviewDoc, wantKeys []string) bool {
	if c.repoMatchesKeys(rec.Repo, wantKeys) {
		return true
	}
	for _, r := range rec.Repos {
		if c.repoMatchesKeys(r, wantKeys) {
			return true
		}
	}
	return false
}

func (c *ControlStore) ensureCollections() error {
	metas := []*collections.CollectionMeta{
		{
			Name: ColAgentTurns,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
				{Name: "session_id", Field: "session_id", ValueType: collections.IndexValueString},
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "status", Field: "status", ValueType: collections.IndexValueString},
				{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name:            store.TextIndexName,
				Version:         collections.TextIndexVersionV2,
				Analyzer:        store.TextAnalyzer,
				AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions:  false,
				Fields: []collections.TextIndexField{
					{Field: "summary", Weight: 3.0},
					{Field: "task_ref", Weight: 2.0},
					{Field: "agent_id", Weight: 1.5},
					{Field: "repo", Weight: 1.5},
					{Field: "host", Weight: 1.0},
				},
			}},
		},
		{
			Name: ColMCPEvents,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "tool", Field: "tool", ValueType: collections.IndexValueString},
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "repos", Field: "repos", ValueType: collections.IndexValueString, MultiKey: true},
				{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
				{Name: "session_id", Field: "session_id", ValueType: collections.IndexValueString},
				{Name: "error_type", Field: "error_type", ValueType: collections.IndexValueString},
				{Name: "client_name", Field: "client_name", ValueType: collections.IndexValueString},
				{Name: "model", Field: "model", ValueType: collections.IndexValueString},
				{Name: "is_error", Field: "is_error", ValueType: collections.IndexValueBool},
				{Name: "zero_hits", Field: "zero_hits", ValueType: collections.IndexValueBool},
				{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColRepoUsage,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
		},
	}

	opened := make(map[string]*collections.Collection, len(metas))
	for _, meta := range metas {
		col, err := c.manager.OpenCollection(meta.Name)
		if errors.Is(err, collections.ErrCollectionNotFound) {
			if _, err := c.manager.CreateCollection(meta); err != nil {
				return fmt.Errorf("telemetry: create collection %q: %w", meta.Name, err)
			}
			col, err = c.manager.OpenCollection(meta.Name)
		}
		if err != nil {
			return fmt.Errorf("telemetry: open collection %q: %w", meta.Name, err)
		}
		if err := ensureControlIndexes(col, meta.Name, meta.Indexes, &c.idxStats); err != nil {
			return fmt.Errorf("telemetry: reconcile indexes for %q: %w", meta.Name, err)
		}
		opened[meta.Name] = col
	}
	c.turnsCol = opened[ColAgentTurns]
	c.eventsCol = opened[ColMCPEvents]
	c.usageCol = opened[ColRepoUsage]
	c.turnsCount.Store(countDocs(c.turnsCol))
	c.eventsCount.Store(countDocs(c.eventsCol))
	c.usageCount.Store(countDocs(c.usageCol))

	// Open storage_trends if already present on disk; otherwise defer creation
	// lazily until the first RecordStorageTrend call so existing control-db
	// instances without storage_trends open cleanly.
	if col, err := c.manager.OpenCollection(ColStorageTrends); err == nil {
		c.trendsCol = col
		c.trendsCount.Store(countDocs(col))
	} else if !errors.Is(err, collections.ErrCollectionNotFound) {
		return fmt.Errorf("telemetry: open collection %q: %w", ColStorageTrends, err)
	}
	return nil
}

func countDocs(col *collections.Collection) int64 {
	if col == nil {
		return 0
	}
	var n int64
	_ = forEachDoc(col, func(_, _ []byte) error {
		n++
		return nil
	})
	return n
}

// Close flushes, checkpoints, and closes the control store.
func (c *ControlStore) Close() error {
	if c == nil {
		return nil
	}
	// Close coord before acquiring c.mu.Lock() to preserve strict lock order
	// (coord -> ControlStore) and prevent AB-BA deadlock when an in-flight
	// coord flush calls c.SyncDurable().
	if c.coord != nil {
		c.coord.Close()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var errs []error
	var syncErrs []error
	if c.manager != nil {
		if err := c.checkpointDurableOnce(); err != nil {
			errs = append(errs, err)
			syncErrs = append(syncErrs, err)
		}
		if err := c.manager.Close(); err != nil {
			errs = append(errs, err)
			syncErrs = append(syncErrs, err)
		}
	}
	if c.closeDB != nil {
		if err := c.closeDB(); err != nil {
			errs = append(errs, err)
			syncErrs = append(syncErrs, err)
		}
	}
	if len(syncErrs) > 0 {
		c.closeSyncErr = fmt.Errorf("telemetry: control store closed without durable sync: %w", errors.Join(syncErrs...))
	}
	return errors.Join(errs...)
}

// SyncDurable ensures crash durability for pending control-plane writes without
// acquiring c.mu.Lock(), so concurrent dashboard/event readers and writes are
// never stalled. Under ProfileCommandWALDurable it uses a CommandWAL
// write-concern sync barrier instead of forcing a full multi-file Checkpoint;
// under ProfileNoWALFast it flushes all collections and runs a backend Checkpoint.
func (c *ControlStore) SyncDurable() error {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.syncDurable()
}

// syncDurable serializes durable sync barriers under syncMu while callers hold
// c.mu.RLock(), never blocking concurrent readers or fast collection writes.
// If an optimistic sync hits a retriable root-publish conflict under heavy
// concurrent multi-collection writes, it escalates once under the writer-only
// writeMu fence (strict lock order: mu -> writeMu -> syncMu; dashboard readers
// remain unblocked).
func (c *ControlStore) syncDurable() error {
	if c.closed {
		return c.closeSyncErr
	}
	err := c.syncDurableOnce()
	if err != nil && isRetriableRootPublishErr(err) {
		c.writeMu.Lock()
		err = c.syncDurableOnce()
		c.writeMu.Unlock()
	}
	return err
}

// syncDurableOnce runs a CommandWAL write-concern sync barrier under syncMu
// when c.durableLog is enabled, or falls back to checkpointDurableOnce when
// opened without a durable command WAL.
//
// Note: CollectionManager.SyncForStandaloneWriteConcern returns
// physicalSync=false, err=nil when the applied CommandWAL prefix is already
// durable on disk (for example after a synchronous DurabilityDurable flush or
// when no new commands were appended since the previous sync) and already falls
// back to Checkpoint internally when CommandWAL is disabled. Do not treat
// physicalSync=false as a failure to fall back to Checkpoint, or every
// already-durable write / idle sync would trigger a full Checkpoint storm.
func (c *ControlStore) syncDurableOnce() error {
	if c.closed {
		return c.closeSyncErr
	}
	if !c.durableLog || (c.backend != nil && !c.backend.CommandWALEnabled()) {
		return c.checkpointDurableOnce()
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if c.manager == nil {
		return nil
	}
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		_, err = c.manager.SyncForStandaloneWriteConcern()
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(time.Duration(1<<min(attempt, 6)) * 50 * time.Microsecond)
	}
	return err
}

// DBDir returns the physical TreeDB storage directory (<dir>/db).
func (c *ControlStore) DBDir() string {
	if c == nil || strings.TrimSpace(c.dir) == "" {
		return ""
	}
	return filepath.Join(c.dir, "db")
}

// DirInfo returns the open-time os.FileInfo of the backing TreeDB directory.
func (c *ControlStore) DirInfo() os.FileInfo {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	b := c.backend
	closed := c.closed
	c.mu.RUnlock()
	if closed || b == nil {
		return nil
	}
	return b.DirInfo()
}

// Checkpoint flushes all pending collection writes and commits an explicit
// TreeDB backend checkpoint barrier. It rejects nil or closed stores so
// callers cannot silently treat a skipped checkpoint as durable.
func (c *ControlStore) Checkpoint() error {
	if c == nil {
		return errors.New("telemetry: cannot checkpoint nil control store")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return errors.New("telemetry: cannot checkpoint closed control store")
	}
	return c.checkpointDurable()
}

// checkpointDurable serializes a full FlushAll + backend.Checkpoint boundary
// for maintenance callers (such as CompactIfNeeded) that require durable roots
// to be published to index.db, escalating once under writeMu on a retriable
// root-publish conflict.
func (c *ControlStore) checkpointDurable() error {
	if c.closed {
		return c.closeSyncErr
	}
	err := c.checkpointDurableOnce()
	if err != nil && isRetriableRootPublishErr(err) {
		c.writeMu.Lock()
		err = c.checkpointDurableOnce()
		c.writeMu.Unlock()
	}
	return err
}

// checkpointDurableOnce runs FlushAll + backend.Checkpoint under syncMu. It
// intentionally does not short-circuit on c.closed because Close() sets
// c.closed = true before running its final checkpoint. Callers that already
// hold c.writeMu.Lock() (such as MaintainTextIndexes) or c.mu.Lock() (Close)
// must call checkpointDurableOnce directly instead of checkpointDurable.
func (c *ControlStore) checkpointDurableOnce() error {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if err := c.flushAllWithRetry(); err != nil {
		return err
	}
	if c.backend != nil {
		var err error
		for attempt := 0; attempt < 16; attempt++ {
			err = c.backend.Checkpoint()
			if err == nil || !isRetriableRootPublishErr(err) {
				return err
			}
			time.Sleep(retryWriteBackoff(attempt))
		}
		return err
	}
	return nil
}

func isRetriableRootPublishErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, collections.ErrConcurrentMutation) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "concurrent modification detected during ordered root publish") ||
		strings.Contains(msg, "concurrent modification detected during ordered root group publish") ||
		strings.Contains(msg, "durable-root candidate base changed:") ||
		strings.Contains(msg, "buffered root base mismatch")
}

func retryWriteBackoff(attempt int) time.Duration {
	base := time.Duration(1<<min(attempt, 6)) * 100 * time.Microsecond
	jitter := time.Duration(randv2.Int64N(int64(base/2) + int64(50*time.Microsecond)))
	return base + jitter
}

func (c *ControlStore) flushAllWithRetry() error {
	if c.manager == nil {
		return nil
	}
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		err = c.manager.FlushAll()
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(time.Duration(1<<min(attempt, 6)) * 50 * time.Microsecond)
	}
	return err
}

// ControlStoreCompactStats summarizes a ControlStore.CompactIfNeeded execution.
type ControlStoreCompactStats struct {
	Compacted           bool                         `json:"compacted"`
	Deferred            bool                         `json:"deferred,omitempty"`
	LeafPackUnsupported bool                         `json:"leaf_pack_unsupported,omitempty"`
	BeforeBytes         int64                        `json:"before_bytes"`
	AfterBytes          int64                        `json:"after_bytes"`
	ReclaimedBytes      int64                        `json:"reclaimed_bytes"`
	BeforeDebt          backenddb.CompactStorageDebt `json:"before_debt"`
	RemainingDebt       backenddb.CompactStorageDebt `json:"remaining_debt"`
	DurationMs          int64                        `json:"duration_ms"`
}

func hasActionableCompactDebt(d backenddb.CompactStorageDebt, ignoreLeafPack bool) bool {
	if d.ValueLogRewriteSegments > 0 || d.ValueLogRewriteBytes > 0 ||
		d.ValueLogGCSegments > 0 || d.ValueLogGCBytes > 0 ||
		d.LeafGCGenerations > 0 || d.LeafGCBytes > 0 ||
		d.ZeroByteValueLogFiles > 0 || d.IndexVacuumRequired {
		return true
	}
	if !ignoreLeafPack && (d.LeafPackGenerations > 0 || d.LeafPackBytes > 0) {
		return true
	}
	return false
}

func compactStorageHasUnsupportedLeafPack(phases []backenddb.CompactStoragePhaseStats) bool {
	for _, p := range phases {
		if strings.Contains(p.Name, "leaf-generation-pack") &&
			p.Status == backenddb.CompactStoragePhaseStatusUnsupported {
			return true
		}
	}
	return false
}

func compactStorageHasDeferredPhase(phases []backenddb.CompactStoragePhaseStats) bool {
	for _, p := range phases {
		if p.Status == backenddb.CompactStoragePhaseStatusDeferred {
			return true
		}
	}
	return false
}

func isTransientCompactConflict(err error) bool {
	if err == nil ||
		backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isRetriableRootPublishErr(err) ||
		errors.Is(err, collections.ErrConcurrentMutation) ||
		errors.Is(err, backenddb.ErrCompactStorageAuditStale) ||
		errors.Is(err, backenddb.ErrRecoverableRootSetStale) ||
		isCheckpointRefreshOvertaken(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "buffered root base mismatch") ||
		strings.Contains(msg, "concurrent mutation") ||
		strings.Contains(msg, "concurrent schema modification detected")
}

// isCheckpointRefreshOvertaken reports whether a live flush overtook the
// checkpoint root refresh that CompactStorage runs after leaf GC and index
// vacuum (#776). The refresh samples AppliedCommandLSN and republishes the
// current roots at that LSN. Its lock stops new WAL appends, but not FlushAll
// publishing a command that is already in the WAL, so either can go first:
//
//   - Flush first: the refresh is rejected with ErrCommandWALAppliedLSNRegression
//     before it changes any root.
//   - Refresh first: both roots are durable, and the check afterwards finds the
//     flushed root selected and the refreshed root as the fallback.
//
// Neither case loses or reorders a write; only the rest of the pass is skipped,
// so planning again picks up whatever debt is left. Anything else, including
// these errors joined with another failure, stays a hard error.
func isCheckpointRefreshOvertaken(err error) bool {
	leaf := err
	for leaf != nil {
		if leaf == backenddb.ErrCommandWALAppliedLSNRegression {
			return true
		}
		if _, joined := leaf.(interface{ Unwrap() []error }); joined {
			return false
		}
		next := errors.Unwrap(leaf)
		if next == nil {
			break
		}
		leaf = next
	}
	// TreeDB does not export this sentinel, so match its text and require the
	// reported LSNs to show that a newer root was selected.
	const refreshNotConverged = "command WAL checkpoint fallback refresh did not converge"
	if leaf == nil || leaf.Error() != refreshNotConverged {
		return false
	}
	_, detail, ok := strings.Cut(err.Error(), refreshNotConverged+": ")
	if !ok {
		return false
	}
	var selected, fallback, want uint64
	if _, scanErr := fmt.Sscanf(detail, "selected_lsn=%d fallback_lsn=%d want_lsn=%d", &selected, &fallback, &want); scanErr != nil {
		return false
	}
	return selected > want && fallback >= want
}

// MaintainTextIndexes runs debt-gated TreeDB text_v2 logical maintenance on
// control-db (sealing agent_turns posting blocks and purging tombstones after
// retention pruning) without duplicating engine-managed storage compaction.
func (c *ControlStore) MaintainTextIndexes(ctx context.Context) (collections.TextIndexMaintenanceManagerStats, error) {
	var stats collections.TextIndexMaintenanceManagerStats
	if c == nil {
		return stats, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	// Follow the same strict lock order as CompactIfNeeded: compactMu -> mu.RLock -> writeMu.
	c.compactMu.Lock()
	defer c.compactMu.Unlock()
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.manager == nil {
		return stats, nil
	}

	opts := collections.TextIndexMaintenanceOptions{
		Force:                             false,
		RunStorageCompaction:              false,
		RunStorageCompactionOnStorageDebt: false,
	}
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		c.writeMu.Lock()
		err := c.checkpointDurableOnce()
		if err == nil {
			stats, err = c.manager.MaintainTextIndexes(ctx, opts)
		}
		c.writeMu.Unlock()
		if err == nil {
			return stats, nil
		}
		if !isTransientCompactConflict(err) || attempt+1 == maxAttempts {
			return stats, fmt.Errorf("telemetry: maintain text indexes: %w", err)
		}
		backoff := time.Duration(1<<min(attempt, 3)) * time.Millisecond
		select {
		case <-ctx.Done():
			return stats, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return stats, nil
}

// CompactIfNeeded inspects control-db compaction debt and runs full TreeDB
// storage compaction when policy debt is non-empty, reclaiming dead leaf_vlog,
// value_vlog, and index.db slack. It relies on TreeDB's online COW/MVCC
// compaction concurrency and never holds c.mu.Lock(), c.writeMu.Lock(),
// c.syncMu.Lock(), or per-collection read locks across CompactStoragePlan or
// CompactStorage so concurrent dashboard readers and live writers stay
// unblocked while Close() remains deadlock- and race-free.
func (c *ControlStore) CompactIfNeeded(ctx context.Context) (ControlStoreCompactStats, error) {
	var stats ControlStoreCompactStats
	if c == nil {
		return stats, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	start := time.Now()

	// Strict lock order: compactMu -> coord.closeMu -> coord.flushMu -> mu -> writeMu -> coord.mu / collectionMu -> syncMu.
	// Dashboard and coord readers never acquire writeMu/compactMu/syncMu.
	// CompactIfNeeded never holds writeMu or syncMu across CompactStoragePlan or
	// CompactStorage (syncDurable only briefly takes syncMu, escalating to
	// writeMu solely on a retriable root-publish conflict).
	// Close() acquires coord.Close -> mu.Lock -> syncMu (never compactMu/writeMu).
	c.compactMu.Lock()
	defer c.compactMu.Unlock()
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed || c.manager == nil || c.backend == nil {
		return stats, nil
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	dbDir := filepath.Join(c.dir, "db")
	beforeUsage, walkErr := store.ScanDBDirStorageUsageContext(ctx, dbDir)
	if walkErr != nil {
		return stats, walkErr
	}
	stats.BeforeBytes = beforeUsage.TotalBytes
	stats.AfterBytes = stats.BeforeBytes

	// Use policy-gated leaf-pack (LeafPackForce=false with a 256 KiB / 25% dead
	// floor) so multi-MB churn compacts deterministically while tiny post-compact
	// checkpoint leaf slack (4-28 KiB) does not cause repeat compactions.
	opts := collections.CompactStorageOptions{
		Mode:                                backenddb.CompactStorageFull,
		AllowStaleAuditSnapshot:             true,
		LeafPackForce:                       false,
		LeafPackMinExpectedReclaimBytes:     256 << 10,
		LeafPackMinExpectedReclaimRatioPPM:  250_000,
		ValueLogRewriteMinSegmentStaleRatio: 0.15,
		ValueLogRewriteMinSegmentStaleBytes: 1,
	}

	compactStorage := c.manager.CompactStorage
	if c.compactStorageFn != nil {
		compactStorage = c.compactStorageFn
	}

	const maxAttempts = 8
	compactStarted := false
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		syncErr := c.checkpointDurable()
		var plan collections.CompactStorageStats
		var planErr error
		if syncErr == nil {
			plan, planErr = c.manager.CompactStoragePlan(ctx, opts)
		} else {
			planErr = syncErr
		}
		if planErr != nil {
			if !isTransientCompactConflict(planErr) {
				return stats, fmt.Errorf("telemetry: compact storage plan: %w", planErr)
			}
			if attempt+1 == maxAttempts {
				stats.Deferred = true
				stats.DurationMs = time.Since(start).Milliseconds()
				return stats, nil
			}
			backoff := time.Duration(1<<min(attempt, 4)) * time.Millisecond
			select {
			case <-ctx.Done():
				return stats, ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}

		if !compactStarted {
			stats.BeforeDebt = plan.Storage.RemainingDebt
		}
		stats.RemainingDebt = plan.Storage.RemainingDebt
		ignoreLeafPack := c.leafPackUnsupported.Load()
		stats.LeafPackUnsupported = ignoreLeafPack
		if !hasActionableCompactDebt(plan.Storage.RemainingDebt, ignoreLeafPack) {
			if compactStarted {
				// An earlier attempt cleared the debt before a transient
				// conflict interrupted it, so this pass did compact.
				stats.Compacted = true
				break
			}
			stats.DurationMs = time.Since(start).Milliseconds()
			return stats, nil
		}
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		compactStarted = true
		compactRes, compactErr := compactStorage(ctx, opts)
		recheckPlan := false
		if compactErr == nil && ctx.Err() == nil {
			recheckPlan = c.settleRetiringLeafGenerationsLocked(ctx, &compactRes.Storage)
		}
		if recheckPlan && ctx.Err() == nil {
			if postPlan, postErr := c.manager.CompactStoragePlan(ctx, opts); postErr == nil {
				compactRes.Storage.RemainingDebt = postPlan.Storage.RemainingDebt
			}
		}
		for settlePass := 0; settlePass < 2 && compactErr == nil && ctx.Err() == nil &&
			!compactStorageHasDeferredPhase(compactRes.Storage.Phases) &&
			(compactRes.Storage.RemainingDebt.ValueLogRewriteSegments > 0 ||
				compactRes.Storage.RemainingDebt.ValueLogGCSegments > 0 ||
				compactRes.Storage.RemainingDebt.LeafGCGenerations > 0); settlePass++ {
			if c.backend != nil {
				c.syncMu.Lock()
				if err := c.backend.RefreshCommandWALCheckpointFallback(); err == nil {
					_ = c.backend.Checkpoint()
				}
				c.syncMu.Unlock()
			}
			followRes, followErr := compactStorage(ctx, opts)
			followRecheck := false
			if followErr == nil && ctx.Err() == nil {
				followRecheck = c.settleRetiringLeafGenerationsLocked(ctx, &followRes.Storage)
			}
			if followErr != nil {
				compactErr = followErr
				break
			}
			compactRes.Storage.RemainingDebt = followRes.Storage.RemainingDebt
			if followRecheck && ctx.Err() == nil {
				if finalPlan, finalErr := c.manager.CompactStoragePlan(ctx, opts); finalErr == nil {
					compactRes.Storage.RemainingDebt = finalPlan.Storage.RemainingDebt
				}
			}
		}

		if compactErr != nil {
			if !isTransientCompactConflict(compactErr) {
				return stats, fmt.Errorf("telemetry: compact storage: %w", compactErr)
			}
			if attempt+1 == maxAttempts {
				stats.Deferred = true
				if afterUsage, uErr := store.ScanDBDirStorageUsageContext(ctx, dbDir); uErr == nil {
					stats.AfterBytes = afterUsage.TotalBytes
				}
				if stats.BeforeBytes > stats.AfterBytes {
					stats.ReclaimedBytes = stats.BeforeBytes - stats.AfterBytes
				}
				stats.DurationMs = time.Since(start).Milliseconds()
				return stats, nil
			}
			backoff := time.Duration(1<<min(attempt, 4)) * time.Millisecond
			select {
			case <-ctx.Done():
				return stats, ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}

		if compactStorageHasUnsupportedLeafPack(compactRes.Storage.Phases) {
			c.leafPackUnsupported.Store(true)
			stats.LeafPackUnsupported = true
		}
		stats.Compacted = true
		stats.RemainingDebt = compactRes.Storage.RemainingDebt
		if compactStorageHasDeferredPhase(compactRes.Storage.Phases) &&
			hasActionableCompactDebt(compactRes.Storage.RemainingDebt, stats.LeafPackUnsupported) {
			stats.Deferred = true
		}
		break
	}

	if afterUsage, uErr := store.ScanDBDirStorageUsageContext(ctx, dbDir); uErr == nil {
		stats.AfterBytes = afterUsage.TotalBytes
	}
	if stats.BeforeBytes > stats.AfterBytes {
		stats.ReclaimedBytes = stats.BeforeBytes - stats.AfterBytes
	}
	stats.DurationMs = time.Since(start).Milliseconds()
	return stats, nil
}

// settleRetiringLeafGenerationsLocked converges the alternate durable fallback
// root slot and reclaims any leaf-log generations left in state="retiring"
// after CompactStorage. When post-vacuum settle-leaf-generation-pack packs a
// generation that crossed LeafPackMinExpectedReclaimBytes only after
// index-vacuum, TreeDB's internal settle-leaf-generation-gc runs without
// ConvergeFallback and leaves the packed source generation retiring behind the
// pre-pack fallback slot until a subsequent CompactStorage call.
//
// Caller must hold c.compactMu and c.mu.RLock.
func (c *ControlStore) settleRetiringLeafGenerationsLocked(ctx context.Context, storage *backenddb.CompactStorageStats) bool {
	if c == nil || c.backend == nil || storage == nil {
		return false
	}
	if storage.RemainingDebt.LeafGCGenerations == 0 &&
		storage.RemainingDebt.LeafGCBytes == 0 &&
		storage.LeafGenerationGC.GenerationsRetiring == 0 {
		return false
	}
	gcStats, err := c.backend.LeafGenerationGC(ctx, backenddb.LeafGenerationGCOptions{
		ConvergeFallback:           true,
		DetachSealedCurrentWriters: true,
	})
	if err != nil {
		return false
	}
	storage.LeafGenerationGC.GenerationsRetiring = gcStats.GenerationsRetiring
	storage.LeafGenerationGC.GenerationsDeleted += gcStats.GenerationsDeleted
	storage.LeafGenerationGC.FilesDeleted += gcStats.FilesDeleted
	storage.LeafGenerationGC.BytesDeleted += gcStats.BytesDeleted
	return true
}

func newTimeSortedID(prefix string, now time.Time) string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s_%016x_%s", prefix, now.UTC().UnixNano(), hex.EncodeToString(rnd[:]))
}

func normalizeTurnStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "working", "blocked", "done", "failed", "idle":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "working"
	}
}

func trimRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// RecordTurn validates (including secret scanning) and durably persists one agent turn.
func (c *ControlStore) RecordTurn(_ context.Context, in TurnInput) (TurnRecord, error) {
	if c == nil {
		return TurnRecord{}, errors.New("telemetry: control store not initialized")
	}
	agentID := trimRunes(in.AgentID, 120)
	sessionID := trimRunes(in.SessionID, 120)
	lane := trimRunes(in.Lane, 180)
	currentWork := trimRunes(in.CurrentWork, 300)
	workSummary := trimRunes(in.WorkSummary, 600)
	nextSteps := capStringSlice(in.NextSteps, 12, 240)
	summary := trimRunes(in.Summary, 600)
	if summary == "" {
		summary = synthesizeTurnSummary(lane, currentWork, workSummary, nextSteps)
	}
	if agentID == "" {
		return TurnRecord{}, errors.New("agent_id is required")
	}
	if sessionID == "" {
		return TurnRecord{}, errors.New("session_id is required")
	}
	if summary == "" {
		return TurnRecord{}, errors.New("summary (or lane/current_work/work_summary) is required")
	}
	if err := memory.ScanSecrets(summary, lane, currentWork, workSummary, strings.Join(nextSteps, " "), in.TaskRef, in.NextAction, in.Branch, strings.Join(in.FilesTouched, " ")); err != nil {
		return TurnRecord{}, err
	}

	now := time.Now().UTC()
	rec := TurnRecord{
		ID:           newTimeSortedID("turn", now),
		AgentID:      agentID,
		SessionID:    sessionID,
		Host:         trimRunes(in.Host, 120),
		Repo:         trimRunes(c.canonicalizeRepo(in.Repo), 160),
		TaskRef:      trimRunes(in.TaskRef, 160),
		Branch:       trimRunes(in.Branch, 160),
		HeadSHA:      trimRunes(in.HeadSHA, 64),
		Status:       normalizeTurnStatus(in.Status),
		Summary:      summary,
		Lane:         lane,
		CurrentWork:  currentWork,
		WorkSummary:  workSummary,
		NextSteps:    nextSteps,
		ToolsUsed:    capStringSlice(in.ToolsUsed, 24, 80),
		FilesTouched: capStringSlice(in.FilesTouched, 40, 240),
		NextAction:   trimRunes(in.NextAction, 300),
		CreatedAt:    now.Unix(),
		CreatedAtISO: now.Format(time.RFC3339),
	}
	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return TurnRecord{}, err
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return TurnRecord{}, errors.New("telemetry: control store closed")
	}
	var insertErr error
	const maxWriteAttempts = 16
	for attempt := 0; attempt < maxWriteAttempts; attempt++ {
		exclusive := attempt >= 1
		if exclusive {
			c.writeMu.Lock()
		} else {
			c.writeMu.RLock()
		}
		c.turnsMu.Lock()
		if attempt > 0 && c.manager != nil {
			if reopened, rErr := c.manager.OpenCollection(ColAgentTurns); rErr == nil && reopened != nil {
				c.turnsCol = reopened
			}
		}
		_, insertErr = doccodec.InsertJSON(c.turnsCol, []byte(rec.ID), raw)
		c.turnsMu.Unlock()
		if insertErr == nil {
			c.turnsCount.Add(1)
			if rec.Repo != "" {
				_ = c.touchRepoLocked(rec.Repo, rec.AgentID, "register_turn", now, false)
			}
			if exclusive {
				c.writeMu.Unlock()
			} else {
				c.writeMu.RUnlock()
			}
			break
		}
		if exclusive {
			c.writeMu.Unlock()
		} else {
			c.writeMu.RUnlock()
		}
		if !isRetriableRootPublishErr(insertErr) {
			break
		}
		if attempt+1 < maxWriteAttempts {
			time.Sleep(retryWriteBackoff(attempt))
		}
	}
	if insertErr != nil {
		c.mu.RUnlock()
		return TurnRecord{}, fmt.Errorf("telemetry: insert turn: %w", insertErr)
	}
	if err := c.syncDurable(); err != nil {
		c.mu.RUnlock()
		return rec, err
	}
	coordSvc := c.coord
	c.mu.RUnlock()

	if coordSvc != nil {
		coordSvc.TouchPresencePassive(coord.TouchPresenceInput{
			AgentID:      rec.AgentID,
			SessionID:    rec.SessionID,
			Host:         rec.Host,
			Repo:         rec.Repo,
			Branch:       rec.Branch,
			TaskRef:      rec.TaskRef,
			Status:       rec.Status,
			Summary:      rec.Summary,
			Lane:         rec.Lane,
			CurrentWork:  rec.CurrentWork,
			WorkSummary:  rec.WorkSummary,
			NextSteps:    rec.NextSteps,
			NextStepsSet: in.NextStepsSet || (in.NextSteps != nil),
			LastTool:     "register_turn",
			IncTurns:     true,
		})
	}
	return rec, nil
}

func synthesizeTurnSummary(lane, currentWork, workSummary string, nextSteps []string) string {
	switch {
	case lane != "" && workSummary != "":
		return trimRunes(lane+": "+workSummary, 600)
	case lane != "" && currentWork != "":
		return trimRunes(lane+": "+currentWork, 600)
	case workSummary != "":
		return trimRunes(workSummary, 600)
	case currentWork != "":
		return trimRunes(currentWork, 600)
	case lane != "":
		return trimRunes(lane, 600)
	case len(nextSteps) > 0:
		return trimRunes("Next: "+strings.Join(nextSteps, "; "), 600)
	default:
		return ""
	}
}

// RecordEvent persists one passive MCP tool event and updates repo_usage counters.
func (c *ControlStore) RecordEvent(ev EventInput) error {
	if c == nil {
		return nil
	}
	now := time.Now().UTC()
	qp := trimRunes(ev.QueryPreview, 120)
	if qp != "" && memory.ScanSecrets(qp) != nil {
		qp = "[redacted]"
	}
	errType := trimRunes(ev.ErrorType, 60)
	if ev.IsError && errType == "" {
		errType = ClassifyErrorType(ev.ErrorMsg)
	}
	estReq := ev.EstReqTokens
	if estReq == 0 && ev.RequestBytes > 0 {
		estReq = EstimateTokens(ev.RequestBytes)
	}
	estResp := ev.EstRespTokens
	if estResp == 0 && ev.ResponseBytes > 0 {
		estResp = EstimateTokens(ev.ResponseBytes)
	}
	rec := EventRecord{
		ID:                 newTimeSortedID("evt", now),
		Tool:               trimRunes(ev.Tool, 80),
		Repo:               trimRunes(c.canonicalizeRepo(ev.Repo), 160),
		Repos:              c.canonicalizeReposSlice(ev.Repos, 24, 160),
		AgentID:            trimRunes(ev.AgentID, 120),
		SessionID:          trimRunes(ev.SessionID, 120),
		TransportSessionID: trimRunes(ev.TransportSessionID, 120),
		Host:               trimRunes(ev.Host, 120),
		ClientName:         trimRunes(ev.ClientName, 80),
		ClientVersion:      trimRunes(ev.ClientVersion, 40),
		Harness:            trimRunes(ev.Harness, 60),
		UserAgent:          trimRunes(ev.UserAgent, 160),
		Model:              trimRunes(ev.Model, 80),
		Mode:               trimRunes(ev.Mode, 40),
		QueryPreview:       qp,
		ArgsSanitized:      SanitizeTextPreview(ev.ArgsSanitized, 768),
		ResponsePreview:    SanitizeTextPreview(ev.ResponsePreview, 512),
		RequestBytes:       ev.RequestBytes,
		ResponseBytes:      ev.ResponseBytes,
		EstReqTokens:       estReq,
		EstRespTokens:      estResp,
		LatencyMs:          ev.LatencyMs,
		Hits:               ev.Hits,
		ZeroHits:           ev.ZeroHits,
		Truncated:          ev.Truncated,
		FallbackNote:       trimRunes(ev.FallbackNote, 120),
		IsError:            ev.IsError,
		ErrorType:          errType,
		ErrorMsg:           SanitizeTextPreview(ev.ErrorMsg, 320),
		CreatedAt:          now.Unix(),
		CreatedAtISO:       now.Format(time.RFC3339),
	}
	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return err
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return nil
	}
	var insertErr error
	const maxEventWriteAttempts = 16
	for attempt := 0; attempt < maxEventWriteAttempts; attempt++ {
		exclusive := attempt >= 1
		if exclusive {
			c.writeMu.Lock()
		} else {
			c.writeMu.RLock()
		}
		c.eventsMu.Lock()
		if attempt > 0 && c.manager != nil {
			if reopened, rErr := c.manager.OpenCollection(ColMCPEvents); rErr == nil && reopened != nil {
				c.eventsCol = reopened
			}
		}
		_, insertErr = doccodec.InsertJSON(c.eventsCol, []byte(rec.ID), raw)
		c.eventsMu.Unlock()
		if insertErr == nil {
			c.eventsCount.Add(1)
			touched := make(map[string]struct{})
			if rec.Repo != "" {
				touched[strings.ToLower(rec.Repo)] = struct{}{}
				_ = c.touchRepoLocked(rec.Repo, rec.AgentID, rec.Tool, now, true)
			}
			for _, r := range rec.Repos {
				key := strings.ToLower(strings.TrimSpace(r))
				if key == "" {
					continue
				}
				if _, dup := touched[key]; dup {
					continue
				}
				touched[key] = struct{}{}
				_ = c.touchRepoLocked(r, rec.AgentID, rec.Tool, now, true)
			}
			if exclusive {
				c.writeMu.Unlock()
			} else {
				c.writeMu.RUnlock()
			}
			return nil
		}
		if exclusive {
			c.writeMu.Unlock()
		} else {
			c.writeMu.RUnlock()
		}
		if !isRetriableRootPublishErr(insertErr) {
			return insertErr
		}
		if attempt+1 < maxEventWriteAttempts {
			time.Sleep(retryWriteBackoff(attempt))
		}
	}
	return insertErr
}

// TouchRepo records activity for repo without incrementing query counts.
func (c *ControlStore) TouchRepo(repo, agentID, tool string) {
	if c == nil {
		return
	}
	canon := c.canonicalizeRepo(repo)
	if canon == "" {
		return
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return
	}
	c.writeMu.RLock()
	defer c.writeMu.RUnlock()
	_ = c.touchRepoLocked(canon, agentID, tool, time.Now().UTC(), false)
}

func (c *ControlStore) touchRepoLocked(repo, agentID, tool string, now time.Time, incQuery bool) error {
	canon := c.canonicalizeRepo(repo)
	key := strings.ToLower(strings.TrimSpace(canon))
	if key == "" {
		return nil
	}
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	var u RepoUsage
	existing, err := doccodec.GetJSON(c.usageCol, []byte(key))
	if err == nil && len(existing) > 0 {
		_ = DecodeRepoUsage(existing, &u)
	}
	if u.Repo == "" {
		u.Repo = canon
	}
	u.LastUsedAt = now.Unix()
	u.UpdatedAt = now.Unix()
	if incQuery {
		u.TotalQueries++
	}
	if strings.TrimSpace(agentID) != "" {
		u.LastAgentID = strings.TrimSpace(agentID)
	}
	if strings.TrimSpace(tool) != "" {
		u.LastTool = strings.TrimSpace(tool)
	}
	raw, err := jsoncodec.Marshal(u)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		_, err = doccodec.InsertJSON(c.usageCol, []byte(key), raw)
		if err == nil {
			c.usageCount.Add(1)
		}
		return err
	}
	_, _, err = doccodec.UpdateJSON(c.usageCol, []byte(key), raw)
	return err
}

func forEachDoc(col *collections.Collection, fn func(id, doc []byte) error) error {
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		emitted := false
		err = doccodec.ForEachJSON(col, 4096, func(id, doc []byte) error {
			emitted = true
			return fn(id, doc)
		})
		if err == nil || emitted || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(time.Duration(1<<min(attempt, 6)) * time.Microsecond)
	}
	return err
}

// RepoLastUsedAt returns the latest recorded UTC usage timestamp for repo
// (checking canonical name and registered aliases) via O(1) point lookups.
func (c *ControlStore) RepoLastUsedAt(repo string) time.Time {
	if c == nil {
		return time.Time{}
	}
	keys := c.repoMatchKeys(repo)
	if len(keys) == 0 {
		return time.Time{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return time.Time{}
	}
	c.usageMu.RLock()
	defer c.usageMu.RUnlock()
	var latest int64
	for _, key := range keys {
		raw, err := doccodec.GetJSON(c.usageCol, []byte(key))
		if err != nil || len(raw) == 0 {
			continue
		}
		var u RepoUsage
		if DecodeRepoUsage(raw, &u) == nil && u.LastUsedAt > latest {
			latest = u.LastUsedAt
		}
	}
	if latest <= 0 {
		return time.Time{}
	}
	return time.Unix(latest, 0).UTC()
}

// RepoUsageMap returns all persisted repo usage records keyed by canonical lowercase
// repo name, merging legacy alias rows into canonical repo totals.
func (c *ControlStore) RepoUsageMap() map[string]RepoUsage {
	out := make(map[string]RepoUsage)
	if c == nil {
		return out
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return out
	}
	c.usageMu.RLock()
	defer c.usageMu.RUnlock()
	_ = forEachDoc(c.usageCol, func(id, doc []byte) error {
		var u RepoUsage
		if DecodeRepoUsage(doc, &u) != nil {
			return nil
		}
		rawName := strings.TrimSpace(u.Repo)
		if rawName == "" {
			rawName = strings.TrimSpace(string(id))
		}
		canon := c.canonicalizeRepo(rawName)
		if canon == "" {
			return nil
		}
		key := strings.ToLower(canon)
		existing, ok := out[key]
		if !ok {
			u.Repo = canon
			out[key] = u
			return nil
		}
		existing.TotalQueries += u.TotalQueries
		if u.LastUsedAt > existing.LastUsedAt {
			existing.LastUsedAt = u.LastUsedAt
			if u.LastAgentID != "" {
				existing.LastAgentID = u.LastAgentID
			}
			if u.LastTool != "" {
				existing.LastTool = u.LastTool
			}
		} else {
			if existing.LastAgentID == "" && u.LastAgentID != "" {
				existing.LastAgentID = u.LastAgentID
			}
			if existing.LastTool == "" && u.LastTool != "" {
				existing.LastTool = u.LastTool
			}
		}
		if u.UpdatedAt > existing.UpdatedAt {
			existing.UpdatedAt = u.UpdatedAt
		}
		existing.Repo = canon
		out[key] = existing
		return nil
	})
	return out
}

// ListTurns returns matching turns sorted newest-first using TreeDB secondary,
// range, and text-v2 indexes before falling back to a full scan.
func (c *ControlStore) ListTurns(filter TurnFilter) ([]TurnRecord, error) {
	if c == nil {
		return nil, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	wantRepoRaw := strings.TrimSpace(filter.Repo)
	wantRepoKeys := c.repoMatchKeys(wantRepoRaw)
	wantAgent := strings.ToLower(strings.TrimSpace(filter.AgentID))
	wantStatus := strings.ToLower(strings.TrimSpace(filter.Status))
	wantQ := strings.ToLower(strings.TrimSpace(filter.Query))

	matchesTurn := func(rec TurnRecord) bool {
		if filter.SinceUnix > 0 && rec.CreatedAt < filter.SinceUnix {
			return false
		}
		if len(wantRepoKeys) > 0 && !c.repoMatchesKeys(rec.Repo, wantRepoKeys) {
			return false
		}
		if wantAgent != "" && !strings.Contains(strings.ToLower(rec.AgentID), wantAgent) {
			return false
		}
		if wantStatus != "" && strings.ToLower(rec.Status) != wantStatus {
			return false
		}
		if wantQ != "" {
			hay := strings.ToLower(rec.Summary + " " + rec.TaskRef + " " + rec.AgentID + " " + rec.Repo + " " + rec.NextAction + " " + rec.Host)
			if !strings.Contains(hay, wantQ) {
				return false
			}
		}
		return true
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, nil
	}
	c.turnsMu.RLock()

	var candidates []TurnRecord
	var fastOrdered []TurnRecord
	usedFastReverse := false
	usedIndexed := false
	// Prefer exact scalar index intersection first (repo, status, created_at) so
	// repo/status/window filters are never truncated by global text-search top-K.
	var idSets [][][]byte
	var usedIdx []string
	if wantRepoRaw != "" {
		if ids, idxs, ok := c.lookupRepoIndexIDsLocked(c.turnsCol, wantRepoRaw, false); ok {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, idxs...)
		}
	}
	if wantStatus != "" {
		if ids, err := c.turnsCol.FindByIndexValue("status", wantStatus); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "status")
		}
	}
	if filter.SinceUnix > 0 {
		if ids, _, err := c.turnsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: filter.SinceUnix, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "created_at")
		}
	}
	// Preserve the range index order for status + window. A generic
	// intersection discards that order, forcing a read and sort of every
	// matching document even for the first page of completion reports.
	if len(idSets) == 2 && len(usedIdx) == 2 && usedIdx[0] == "status" && usedIdx[1] == "created_at" {
		status, ordered := idSets[0], idSets[1]
		hits := make(map[string]bool, len(ordered))
		for _, id := range ordered {
			hits[string(id)] = false
		}
		for _, id := range status {
			if _, ok := hits[string(id)]; ok {
				hits[string(id)] = true
			}
		}
		matches := ordered[:0]
		for _, id := range ordered {
			if hits[string(id)] {
				matches = append(matches, id)
			}
		}
		c.idxStats.recordIndexed(ColAgentTurns, usedIdx...)
		fastOrdered = c.loadTurnsReverseLimitLocked(matches, limit, matchesTurn)
		usedFastReverse, usedIndexed = true, true
	} else if len(idSets) == 1 && len(usedIdx) == 1 && usedIdx[0] == "created_at" {
		// FindByIndexRange returns IDs sorted ascending by (created_at, id).
		// Traverse newest-first and stop as soon as we have limit matches.
		c.idxStats.recordIndexed(ColAgentTurns, "created_at")
		fastOrdered = c.loadTurnsReverseLimitLocked(idSets[0], limit, matchesTurn)
		usedFastReverse = true
		usedIndexed = true
	} else if len(idSets) > 0 {
		c.idxStats.recordIndexed(ColAgentTurns, usedIdx...)
		candidates = c.loadTurnsByIDsLocked(intersectBytes(idSets))
		usedIndexed = true
	} else if wantQ != "" && wantAgent == "" {
		if hits, ok := c.searchTurnsTextLocked(filter.Query, limit); ok {
			candidates = hits
			usedIndexed = true
		}
	} else if wantAgent == "" && wantQ == "" {
		// Unfiltered recent list: check recent 7d window via created_at index first.
		cut7d := time.Now().UTC().Add(-7 * 24 * time.Hour).Unix()
		if ids, _, err := c.turnsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: cut7d, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil && len(ids) >= limit {
			c.idxStats.recordIndexed(ColAgentTurns, "created_at")
			fastOrdered = c.loadTurnsReverseLimitLocked(ids, limit, matchesTurn)
			usedFastReverse = true
			usedIndexed = true
		}
	}

	if !usedIndexed {
		c.idxStats.recordFullScan()
		err := forEachDoc(c.turnsCol, func(_, doc []byte) error {
			var rec TurnRecord
			if DecodeTurnRecord(doc, &rec) == nil {
				candidates = append(candidates, rec)
			}
			return nil
		})
		if err != nil {
			c.turnsMu.RUnlock()
			c.mu.RUnlock()
			return nil, err
		}
	}
	c.turnsMu.RUnlock()
	c.mu.RUnlock()

	if usedFastReverse {
		return fastOrdered, nil
	}

	all := make([]TurnRecord, 0, min(len(candidates), limit))
	for _, rec := range candidates {
		if matchesTurn(rec) {
			all = append(all, rec)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].CreatedAt != all[j].CreatedAt {
			return all[i].CreatedAt > all[j].CreatedAt
		}
		return all[i].ID > all[j].ID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// RecentEvents returns the most recent MCP events sorted newest-first.
func (c *ControlStore) RecentEvents(limit int) ([]EventRecord, error) {
	return c.ListEvents(EventFilter{Limit: limit})
}

// ListEvents returns MCP events matching filter sorted newest-first using
// TreeDB secondary, multi-key, and range index intersection.
func (c *ControlStore) ListEvents(filter EventFilter) ([]EventRecord, error) {
	if c == nil {
		return nil, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 2000 {
		limit = 2000
	}
	wantToolRaw := strings.TrimSpace(filter.Tool)
	wantTool := strings.ToLower(wantToolRaw)
	wantRepoRaw := strings.TrimSpace(filter.Repo)
	wantRepoKeys := c.repoMatchKeys(wantRepoRaw)
	wantAgentRaw := strings.TrimSpace(filter.AgentID)
	wantAgent := strings.ToLower(wantAgentRaw)
	wantSessionRaw := strings.TrimSpace(filter.SessionID)
	wantErrTypeRaw := strings.TrimSpace(filter.ErrorType)
	wantErrType := strings.ToLower(wantErrTypeRaw)
	wantClientRaw := strings.TrimSpace(filter.ClientName)
	wantClient := strings.ToLower(wantClientRaw)
	wantModelRaw := strings.TrimSpace(filter.Model)
	wantModel := strings.ToLower(wantModelRaw)
	wantQ := strings.ToLower(strings.TrimSpace(filter.Query))

	matchesEvent := func(rec EventRecord) bool {
		if filter.SinceUnix > 0 && rec.CreatedAt < filter.SinceUnix {
			return false
		}
		if wantTool != "" && strings.ToLower(rec.Tool) != wantTool {
			return false
		}
		if len(wantRepoKeys) > 0 && !c.eventMatchesRepoKeys(rec, wantRepoKeys) {
			return false
		}
		if wantAgent != "" && !strings.Contains(strings.ToLower(rec.AgentID), wantAgent) {
			return false
		}
		if wantSessionRaw != "" && strings.TrimSpace(rec.SessionID) != wantSessionRaw && strings.TrimSpace(rec.TransportSessionID) != wantSessionRaw {
			return false
		}
		if wantErrType != "" && strings.ToLower(rec.ErrorType) != wantErrType && strings.ToLower(ClassifyErrorType(rec.ErrorMsg)) != wantErrType {
			return false
		}
		if wantClient != "" && !strings.Contains(strings.ToLower(rec.ClientName+" "+rec.Harness), wantClient) {
			return false
		}
		if wantModel != "" && !strings.Contains(strings.ToLower(rec.Model), wantModel) {
			return false
		}
		if filter.ErrorsOnly && !rec.IsError {
			return false
		}
		if filter.ZeroHitsOnly && !rec.ZeroHits {
			return false
		}
		if filter.MinLatencyMs > 0 && rec.LatencyMs < filter.MinLatencyMs {
			return false
		}
		if wantQ != "" {
			hay := strings.ToLower(rec.Tool + " " + rec.Repo + " " + rec.QueryPreview + " " + rec.ArgsSanitized + " " + rec.AgentID + " " + rec.ClientName + " " + rec.Harness + " " + rec.Model + " " + rec.ErrorType + " " + rec.ErrorMsg + " " + rec.FallbackNote)
			if !strings.Contains(hay, wantQ) {
				return false
			}
		}
		return true
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, nil
	}
	c.eventsMu.RLock()

	var idSets [][][]byte
	var usedIdx []string
	if wantSessionRaw != "" {
		if ids, err := c.eventsCol.FindByIndexValue("session_id", wantSessionRaw); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "session_id")
		}
	}
	if wantErrTypeRaw != "" {
		if ids, err := c.eventsCol.FindByIndexValue("error_type", wantErrType); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "error_type")
		}
	}
	if wantClientRaw != "" {
		if ids, err := c.eventsCol.FindByIndexValue("client_name", wantClientRaw); err == nil {
			if wantClient != wantClientRaw {
				if lowIDs, err2 := c.eventsCol.FindByIndexValue("client_name", wantClient); err2 == nil {
					ids = unionBytes(ids, lowIDs)
				}
			}
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "client_name")
		}
	}
	if wantModelRaw != "" {
		if ids, err := c.eventsCol.FindByIndexValue("model", wantModelRaw); err == nil {
			if wantModel != wantModelRaw {
				if lowIDs, err2 := c.eventsCol.FindByIndexValue("model", wantModel); err2 == nil {
					ids = unionBytes(ids, lowIDs)
				}
			}
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "model")
		}
	}
	if wantToolRaw != "" {
		if ids, err := c.eventsCol.FindByIndexValue("tool", wantTool); err == nil {
			if wantToolRaw != wantTool {
				if rawIDs, err2 := c.eventsCol.FindByIndexValue("tool", wantToolRaw); err2 == nil {
					ids = unionBytes(ids, rawIDs)
				}
			}
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "tool")
		}
	}
	if wantRepoRaw != "" {
		if ids, idxs, ok := c.lookupRepoIndexIDsLocked(c.eventsCol, wantRepoRaw, true); ok {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, idxs...)
		}
	}
	if filter.ErrorsOnly {
		if ids, err := c.eventsCol.FindByIndexValue("is_error", true); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "is_error")
		}
	}
	if filter.ZeroHitsOnly {
		if ids, err := c.eventsCol.FindByIndexValue("zero_hits", true); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "zero_hits")
		}
	}
	if filter.SinceUnix > 0 {
		if ids, _, err := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: filter.SinceUnix, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "created_at")
		}
	}

	var candidates []EventRecord
	var fastOrdered []EventRecord
	usedFastReverse := false
	if len(idSets) == 1 && len(usedIdx) == 1 && usedIdx[0] == "created_at" {
		// FindByIndexRange returns IDs sorted ascending by (created_at, id).
		// Traverse newest-first and stop as soon as we collect limit matching events.
		c.idxStats.recordIndexed(ColMCPEvents, "created_at")
		fastOrdered = c.loadEventsReverseLimitLocked(idSets[0], limit, matchesEvent)
		usedFastReverse = true
	} else if len(idSets) > 0 {
		c.idxStats.recordIndexed(ColMCPEvents, usedIdx...)
		candidates = c.loadEventsByIDsLocked(intersectBytes(idSets))
	} else {
		// Unfiltered recent list: check recent 24h window via created_at index first.
		usedRange := false
		if wantAgent == "" && wantQ == "" && filter.MinLatencyMs == 0 {
			cut24h := time.Now().UTC().Add(-24 * time.Hour).Unix()
			if ids, _, err := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cut24h, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); err == nil && len(ids) >= limit {
				c.idxStats.recordIndexed(ColMCPEvents, "created_at")
				fastOrdered = c.loadEventsReverseLimitLocked(ids, limit, matchesEvent)
				usedFastReverse = true
				usedRange = true
			}
		}
		if !usedRange {
			c.idxStats.recordFullScan()
			err := forEachDoc(c.eventsCol, func(_, doc []byte) error {
				var rec EventRecord
				if DecodeEventRecord(doc, &rec) == nil {
					candidates = append(candidates, rec)
				}
				return nil
			})
			if err != nil {
				c.eventsMu.RUnlock()
				c.mu.RUnlock()
				return nil, err
			}
		}
	}
	c.eventsMu.RUnlock()
	c.mu.RUnlock()

	if usedFastReverse {
		return fastOrdered, nil
	}

	all := make([]EventRecord, 0, min(len(candidates), limit))
	for _, rec := range candidates {
		if matchesEvent(rec) {
			all = append(all, rec)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].CreatedAt != all[j].CreatedAt {
			return all[i].CreatedAt > all[j].CreatedAt
		}
		return all[i].ID > all[j].ID
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// DashboardSnapshot computes overview KPIs, 24h per-repo query counts, active sessions,
// recent turns, and recent events using TreeDB's created_at range index.
func (c *ControlStore) DashboardSnapshot(now time.Time, turnLimit, eventLimit int) (DashboardOverview, map[string]int, []AgentSessionSummary, []TurnRecord, []EventRecord) {
	return c.DashboardSnapshotFiltered(now, 24*time.Hour, "", turnLimit, eventLimit)
}

// eventOverviewDoc is a slim projection of EventRecord for overview aggregation,
// skipping large preview/argument fields (ArgsSanitized, ResponsePreview,
// QueryPreview, UserAgent) that are only needed for the newest eventLimit rows.
type eventOverviewDoc struct {
	ID            string   `json:"id"`
	Tool          string   `json:"tool"`
	Repo          string   `json:"repo,omitempty"`
	Repos         []string `json:"repos,omitempty"`
	AgentID       string   `json:"agent_id,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	ClientName    string   `json:"client_name,omitempty"`
	ClientVersion string   `json:"client_version,omitempty"`
	Harness       string   `json:"harness,omitempty"`
	Model         string   `json:"model,omitempty"`
	EstReqTokens  int      `json:"est_req_tokens,omitempty"`
	EstRespTokens int      `json:"est_resp_tokens,omitempty"`
	LatencyMs     int64    `json:"latency_ms"`
	ZeroHits      bool     `json:"zero_hits,omitempty"`
	FallbackNote  string   `json:"fallback_note,omitempty"`
	IsError       bool     `json:"is_error,omitempty"`
	ErrorType     string   `json:"error_type,omitempty"`
	ErrorMsg      string   `json:"error_msg,omitempty"`
	CreatedAt     int64    `json:"created_at"`
	CreatedAtISO  string   `json:"created_at_iso"`
}

func overviewDocMatchesRepo(rec eventOverviewDoc, wantRepoLower string) bool {
	if strings.ToLower(rec.Repo) == wantRepoLower {
		return true
	}
	for _, r := range rec.Repos {
		if strings.ToLower(r) == wantRepoLower {
			return true
		}
	}
	return false
}

const maxSingleSnapshotScan = 100_000

// DashboardSnapshotFiltered computes overview KPIs, per-repo query counts, tool
// breakdown, active sessions, recent turns, and recent events scoped to window
// (<= 0 means all time) and optional repo filter using TreeDB indexes.
func (c *ControlStore) DashboardSnapshotFiltered(now time.Time, window time.Duration, repo string, turnLimit, eventLimit int) (DashboardOverview, map[string]int, []AgentSessionSummary, []TurnRecord, []EventRecord) {
	overview := DashboardOverview{
		ToolCounts24h: make(map[string]int),
	}
	repoQueries24h := make(map[string]int)
	if c == nil {
		return overview, repoQueries24h, nil, nil, nil
	}
	if turnLimit <= 0 {
		turnLimit = 50
	}
	if eventLimit <= 0 {
		eventLimit = 50
	}
	var cutWindow int64
	if window > 0 {
		cutWindow = now.Add(-window).Unix()
	}
	cut15m := now.Add(-15 * time.Minute).Unix()
	wantRepoRaw := strings.TrimSpace(repo)
	wantRepoKeys := c.repoMatchKeys(wantRepoRaw)

	var turns []TurnRecord
	var overviewEvents []eventOverviewDoc
	var recentEvents []EventRecord
	turnsAscSorted := false
	eventsAscSorted := false

	// Keep raw JSON bytes in a fixed-size circular ring for the newest eventLimit
	// events when scanning in ascending index order so we only full-unmarshal
	// EventRecord (including large ArgsSanitized/ResponsePreview) for the tail.
	var ringDocs [][]byte
	ringTotal := 0

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return overview, repoQueries24h, nil, nil, nil
	}

	// 1. Load turns via created_at range (single-snapshot fast path when repo == "")
	// or secondary index intersection.
	c.turnsMu.RLock()
	if cutWindow > 0 && wantRepoRaw == "" {
		var truncated bool
		var err error
		if turnReader, rErr := doccodec.NewReader(c.turnsCol); rErr == nil {
			truncated, err = c.turnsCol.ScanBorrowedDocumentsByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
				Limit: maxSingleSnapshotScan,
			}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
				jsonDoc, mErr := turnReader.JSON(doc.Document)
				if mErr != nil {
					return true, nil
				}
				var rec TurnRecord
				if DecodeTurnRecord(jsonDoc, &rec) == nil {
					if rec.CreatedAt >= cutWindow {
						turns = append(turns, rec)
					}
				}
				return true, nil
			})
			_ = turnReader.Close()
		} else {
			err = rErr
		}
		if err == nil && !truncated {
			c.idxStats.recordIndexed(ColAgentTurns, "created_at")
			turnsAscSorted = true
		} else {
			turns = turns[:0]
			if ids, _, rErr := c.turnsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); rErr == nil {
				c.idxStats.recordIndexed(ColAgentTurns, "created_at")
				for _, rec := range c.loadTurnsByIDsLocked(ids) {
					if rec.CreatedAt >= cutWindow {
						turns = append(turns, rec)
					}
				}
				turnsAscSorted = true
			}
		}
	} else {
		var idSets [][][]byte
		var usedIdx []string
		if cutWindow > 0 {
			if ids, _, err := c.turnsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "created_at")
			}
		}
		if wantRepoRaw != "" {
			if ids, idxs, ok := c.lookupRepoIndexIDsLocked(c.turnsCol, wantRepoRaw, false); ok {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, idxs...)
			}
		}
		if len(idSets) > 0 {
			c.idxStats.recordIndexed(ColAgentTurns, usedIdx...)
			for _, rec := range c.loadTurnsByIDsLocked(intersectBytes(idSets)) {
				if len(wantRepoKeys) > 0 && !c.repoMatchesKeys(rec.Repo, wantRepoKeys) {
					continue
				}
				if cutWindow > 0 && rec.CreatedAt < cutWindow {
					continue
				}
				turns = append(turns, rec)
			}
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.turnsCol, func(_, doc []byte) error {
				var rec TurnRecord
				if DecodeTurnRecord(doc, &rec) == nil {
					if len(wantRepoKeys) > 0 && !c.repoMatchesKeys(rec.Repo, wantRepoKeys) {
						return nil
					}
					if cutWindow > 0 && rec.CreatedAt < cutWindow {
						return nil
					}
					turns = append(turns, rec)
				}
				return nil
			})
		}
	}
	c.turnsMu.RUnlock()

	// 2. Load events via created_at single-snapshot range scan (slim projection +
	// circular tail buffer for full EventRecord decode) or secondary indexes.
	c.eventsMu.RLock()
	usedRingFull := false
	if cutWindow > 0 && wantRepoRaw == "" {
		ringDocs = make([][]byte, eventLimit)
		var truncated bool
		var err error
		if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
			truncated, err = c.eventsCol.ScanBorrowedDocumentsByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
				Limit: maxSingleSnapshotScan,
			}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
				jsonDoc, mErr := evtReader.JSON(doc.Document)
				if mErr != nil {
					return true, nil
				}
				var rec eventOverviewDoc
				if unmarshalEventOverviewFast(jsonDoc, &rec) {
					if rec.CreatedAt >= cutWindow {
						overviewEvents = append(overviewEvents, rec)
						slot := ringTotal % eventLimit
						ringDocs[slot] = append(ringDocs[slot][:0], jsonDoc...)
						ringTotal++
					}
				}
				return true, nil
			})
			_ = evtReader.Close()
		} else {
			err = rErr
		}
		if err == nil && !truncated {
			c.idxStats.recordIndexed(ColMCPEvents, "created_at")
			eventsAscSorted = true
			usedRingFull = true
		} else {
			overviewEvents = overviewEvents[:0]
			ringTotal = 0
		}
	}
	if !usedRingFull {
		var idSets [][][]byte
		var usedIdx []string
		if cutWindow > 0 {
			if ids, _, err := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "created_at")
			}
		}
		if wantRepoRaw != "" {
			if ids, idxs, ok := c.lookupRepoIndexIDsLocked(c.eventsCol, wantRepoRaw, true); ok {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, idxs...)
			}
		}
		if len(idSets) > 0 {
			c.idxStats.recordIndexed(ColMCPEvents, usedIdx...)
			ids := intersectBytes(idSets)
			if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
				var buf []byte
				for _, id := range ids {
					raw, nextBuf, found, gErr := evtReader.GetIntoJSON(id, buf)
					buf = nextBuf
					if gErr != nil || !found || len(raw) == 0 {
						continue
					}
					var rec eventOverviewDoc
					if !unmarshalEventOverviewFast(raw, &rec) {
						continue
					}
					if len(wantRepoKeys) > 0 && !c.overviewDocMatchesRepoKeys(rec, wantRepoKeys) {
						continue
					}
					if cutWindow > 0 && rec.CreatedAt < cutWindow {
						continue
					}
					overviewEvents = append(overviewEvents, rec)
				}
				_ = evtReader.Close()
			}
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.eventsCol, func(_, doc []byte) error {
				var rec eventOverviewDoc
				if unmarshalEventOverviewFast(doc, &rec) {
					if len(wantRepoKeys) > 0 && !c.overviewDocMatchesRepoKeys(rec, wantRepoKeys) {
						return nil
					}
					if cutWindow > 0 && rec.CreatedAt < cutWindow {
						return nil
					}
					overviewEvents = append(overviewEvents, rec)
				}
				return nil
			})
		}
		// Sort overviewEvents newest-first and load full EventRecord only for top eventLimit.
		sortOverviewEventsDesc(overviewEvents)
		topN := min(len(overviewEvents), eventLimit)
		if topN > 0 {
			recentEvents = make([]EventRecord, 0, topN)
			if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
				var buf []byte
				for i := 0; i < topN; i++ {
					raw, nextBuf, found, gErr := evtReader.GetIntoJSON([]byte(overviewEvents[i].ID), buf)
					buf = nextBuf
					if gErr != nil || !found || len(raw) == 0 {
						continue
					}
					var full EventRecord
					if DecodeEventRecord(raw, &full) == nil {
						recentEvents = append(recentEvents, full)
					}
				}
				_ = evtReader.Close()
			}
		}
	}
	c.eventsMu.RUnlock()
	c.mu.RUnlock()

	// Order turns newest-first (O(N) reverse if already ascending from index).
	if turnsAscSorted && isTurnsAsc(turns) {
		reverseTurns(turns)
	} else {
		sort.Slice(turns, func(i, j int) bool {
			if turns[i].CreatedAt != turns[j].CreatedAt {
				return turns[i].CreatedAt > turns[j].CreatedAt
			}
			return turns[i].ID > turns[j].ID
		})
	}

	// Order overviewEvents newest-first and decode newest eventLimit full EventRecords.
	if usedRingFull {
		if eventsAscSorted && isOverviewEventsAsc(overviewEvents) {
			reverseOverviewEvents(overviewEvents)
			topN := min(ringTotal, eventLimit)
			recentEvents = make([]EventRecord, 0, topN)
			for i := 0; i < topN; i++ {
				slot := (ringTotal - 1 - i) % eventLimit
				var full EventRecord
				if DecodeEventRecord(ringDocs[slot], &full) == nil {
					recentEvents = append(recentEvents, full)
				}
			}
		} else {
			sortOverviewEventsDesc(overviewEvents)
			topN := min(len(overviewEvents), eventLimit)
			if topN > 0 {
				c.mu.RLock()
				recentEvents = make([]EventRecord, 0, topN)
				if !c.closed {
					c.eventsMu.RLock()
					if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
						var buf []byte
						for i := 0; i < topN; i++ {
							raw, nextBuf, found, gErr := evtReader.GetIntoJSON([]byte(overviewEvents[i].ID), buf)
							buf = nextBuf
							if gErr != nil || !found || len(raw) == 0 {
								continue
							}
							var full EventRecord
							if DecodeEventRecord(raw, &full) == nil {
								recentEvents = append(recentEvents, full)
							}
						}
						_ = evtReader.Close()
					}
					c.eventsMu.RUnlock()
				}
				c.mu.RUnlock()
			}
		}
	}

	agents15m := make(map[string]struct{})
	agentsWindow := make(map[string]struct{})
	sessions := make(map[string]*AgentSessionSummary)

	for _, t := range turns {
		overview.Turns24h++
		if t.AgentID != "" {
			agentsWindow[t.AgentID] = struct{}{}
			if t.CreatedAt >= cut15m {
				agents15m[t.AgentID] = struct{}{}
			}
		}
		key := t.AgentID + "::" + t.SessionID
		s, ok := sessions[key]
		if !ok {
			sessions[key] = &AgentSessionSummary{
				AgentID:     t.AgentID,
				SessionID:   t.SessionID,
				Host:        t.Host,
				Repo:        c.canonicalizeRepo(t.Repo),
				TaskRef:     t.TaskRef,
				Status:      t.Status,
				Summary:     t.Summary,
				NextAction:  t.NextAction,
				LastSeenAt:  t.CreatedAt,
				LastSeenISO: t.CreatedAtISO,
				TurnCount:   1,
			}
		} else {
			s.TurnCount++
		}
	}

	latencies := make([]int64, 0, len(overviewEvents))
	for _, e := range overviewEvents {
		overview.Queries24h++
		if e.IsError {
			overview.Errors24h++
		}
		if e.ZeroHits {
			overview.ZeroHitQueries24h++
		}
		if e.FallbackNote != "" {
			overview.FallbackQueries24h++
		}
		if e.Tool != "" {
			overview.ToolCounts24h[e.Tool]++
		}
		overview.TotalReqTokens24h += int64(e.EstReqTokens)
		overview.TotalRespTokens24h += int64(e.EstRespTokens)
		latencies = append(latencies, e.LatencyMs)
		eRepoLow := strings.ToLower(c.canonicalizeRepo(e.Repo))
		if eRepoLow != "" {
			repoQueries24h[eRepoLow]++
		}
		var seenExtra map[string]struct{}
		for _, r := range e.Repos {
			k := strings.ToLower(c.canonicalizeRepo(r))
			if k == "" || k == eRepoLow {
				continue
			}
			if len(e.Repos) > 1 {
				if seenExtra == nil {
					seenExtra = make(map[string]struct{}, len(e.Repos))
				}
				if _, dup := seenExtra[k]; dup {
					continue
				}
				seenExtra[k] = struct{}{}
			}
			repoQueries24h[k]++
		}
		if e.AgentID != "" {
			agentsWindow[e.AgentID] = struct{}{}
			if e.CreatedAt >= cut15m {
				agents15m[e.AgentID] = struct{}{}
			}
			if e.SessionID != "" {
				key := e.AgentID + "::" + e.SessionID
				if s, ok := sessions[key]; ok {
					s.MCPCallCount++
					if e.CreatedAt > s.LastSeenAt {
						s.LastSeenAt = e.CreatedAt
						s.LastSeenISO = e.CreatedAtISO
					}
				}
			}
		}
	}

	overview.ActiveAgents15m = len(agents15m)
	overview.ActiveAgents24h = len(agentsWindow)
	if overview.Queries24h > 0 {
		overview.ErrorRatePct24h = float64(overview.Errors24h) * 100.0 / float64(overview.Queries24h)
	}
	if len(latencies) > 0 {
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		overview.P50LatencyMs24h = percentileInt64(latencies, 0.50)
		overview.P95LatencyMs24h = percentileInt64(latencies, 0.95)
	}
	overview.ToolBreakdown = computeToolBreakdownOverview(overviewEvents)
	overview.FailureGroups = computeFailureGroupsOverview(overviewEvents)
	overview.ClientBreakdown = computeClientBreakdownOverview(overviewEvents)
	overview.ModelBreakdown = computeModelBreakdownOverview(overviewEvents)

	sessionList := make([]AgentSessionSummary, 0, len(sessions))
	for _, s := range sessions {
		sessionList = append(sessionList, *s)
	}
	sort.Slice(sessionList, func(i, j int) bool {
		return sessionList[i].LastSeenAt > sessionList[j].LastSeenAt
	})
	if len(turns) > turnLimit {
		turns = turns[:turnLimit]
	}
	if len(recentEvents) > eventLimit {
		recentEvents = recentEvents[:eventLimit]
	}
	return overview, repoQueries24h, sessionList, turns, recentEvents
}

// AgentSessionSummaries computes per-agent session summaries (turns + MCP call
// counts) without materializing full EventRecords or computing tool/failure
// breakdowns. Used by /api/agents to avoid redundant overview aggregation.
func (c *ControlStore) AgentSessionSummaries(now time.Time, window time.Duration, repo string) []AgentSessionSummary {
	if c == nil {
		return nil
	}
	var cutWindow int64
	if window > 0 {
		cutWindow = now.Add(-window).Unix()
	}
	wantRepoRaw := strings.TrimSpace(repo)
	wantRepoKeys := c.repoMatchKeys(wantRepoRaw)

	var turns []TurnRecord
	turnsAscSorted := false

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil
	}

	// 1. Load turns in window.
	c.turnsMu.RLock()
	if cutWindow > 0 && wantRepoRaw == "" {
		var truncated bool
		var err error
		if turnReader, rErr := doccodec.NewReader(c.turnsCol); rErr == nil {
			truncated, err = c.turnsCol.ScanBorrowedDocumentsByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
				Limit: maxSingleSnapshotScan,
			}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
				jsonDoc, mErr := turnReader.JSON(doc.Document)
				if mErr != nil {
					return true, nil
				}
				var rec TurnRecord
				if DecodeTurnRecord(jsonDoc, &rec) == nil && rec.CreatedAt >= cutWindow {
					turns = append(turns, rec)
				}
				return true, nil
			})
			_ = turnReader.Close()
		} else {
			err = rErr
		}
		if err == nil && !truncated {
			c.idxStats.recordIndexed(ColAgentTurns, "created_at")
			turnsAscSorted = true
		} else {
			turns = turns[:0]
			if ids, _, rErr := c.turnsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); rErr == nil {
				c.idxStats.recordIndexed(ColAgentTurns, "created_at")
				for _, rec := range c.loadTurnsByIDsLocked(ids) {
					if rec.CreatedAt >= cutWindow {
						turns = append(turns, rec)
					}
				}
				turnsAscSorted = true
			}
		}
	} else {
		var idSets [][][]byte
		var usedIdx []string
		if cutWindow > 0 {
			if ids, _, err := c.turnsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "created_at")
			}
		}
		if wantRepoRaw != "" {
			if ids, idxs, ok := c.lookupRepoIndexIDsLocked(c.turnsCol, wantRepoRaw, false); ok {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, idxs...)
			}
		}
		if len(idSets) > 0 {
			c.idxStats.recordIndexed(ColAgentTurns, usedIdx...)
			for _, rec := range c.loadTurnsByIDsLocked(intersectBytes(idSets)) {
				if len(wantRepoKeys) > 0 && !c.repoMatchesKeys(rec.Repo, wantRepoKeys) {
					continue
				}
				if cutWindow > 0 && rec.CreatedAt < cutWindow {
					continue
				}
				turns = append(turns, rec)
			}
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.turnsCol, func(_, doc []byte) error {
				var rec TurnRecord
				if DecodeTurnRecord(doc, &rec) == nil {
					if len(wantRepoKeys) > 0 && !c.repoMatchesKeys(rec.Repo, wantRepoKeys) {
						return nil
					}
					if cutWindow > 0 && rec.CreatedAt < cutWindow {
						return nil
					}
					turns = append(turns, rec)
				}
				return nil
			})
		}
	}
	c.turnsMu.RUnlock()

	if len(turns) == 0 {
		c.mu.RUnlock()
		return nil
	}

	if turnsAscSorted && isTurnsAsc(turns) {
		reverseTurns(turns)
	} else {
		sort.Slice(turns, func(i, j int) bool {
			if turns[i].CreatedAt != turns[j].CreatedAt {
				return turns[i].CreatedAt > turns[j].CreatedAt
			}
			return turns[i].ID > turns[j].ID
		})
	}

	sessions := make(map[string]*AgentSessionSummary, len(turns))
	for _, t := range turns {
		key := t.AgentID + "::" + t.SessionID
		s, ok := sessions[key]
		if !ok {
			sessions[key] = &AgentSessionSummary{
				AgentID:     t.AgentID,
				SessionID:   t.SessionID,
				Host:        t.Host,
				Repo:        c.canonicalizeRepo(t.Repo),
				TaskRef:     t.TaskRef,
				Status:      t.Status,
				Summary:     t.Summary,
				NextAction:  t.NextAction,
				LastSeenAt:  t.CreatedAt,
				LastSeenISO: t.CreatedAtISO,
				TurnCount:   1,
			}
		} else {
			s.TurnCount++
		}
	}

	// 2. Count matching MCP events per discovered turn session using zero-alloc
	// jsonparser field scanning in a single TreeDB snapshot.
	c.eventsMu.RLock()
	var keyBuf []byte
	scannedEvents := false
	if cutWindow > 0 && wantRepoRaw == "" {
		var truncated bool
		var err error
		if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
			truncated, err = c.eventsCol.ScanBorrowedDocumentsByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
				Limit: maxSingleSnapshotScan,
			}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
				jsonDoc, mErr := evtReader.JSON(doc.Document)
				if mErr != nil {
					return true, nil
				}
				applyEventTouchZeroAllocKeys(jsonDoc, cutWindow, wantRepoKeys, sessions, &keyBuf)
				return true, nil
			})
			_ = evtReader.Close()
		} else {
			err = rErr
		}
		if err == nil && !truncated {
			c.idxStats.recordIndexed(ColMCPEvents, "created_at")
			scannedEvents = true
		}
	}
	if !scannedEvents {
		var idSets [][][]byte
		var usedIdx []string
		if cutWindow > 0 {
			if ids, _, err := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cutWindow, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "created_at")
			}
		}
		if wantRepoRaw != "" {
			if ids, idxs, ok := c.lookupRepoIndexIDsLocked(c.eventsCol, wantRepoRaw, true); ok {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, idxs...)
			}
		}
		if len(idSets) > 0 {
			c.idxStats.recordIndexed(ColMCPEvents, usedIdx...)
			if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
				var buf []byte
				for _, id := range intersectBytes(idSets) {
					raw, nextBuf, found, gErr := evtReader.GetIntoJSON(id, buf)
					buf = nextBuf
					if gErr != nil || !found || len(raw) == 0 {
						continue
					}
					applyEventTouchZeroAllocKeys(raw, cutWindow, wantRepoKeys, sessions, &keyBuf)
				}
				_ = evtReader.Close()
			}
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.eventsCol, func(_, doc []byte) error {
				applyEventTouchZeroAllocKeys(doc, cutWindow, wantRepoKeys, sessions, &keyBuf)
				return nil
			})
		}
	}
	c.eventsMu.RUnlock()
	c.mu.RUnlock()

	sessionList := make([]AgentSessionSummary, 0, len(sessions))
	for _, s := range sessions {
		sessionList = append(sessionList, *s)
	}
	sort.Slice(sessionList, func(i, j int) bool {
		return sessionList[i].LastSeenAt > sessionList[j].LastSeenAt
	})
	return sessionList
}

// RepoQueries24h returns per-repo MCP query counts over the last 24h using a
// single-snapshot slim scan without loading turns or building breakdowns.
func (c *ControlStore) RepoQueries24h(now time.Time) map[string]int {
	out := make(map[string]int)
	if c == nil {
		return out
	}
	cut24h := now.Add(-24 * time.Hour).Unix()
	tally := func(r eventRepoOnlyDoc) {
		repoLow := strings.ToLower(c.canonicalizeRepo(r.Repo))
		if repoLow != "" {
			out[repoLow]++
		}
		var seenExtra map[string]struct{}
		for _, rr := range r.Repos {
			k := strings.ToLower(c.canonicalizeRepo(rr))
			if k == "" || k == repoLow {
				continue
			}
			if len(r.Repos) > 1 {
				if seenExtra == nil {
					seenExtra = make(map[string]struct{}, len(r.Repos))
				}
				if _, dup := seenExtra[k]; dup {
					continue
				}
				seenExtra[k] = struct{}{}
			}
			out[k]++
		}
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return out
	}
	c.eventsMu.RLock()
	defer c.eventsMu.RUnlock()
	if c.eventsCol == nil {
		return out
	}
	var truncated bool
	var err error
	if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
		truncated, err = c.eventsCol.ScanBorrowedDocumentsByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: cut24h, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
			Limit: maxSingleSnapshotScan,
		}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
			jsonDoc, mErr := evtReader.JSON(doc.Document)
			if mErr != nil {
				return true, nil
			}
			var r eventRepoOnlyDoc
			if unmarshalEventRepoOnlyFast(jsonDoc, &r) {
				tally(r)
			}
			return true, nil
		})
		_ = evtReader.Close()
	} else {
		err = rErr
	}
	if err == nil && !truncated {
		c.idxStats.recordIndexed(ColMCPEvents, "created_at")
		return out
	}
	clear(out)
	if ids, _, rErr := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
		Lower: collections.IndexRangeBound{Value: cut24h, Inclusive: true},
		Upper: collections.IndexRangeBound{Unbounded: true},
	}); rErr == nil {
		c.idxStats.recordIndexed(ColMCPEvents, "created_at")
		if evtReader, rErr2 := doccodec.NewReader(c.eventsCol); rErr2 == nil {
			var buf []byte
			for _, id := range ids {
				raw, nextBuf, found, gErr := evtReader.GetIntoJSON(id, buf)
				buf = nextBuf
				if gErr != nil || !found || len(raw) == 0 {
					continue
				}
				var r eventRepoOnlyDoc
				if unmarshalEventRepoOnlyFast(raw, &r) {
					tally(r)
				}
			}
			_ = evtReader.Close()
		}
	}
	return out
}

func isTurnsAsc(turns []TurnRecord) bool {
	for i := 1; i < len(turns); i++ {
		if turns[i].CreatedAt < turns[i-1].CreatedAt ||
			(turns[i].CreatedAt == turns[i-1].CreatedAt && turns[i].ID < turns[i-1].ID) {
			return false
		}
	}
	return true
}

func reverseTurns(turns []TurnRecord) {
	for i, j := 0, len(turns)-1; i < j; i, j = i+1, j-1 {
		turns[i], turns[j] = turns[j], turns[i]
	}
}

func isOverviewEventsAsc(events []eventOverviewDoc) bool {
	for i := 1; i < len(events); i++ {
		if events[i].CreatedAt < events[i-1].CreatedAt ||
			(events[i].CreatedAt == events[i-1].CreatedAt && events[i].ID < events[i-1].ID) {
			return false
		}
	}
	return true
}

func reverseOverviewEvents(events []eventOverviewDoc) {
	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
}

func sortOverviewEventsDesc(events []eventOverviewDoc) {
	sort.Slice(events, func(i, j int) bool {
		if events[i].CreatedAt != events[j].CreatedAt {
			return events[i].CreatedAt > events[j].CreatedAt
		}
		return events[i].ID > events[j].ID
	})
}

func eventMatchesRepo(rec EventRecord, wantRepoLower string) bool {
	if strings.ToLower(rec.Repo) == wantRepoLower {
		return true
	}
	for _, r := range rec.Repos {
		if strings.ToLower(r) == wantRepoLower {
			return true
		}
	}
	return false
}

// Prune deletes events older than eventRetention and turns older than turnRetention
// using TreeDB's created_at range index.
func (c *ControlStore) Prune(now time.Time, eventRetention, turnRetention time.Duration) (deletedEvents, deletedTurns int, err error) {
	if c == nil {
		return 0, 0, nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.closed {
		return 0, 0, nil
	}
	c.writeMu.RLock()
	if eventRetention > 0 {
		cut := now.Add(-eventRetention).Unix()
		c.eventsMu.Lock()
		var delIDs [][]byte
		if ids, _, rErr := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: int64(1), Inclusive: true},
			Upper: collections.IndexRangeBound{Value: cut, Inclusive: false},
		}); rErr == nil {
			c.idxStats.recordIndexed(ColMCPEvents, "created_at")
			delIDs = ids
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.eventsCol, func(id, doc []byte) error {
				var rec EventRecord
				if DecodeEventRecord(doc, &rec) == nil && rec.CreatedAt > 0 && rec.CreatedAt < cut {
					delIDs = append(delIDs, append([]byte(nil), id...))
				}
				return nil
			})
		}
		for _, id := range delIDs {
			if deleted, dErr := c.eventsCol.DeleteDocument(id); dErr == nil && deleted {
				deletedEvents++
				c.eventsCount.Add(-1)
			}
		}
		c.eventsMu.Unlock()
	}
	if turnRetention > 0 {
		cut := now.Add(-turnRetention).Unix()
		c.turnsMu.Lock()
		var delIDs [][]byte
		if ids, _, rErr := c.turnsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: int64(1), Inclusive: true},
			Upper: collections.IndexRangeBound{Value: cut, Inclusive: false},
		}); rErr == nil {
			c.idxStats.recordIndexed(ColAgentTurns, "created_at")
			delIDs = ids
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.turnsCol, func(id, doc []byte) error {
				var rec TurnRecord
				if DecodeTurnRecord(doc, &rec) == nil && rec.CreatedAt > 0 && rec.CreatedAt < cut {
					delIDs = append(delIDs, append([]byte(nil), id...))
				}
				return nil
			})
		}
		for _, id := range delIDs {
			if deleted, dErr := c.turnsCol.DeleteDocument(id); dErr == nil && deleted {
				deletedTurns++
				c.turnsCount.Add(-1)
			}
		}
		c.turnsMu.Unlock()
	}
	deletedTrends := c.pruneStorageTrendsLocked(now, DefaultStorageTrendRetention)
	c.writeMu.RUnlock()
	if deletedEvents > 0 || deletedTurns > 0 || deletedTrends > 0 {
		err = c.syncDurable()
	}
	return deletedEvents, deletedTurns, err
}

func capStringSlice(in []string, maxItems, maxRunes int) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(in), maxItems))
	for _, s := range in {
		t := trimRunes(s, maxRunes)
		if t == "" {
			continue
		}
		out = append(out, t)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}
