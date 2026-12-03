package coord

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
)

const (
	ColAgentPresence = "agent_presence"

	// passivePersistInterval throttles TreeDB writes for passive MCP tool-call
	// presence touches when key agent metadata hasn't changed.
	passivePersistInterval = 30 * time.Second

	// Bounded ephemeral cache caps (TreeDB remains the durable source of truth).
	maxPresenceCacheEntries = 256
	presenceCacheTTLSec     = 30 * 60
	maxPiggySeqEntries      = 512

	// onlineThresholdSec marks an agent as "online" if seen within 3 minutes.
	onlineThresholdSec = 3 * 60
	// activeThresholdSec marks a hook-less agent as "active" if seen within 6 minutes
	// (active leases, live push streams, and active subagents keep an agent active longer).
	activeThresholdSec = 6 * 60
)

// AgentPresenceRecord is a durable presence record stored in TreeDB's
// agent_presence collection (keyed by agent_lower).
type AgentPresenceRecord struct {
	AgentID          string         `json:"agent_id"`
	AgentLower       string         `json:"agent_lower"`
	SessionID        string         `json:"session_id,omitempty"`
	Host             string         `json:"host,omitempty"`
	Client           string         `json:"client,omitempty"`
	Model            string         `json:"model,omitempty"`
	Repo             string         `json:"repo,omitempty"`
	RepoLower        string         `json:"repo_lower,omitempty"`
	Branch           string         `json:"branch,omitempty"`
	TaskRef          string         `json:"task_ref,omitempty"`
	Status           string         `json:"status"` // online | working | idle | blocked | done | offline
	Summary          string         `json:"summary,omitempty"`
	LastTool         string         `json:"last_tool,omitempty"`
	Capabilities     []string       `json:"capabilities,omitempty"`
	FirstSeenAt      int64          `json:"first_seen_at"`
	FirstSeenISO     string         `json:"first_seen_iso"`
	LastSeenAt       int64          `json:"last_seen_at"`
	LastSeenISO      string         `json:"last_seen_iso"`
	CallCount        int64          `json:"call_count"`
	TurnCount        int64          `json:"turn_count"`
	TokenInputTotal  int64          `json:"token_input_total,omitempty"`
	TokenCacheRead   int64          `json:"token_cache_read,omitempty"`
	TokenCacheWrite  int64          `json:"token_cache_write,omitempty"`
	TokenOutputTotal int64          `json:"token_output_total,omitempty"`
	TokenTotal       int64          `json:"token_total,omitempty"`
	TokenCacheHitPct float64        `json:"token_cache_hit_pct,omitempty"`
	LLMCalls         int64          `json:"llm_calls,omitempty"`
	LLMCacheHits     int64          `json:"llm_cache_hits,omitempty"`
	LLMCacheHitPct   float64        `json:"llm_cache_hit_pct,omitempty"`
	ParentSessionID  string         `json:"parent_session_id,omitempty"`
	ParentAgentID    string         `json:"parent_agent_id,omitempty"`
	SubagentRole     string         `json:"subagent_role,omitempty"`
	SubagentChildren []SubagentLink `json:"subagent_children,omitempty"`
}

// TouchPresenceInput updates an agent's presence record (explicit heartbeat or passive tool touch).
type TouchPresenceInput struct {
	AgentID          string         `json:"agent_id"`
	SessionID        string         `json:"session_id,omitempty"`
	Host             string         `json:"host,omitempty"`
	Client           string         `json:"client,omitempty"`
	Model            string         `json:"model,omitempty"`
	Repo             string         `json:"repo,omitempty"`
	Branch           string         `json:"branch,omitempty"`
	TaskRef          string         `json:"task_ref,omitempty"`
	Status           string         `json:"status,omitempty"`
	Summary          string         `json:"summary,omitempty"`
	LastTool         string         `json:"last_tool,omitempty"`
	Capabilities     []string       `json:"capabilities,omitempty"`
	TokenInputTotal  int64          `json:"token_input_total,omitempty"`
	TokenCacheRead   int64          `json:"token_cache_read,omitempty"`
	TokenCacheWrite  int64          `json:"token_cache_write,omitempty"`
	TokenOutputTotal int64          `json:"token_output_total,omitempty"`
	TokenTotal       int64          `json:"token_total,omitempty"`
	LLMCalls         int64          `json:"llm_calls,omitempty"`
	LLMCacheHits     int64          `json:"llm_cache_hits,omitempty"`
	ParentSessionID  string         `json:"parent_session_id,omitempty"`
	ParentAgentID    string         `json:"parent_agent_id,omitempty"`
	SubagentRole     string         `json:"subagent_role,omitempty"`
	SubagentChildren []SubagentLink `json:"subagent_children,omitempty"`
	IncCalls         bool           `json:"-"`
	IncTurns         bool           `json:"-"`
}

// ExternalSessionHint allows callers (such as ControlStore) to merge turn/MCP
// session telemetry into ListActiveAgents without circular package imports.
type ExternalSessionHint struct {
	AgentID      string
	SessionID    string
	Host         string
	Repo         string
	Branch       string
	TaskRef      string
	Status       string
	Summary      string
	LastSeenAt   int64
	LastSeenISO  string
	TurnCount    int
	MCPCallCount int
}

// ActiveAgentsOptions configures unified active-agent discovery.
type ActiveAgentsOptions struct {
	Repo             string
	State            string // "" / "all" | "online" | "active" | "push_ready" | "idle" | "stale"
	Query            string
	SinceUnix        int64
	Limit            int
	ExternalSessions []ExternalSessionHint
}

// AgentSummary is the unified view of one active or recent agent across
// presence, live push subscriptions, sessions, leases, and unread mail.
type AgentSummary struct {
	AgentID             string         `json:"agent_id"`
	SessionID           string         `json:"session_id,omitempty"`
	Host                string         `json:"host,omitempty"`
	Client              string         `json:"client,omitempty"`
	Model               string         `json:"model,omitempty"`
	Repo                string         `json:"repo,omitempty"`
	Branch              string         `json:"branch,omitempty"`
	TaskRef             string         `json:"task_ref,omitempty"`
	Status              string         `json:"status"`
	State               string         `json:"state"`     // online | active | inactive | stale | offline
	IsActive            bool           `json:"is_active"` // true when live-push connected, holding an active lease, or inside an active run
	Summary             string         `json:"summary,omitempty"`
	LastTool            string         `json:"last_tool,omitempty"`
	PushConnected       bool           `json:"push_connected"`
	PushStreams         int            `json:"push_streams"`
	PushTransports      []string       `json:"push_transports,omitempty"`
	DeliveryChannel     string         `json:"delivery_channel"` // live_push | piggyback | inbox_only
	ActiveLeaseCount    int            `json:"active_lease_count"`
	StaleLeaseCount     int            `json:"stale_lease_count"`
	LeasedResources     []string       `json:"leased_resources,omitempty"`
	UnreadCount         int            `json:"unread_count"`
	UrgentUnreadCount   int            `json:"urgent_unread_count"`
	TurnCount           int            `json:"turn_count"`
	CallCount           int64          `json:"call_count"`
	TokenInputTotal     int64          `json:"token_input_total,omitempty"`
	TokenCacheRead      int64          `json:"token_cache_read,omitempty"`
	TokenCacheWrite     int64          `json:"token_cache_write,omitempty"`
	TokenOutputTotal    int64          `json:"token_output_total,omitempty"`
	TokenTotal          int64          `json:"token_total,omitempty"`
	TokenCacheHitPct    float64        `json:"token_cache_hit_pct,omitempty"`
	LLMCalls            int64          `json:"llm_calls,omitempty"`
	LLMCacheHits        int64          `json:"llm_cache_hits,omitempty"`
	LLMCacheHitPct      float64        `json:"llm_cache_hit_pct,omitempty"`
	AliasIDs            []string       `json:"alias_ids,omitempty"`
	ParentSessionID     string         `json:"parent_session_id,omitempty"`
	ParentAgentID       string         `json:"parent_agent_id,omitempty"`
	SubagentRole        string         `json:"subagent_role,omitempty"`
	SubagentChildren    []SubagentLink `json:"subagent_children,omitempty"`
	SubagentCount       int            `json:"subagent_count,omitempty"`
	ActiveSubagentCount int            `json:"active_subagent_count,omitempty"`
	LastSeenAt          int64          `json:"last_seen_at"`
	LastSeenISO         string         `json:"last_seen_iso"`
}

// AgentListSummary aggregates top-level active/inactive agent counts for KPI cards.
type AgentListSummary struct {
	OnlineCount        int     `json:"online_count"`
	PushConnectedCount int     `json:"push_connected_count"`
	ActiveCount        int     `json:"active_count"`
	ActiveTotalCount   int     `json:"active_total_count"`
	InactiveCount      int     `json:"inactive_count"`
	IdleCount          int     `json:"idle_count"`
	StaleCount         int     `json:"stale_count"`
	TotalCount         int     `json:"total_count"`
	TokenInputTotal    int64   `json:"token_input_total,omitempty"`
	TokenCacheRead     int64   `json:"token_cache_read,omitempty"`
	TokenCacheWrite    int64   `json:"token_cache_write,omitempty"`
	TokenOutputTotal   int64   `json:"token_output_total,omitempty"`
	TokenTotal         int64   `json:"token_total,omitempty"`
	TokenCacheHitPct   float64 `json:"token_cache_hit_pct,omitempty"`
	LLMCalls           int64   `json:"llm_calls,omitempty"`
	LLMCacheHits       int64   `json:"llm_cache_hits,omitempty"`
	LLMCacheHitPct     float64 `json:"llm_cache_hit_pct,omitempty"`
}

// PushSubscription represents one low-resource live message push stream
// (SSE, MCP Streamable HTTP SSE, or HTTP long-poll).
type PushSubscription struct {
	ID          uint64
	AgentID     string
	AgentLower  string
	Transport   string // sse | mcp-sse | longpoll | watch
	SessionID   string
	Host        string
	Repo        string
	ConnectedAt int64
	Ch          chan MessageRecord
}

type brokerAgentSnapshot struct {
	AgentID     string
	Streams     int
	Transports  []string
	SessionID   string
	Host        string
	Repo        string
	ConnectedAt int64
}

type pushBroker struct {
	mu      sync.RWMutex
	nextID  uint64
	closed  bool
	closeCh chan struct{}
	byAgent map[string]map[uint64]*PushSubscription
}

func newPushBroker() *pushBroker {
	return &pushBroker{
		closeCh: make(chan struct{}),
		byAgent: make(map[string]map[uint64]*PushSubscription),
	}
}

func (b *pushBroker) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	close(b.closeCh)
	for _, m := range b.byAgent {
		for _, sub := range m {
			close(sub.Ch)
		}
	}
	b.byAgent = make(map[string]map[uint64]*PushSubscription)
}

func (b *pushBroker) ClosedCh() <-chan struct{} {
	if b == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return b.closeCh
}

func (b *pushBroker) Subscribe(agentID, transport, sessionID, host, repo string, nowUnix int64) (*PushSubscription, func()) {
	trimmed := trimRunes(agentID, 120)
	low := strings.ToLower(trimmed)
	if transport == "" {
		transport = "sse"
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		ch := make(chan MessageRecord)
		close(ch)
		return &PushSubscription{AgentID: trimmed, AgentLower: low, Transport: transport, Ch: ch}, func() {}
	}
	b.nextID++
	sub := &PushSubscription{
		ID:          b.nextID,
		AgentID:     trimmed,
		AgentLower:  low,
		Transport:   transport,
		SessionID:   trimRunes(sessionID, 120),
		Host:        trimRunes(host, 120),
		Repo:        trimRunes(repo, 160),
		ConnectedAt: nowUnix,
		Ch:          make(chan MessageRecord, 32),
	}
	m := b.byAgent[low]
	if m == nil {
		m = make(map[uint64]*PushSubscription, 1)
		b.byAgent[low] = m
	}
	m[sub.ID] = sub
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if subs, ok := b.byAgent[low]; ok {
				if _, exists := subs[sub.ID]; exists {
					delete(subs, sub.ID)
					close(sub.Ch)
				}
				if len(subs) == 0 {
					delete(b.byAgent, low)
				}
			}
		})
	}
	return sub, unsub
}

// LiveTargetsFor returns the deduplicated agent IDs that currently have at
// least one live push subscriber matching a message to toLower/broadcast/repoLower.
func (b *pushBroker) LiveTargetsFor(toLower, fromLower, repoLower string, broadcast bool) []string {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed || len(b.byAgent) == 0 {
		return nil
	}
	subMatchesRepo := func(sub *PushSubscription) bool {
		if repoLower == "" || sub.Repo == "" {
			return true
		}
		return strings.ToLower(sub.Repo) == repoLower
	}
	if !broadcast {
		subs := b.byAgent[toLower]
		for _, sub := range subs {
			if subMatchesRepo(sub) {
				return []string{sub.AgentID}
			}
		}
		return nil
	}
	var out []string
	for low, subs := range b.byAgent {
		if low == fromLower || len(subs) == 0 {
			continue
		}
		for _, sub := range subs {
			if subMatchesRepo(sub) {
				out = append(out, sub.AgentID)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// Publish fans out rec to all matching live push subscribers without blocking,
// respecting each subscriber's repo filter and channel capacity.
// Returns the deduplicated agent IDs that actually accepted rec into their stream buffer.
func (b *pushBroker) Publish(rec MessageRecord) []string {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed || len(b.byAgent) == 0 {
		return nil
	}
	subMatchesRepo := func(sub *PushSubscription) bool {
		if rec.RepoLower == "" || sub.Repo == "" {
			return true
		}
		return strings.ToLower(sub.Repo) == rec.RepoLower
	}
	acceptedAgents := make(map[string]string)
	sendToMap := func(low string, subs map[uint64]*PushSubscription) {
		for _, sub := range subs {
			if !subMatchesRepo(sub) {
				continue
			}
			select {
			case sub.Ch <- rec:
				if _, exists := acceptedAgents[low]; !exists {
					acceptedAgents[low] = sub.AgentID
				}
			default:
				// Subscriber buffer full; do not mark delivered so piggyback/catch-up recovers it.
			}
		}
	}
	if rec.Broadcast || isBroadcastTarget(rec.ToAgentID) {
		for low, subs := range b.byAgent {
			if low == rec.FromLower {
				continue
			}
			sendToMap(low, subs)
		}
	} else if subs := b.byAgent[rec.ToLower]; len(subs) > 0 {
		sendToMap(rec.ToLower, subs)
	}
	if len(acceptedAgents) == 0 {
		return nil
	}
	out := make([]string, 0, len(acceptedAgents))
	for _, aid := range acceptedAgents {
		out = append(out, aid)
	}
	sort.Strings(out)
	return out
}

func (b *pushBroker) StreamCount(agentLower string) int {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.byAgent[agentLower])
}

func (b *pushBroker) Snapshot() map[string]brokerAgentSnapshot {
	out := make(map[string]brokerAgentSnapshot)
	if b == nil {
		return out
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for low, subs := range b.byAgent {
		if len(subs) == 0 {
			continue
		}
		var snap brokerAgentSnapshot
		seenT := make(map[string]struct{}, 3)
		for _, sub := range subs {
			if snap.AgentID == "" {
				snap.AgentID = sub.AgentID
			}
			snap.Streams++
			if sub.ConnectedAt > snap.ConnectedAt {
				snap.ConnectedAt = sub.ConnectedAt
				if sub.SessionID != "" {
					snap.SessionID = sub.SessionID
				}
				if sub.Host != "" {
					snap.Host = sub.Host
				}
				if sub.Repo != "" {
					snap.Repo = sub.Repo
				}
			}
			if _, ok := seenT[sub.Transport]; !ok {
				seenT[sub.Transport] = struct{}{}
				snap.Transports = append(snap.Transports, sub.Transport)
			}
		}
		sort.Strings(snap.Transports)
		out[low] = snap
	}
	return out
}

type presenceCacheEntry struct {
	rec           AgentPresenceRecord
	lastPersisted int64
}

type presenceState struct {
	cacheMu sync.Mutex
	cache   map[string]presenceCacheEntry

	msgSeq        atomic.Uint64
	lastAutoPrune atomic.Int64
	piggyMu       sync.Mutex
	piggyLastSeq  map[string]uint64
}

func newPresenceState() *presenceState {
	p := &presenceState{
		cache:        make(map[string]presenceCacheEntry),
		piggyLastSeq: make(map[string]uint64),
	}
	p.msgSeq.Store(1)
	return p
}

func normalizePresenceStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "online", "active", "working", "idle", "inactive", "blocked", "done", "failed", "offline":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "working"
	}
}

func isInactiveTurnStatus(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "done", "idle", "inactive", "failed", "offline":
		return true
	default:
		return false
	}
}

func populatePresenceLowerFields(rec *AgentPresenceRecord) bool {
	changed := false
	al := strings.ToLower(strings.TrimSpace(rec.AgentID))
	rl := strings.ToLower(strings.TrimSpace(rec.Repo))
	if rec.AgentLower != al {
		rec.AgentLower = al
		changed = true
	}
	if rec.RepoLower != rl {
		rec.RepoLower = rl
		changed = true
	}
	return changed
}

// Close marks the service closed, drains in-flight flushes and operations, and
// closes the in-process push broker so active SSE/long-poll streams terminate
// cleanly during daemon shutdown.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	if s.broker != nil {
		s.broker.Close()
	}
}

// SubscribeMessages opens a low-resource live push subscription for agentID
// (blocking zero CPU while idle) and records live presence.
func (s *Service) SubscribeMessages(agentID, transport, sessionID, host, repo string) (*PushSubscription, func(), error) {
	if s == nil {
		return nil, nil, errors.New("coord: service not initialized")
	}
	aid := trimRunes(agentID, 120)
	if aid == "" {
		return nil, nil, errors.New("agent_id is required to subscribe")
	}
	now := s.now()
	sub, rawUnsub := s.broker.Subscribe(aid, transport, sessionID, host, repo, now.Unix())
	if !s.readOnly {
		s.TouchPresencePassive(TouchPresenceInput{
			AgentID:      aid,
			SessionID:    sessionID,
			Host:         host,
			Repo:         repo,
			Status:       "online",
			Client:       transport,
			Capabilities: []string{transport},
		})
	}
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			rawUnsub()
			if s.readOnly || s.broker == nil {
				return
			}
			// When the last live push stream for this agent disconnects, mark
			// stream-driven "online" presence as "offline" so disconnected
			// watchers immediately move to the Inactive partition.
			if s.broker.StreamCount(sub.AgentLower) == 0 {
				s.presence.cacheMu.Lock()
				cur, hasCur := s.presence.cache[sub.AgentLower]
				s.presence.cacheMu.Unlock()
				if !hasCur || cur.rec.Status == "" || cur.rec.Status == "online" {
					_, _ = s.upsertPresence(TouchPresenceInput{
						AgentID: aid,
						Status:  "offline",
					}, true, false)
				}
			}
		})
	}
	return sub, unsub, nil
}

// BrokerClosedCh returns a channel closed when the coord service shuts down.
func (s *Service) BrokerClosedCh() <-chan struct{} {
	if s == nil || s.broker == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.broker.ClosedCh()
}

// TouchPresence explicitly records or heartbeats an agent's presence in TreeDB.
func (s *Service) TouchPresence(_ context.Context, in TouchPresenceInput) (AgentPresenceRecord, error) {
	if s == nil {
		return AgentPresenceRecord{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return AgentPresenceRecord{}, errors.New("coord: store is read-only")
	}
	aid := trimRunes(in.AgentID, 120)
	if aid == "" {
		return AgentPresenceRecord{}, errors.New("agent_id is required")
	}
	if err := memory.ScanSecrets(in.Summary, in.TaskRef, in.Branch); err != nil {
		return AgentPresenceRecord{}, err
	}
	return s.upsertPresence(in, true, true)
}

// TouchPresencePassive cheaply records passive agent presence (from MCP tool
// calls or stream connections). Updates the in-memory presence cache immediately
// and writes to TreeDB at most once every 30s per agent unless key metadata changed.
func (s *Service) TouchPresencePassive(in TouchPresenceInput) {
	if s == nil || s.readOnly {
		return
	}
	aid := trimRunes(in.AgentID, 120)
	if aid == "" {
		return
	}
	if in.Summary != "" && memory.ScanSecrets(in.Summary) != nil {
		in.Summary = ""
	}
	_, _ = s.upsertPresence(in, false, false)
}

func (s *Service) upsertPresence(in TouchPresenceInput, forcePersist, flush bool) (AgentPresenceRecord, error) {
	aid := trimRunes(in.AgentID, 120)
	low := strings.ToLower(aid)
	now := s.now()
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339)

	// Fast check against in-memory cache first.
	s.presence.cacheMu.Lock()
	cached, hasCached := s.presence.cache[low]
	s.presence.cacheMu.Unlock()

	var rec AgentPresenceRecord
	if hasCached {
		rec = cached.rec
	} else if s.presenceCol != nil {
		s.mu.RLock()
		if !s.closed {
			if raw, err := doccodec.GetJSON(s.presenceCol, []byte(low)); err == nil && len(raw) > 0 {
				_ = DecodeAgentPresenceRecord(raw, &rec)
			}
		}
		s.mu.RUnlock()
	}

	prevRepo := rec.RepoLower
	prevStatus := rec.Status
	prevSession := rec.SessionID
	prevTask := rec.TaskRef
	prevSummary := rec.Summary

	if rec.AgentID == "" {
		rec.AgentID = aid
		rec.AgentLower = low
		rec.FirstSeenAt = nowUnix
		rec.FirstSeenISO = nowISO
	} else {
		rec.AgentID = aid
		rec.AgentLower = low
	}
	if v := trimRunes(in.SessionID, 120); v != "" {
		rec.SessionID = v
	}
	if v := trimRunes(in.Host, 120); v != "" {
		rec.Host = v
	}
	if v := trimRunes(in.Client, 60); v != "" {
		rec.Client = v
	}
	if v := trimRunes(in.Model, 80); v != "" {
		rec.Model = v
	}
	if v := trimRunes(in.Repo, 160); v != "" {
		rec.Repo = v
		rec.RepoLower = strings.ToLower(v)
	}
	if v := trimRunes(in.Branch, 160); v != "" {
		rec.Branch = v
	}
	if v := trimRunes(in.TaskRef, 160); v != "" {
		rec.TaskRef = v
	}
	if strings.TrimSpace(in.Status) != "" {
		rec.Status = normalizePresenceStatus(in.Status)
	} else if rec.Status == "" || rec.Status == "offline" {
		rec.Status = "online"
	}
	if v := trimRunes(in.Summary, 400); v != "" {
		rec.Summary = v
	}
	if v := trimRunes(in.LastTool, 80); v != "" {
		rec.LastTool = v
	}
	if len(in.Capabilities) > 0 {
		merged := append([]string(nil), rec.Capabilities...)
		merged = append(merged, in.Capabilities...)
		rec.Capabilities = capStringSlice(merged, 12, 40)
	}
	if in.IncCalls {
		rec.CallCount++
	}
	if in.IncTurns {
		rec.TurnCount++
	}
	if in.TokenInputTotal > 0 || in.TokenCacheRead > 0 || in.TokenCacheWrite > 0 || in.TokenOutputTotal > 0 || in.TokenTotal > 0 {
		if in.TokenInputTotal >= 0 {
			rec.TokenInputTotal = in.TokenInputTotal
		}
		if in.TokenCacheRead >= 0 {
			rec.TokenCacheRead = in.TokenCacheRead
		}
		if in.TokenCacheWrite >= 0 {
			rec.TokenCacheWrite = in.TokenCacheWrite
		}
		if in.TokenOutputTotal >= 0 {
			rec.TokenOutputTotal = in.TokenOutputTotal
		}
		if in.TokenTotal > 0 {
			rec.TokenTotal = in.TokenTotal
		} else {
			rec.TokenTotal = rec.TokenInputTotal + rec.TokenOutputTotal
		}
		if rec.TokenInputTotal > 0 {
			pct := float64(rec.TokenCacheRead) * 100.0 / float64(rec.TokenInputTotal)
			if pct > 100.0 {
				pct = 100.0
			}
			rec.TokenCacheHitPct = float64(int(pct*10+0.5)) / 10.0
		} else {
			rec.TokenCacheHitPct = 0
		}
	}
	if in.LLMCalls > 0 {
		rec.LLMCalls = in.LLMCalls
		if in.LLMCacheHits >= 0 {
			hits := in.LLMCacheHits
			if hits > rec.LLMCalls {
				hits = rec.LLMCalls
			}
			rec.LLMCacheHits = hits
			pct := float64(hits) * 100.0 / float64(rec.LLMCalls)
			rec.LLMCacheHitPct = float64(int(pct*10+0.5)) / 10.0
		}
	}
	if v := trimRunes(in.ParentSessionID, 120); v != "" {
		rec.ParentSessionID = v
	}
	if v := trimRunes(in.ParentAgentID, 120); v != "" {
		rec.ParentAgentID = v
	}
	if v := trimRunes(in.SubagentRole, 80); v != "" {
		rec.SubagentRole = v
	}
	if len(in.SubagentChildren) > 0 {
		rec.SubagentChildren = mergeSubagentLinks(rec.SubagentChildren, in.SubagentChildren)
	}
	rec.LastSeenAt = nowUnix
	rec.LastSeenISO = nowISO
	populatePresenceLowerFields(&rec)

	metaChanged := !hasCached ||
		rec.RepoLower != prevRepo ||
		rec.Status != prevStatus ||
		rec.SessionID != prevSession ||
		rec.TaskRef != prevTask ||
		rec.Summary != prevSummary
	dueForPersist := forcePersist || metaChanged || (nowUnix-cached.lastPersisted) >= int64(passivePersistInterval.Seconds())

	persistedAt := cached.lastPersisted
	if dueForPersist && s.presenceCol != nil && !s.readOnly {
		raw, err := jsoncodec.Marshal(rec)
		if err != nil {
			return rec, err
		}
		unlock := s.lockWrite()
		if s.closed {
			unlock()
			return rec, errors.New("coord: service closed")
		}
		inserted, pErr := s.putDocTrack(s.presenceCol, []byte(low), raw)
		err = pErr
		if err == nil && inserted {
			s.presenceCount.Add(1)
		}
		unlock()
		if err == nil && flush {
			err = s.flushUnlocked()
		}
		if err != nil {
			return rec, fmt.Errorf("coord: upsert presence: %w", err)
		}
		persistedAt = nowUnix
	}

	s.presence.cacheMu.Lock()
	s.presence.putCacheLocked(low, presenceCacheEntry{rec: rec, lastPersisted: persistedAt}, nowUnix)
	s.presence.cacheMu.Unlock()
	return rec, nil
}

func (p *presenceState) putCacheLocked(low string, entry presenceCacheEntry, nowUnix int64) {
	if p.cache == nil {
		p.cache = make(map[string]presenceCacheEntry)
	}
	p.cache[low] = entry
	if len(p.cache) <= maxPresenceCacheEntries {
		return
	}
	// Evict expired entries first.
	cutoff := nowUnix - presenceCacheTTLSec
	for k, v := range p.cache {
		if k != low && v.rec.LastSeenAt < cutoff {
			delete(p.cache, k)
		}
	}
	// If still over cap, evict oldest entries down to cap.
	for len(p.cache) > maxPresenceCacheEntries {
		oldestKey := ""
		var oldestAt int64 = 1<<62 - 1
		for k, v := range p.cache {
			if k == low {
				continue
			}
			if v.rec.LastSeenAt < oldestAt {
				oldestAt = v.rec.LastSeenAt
				oldestKey = k
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.cache, oldestKey)
	}
}

func (p *presenceState) pruneExpiredCacheLocked(nowUnix int64) {
	if len(p.cache) == 0 {
		return
	}
	cutoff := nowUnix - presenceCacheTTLSec
	for k, v := range p.cache {
		if v.rec.LastSeenAt < cutoff {
			delete(p.cache, k)
		}
	}
}

func (p *presenceState) setPiggySeqLocked(low string, seq uint64) {
	if p.piggyLastSeq == nil {
		p.piggyLastSeq = make(map[string]uint64)
	}
	if len(p.piggyLastSeq) >= maxPiggySeqEntries {
		// Evict entries with lowest sequence numbers (oldest idle callers);
		// evicted callers simply run one indexed TreeDB check on their next call.
		target := maxPiggySeqEntries / 2
		type kv struct {
			k string
			v uint64
		}
		items := make([]kv, 0, len(p.piggyLastSeq))
		for k, v := range p.piggyLastSeq {
			items = append(items, kv{k: k, v: v})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].v < items[j].v })
		for i := 0; i < len(items) && len(p.piggyLastSeq) > target; i++ {
			if items[i].k != low {
				delete(p.piggyLastSeq, items[i].k)
			}
		}
	}
	if p.piggyLastSeq[low] < seq {
		p.piggyLastSeq[low] = seq
	}
}

// WaitMessagesOptions configures low-resource blocking long-poll message wait.
type WaitMessagesOptions struct {
	AgentID       string
	Repo          string
	ThreadID      string
	Priority      string
	AfterID       string
	Timeout       time.Duration
	Transport     string
	SessionID     string
	Host          string
	MarkDelivered bool
	Limit         int
}

// WaitMessagesResult is returned by WaitForMessages.
type WaitMessagesResult struct {
	AgentID  string          `json:"agent_id"`
	Messages []MessageRecord `json:"messages"`
	Pushed   bool            `json:"pushed"`
	TimedOut bool            `json:"timed_out,omitempty"`
}

// WaitForMessages implements low-resource long-polling: returns immediately if
// unread messages already exist in TreeDB (via to_lower+broadcast index), or
// blocks on an in-memory subscriber channel (0% CPU) until a message arrives
// or Timeout elapses.
func (s *Service) WaitForMessages(ctx context.Context, opts WaitMessagesOptions) (WaitMessagesResult, error) {
	if s == nil {
		return WaitMessagesResult{}, errors.New("coord: service not initialized")
	}
	aid := trimRunes(opts.AgentID, 120)
	if aid == "" {
		return WaitMessagesResult{}, errors.New("agent_id is required")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 25 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	transport := strings.TrimSpace(opts.Transport)
	if transport == "" {
		transport = "longpoll"
	}

	// Subscribe BEFORE checking inbox so no message published during the check is lost.
	sub, unsub, err := s.SubscribeMessages(aid, transport, opts.SessionID, opts.Host, opts.Repo)
	if err != nil {
		return WaitMessagesResult{}, err
	}
	defer unsub()

	unreadOnly := true
	inbox, err := s.Inbox(ctx, InboxOptions{
		AgentID:    aid,
		Repo:       opts.Repo,
		ThreadID:   opts.ThreadID,
		Priority:   opts.Priority,
		UnreadOnly: &unreadOnly,
		Limit:      limit,
	})
	if err == nil && len(inbox.Messages) > 0 {
		filtered := filterMessagesAfterID(inbox.Messages, opts.AfterID)
		if len(filtered) > 0 {
			if opts.MarkDelivered && !s.readOnly {
				ids := make([]string, 0, len(filtered))
				for _, m := range filtered {
					ids = append(ids, m.ID)
				}
				s.MarkDelivered(ctx, aid, ids, transport)
			}
			return WaitMessagesResult{
				AgentID:  aid,
				Messages: filtered,
				Pushed:   false,
			}, nil
		}
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	repoLow := strings.ToLower(strings.TrimSpace(opts.Repo))
	threadLow := strings.ToLower(strings.TrimSpace(opts.ThreadID))
	prioLow := strings.ToLower(strings.TrimSpace(opts.Priority))

	for {
		select {
		case msg, ok := <-sub.Ch:
			if !ok {
				return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil
			}
			if repoLow != "" && msg.Repo != "" && strings.ToLower(msg.Repo) != repoLow {
				continue
			}
			if threadLow != "" && strings.ToLower(msg.ThreadID) != threadLow {
				continue
			}
			if prioLow != "" && strings.ToLower(msg.Priority) != prioLow {
				continue
			}
			if opts.AfterID != "" && msg.ID <= opts.AfterID {
				continue
			}
			msgs := []MessageRecord{msg}
			// Drain any additional immediately queued messages without blocking.
			for len(msgs) < limit {
				select {
				case next, ok := <-sub.Ch:
					if !ok {
						goto doneDrain
					}
					if repoLow != "" && next.Repo != "" && strings.ToLower(next.Repo) != repoLow {
						continue
					}
					if threadLow != "" && strings.ToLower(next.ThreadID) != threadLow {
						continue
					}
					if prioLow != "" && strings.ToLower(next.Priority) != prioLow {
						continue
					}
					msgs = append(msgs, next)
				default:
					goto doneDrain
				}
			}
		doneDrain:
			if opts.MarkDelivered && !s.readOnly {
				ids := make([]string, 0, len(msgs))
				for _, m := range msgs {
					ids = append(ids, m.ID)
				}
				s.MarkDelivered(ctx, aid, ids, transport)
			}
			return WaitMessagesResult{
				AgentID:  aid,
				Messages: msgs,
				Pushed:   true,
			}, nil
		case <-timer.C:
			return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil
		case <-s.BrokerClosedCh():
			return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil
		case <-ctx.Done():
			return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, ctx.Err()
		}
	}
}

func filterMessagesAfterID(msgs []MessageRecord, afterID string) []MessageRecord {
	afterID = strings.TrimSpace(afterID)
	if afterID == "" {
		return msgs
	}
	out := make([]MessageRecord, 0, len(msgs))
	for _, m := range msgs {
		if m.ID > afterID {
			out = append(out, m)
		}
	}
	return out
}

// PopPiggybackMessages checks for unread messages that have not yet been
// delivered to agentID, using an O(1) atomic sequence fast path so idle calls
// do zero TreeDB reads. Applies the undelivered predicate BEFORE limiting so
// older undelivered messages are never stranded behind newer delivered ones.
func (s *Service) PopPiggybackMessages(ctx context.Context, agentID string, limit int) []MessageRecord {
	if s == nil || s.msgCol == nil {
		return nil
	}
	aid := trimRunes(agentID, 120)
	if aid == "" {
		return nil
	}
	low := strings.ToLower(aid)
	curSeq := s.presence.msgSeq.Load()

	s.presence.piggyMu.Lock()
	lastSeq := s.presence.piggyLastSeq[low]
	s.presence.piggyMu.Unlock()
	if lastSeq == curSeq {
		return nil
	}

	if limit <= 0 {
		limit = 5
	}

	// Query all candidate messages for agentID via TreeDB's to_lower + broadcast
	// secondary indexes, filter undelivered unread BEFORE applying limit.
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil
	}
	nowUnix := s.now().Unix()
	var candidates []MessageRecord
	if ids, ok := s.findMessageIDsForAgentLocked(aid); ok {
		candidates = s.loadMessagesByIDsLocked(ids)
	} else {
		s.stats.recordFullScan()
		_ = forEachDoc(s.msgCol, func(_, doc []byte) error {
			var rec MessageRecord
			if DecodeMessageRecord(doc, &rec) == nil {
				candidates = append(candidates, rec)
			}
			return nil
		})
	}
	s.mu.RUnlock()

	var undelivered []MessageRecord
	for _, m := range candidates {
		if m.ExpiresAt > 0 && nowUnix > m.ExpiresAt {
			continue
		}
		if !messageMatchesAgent(m, low) || !isUnreadForAgent(m, low) {
			continue
		}
		if m.DeliveredBy != nil {
			if _, ok := m.DeliveredBy[low]; ok {
				continue
			}
		}
		m.Unread = true
		undelivered = append(undelivered, m)
	}
	sort.Slice(undelivered, func(i, j int) bool {
		if undelivered[i].CreatedAt != undelivered[j].CreatedAt {
			return undelivered[i].CreatedAt > undelivered[j].CreatedAt
		}
		return undelivered[i].ID > undelivered[j].ID
	})

	hasMore := len(undelivered) > limit
	if hasMore {
		undelivered = undelivered[:limit]
	}
	if len(undelivered) > 0 && !s.readOnly {
		ids := make([]string, 0, len(undelivered))
		for _, m := range undelivered {
			ids = append(ids, m.ID)
		}
		s.MarkDelivered(ctx, aid, ids, "piggyback")
	}
	// Advance bounded piggyLastSeq to curSeq only when no undelivered messages remain.
	if !hasMore {
		s.presence.piggyMu.Lock()
		s.presence.setPiggySeqLocked(low, curSeq)
		s.presence.piggyMu.Unlock()
	}
	return undelivered
}

// MarkDelivered records that messageIDs were pushed/delivered to agentID
// (without marking them acked).
func (s *Service) MarkDelivered(_ context.Context, agentID string, messageIDs []string, mode string) {
	if s == nil || s.readOnly || s.msgCol == nil || len(messageIDs) == 0 {
		return
	}
	low := strings.ToLower(strings.TrimSpace(agentID))
	if low == "" {
		return
	}
	changed := false
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			return
		}
		nowUnix := s.now().Unix()
		for _, id := range messageIDs {
			raw, err := doccodec.GetJSON(s.msgCol, []byte(id))
			if err != nil || len(raw) == 0 {
				continue
			}
			var rec MessageRecord
			if DecodeMessageRecord(raw, &rec) != nil {
				continue
			}
			if rec.DeliveredBy == nil {
				rec.DeliveredBy = make(map[string]int64, 1)
			}
			if _, already := rec.DeliveredBy[low]; !already {
				rec.DeliveredBy[low] = nowUnix
				rec.DeliveredCount = len(rec.DeliveredBy)
				if rec.DeliveryMode == "" || rec.DeliveryMode == "queued" {
					if mode != "" {
						rec.DeliveryMode = mode
					} else {
						rec.DeliveryMode = "delivered"
					}
				}
				if updated, err := jsoncodec.Marshal(rec); err == nil {
					if s.putDoc(s.msgCol, []byte(id), updated) == nil {
						changed = true
					}
				}
			}
		}
	}()
	if changed {
		// Flush without forcing a full heavy checkpoint on every passive delivery
		// and without holding s.mu so readers are never stalled.
		_ = s.flushManagerOnlyUnlocked()
	}
}

func (s *Service) loadPresenceByIDsLocked(ids [][]byte) []AgentPresenceRecord {
	if len(ids) == 0 || s.presenceCol == nil {
		return nil
	}
	reader, err := doccodec.NewReader(s.presenceCol)
	if err != nil {
		return nil
	}
	defer reader.Close()

	out := make([]AgentPresenceRecord, 0, len(ids))
	var buf []byte
	for _, id := range ids {
		raw, nextBuf, found, err := reader.GetIntoJSON(id, buf)
		buf = nextBuf
		if err != nil || !found || len(raw) == 0 {
			continue
		}
		var rec AgentPresenceRecord
		if DecodeAgentPresenceRecord(raw, &rec) == nil {
			out = append(out, rec)
		}
	}
	return out
}

// ListActiveAgents synthesizes a unified roster of active/recent agents across
// TreeDB agent_presence (indexed by last_seen_at/repo_lower), live push streams,
// open/stale leases, unread messages, and external turn/MCP session hints.
func (s *Service) ListActiveAgents(ctx context.Context, opts ActiveAgentsOptions) ([]AgentSummary, AgentListSummary) {
	if s == nil {
		return []AgentSummary{}, AgentListSummary{}
	}
	now := s.now()
	nowUnix := now.Unix()
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 300 {
		limit = 300
	}
	repoLow := strings.ToLower(strings.TrimSpace(opts.Repo))
	stateLow := strings.ToLower(strings.TrimSpace(opts.State))
	qLow := strings.ToLower(strings.TrimSpace(opts.Query))

	byAgent := make(map[string]*AgentSummary)
	ensure := func(aid string) *AgentSummary {
		trimmed := trimRunes(aid, 120)
		if trimmed == "" {
			return nil
		}
		low := strings.ToLower(trimmed)
		if cur, ok := byAgent[low]; ok {
			return cur
		}
		a := &AgentSummary{
			AgentID: trimmed,
			Status:  "active",
		}
		byAgent[low] = a
		return a
	}

	// Lazy automatic expiry + duplicate cleanup for dead presence rows (at most once every 10 minutes).
	if !s.readOnly && s.presenceCol != nil {
		lastPrune := s.presence.lastAutoPrune.Load()
		if nowUnix-lastPrune >= autoPruneIntervalSec && s.presence.lastAutoPrune.CompareAndSwap(lastPrune, nowUnix) {
			_, _ = s.PruneStalePresence(ctx, presenceExpirySec, true)
		}
	}

	// 1. Load persisted agent_presence via TreeDB secondary/range indexes.
	var presRecords []AgentPresenceRecord
	s.mu.RLock()
	if !s.closed && s.presenceCol != nil {
		var idSets [][][]byte
		var usedIdx []string
		canUseIdx := !s.readOnly || (collectionHasIndex(s.presenceCol, "repo_lower") && collectionHasIndex(s.presenceCol, "last_seen_at"))
		if canUseIdx {
			if repoLow != "" {
				if ids, err := s.presenceCol.FindByIndexValue("repo_lower", repoLow); err == nil {
					idSets = append(idSets, ids)
					usedIdx = append(usedIdx, "repo_lower")
				}
			}
			if opts.SinceUnix > 0 {
				if ids, _, err := s.presenceCol.FindByIndexRange("last_seen_at", collections.IndexRangeOptions{
					Lower: collections.IndexRangeBound{Value: opts.SinceUnix, Inclusive: true},
					Upper: collections.IndexRangeBound{Unbounded: true},
				}); err == nil {
					idSets = append(idSets, ids)
					usedIdx = append(usedIdx, "last_seen_at")
				}
			}
		}
		if len(idSets) > 0 {
			s.stats.recordIndexed(ColAgentPresence, usedIdx...)
			presRecords = s.loadPresenceByIDsLocked(intersectIDSets(idSets))
		} else if canUseIdx {
			// Default bounded range scan (30d) via last_seen_at index.
			cut30d := nowUnix - MaxMessageTTLSec
			if ids, _, err := s.presenceCol.FindByIndexRange("last_seen_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cut30d, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); err == nil {
				s.stats.recordIndexed(ColAgentPresence, "last_seen_at")
				presRecords = s.loadPresenceByIDsLocked(ids)
			}
		} else {
			s.stats.recordFullScan()
			_ = forEachDoc(s.presenceCol, func(_, doc []byte) error {
				var rec AgentPresenceRecord
				if DecodeAgentPresenceRecord(doc, &rec) == nil {
					presRecords = append(presRecords, rec)
				}
				return nil
			})
		}
	}
	s.mu.RUnlock()

	for _, rec := range presRecords {
		a := ensure(rec.AgentID)
		if a == nil {
			continue
		}
		a.SessionID = rec.SessionID
		a.Host = rec.Host
		a.Client = rec.Client
		a.Model = rec.Model
		a.Repo = rec.Repo
		a.Branch = rec.Branch
		a.TaskRef = rec.TaskRef
		a.Status = rec.Status
		a.Summary = rec.Summary
		a.LastTool = rec.LastTool
		a.CallCount = rec.CallCount
		a.TurnCount = int(rec.TurnCount)
		a.TokenInputTotal = rec.TokenInputTotal
		a.TokenCacheRead = rec.TokenCacheRead
		a.TokenCacheWrite = rec.TokenCacheWrite
		a.TokenOutputTotal = rec.TokenOutputTotal
		a.TokenTotal = rec.TokenTotal
		a.TokenCacheHitPct = rec.TokenCacheHitPct
		a.LLMCalls = rec.LLMCalls
		a.LLMCacheHits = rec.LLMCacheHits
		a.LLMCacheHitPct = rec.LLMCacheHitPct
		a.ParentSessionID = rec.ParentSessionID
		a.ParentAgentID = rec.ParentAgentID
		a.SubagentRole = rec.SubagentRole
		a.SubagentChildren = mergeSubagentLinks(a.SubagentChildren, rec.SubagentChildren)
		a.LastSeenAt = rec.LastSeenAt
		a.LastSeenISO = rec.LastSeenISO
	}

	// 1b. Overlay freshest entries from bounded ephemeral passive-throttle buffer.
	s.presence.cacheMu.Lock()
	s.presence.pruneExpiredCacheLocked(nowUnix)
	for _, entry := range s.presence.cache {
		rec := entry.rec
		if opts.SinceUnix > 0 && rec.LastSeenAt < opts.SinceUnix {
			continue
		}
		if repoLow != "" && rec.RepoLower != repoLow {
			continue
		}
		a := ensure(rec.AgentID)
		if a == nil {
			continue
		}
		if rec.LastSeenAt >= a.LastSeenAt {
			a.LastSeenAt = rec.LastSeenAt
			a.LastSeenISO = rec.LastSeenISO
			if rec.SessionID != "" {
				a.SessionID = rec.SessionID
			}
			if rec.Host != "" {
				a.Host = rec.Host
			}
			if rec.Client != "" {
				a.Client = rec.Client
			}
			if rec.Model != "" {
				a.Model = rec.Model
			}
			if rec.Repo != "" {
				a.Repo = rec.Repo
			}
			if rec.Branch != "" {
				a.Branch = rec.Branch
			}
			if rec.TaskRef != "" {
				a.TaskRef = rec.TaskRef
			}
			if rec.Status != "" {
				a.Status = rec.Status
			}
			if rec.Summary != "" {
				a.Summary = rec.Summary
			}
			if rec.LastTool != "" {
				a.LastTool = rec.LastTool
			}
			if rec.TokenTotal > 0 || rec.TokenInputTotal > 0 {
				a.TokenInputTotal = rec.TokenInputTotal
				a.TokenCacheRead = rec.TokenCacheRead
				a.TokenCacheWrite = rec.TokenCacheWrite
				a.TokenOutputTotal = rec.TokenOutputTotal
				a.TokenTotal = rec.TokenTotal
				a.TokenCacheHitPct = rec.TokenCacheHitPct
			}
			if rec.LLMCalls > 0 {
				a.LLMCalls = rec.LLMCalls
				a.LLMCacheHits = rec.LLMCacheHits
				a.LLMCacheHitPct = rec.LLMCacheHitPct
			}
			if rec.ParentSessionID != "" {
				a.ParentSessionID = rec.ParentSessionID
			}
			if rec.ParentAgentID != "" {
				a.ParentAgentID = rec.ParentAgentID
			}
			if rec.SubagentRole != "" {
				a.SubagentRole = rec.SubagentRole
			}
			if len(rec.SubagentChildren) > 0 {
				a.SubagentChildren = mergeSubagentLinks(a.SubagentChildren, rec.SubagentChildren)
			}
		}
		if rec.CallCount > a.CallCount {
			a.CallCount = rec.CallCount
		}
		if int(rec.TurnCount) > a.TurnCount {
			a.TurnCount = int(rec.TurnCount)
		}
	}
	s.presence.cacheMu.Unlock()

	// 2. Merge live push subscriptions (always online even if never called register_turn).
	liveSnaps := s.broker.Snapshot()
	for _, snap := range liveSnaps {
		if repoLow != "" && snap.Repo != "" && strings.ToLower(snap.Repo) != repoLow {
			// Keep if already matched via presence/session, skip otherwise.
			if _, exists := byAgent[strings.ToLower(snap.AgentID)]; !exists {
				continue
			}
		}
		a := ensure(snap.AgentID)
		if a == nil {
			continue
		}
		a.PushConnected = true
		a.PushStreams = snap.Streams
		a.PushTransports = snap.Transports
		if a.SessionID == "" && snap.SessionID != "" {
			a.SessionID = snap.SessionID
		}
		if a.Host == "" && snap.Host != "" {
			a.Host = snap.Host
		}
		if a.Repo == "" && snap.Repo != "" {
			a.Repo = snap.Repo
		}
		if a.Client == "" && len(snap.Transports) > 0 {
			a.Client = snap.Transports[0]
		}
		if nowUnix > a.LastSeenAt {
			a.LastSeenAt = nowUnix
			a.LastSeenISO = now.Format(time.RFC3339)
		}
	}

	// 3. Merge external session telemetry (from ControlStore or coord_turns).
	for _, ext := range opts.ExternalSessions {
		if opts.SinceUnix > 0 && ext.LastSeenAt < opts.SinceUnix {
			continue
		}
		if repoLow != "" && strings.ToLower(ext.Repo) != repoLow {
			continue
		}
		a := ensure(ext.AgentID)
		if a == nil {
			continue
		}
		if ext.LastSeenAt >= a.LastSeenAt {
			a.LastSeenAt = ext.LastSeenAt
			a.LastSeenISO = ext.LastSeenISO
			if ext.SessionID != "" {
				a.SessionID = ext.SessionID
			}
			if ext.Host != "" {
				a.Host = ext.Host
			}
			if ext.Repo != "" {
				a.Repo = ext.Repo
			}
			if ext.Branch != "" {
				a.Branch = ext.Branch
			}
			if ext.TaskRef != "" {
				a.TaskRef = ext.TaskRef
			}
			if ext.Status != "" {
				a.Status = ext.Status
			}
			if ext.Summary != "" {
				a.Summary = ext.Summary
			}
		}
		a.TurnCount += ext.TurnCount
		a.CallCount += int64(ext.MCPCallCount)
	}

	// 4. Merge open leases (active + stale) via indexed ListLeases.
	openLeases := s.ListLeases(ctx, LeaseFilter{
		Repo:   opts.Repo,
		Status: "open",
		Limit:  200,
	})
	for _, l := range openLeases {
		a := ensure(l.HolderAgentID)
		if a == nil {
			continue
		}
		if l.State == "active" {
			a.ActiveLeaseCount++
		} else if l.State == "stale" {
			a.StaleLeaseCount++
		}
		if len(a.LeasedResources) < 6 {
			a.LeasedResources = append(a.LeasedResources, l.Resource)
		}
		if l.LastHeartbeatAt > a.LastSeenAt {
			a.LastSeenAt = l.LastHeartbeatAt
			a.LastSeenISO = l.LastHeartbeatISO
		}
		if a.Repo == "" && l.Repo != "" {
			a.Repo = l.Repo
		}
		if a.Branch == "" && l.Branch != "" {
			a.Branch = l.Branch
		}
		if a.TaskRef == "" && l.TaskRef != "" {
			a.TaskRef = l.TaskRef
		}
		if a.Host == "" && l.HolderHost != "" {
			a.Host = l.HolderHost
		}
		if a.Summary == "" && l.Summary != "" {
			a.Summary = l.Summary
		}
	}

	// 5. Compute unread / urgent mail counts per discovered agent via indexed Inbox lookup.
	recentMsgs := s.ListMessages(ctx, MessageListOptions{
		Repo:  opts.Repo,
		Limit: 200,
	})
	for _, m := range recentMsgs {
		if m.ExpiresAt > 0 && nowUnix > m.ExpiresAt {
			continue
		}
		for low, a := range byAgent {
			if messageMatchesAgent(m, low) && isUnreadForAgent(m, low) {
				a.UnreadCount++
				if m.Priority == "urgent" {
					a.UrgentUnreadCount++
				}
			}
		}
	}

	// 6. Coalesce duplicate identities sharing a canonical session_id, compute
	//    active/inactive state, resolve parent <-> child subagent links, and filter.
	coalesced := coalesceAgentsBySession(byAgent)

	for _, a := range coalesced {
		age := nowUnix - a.LastSeenAt
		if a.PushConnected {
			a.IsActive = true
			a.State = "online"
			a.DeliveryChannel = "live_push"
		} else if a.ActiveLeaseCount > 0 {
			a.IsActive = true
			if a.LastSeenAt > 0 && age <= onlineThresholdSec && !isInactiveTurnStatus(a.Status) {
				a.State = "online"
			} else {
				a.State = "active"
			}
			a.DeliveryChannel = "piggyback"
		} else if isInactiveTurnStatus(a.Status) {
			// Autonomous run ended (done/idle/failed/inactive) or stream disconnected (offline):
			// immediately classify as inactive even if recently seen.
			a.IsActive = false
			if a.StaleLeaseCount > 0 {
				a.State = "stale"
			} else {
				a.State = "inactive"
			}
			if a.CallCount > 0 || a.TurnCount > 0 {
				a.DeliveryChannel = "piggyback"
			} else {
				a.DeliveryChannel = "inbox_only"
			}
		} else if a.LastSeenAt > 0 && age <= activeThresholdSec {
			a.IsActive = true
			if age <= onlineThresholdSec {
				a.State = "online"
			} else {
				a.State = "active"
			}
			a.DeliveryChannel = "piggyback"
		} else if a.StaleLeaseCount > 0 {
			a.IsActive = false
			a.State = "stale"
			a.DeliveryChannel = "inbox_only"
		} else {
			a.IsActive = false
			a.State = "inactive"
			if a.CallCount > 0 || a.TurnCount > 0 {
				a.DeliveryChannel = "piggyback"
			} else {
				a.DeliveryChannel = "inbox_only"
			}
		}
	}

	// Resolve parent <-> child subagent links (and keep parents with active children active).
	resolveSubagentLinks(coalesced)

	var summary AgentListSummary
	var out []AgentSummary
	for _, a := range coalesced {
		if repoLow != "" && strings.ToLower(a.Repo) != repoLow && !a.PushConnected && a.ActiveLeaseCount == 0 && a.StaleLeaseCount == 0 && a.ActiveSubagentCount == 0 {
			continue
		}
		if opts.SinceUnix > 0 && a.LastSeenAt > 0 && a.LastSeenAt < opts.SinceUnix && !a.PushConnected && a.ActiveLeaseCount == 0 && a.ActiveSubagentCount == 0 {
			continue
		}

		summary.TotalCount++
		summary.TokenInputTotal += a.TokenInputTotal
		summary.TokenCacheRead += a.TokenCacheRead
		summary.TokenCacheWrite += a.TokenCacheWrite
		summary.TokenOutputTotal += a.TokenOutputTotal
		summary.TokenTotal += a.TokenTotal
		summary.LLMCalls += a.LLMCalls
		summary.LLMCacheHits += a.LLMCacheHits
		if a.PushConnected {
			summary.PushConnectedCount++
		}
		if a.IsActive {
			summary.ActiveTotalCount++
		} else {
			summary.InactiveCount++
		}
		switch a.State {
		case "online":
			summary.OnlineCount++
		case "active":
			summary.ActiveCount++
		case "stale":
			summary.StaleCount++
		default:
			summary.IdleCount++
		}

		// Apply optional state & text query filters after computing summary counts.
		switch stateLow {
		case "", "all":
		case "push_ready":
			if !a.PushConnected {
				continue
			}
		case "active_or_online", "active_only":
			if !a.IsActive {
				continue
			}
		case "inactive", "idle":
			if a.IsActive {
				continue
			}
		default:
			if a.State != stateLow {
				continue
			}
		}
		if qLow != "" {
			hay := strings.ToLower(a.AgentID + " " + strings.Join(a.AliasIDs, " ") + " " + a.Host + " " + a.Repo + " " + a.TaskRef + " " + a.Branch + " " + a.Summary + " " + a.Client + " " + a.Model + " " + a.LastTool + " " + a.SubagentRole + " " + a.ParentAgentID)
			if !strings.Contains(hay, qLow) {
				continue
			}
		}
		out = append(out, *a)
	}
	if summary.TokenInputTotal > 0 {
		pct := float64(summary.TokenCacheRead) * 100.0 / float64(summary.TokenInputTotal)
		if pct > 100.0 {
			pct = 100.0
		}
		summary.TokenCacheHitPct = float64(int(pct*10+0.5)) / 10.0
	}
	if summary.LLMCalls > 0 {
		hits := summary.LLMCacheHits
		if hits > summary.LLMCalls {
			hits = summary.LLMCalls
		}
		pct := float64(hits) * 100.0 / float64(summary.LLMCalls)
		summary.LLMCacheHitPct = float64(int(pct*10+0.5)) / 10.0
	}

	stateRank := func(a AgentSummary) int {
		if a.PushConnected {
			return 0
		}
		switch a.State {
		case "online":
			return 1
		case "active":
			return 2
		case "stale":
			return 3
		case "idle":
			return 4
		default:
			return 5
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := stateRank(out[i]), stateRank(out[j])
		if ri != rj {
			return ri < rj
		}
		if out[i].LastSeenAt != out[j].LastSeenAt {
			return out[i].LastSeenAt > out[j].LastSeenAt
		}
		return out[i].AgentID < out[j].AgentID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []AgentSummary{}
	}
	return out, summary
}
