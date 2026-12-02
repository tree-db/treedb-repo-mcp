package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"
	backenddb "github.com/snissn/gomap/TreeDB/db"

	"github.com/snissn/treedb-repo-mcp/internal/coord"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/store"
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
	Summary      string   `json:"summary"`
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
	ToolsUsed    []string `json:"tools_used,omitempty"`
	FilesTouched []string `json:"files_touched,omitempty"`
	NextAction   string   `json:"next_action,omitempty"`
	CreatedAt    int64    `json:"created_at"` // unix seconds
	CreatedAtISO string   `json:"created_at_iso"`
}

// EventInput captures passive telemetry for one MCP tool invocation.
type EventInput struct {
	Tool         string   `json:"tool"`
	Repo         string   `json:"repo,omitempty"`
	Repos        []string `json:"repos,omitempty"`
	AgentID      string   `json:"agent_id,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	Host         string   `json:"host,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	QueryPreview string   `json:"query_preview,omitempty"`
	LatencyMs    int64    `json:"latency_ms"`
	Hits         int      `json:"hits,omitempty"`
	ZeroHits     bool     `json:"zero_hits,omitempty"`
	Truncated    bool     `json:"truncated,omitempty"`
	FallbackNote string   `json:"fallback_note,omitempty"`
	IsError      bool     `json:"is_error,omitempty"`
	ErrorMsg     string   `json:"error_msg,omitempty"`
}

// EventRecord is a persisted MCP tool call event.
type EventRecord struct {
	ID           string   `json:"id"`
	Tool         string   `json:"tool"`
	Repo         string   `json:"repo,omitempty"`
	Repos        []string `json:"repos,omitempty"`
	AgentID      string   `json:"agent_id,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	Host         string   `json:"host,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	QueryPreview string   `json:"query_preview,omitempty"`
	LatencyMs    int64    `json:"latency_ms"`
	Hits         int      `json:"hits,omitempty"`
	ZeroHits     bool     `json:"zero_hits,omitempty"`
	Truncated    bool     `json:"truncated,omitempty"`
	FallbackNote string   `json:"fallback_note,omitempty"`
	IsError      bool     `json:"is_error,omitempty"`
	ErrorMsg     string   `json:"error_msg,omitempty"`
	CreatedAt    int64    `json:"created_at"`
	CreatedAtISO string   `json:"created_at_iso"`
}

// EventFilter filters ListEvents queries for evaluation and debugging.
type EventFilter struct {
	Tool         string
	Repo         string
	ErrorsOnly   bool
	ZeroHitsOnly bool
	MinLatencyMs int64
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
	Repo    string
	AgentID string
	Status  string
	Query   string
	Limit   int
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
	ActiveAgents15m    int            `json:"active_agents_15m"`
	ActiveAgents24h    int            `json:"active_agents_24h"`
	Turns24h           int            `json:"turns_24h"`
	Queries24h         int            `json:"queries_24h"`
	Errors24h          int            `json:"errors_24h"`
	ErrorRatePct24h    float64        `json:"error_rate_pct_24h"`
	ZeroHitQueries24h  int            `json:"zero_hit_queries_24h"`
	FallbackQueries24h int            `json:"fallback_queries_24h"`
	P50LatencyMs24h    int64          `json:"p50_latency_ms_24h"`
	P95LatencyMs24h    int64          `json:"p95_latency_ms_24h"`
	ToolCounts24h      map[string]int `json:"tool_counts_24h"`
}

// ControlStore stores agent turns, passive MCP events, and per-repo usage in a
// dedicated TreeDB database (control.db).
type ControlStore struct {
	dir     string
	backend *backenddb.DB
	closeDB func() error
	manager *collections.CollectionManager

	turnsCol  *collections.Collection
	eventsCol *collections.Collection
	usageCol  *collections.Collection
	coord     *coord.Service

	mu     sync.Mutex
	closed bool
}

// OpenControlStore opens or creates the TreeDB control store at dir.
func OpenControlStore(dir string) (*ControlStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("telemetry: control_db_dir is required")
	}
	dbDir := filepath.Join(dir, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return nil, fmt.Errorf("telemetry: create dir: %w", err)
	}
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff

	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		return nil, fmt.Errorf("telemetry: open treedb %q: %w", dbDir, err)
	}
	mgr := collections.NewCollectionManager(backend)
	cs := &ControlStore{
		dir:     dir,
		backend: backend,
		closeDB: closeFn,
		manager: mgr,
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
	cs.coord = coordSvc
	return cs, nil
}

// Coord returns the shared agent messaging, lease, and coordination service backed by control.db.
func (c *ControlStore) Coord() *coord.Service {
	if c == nil {
		return nil
	}
	return c.coord
}

func (c *ControlStore) ensureCollections() error {
	metas := []*collections.CollectionMeta{
		{
			Name: ColAgentTurns,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatJSON,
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
				DocumentFormat:          collections.DocumentFormatJSON,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "tool", Field: "tool", ValueType: collections.IndexValueString},
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
				{Name: "is_error", Field: "is_error", ValueType: collections.IndexValueBool},
				{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColRepoUsage,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatJSON,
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
		opened[meta.Name] = col
	}
	c.turnsCol = opened[ColAgentTurns]
	c.eventsCol = opened[ColMCPEvents]
	c.usageCol = opened[ColRepoUsage]
	return nil
}

// Close flushes, checkpoints, and closes the control store.
func (c *ControlStore) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var errs []error
	if c.manager != nil {
		if err := c.manager.FlushAll(); err != nil {
			errs = append(errs, err)
		}
		if c.backend != nil {
			if err := c.backend.Checkpoint(); err != nil {
				errs = append(errs, err)
			}
		}
		if err := c.manager.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.closeDB != nil {
		if err := c.closeDB(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SyncDurable flushes collections and checkpoints TreeDB.
func (c *ControlStore) SyncDurable() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.syncDurableLocked()
}

func (c *ControlStore) syncDurableLocked() error {
	if c.closed {
		return nil
	}
	if err := c.manager.FlushAll(); err != nil {
		return err
	}
	if c.backend != nil {
		return c.backend.Checkpoint()
	}
	return nil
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
	summary := trimRunes(in.Summary, 600)
	if agentID == "" {
		return TurnRecord{}, errors.New("agent_id is required")
	}
	if sessionID == "" {
		return TurnRecord{}, errors.New("session_id is required")
	}
	if summary == "" {
		return TurnRecord{}, errors.New("summary is required")
	}
	if err := memory.ScanSecrets(summary, in.TaskRef, in.NextAction, in.Branch, strings.Join(in.FilesTouched, " ")); err != nil {
		return TurnRecord{}, err
	}

	now := time.Now().UTC()
	rec := TurnRecord{
		ID:           newTimeSortedID("turn", now),
		AgentID:      agentID,
		SessionID:    sessionID,
		Host:         trimRunes(in.Host, 120),
		Repo:         trimRunes(in.Repo, 160),
		TaskRef:      trimRunes(in.TaskRef, 160),
		Branch:       trimRunes(in.Branch, 160),
		HeadSHA:      trimRunes(in.HeadSHA, 64),
		Status:       normalizeTurnStatus(in.Status),
		Summary:      summary,
		ToolsUsed:    capStringSlice(in.ToolsUsed, 24, 80),
		FilesTouched: capStringSlice(in.FilesTouched, 40, 240),
		NextAction:   trimRunes(in.NextAction, 300),
		CreatedAt:    now.Unix(),
		CreatedAtISO: now.Format(time.RFC3339),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return TurnRecord{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return TurnRecord{}, errors.New("telemetry: control store closed")
	}
	if _, err := c.turnsCol.Insert([]byte(rec.ID), raw); err != nil {
		return TurnRecord{}, fmt.Errorf("telemetry: insert turn: %w", err)
	}
	if rec.Repo != "" {
		_ = c.touchRepoLocked(rec.Repo, rec.AgentID, "register_turn", now, false)
	}
	if err := c.syncDurableLocked(); err != nil {
		return rec, err
	}
	return rec, nil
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
	rec := EventRecord{
		ID:           newTimeSortedID("evt", now),
		Tool:         trimRunes(ev.Tool, 80),
		Repo:         trimRunes(ev.Repo, 160),
		Repos:        capStringSlice(ev.Repos, 24, 160),
		AgentID:      trimRunes(ev.AgentID, 120),
		SessionID:    trimRunes(ev.SessionID, 120),
		Host:         trimRunes(ev.Host, 120),
		Mode:         trimRunes(ev.Mode, 40),
		QueryPreview: qp,
		LatencyMs:    ev.LatencyMs,
		Hits:         ev.Hits,
		ZeroHits:     ev.ZeroHits,
		Truncated:    ev.Truncated,
		FallbackNote: trimRunes(ev.FallbackNote, 120),
		IsError:      ev.IsError,
		ErrorMsg:     trimRunes(ev.ErrorMsg, 240),
		CreatedAt:    now.Unix(),
		CreatedAtISO: now.Format(time.RFC3339),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if _, err := c.eventsCol.Insert([]byte(rec.ID), raw); err != nil {
		return err
	}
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
	return nil
}

// TouchRepo records activity for repo without incrementing query counts.
func (c *ControlStore) TouchRepo(repo, agentID, tool string) {
	if c == nil || strings.TrimSpace(repo) == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	_ = c.touchRepoLocked(repo, agentID, tool, time.Now().UTC(), false)
}

func (c *ControlStore) touchRepoLocked(repo, agentID, tool string, now time.Time, incQuery bool) error {
	key := strings.ToLower(strings.TrimSpace(repo))
	if key == "" {
		return nil
	}
	var u RepoUsage
	existing, err := c.usageCol.Get([]byte(key))
	if err == nil && len(existing) > 0 {
		_ = json.Unmarshal(existing, &u)
	}
	if u.Repo == "" {
		u.Repo = strings.TrimSpace(repo)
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
	raw, err := json.Marshal(u)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		_, err = c.usageCol.Insert([]byte(key), raw)
		return err
	}
	_, _, err = c.usageCol.Update([]byte(key), func([]byte) ([]byte, bool, error) {
		return raw, true, nil
	})
	return err
}

func forEachDoc(col *collections.Collection, fn func(id, doc []byte) error) error {
	const pageSize = 4096
	var afterID []byte
	for {
		var lastID []byte
		more, err := col.ScanDocumentsAfterFunc(afterID, pageSize, func(rec collections.DocumentRecord) (bool, error) {
			lastID = append(lastID[:0], rec.ID...)
			if err := fn(rec.ID, rec.Document); err != nil {
				return false, err
			}
			return true, nil
		})
		if err != nil {
			return err
		}
		if !more || len(lastID) == 0 {
			return nil
		}
		afterID = append(afterID[:0], lastID...)
	}
}

// RepoUsageMap returns all persisted repo usage records keyed by lowercase repo name.
func (c *ControlStore) RepoUsageMap() map[string]RepoUsage {
	out := make(map[string]RepoUsage)
	if c == nil {
		return out
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return out
	}
	_ = forEachDoc(c.usageCol, func(id, doc []byte) error {
		var u RepoUsage
		if json.Unmarshal(doc, &u) == nil {
			out[strings.ToLower(string(id))] = u
		}
		return nil
	})
	return out
}

// ListTurns returns matching turns sorted newest-first.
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
	wantRepo := strings.ToLower(strings.TrimSpace(filter.Repo))
	wantAgent := strings.ToLower(strings.TrimSpace(filter.AgentID))
	wantStatus := strings.ToLower(strings.TrimSpace(filter.Status))
	wantQ := strings.ToLower(strings.TrimSpace(filter.Query))

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, nil
	}
	var all []TurnRecord
	err := forEachDoc(c.turnsCol, func(_, doc []byte) error {
		var rec TurnRecord
		if json.Unmarshal(doc, &rec) != nil {
			return nil
		}
		if wantRepo != "" && strings.ToLower(rec.Repo) != wantRepo {
			return nil
		}
		if wantAgent != "" && !strings.Contains(strings.ToLower(rec.AgentID), wantAgent) {
			return nil
		}
		if wantStatus != "" && strings.ToLower(rec.Status) != wantStatus {
			return nil
		}
		if wantQ != "" {
			hay := strings.ToLower(rec.Summary + " " + rec.TaskRef + " " + rec.AgentID + " " + rec.Repo + " " + rec.NextAction + " " + rec.Host)
			if !strings.Contains(hay, wantQ) {
				return nil
			}
		}
		all = append(all, rec)
		return nil
	})
	if err != nil {
		return nil, err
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

// ListEvents returns MCP events matching filter sorted newest-first.
func (c *ControlStore) ListEvents(filter EventFilter) ([]EventRecord, error) {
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
	wantTool := strings.ToLower(strings.TrimSpace(filter.Tool))
	wantRepo := strings.ToLower(strings.TrimSpace(filter.Repo))

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, nil
	}
	var all []EventRecord
	err := forEachDoc(c.eventsCol, func(_, doc []byte) error {
		var rec EventRecord
		if json.Unmarshal(doc, &rec) != nil {
			return nil
		}
		if wantTool != "" && strings.ToLower(rec.Tool) != wantTool {
			return nil
		}
		if wantRepo != "" && strings.ToLower(rec.Repo) != wantRepo {
			matched := false
			for _, r := range rec.Repos {
				if strings.ToLower(r) == wantRepo {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}
		if filter.ErrorsOnly && !rec.IsError {
			return nil
		}
		if filter.ZeroHitsOnly && !rec.ZeroHits {
			return nil
		}
		if filter.MinLatencyMs > 0 && rec.LatencyMs < filter.MinLatencyMs {
			return nil
		}
		all = append(all, rec)
		return nil
	})
	if err != nil {
		return nil, err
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
// recent turns, and recent events in a single pass.
func (c *ControlStore) DashboardSnapshot(now time.Time, turnLimit, eventLimit int) (DashboardOverview, map[string]int, []AgentSessionSummary, []TurnRecord, []EventRecord) {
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
	cut24h := now.Add(-24 * time.Hour).Unix()
	cut15m := now.Add(-15 * time.Minute).Unix()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return overview, repoQueries24h, nil, nil, nil
	}

	var turns []TurnRecord
	var events []EventRecord
	_ = forEachDoc(c.turnsCol, func(_, doc []byte) error {
		var rec TurnRecord
		if json.Unmarshal(doc, &rec) == nil {
			turns = append(turns, rec)
		}
		return nil
	})
	_ = forEachDoc(c.eventsCol, func(_, doc []byte) error {
		var rec EventRecord
		if json.Unmarshal(doc, &rec) == nil {
			events = append(events, rec)
		}
		return nil
	})

	sort.Slice(turns, func(i, j int) bool {
		if turns[i].CreatedAt != turns[j].CreatedAt {
			return turns[i].CreatedAt > turns[j].CreatedAt
		}
		return turns[i].ID > turns[j].ID
	})
	sort.Slice(events, func(i, j int) bool {
		if events[i].CreatedAt != events[j].CreatedAt {
			return events[i].CreatedAt > events[j].CreatedAt
		}
		return events[i].ID > events[j].ID
	})

	agents15m := make(map[string]struct{})
	agents24h := make(map[string]struct{})
	sessions := make(map[string]*AgentSessionSummary)

	for _, t := range turns {
		if t.CreatedAt >= cut24h {
			overview.Turns24h++
			if t.AgentID != "" {
				agents24h[t.AgentID] = struct{}{}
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
					Repo:        t.Repo,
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
	}

	var latencies []int64
	for _, e := range events {
		if e.CreatedAt >= cut24h {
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
			latencies = append(latencies, e.LatencyMs)
			if e.Repo != "" {
				repoQueries24h[strings.ToLower(e.Repo)]++
			}
			for _, r := range e.Repos {
				k := strings.ToLower(strings.TrimSpace(r))
				if k != "" && k != strings.ToLower(e.Repo) {
					repoQueries24h[k]++
				}
			}
			if e.AgentID != "" {
				agents24h[e.AgentID] = struct{}{}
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
	}

	overview.ActiveAgents15m = len(agents15m)
	overview.ActiveAgents24h = len(agents24h)
	if overview.Queries24h > 0 {
		overview.ErrorRatePct24h = float64(overview.Errors24h) * 100.0 / float64(overview.Queries24h)
	}
	if len(latencies) > 0 {
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		overview.P50LatencyMs24h = latencies[len(latencies)/2]
		p95Idx := int(float64(len(latencies)-1) * 0.95)
		overview.P95LatencyMs24h = latencies[p95Idx]
	}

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
	if len(events) > eventLimit {
		events = events[:eventLimit]
	}
	return overview, repoQueries24h, sessionList, turns, events
}

// Prune deletes events older than eventRetention and turns older than turnRetention.
func (c *ControlStore) Prune(now time.Time, eventRetention, turnRetention time.Duration) (deletedEvents, deletedTurns int, err error) {
	if c == nil {
		return 0, 0, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, 0, nil
	}
	if eventRetention > 0 {
		cut := now.Add(-eventRetention).Unix()
		var delIDs [][]byte
		_ = forEachDoc(c.eventsCol, func(id, doc []byte) error {
			var rec EventRecord
			if json.Unmarshal(doc, &rec) == nil && rec.CreatedAt > 0 && rec.CreatedAt < cut {
				cp := append([]byte(nil), id...)
				delIDs = append(delIDs, cp)
			}
			return nil
		})
		for _, id := range delIDs {
			if dErr := c.eventsCol.Delete(id); dErr == nil {
				deletedEvents++
			}
		}
	}
	if turnRetention > 0 {
		cut := now.Add(-turnRetention).Unix()
		var delIDs [][]byte
		_ = forEachDoc(c.turnsCol, func(id, doc []byte) error {
			var rec TurnRecord
			if json.Unmarshal(doc, &rec) == nil && rec.CreatedAt > 0 && rec.CreatedAt < cut {
				cp := append([]byte(nil), id...)
				delIDs = append(delIDs, cp)
			}
			return nil
		})
		for _, id := range delIDs {
			if dErr := c.turnsCol.Delete(id); dErr == nil {
				deletedTurns++
			}
		}
	}
	if deletedEvents > 0 || deletedTurns > 0 {
		err = c.syncDurableLocked()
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
