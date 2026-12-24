package coord

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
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
	AgentID             string         `json:"agent_id"`
	AgentLower          string         `json:"agent_lower"`
	SessionID           string         `json:"session_id,omitempty"`
	SessionLower        string         `json:"session_lower,omitempty"`
	Host                string         `json:"host,omitempty"`
	Client              string         `json:"client,omitempty"`
	Model               string         `json:"model,omitempty"`
	Repo                string         `json:"repo,omitempty"`
	RepoLower           string         `json:"repo_lower,omitempty"`
	RegisteredRepo      string         `json:"registered_repo,omitempty"`
	Branch              string         `json:"branch,omitempty"`
	TaskRef             string         `json:"task_ref,omitempty"`
	Status              string         `json:"status"` // online | working | idle | blocked | done | offline
	Summary             string         `json:"summary,omitempty"`
	Lane                string         `json:"lane,omitempty"`
	CurrentWork         string         `json:"current_work,omitempty"`
	WorkUpdatedAt       int64          `json:"work_updated_at,omitempty"` // when CurrentWork was last reported; 0 in older records
	WorkSummary         string         `json:"work_summary,omitempty"`
	NextSteps           []string       `json:"next_steps,omitempty"`
	NextStepsSet        bool           `json:"-"`
	LastTool            string         `json:"last_tool,omitempty"`
	Capabilities        []string       `json:"capabilities,omitempty"`
	FirstSeenAt         int64          `json:"first_seen_at"`
	FirstSeenISO        string         `json:"first_seen_iso"`
	SessionSinceAt      int64          `json:"session_since_at,omitempty"` // when the agent was first seen with SessionID; 0 in older records
	LastSeenAt          int64          `json:"last_seen_at"`
	LastSeenISO         string         `json:"last_seen_iso"`
	CallCount           int64          `json:"call_count"`
	TurnCount           int64          `json:"turn_count"`
	TokenInputTotal     int64          `json:"token_input_total,omitempty"`
	TokenCacheRead      int64          `json:"token_cache_read,omitempty"`
	TokenCacheWrite     int64          `json:"token_cache_write,omitempty"`
	TokenOutputTotal    int64          `json:"token_output_total,omitempty"`
	TokenTotal          int64          `json:"token_total,omitempty"`
	TokenCacheHitPct    float64        `json:"token_cache_hit_pct,omitempty"`
	LLMCalls            int64          `json:"llm_calls,omitempty"`
	LLMCacheHits        int64          `json:"llm_cache_hits,omitempty"`
	LLMCacheHitPct      float64        `json:"llm_cache_hit_pct,omitempty"`
	ParentSessionID     string         `json:"parent_session_id,omitempty"`
	ParentAgentID       string         `json:"parent_agent_id,omitempty"`
	SubagentRole        string         `json:"subagent_role,omitempty"`
	SubagentChildren    []SubagentLink `json:"subagent_children,omitempty"`
	DisplayName         string         `json:"display_name,omitempty"`
	LatestPromptPreview string         `json:"latest_prompt_preview,omitempty"`
	ActiveRepo          string         `json:"active_repo,omitempty"`
	ResumeCommand       string         `json:"resume_command,omitempty"`
}

// TouchPresenceInput updates an agent's presence record (explicit heartbeat or passive tool touch).
type TouchPresenceInput struct {
	AgentID             string         `json:"agent_id"`
	SessionID           string         `json:"session_id,omitempty"`
	Host                string         `json:"host,omitempty"`
	Client              string         `json:"client,omitempty"`
	Model               string         `json:"model,omitempty"`
	Repo                string         `json:"repo,omitempty"`
	Branch              string         `json:"branch,omitempty"`
	TaskRef             string         `json:"task_ref,omitempty"`
	Status              string         `json:"status,omitempty"`
	Summary             string         `json:"summary,omitempty"`
	Lane                string         `json:"lane,omitempty"`
	CurrentWork         string         `json:"current_work,omitempty"`
	WorkSummary         string         `json:"work_summary,omitempty"`
	NextSteps           []string       `json:"next_steps,omitempty"`
	NextStepsSet        bool           `json:"-"`
	LastTool            string         `json:"last_tool,omitempty"`
	Capabilities        []string       `json:"capabilities,omitempty"`
	TokenInputTotal     int64          `json:"token_input_total,omitempty"`
	TokenCacheRead      int64          `json:"token_cache_read,omitempty"`
	TokenCacheWrite     int64          `json:"token_cache_write,omitempty"`
	TokenOutputTotal    int64          `json:"token_output_total,omitempty"`
	TokenTotal          int64          `json:"token_total,omitempty"`
	LLMCalls            int64          `json:"llm_calls,omitempty"`
	LLMCacheHits        int64          `json:"llm_cache_hits,omitempty"`
	ParentSessionID     string         `json:"parent_session_id,omitempty"`
	ParentAgentID       string         `json:"parent_agent_id,omitempty"`
	SubagentRole        string         `json:"subagent_role,omitempty"`
	SubagentChildren    []SubagentLink `json:"subagent_children,omitempty"`
	DisplayName         string         `json:"display_name,omitempty"`
	LatestPromptPreview string         `json:"latest_prompt_preview,omitempty"`
	ActiveRepo          string         `json:"active_repo,omitempty"`
	ResumeCommand       string         `json:"resume_command,omitempty"`
	IncCalls            bool           `json:"-"`
	IncTurns            bool           `json:"-"`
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

// Search older names only on an explicit query miss. Never merge an old
// alias's task or terminal state into the current session.
func (s *Service) currentAliasMatches(sessionID, query string, repoKeys []string) bool {
	if !isCanonicalSessionID(sessionID) {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.presenceCol == nil {
		return false
	}
	_, aliases := s.resolveSessionIdentityLocked("", sessionID)
	for alias := range aliases {
		if !strings.Contains(alias, query) {
			continue
		}
		if len(repoKeys) == 0 {
			return true
		}
		for _, rec := range s.loadPresenceByIDsLocked([][]byte{[]byte(alias)}) {
			if s.repoMatchesKeys(rec.Repo, repoKeys) {
				return true
			}
		}
	}
	return false
}

// CurrentAgents uses the same activity cutoff and identity rules as the full
// roster. Live connections and leases are merged even outside the cutoff.
func (s *Service) CurrentAgents(ctx context.Context, repo, query string, limit int) ([]AgentSummary, AgentListSummary) {
	return s.ListActiveAgents(ctx, ActiveAgentsOptions{
		Repo: repo, Query: query, Limit: limit, State: "active_only",
		SinceUnix:    s.now().Unix() - activeThresholdSec,
		PresenceOnly: true, IncludeSubagentChildren: "active_only",
	})
}

// MessageCountSummary aggregates message counts across all matching non-expired
// messages in a repo/window without applying any row truncation limit.
type MessageCountSummary struct {
	TotalCount   int
	UnackedCount int
	UrgentCount  int
}

// CountMessagesSummary counts all non-expired messages matching repo and
// sinceUnix without row limit truncation.
func (s *Service) CountMessagesSummary(ctx context.Context, repo string, sinceUnix int64) MessageCountSummary {
	if s == nil || (ctx != nil && ctx.Err() != nil) {
		return MessageCountSummary{}
	}
	repoKeys := s.repoMatchKeys(repo)
	s.mu.RLock()
	if s.closed || s.msgCol == nil {
		s.mu.RUnlock()
		return MessageCountSummary{}
	}
	nowUnix := s.now().Unix()

	var idSets [][][]byte
	var usedIdx []string
	canUseNormalized := !s.readOnly || collectionHasIndex(s.msgCol, "repo_lower")
	if canUseNormalized && len(repoKeys) > 0 {
		if ids, err := findByRepoLowerKeys(s.msgCol, repoKeys); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "repo_lower")
		}
	}
	if sinceUnix > 0 {
		if ids, _, err := s.msgCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: sinceUnix, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "created_at")
		}
	}

	var candidates []MessageRecord
	if len(idSets) > 0 {
		s.stats.recordIndexed(ColAgentMessages, usedIdx...)
		candidates, _ = s.loadMessagesByIDsLocked(intersectIDSets(idSets))
	} else {
		if ids, _, err := s.msgCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: nowUnix - MaxMessageTTLSec, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			s.stats.recordIndexed(ColAgentMessages, "created_at")
			candidates, _ = s.loadMessagesByIDsLocked(ids)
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
	}
	s.mu.RUnlock()

	var sum MessageCountSummary
	for _, rec := range candidates {
		if ctx != nil && ctx.Err() != nil {
			return MessageCountSummary{}
		}
		if rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			continue
		}
		if sinceUnix > 0 && rec.CreatedAt < sinceUnix {
			continue
		}
		if len(repoKeys) > 0 && !s.repoMatchesKeys(rec.Repo, repoKeys) {
			continue
		}
		sum.TotalCount++
		if rec.AckCount == 0 {
			sum.UnackedCount++
		}
		if rec.Priority == "urgent" {
			sum.UrgentCount++
		}
	}
	return sum
}

// LeaseCountSummary aggregates active and stale lease counts across all
// matching open leases without applying any row truncation limit.
type LeaseCountSummary struct {
	ActiveCount int
	StaleCount  int
}

// CountLeaseSummary counts all active and stale leases matching repo without
// row limit truncation.
func (s *Service) CountLeaseSummary(ctx context.Context, repo string) LeaseCountSummary {
	if s == nil || (ctx != nil && ctx.Err() != nil) {
		return LeaseCountSummary{}
	}
	repoKeys := s.repoMatchKeys(repo)
	s.mu.RLock()
	if s.closed || s.leaseCol == nil {
		s.mu.RUnlock()
		return LeaseCountSummary{}
	}
	now := s.now()

	var idSets [][][]byte
	var usedIdx []string
	if len(repoKeys) > 0 && (!s.readOnly || collectionHasIndex(s.leaseCol, "repo_lower")) {
		if ids, err := findByRepoLowerKeys(s.leaseCol, repoKeys); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "repo_lower")
		}
	}
	activeIDs, err1 := s.leaseCol.FindByIndexValue("state", "active")
	staleIDs, err2 := s.leaseCol.FindByIndexValue("state", "stale")
	if err1 == nil && err2 == nil {
		idSets = append(idSets, unionIDSets(activeIDs, staleIDs))
		usedIdx = append(usedIdx, "state")
	}

	var candidates []LeaseRecord
	if len(idSets) > 0 {
		s.stats.recordIndexed(ColAgentLeases, usedIdx...)
		candidates = s.loadLeasesByIDsLocked(intersectIDSets(idSets))
	} else {
		s.stats.recordFullScan()
		_ = forEachDoc(s.leaseCol, func(_, doc []byte) error {
			var rec LeaseRecord
			if DecodeLeaseRecord(doc, &rec) == nil {
				candidates = append(candidates, rec)
			}
			return nil
		})
	}
	s.mu.RUnlock()

	var sum LeaseCountSummary
	for _, rec := range candidates {
		if ctx != nil && ctx.Err() != nil {
			return LeaseCountSummary{}
		}
		rec = hydrateLease(rec, now)
		if rec.State == "pruned" {
			continue
		}
		if len(repoKeys) > 0 && !s.repoMatchesKeys(rec.Repo, repoKeys) {
			continue
		}
		switch rec.State {
		case "active":
			sum.ActiveCount++
		case "stale":
			sum.StaleCount++
		}
	}
	return sum
}

// ActiveAgentsOptions configures unified active-agent discovery.
type ActiveAgentsOptions struct {
	// PresenceOnly skips mailbox enrichment and opportunistic maintenance on the hot polling path.
	PresenceOnly            bool
	Repo                    string
	State                   string // "" / "all" | "online" | "active" | "push_ready" | "idle" | "stale"
	Query                   string
	SinceUnix               int64
	Limit                   int
	Unlimited               bool // Return every match; the caller orders and trims.
	ExternalSessions        []ExternalSessionHint
	IncludeSubagentChildren string // "" / "all" | "active_only" | "none"
	// AllowRepo leaves out agents of other repos before the agents of one session
	// are merged, so that they do not affect its status.
	AllowRepo func(repo string) bool
}

// AgentSummary is the unified view of one active or recent agent across
// presence, live push subscriptions, sessions, leases, and unread mail.
type AgentSummary struct {
	AgentID                 string         `json:"agent_id"`
	SessionID               string         `json:"session_id,omitempty"`
	Host                    string         `json:"host,omitempty"`
	Client                  string         `json:"client,omitempty"`
	Model                   string         `json:"model,omitempty"`
	Repo                    string         `json:"repo,omitempty"`
	Branch                  string         `json:"branch,omitempty"`
	TaskRef                 string         `json:"task_ref,omitempty"`
	Status                  string         `json:"status"`
	State                   string         `json:"state"`                    // online | active | inactive | stale | offline
	ActivityState           string         `json:"activity_state,omitempty"` // working | blocked | done | idle | inactive
	IsActive                bool           `json:"is_active"`                // true when live-push connected, holding an active lease, or inside an active run
	Summary                 string         `json:"summary,omitempty"`
	Lane                    string         `json:"lane,omitempty"`
	CurrentWork             string         `json:"current_work,omitempty"`
	WorkUpdatedAt           int64          `json:"work_updated_at,omitempty"` // when CurrentWork was last reported, if known
	WorkSummary             string         `json:"work_summary,omitempty"`
	NextSteps               []string       `json:"next_steps,omitempty"`
	HasFollowUps            bool           `json:"has_follow_ups"`
	LastTool                string         `json:"last_tool,omitempty"`
	PushConnected           bool           `json:"push_connected"`
	WatchConnected          bool           `json:"watch_connected"`
	PushStreams             int            `json:"push_streams"`
	PushTransports          []string       `json:"push_transports,omitempty"`
	DeliveryChannel         string         `json:"delivery_channel"` // live_push | piggyback | inbox_only
	ActiveLeaseCount        int            `json:"active_lease_count"`
	StaleLeaseCount         int            `json:"stale_lease_count"`
	LeasedResources         []string       `json:"leased_resources,omitempty"`
	UnreadCount             int            `json:"unread_count"`
	UrgentUnreadCount       int            `json:"urgent_unread_count"`
	TurnCount               int            `json:"turn_count"`
	CallCount               int64          `json:"call_count"`
	TokenInputTotal         int64          `json:"token_input_total,omitempty"`
	TokenUncachedInput      int64          `json:"token_uncached_input,omitempty"`
	TokenCacheRead          int64          `json:"token_cache_read,omitempty"`
	TokenCacheWrite         int64          `json:"token_cache_write,omitempty"`
	TokenOutputTotal        int64          `json:"token_output_total,omitempty"`
	TokenTotal              int64          `json:"token_total,omitempty"`
	TokenCacheHitPct        float64        `json:"token_cache_hit_pct,omitempty"`
	LLMCalls                int64          `json:"llm_calls,omitempty"`
	LLMCacheHits            int64          `json:"llm_cache_hits,omitempty"`
	LLMCacheHitPct          float64        `json:"llm_cache_hit_pct,omitempty"`
	AliasIDs                []string       `json:"alias_ids,omitempty"`
	ParentSessionID         string         `json:"parent_session_id,omitempty"`
	ParentAgentID           string         `json:"parent_agent_id,omitempty"`
	SubagentRole            string         `json:"subagent_role,omitempty"`
	SubagentChildren        []SubagentLink `json:"subagent_children,omitempty"`
	SubagentCount           int            `json:"subagent_count,omitempty"`
	ActiveSubagentCount     int            `json:"active_subagent_count,omitempty"`
	HistoricalSubagentCount int            `json:"historical_subagent_count,omitempty"`
	DisplayName             string         `json:"display_name,omitempty"`
	LatestPromptPreview     string         `json:"latest_prompt_preview,omitempty"`
	ActiveRepo              string         `json:"active_repo,omitempty"`
	ResumeCommand           string         `json:"resume_command,omitempty"`
	LastSeenAt              int64          `json:"last_seen_at"`
	LastSeenISO             string         `json:"last_seen_iso"`

	FirstSeenAt int64           `json:"-"` // with SessionID, when that is known
	Members     []*AgentSummary `json:"-"` // the merged agents, newest first; empty when there is one
}

// AgentListSummary aggregates top-level active/inactive agent counts for KPI cards.
type AgentListSummary struct {
	OnlineCount         int     `json:"online_count"`
	PushConnectedCount  int     `json:"push_connected_count"`
	WatchConnectedCount int     `json:"watch_connected_count,omitempty"`
	ActiveCount         int     `json:"active_count"`
	ActiveTotalCount    int     `json:"active_total_count"`
	InactiveCount       int     `json:"inactive_count"`
	IdleCount           int     `json:"idle_count"`
	StaleCount          int     `json:"stale_count"`
	TotalCount          int     `json:"total_count"`
	WorkingCount        int     `json:"working_count,omitempty"`
	BlockedCount        int     `json:"blocked_count,omitempty"`
	DoneCount           int     `json:"done_count,omitempty"`
	FollowUpsCount      int     `json:"follow_ups_count,omitempty"`
	TokenInputTotal     int64   `json:"token_input_total,omitempty"`
	TokenUncachedInput  int64   `json:"token_uncached_input,omitempty"`
	TokenCacheRead      int64   `json:"token_cache_read,omitempty"`
	TokenCacheWrite     int64   `json:"token_cache_write,omitempty"`
	TokenOutputTotal    int64   `json:"token_output_total,omitempty"`
	TokenTotal          int64   `json:"token_total,omitempty"`
	TokenCacheHitPct    float64 `json:"token_cache_hit_pct,omitempty"`
	LLMCalls            int64   `json:"llm_calls,omitempty"`
	LLMCacheHits        int64   `json:"llm_cache_hits,omitempty"`
	LLMCacheHitPct      float64 `json:"llm_cache_hit_pct,omitempty"`
}

// PushSubscription represents one low-resource live message push stream
// (SSE, MCP Streamable HTTP SSE, or HTTP long-poll).
type PushSubscription struct {
	ID                 uint64
	AgentID            string
	AgentLower         string
	MCPSessionID       string
	MCPSessionLower    string
	Transport          string // sse | mcp-sse | longpoll | watch
	SessionID          string
	Host               string
	Repo               string
	ConnectedAt        int64
	BindGen            uint64
	ServerBindSeq      uint64
	DeliverUnread      bool
	AfterID            string
	ThreadID           string
	Priority           string
	deferMarkDelivered bool
	supersededAgents   map[string]struct{}
	backlogPending     atomic.Bool
	backlogWakeCh      chan struct{}
	Ch                 chan MessageRecord
}

func (s *PushSubscription) markBacklogPending() {
	if s == nil {
		return
	}
	s.backlogPending.Store(true)
	if s.backlogWakeCh != nil {
		select {
		case s.backlogWakeCh <- struct{}{}:
		default:
		}
	}
}

// BacklogWakeCh returns a coalesced signal channel notified whenever
// backlogPending transitions true so passive SSE loops wake immediately even
// when no live message is enqueued on Ch.
func (s *PushSubscription) BacklogWakeCh() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.backlogWakeCh
}

// HasBacklogPending reports whether a deferred replay page or full-channel
// drop left unread messages in TreeDB that must be drained in order.
func (s *PushSubscription) HasBacklogPending() bool {
	if s == nil {
		return false
	}
	return s.backlogPending.Load()
}

// TakeBacklogPending atomically reads and clears backlogPending.
func (s *PushSubscription) TakeBacklogPending() bool {
	if s == nil {
		return false
	}
	return s.backlogPending.Swap(false)
}

// SubscribeSessionOptions configures a session-bound live push subscription,
// including SSE replay controls preserved across deferred identity binding.
type SubscribeSessionOptions struct {
	MCPSessionID       string
	AgentID            string
	Transport          string
	SessionID          string
	Host               string
	Repo               string
	DeliverUnread      *bool  // nil defaults to true
	AfterID            string // exclusive cursor (Last-Event-ID / after_id)
	ThreadID           string // optional exact thread filter (case-insensitive)
	Priority           string // optional exact priority filter (case-insensitive)
	DeferMarkDelivered bool   // if true, caller marks delivered only after confirmed write
	ServerBindSeq      uint64 // optional monotonic binding sequence from server
}

type reboundSubInfo struct {
	ID              uint64
	AgentID         string
	AgentLower      string
	OldAgentID      string
	OldAgentLower   string
	MCPSessionLower string
	SessionID       string
	Transport       string
	Host            string
	Repo            string
	ThreadID        string
	Priority        string
	BindGen         uint64
	DeliverUnread   bool
	AfterID         string
	WasUnbound      bool
	AgentChanged    bool
	SessionChanged  bool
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
	mu        sync.RWMutex
	nextID    uint64
	closed    bool
	closeCh   chan struct{}
	byAgent   map[string]map[uint64]*PushSubscription
	bySession map[string]map[uint64]*PushSubscription
}

func newPushBroker() *pushBroker {
	return &pushBroker{
		closeCh:   make(chan struct{}),
		byAgent:   make(map[string]map[uint64]*PushSubscription),
		bySession: make(map[string]map[uint64]*PushSubscription),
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
	closedIDs := make(map[uint64]struct{})
	for _, m := range b.byAgent {
		for id, sub := range m {
			if _, seen := closedIDs[id]; !seen {
				closedIDs[id] = struct{}{}
				close(sub.Ch)
			}
		}
	}
	for _, m := range b.bySession {
		for id, sub := range m {
			if _, seen := closedIDs[id]; !seen {
				closedIDs[id] = struct{}{}
				close(sub.Ch)
			}
		}
	}
	b.byAgent = make(map[string]map[uint64]*PushSubscription)
	b.bySession = make(map[string]map[uint64]*PushSubscription)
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
	sub, rawUnsub := b.SubscribeSession("", agentID, transport, sessionID, host, repo, nowUnix)
	return sub, func() {
		_, _, _ = rawUnsub()
	}
}

// SubscribeSession registers a live push subscription keyed by agentID (if non-empty)
// and/or mcpSessionID (if non-empty). When agentID is empty (unbound GET /mcp stream),
// the subscription is indexed ONLY in bySession (never in byAgent) so unbound streams
// never produce ghost rows in ListActiveAgents or /dashboard.
// The returned unsub reads the current (possibly rebound) subscription identity strictly
// under b.mu.Lock(), removes it from both indexes, closes sub.Ch once, and returns the
// final (agentID, agentLower, sessionID).
func (b *pushBroker) SubscribeSession(mcpSessionID, agentID, transport, sessionID, host, repo string, nowUnix int64) (*PushSubscription, func() (finalAgentID, finalAgentLower, finalSessionID string)) {
	return b.SubscribeSessionWithReplay(mcpSessionID, agentID, transport, sessionID, host, repo, true, "", 0, nowUnix)
}

func (b *pushBroker) SubscribeSessionWithReplay(mcpSessionID, agentID, transport, sessionID, host, repo string, deliverUnread bool, afterID string, serverBindSeq uint64, nowUnix int64) (*PushSubscription, func() (finalAgentID, finalAgentLower, finalSessionID string)) {
	return b.subscribeSessionWithOptions(mcpSessionID, agentID, transport, sessionID, host, repo, deliverUnread, afterID, "", "", false, serverBindSeq, nowUnix)
}

func (b *pushBroker) subscribeSessionWithOptions(mcpSessionID, agentID, transport, sessionID, host, repo string, deliverUnread bool, afterID, threadID, priority string, deferMarkDelivered bool, serverBindSeq uint64, nowUnix int64) (*PushSubscription, func() (finalAgentID, finalAgentLower, finalSessionID string)) {
	trimmedAgent := trimRunes(agentID, 120)
	agentLow := strings.ToLower(trimmedAgent)
	trimmedMCPSess := trimRunes(mcpSessionID, 120)
	mcpSessLow := strings.ToLower(trimmedMCPSess)
	trimmedSess := trimRunes(sessionID, 120)
	trimmedAfter := strings.TrimSpace(afterID)
	threadLow := strings.ToLower(strings.TrimSpace(threadID))
	prioLow := strings.ToLower(strings.TrimSpace(priority))
	if transport == "" {
		transport = "sse"
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		ch := make(chan MessageRecord)
		close(ch)
		return &PushSubscription{
			AgentID:         trimmedAgent,
			AgentLower:      agentLow,
			MCPSessionID:    trimmedMCPSess,
			MCPSessionLower: mcpSessLow,
			Transport:       transport,
			SessionID:       trimmedSess,
			ServerBindSeq:   serverBindSeq,
			DeliverUnread:   deliverUnread,
			AfterID:         trimmedAfter,
			ThreadID:        threadLow,
			Priority:        prioLow,
			Ch:              ch,
		}, func() (string, string, string) { return trimmedAgent, agentLow, trimmedSess }
	}
	b.nextID++
	sub := &PushSubscription{
		ID:                 b.nextID,
		AgentID:            trimmedAgent,
		AgentLower:         agentLow,
		MCPSessionID:       trimmedMCPSess,
		MCPSessionLower:    mcpSessLow,
		Transport:          transport,
		SessionID:          trimmedSess,
		Host:               trimRunes(host, 120),
		Repo:               trimRunes(repo, 160),
		ConnectedAt:        nowUnix,
		ServerBindSeq:      serverBindSeq,
		DeliverUnread:      deliverUnread,
		AfterID:            trimmedAfter,
		ThreadID:           threadLow,
		Priority:           prioLow,
		deferMarkDelivered: deferMarkDelivered,
		backlogWakeCh:      make(chan struct{}, 1),
		Ch:                 make(chan MessageRecord, 32),
	}
	if agentLow != "" {
		m := b.byAgent[agentLow]
		if m == nil {
			m = make(map[uint64]*PushSubscription, 1)
			b.byAgent[agentLow] = m
		}
		m[sub.ID] = sub
	}
	if mcpSessLow != "" {
		m := b.bySession[mcpSessLow]
		if m == nil {
			m = make(map[uint64]*PushSubscription, 1)
			b.bySession[mcpSessLow] = m
		}
		m[sub.ID] = sub
	}
	b.mu.Unlock()

	var once sync.Once
	var retAgentID, retAgentLower, retSessionID string
	unsub := func() (string, string, string) {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			retAgentID = sub.AgentID
			retAgentLower = sub.AgentLower
			retSessionID = sub.SessionID
			removed := false
			if sub.AgentLower != "" {
				if subs, ok := b.byAgent[sub.AgentLower]; ok {
					if _, exists := subs[sub.ID]; exists {
						delete(subs, sub.ID)
						removed = true
					}
					if len(subs) == 0 {
						delete(b.byAgent, sub.AgentLower)
					}
				}
			}
			if sub.MCPSessionLower != "" {
				if subs, ok := b.bySession[sub.MCPSessionLower]; ok {
					if _, exists := subs[sub.ID]; exists {
						delete(subs, sub.ID)
						removed = true
					}
					if len(subs) == 0 {
						delete(b.bySession, sub.MCPSessionLower)
					}
				}
			}
			if removed {
				close(sub.Ch)
			}
		})
		return retAgentID, retAgentLower, retSessionID
	}
	return sub, unsub
}

// RebindSession moves all live subscriptions registered under mcpSessionID into
// byAgent[newAgentLower] and updates their metadata strictly under b.mu.Lock().
func (b *pushBroker) RebindSession(mcpSessionID, newAgentID, newSessionID, host, repo string) []reboundSubInfo {
	return b.RebindSessionVersioned(mcpSessionID, newAgentID, newSessionID, host, repo, 0)
}

// RebindSessionVersioned moves live subscriptions registered under mcpSessionID
// into byAgent[newAgentLower] under b.mu.Lock(), rejecting stale out-of-order
// calls whose non-zero bindSeq is older than sub.ServerBindSeq.
func (b *pushBroker) RebindSessionVersioned(mcpSessionID, newAgentID, newSessionID, host, repo string, bindSeq uint64) []reboundSubInfo {
	if b == nil {
		return nil
	}
	mcpSessLow := strings.ToLower(trimRunes(mcpSessionID, 120))
	newAgentTrim := trimRunes(newAgentID, 120)
	newAgentLow := strings.ToLower(newAgentTrim)
	if mcpSessLow == "" || newAgentLow == "" {
		return nil
	}
	newSessTrim := trimRunes(newSessionID, 120)
	hostTrim := trimRunes(host, 120)
	repoTrim := trimRunes(repo, 160)

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	subs := b.bySession[mcpSessLow]
	if len(subs) == 0 {
		return nil
	}
	out := make([]reboundSubInfo, 0, len(subs))
	for _, sub := range subs {
		if bindSeq > 0 && bindSeq < sub.ServerBindSeq {
			// Stale out-of-order rebind; a newer session binding already won.
			continue
		}
		if bindSeq > sub.ServerBindSeq {
			sub.ServerBindSeq = bindSeq
		}
		oldAgentID := sub.AgentID
		oldAgentLow := sub.AgentLower
		oldSess := sub.SessionID
		oldSessLow := strings.ToLower(strings.TrimSpace(oldSess))
		wasUnbound := oldAgentLow == ""
		agentChanged := oldAgentLow != newAgentLow
		if agentChanged {
			if oldAgentLow != "" {
				if oldMap, ok := b.byAgent[oldAgentLow]; ok {
					delete(oldMap, sub.ID)
					if len(oldMap) == 0 {
						delete(b.byAgent, oldAgentLow)
					}
				}
				if sub.supersededAgents == nil {
					sub.supersededAgents = make(map[string]struct{}, 2)
				}
				sub.supersededAgents[oldAgentLow] = struct{}{}
			}
			delete(sub.supersededAgents, newAgentLow)
			sub.AgentID = newAgentTrim
			sub.AgentLower = newAgentLow
			dst := b.byAgent[newAgentLow]
			if dst == nil {
				dst = make(map[uint64]*PushSubscription, 1)
				b.byAgent[newAgentLow] = dst
			}
			dst[sub.ID] = sub
		} else if sub.AgentID != newAgentTrim {
			sub.AgentID = newAgentTrim
		}
		if newSessTrim != "" && (sub.SessionID == "" || strings.EqualFold(sub.SessionID, sub.MCPSessionID) || isCanonicalSessionID(newSessTrim)) {
			sub.SessionID = newSessTrim
		}
		if hostTrim != "" && sub.Host == "" {
			sub.Host = hostTrim
		}
		if repoTrim != "" && sub.Repo == "" {
			sub.Repo = repoTrim
		}
		newSessLow := strings.ToLower(strings.TrimSpace(sub.SessionID))
		sessionChanged := sub.SessionID != oldSess
		if wasUnbound || agentChanged || sessionChanged {
			sub.BindGen++
			// Mark backlog pending atomically under b.mu.Lock() before any
			// concurrent PublishWithIdentity can observe the new identity so
			// live messages cannot overtake deferred replay even when <32 msgs.
			// Also wake live-only (!DeliverUnread) streams because the rebind
			// below discards pre-rebind buffered messages from sub.Ch; the
			// stream's connectAfterID floor still excludes historical mail.
			sub.markBacklogPending()
		}
		// Atomically drain any pre-rebind buffered messages from sub.Ch under
		// b.mu.Lock() (all senders hold b.mu.RLock()) when a bound stream moves
		// to a different agent or session so superseded mail never leaks.
		if (oldAgentLow != "" && oldAgentLow != newAgentLow) || (oldSessLow != "" && newSessLow != "" && oldSessLow != newSessLow) {
			for {
				select {
				case <-sub.Ch:
				default:
					goto doneDrainRebind
				}
			}
		doneDrainRebind:
		}
		out = append(out, reboundSubInfo{
			ID:              sub.ID,
			AgentID:         sub.AgentID,
			AgentLower:      sub.AgentLower,
			OldAgentID:      oldAgentID,
			OldAgentLower:   oldAgentLow,
			MCPSessionLower: sub.MCPSessionLower,
			SessionID:       sub.SessionID,
			Transport:       sub.Transport,
			Host:            sub.Host,
			Repo:            sub.Repo,
			ThreadID:        sub.ThreadID,
			Priority:        sub.Priority,
			BindGen:         sub.BindGen,
			DeliverUnread:   sub.DeliverUnread,
			AfterID:         sub.AfterID,
			WasUnbound:      wasUnbound,
			AgentChanged:    agentChanged,
			SessionChanged:  sessionChanged,
		})
	}
	return out
}

// SubscriptionMatchesBindGen reports whether subID is still registered and
// matches expectedBindGen (and agentLower when provided) under b.mu.RLock().
func (b *pushBroker) SubscriptionMatchesBindGen(mcpSessionLower, agentLower string, subID, expectedBindGen uint64) bool {
	if b == nil || subID == 0 {
		return false
	}
	mcpSessLow := strings.ToLower(strings.TrimSpace(mcpSessionLower))
	agentLow := strings.ToLower(strings.TrimSpace(agentLower))
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return false
	}
	var sub *PushSubscription
	if mcpSessLow != "" {
		sub = b.bySession[mcpSessLow][subID]
	}
	if sub == nil && agentLow != "" {
		sub = b.byAgent[agentLow][subID]
	}
	if sub == nil || sub.BindGen != expectedBindGen {
		return false
	}
	if agentLow != "" && sub.AgentLower != agentLow {
		return false
	}
	return true
}

func (b *pushBroker) subscriptionIdentity(mcpSessionID, agentID string, subID uint64) (agentLower, sessionID, repo string, superseded map[string]struct{}, ok bool) {
	if b == nil || subID == 0 {
		return "", "", "", nil, false
	}
	mcpSessLow := strings.ToLower(strings.TrimSpace(mcpSessionID))
	agentLow := strings.ToLower(strings.TrimSpace(agentID))
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return "", "", "", nil, false
	}
	var sub *PushSubscription
	if mcpSessLow != "" {
		sub = b.bySession[mcpSessLow][subID]
	} else if agentLow != "" {
		sub = b.byAgent[agentLow][subID]
	}
	if sub == nil || sub.AgentLower == "" {
		return "", "", "", nil, false
	}
	if len(sub.supersededAgents) > 0 {
		superseded = make(map[string]struct{}, len(sub.supersededAgents))
		for k := range sub.supersededAgents {
			superseded[k] = struct{}{}
		}
	}
	return sub.AgentLower, sub.SessionID, sub.Repo, superseded, true
}

// TryDeliverToSubscription performs a non-blocking send onto a live subscription
// under b.mu.RLock() only if the subscription still matches expectedBindGen (and
// agentLower when provided), so catch-up replay can never race with unsub(),
// Close(), or a concurrent RebindSession moving the stream to a new identity.
func (b *pushBroker) TryDeliverToSubscription(mcpSessionLower, agentLower string, subID, expectedBindGen uint64, rec MessageRecord) bool {
	if b == nil || subID == 0 {
		return false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return false
	}
	var sub *PushSubscription
	if mcpSessionLower != "" {
		sub = b.bySession[mcpSessionLower][subID]
	}
	if sub == nil && agentLower != "" {
		sub = b.byAgent[agentLower][subID]
	}
	if sub == nil || sub.BindGen != expectedBindGen {
		return false
	}
	if agentLower != "" && sub.AgentLower != agentLower {
		return false
	}
	if sub.ThreadID != "" && !strings.EqualFold(rec.ThreadID, sub.ThreadID) {
		return false
	}
	if sub.Priority != "" && !strings.EqualFold(rec.Priority, sub.Priority) {
		return false
	}
	select {
	case sub.Ch <- rec:
		return true
	default:
		sub.markBacklogPending()
		return false
	}
}

func (b *pushBroker) markSubscriptionBacklogPending(mcpSessionLower, agentLower string, subID, expectedBindGen uint64) {
	if b == nil || subID == 0 {
		return
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return
	}
	var sub *PushSubscription
	if mcpSessionLower != "" {
		sub = b.bySession[mcpSessionLower][subID]
	}
	if sub == nil && agentLower != "" {
		sub = b.byAgent[agentLower][subID]
	}
	if sub != nil && sub.BindGen == expectedBindGen {
		sub.markBacklogPending()
	}
}

func (b *pushBroker) canonicalSessionForAgent(agentLower string) string {
	if b == nil || agentLower == "" {
		return ""
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return ""
	}
	return b.canonicalSessionForAgentLocked(agentLower)
}

func (b *pushBroker) canonicalSessionForAgentLocked(agentLower string) string {
	var bestSess string
	var bestConn int64 = -1
	for _, sub := range b.byAgent[agentLower] {
		if isCanonicalSessionID(sub.SessionID) && sub.ConnectedAt >= bestConn {
			bestConn = sub.ConnectedAt
			bestSess = strings.ToLower(strings.TrimSpace(sub.SessionID))
		}
	}
	return bestSess
}

func (b *pushBroker) collectAliasesForSession(canonSessionLower string, dst map[string]struct{}) {
	if b == nil || canonSessionLower == "" || dst == nil {
		return
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return
	}
	for low, subs := range b.byAgent {
		for _, sub := range subs {
			if isCanonicalSessionID(sub.SessionID) && strings.ToLower(strings.TrimSpace(sub.SessionID)) == canonSessionLower {
				dst[low] = struct{}{}
				break
			}
		}
	}
}

// identitySnapshot captures a single O(N) snapshot of canonical session <-> agent
// bindings from active push subscriptions under one read lock.
func (b *pushBroker) identitySnapshot() (bySess map[string][]string, byAgent map[string]string) {
	if b == nil {
		return nil, nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed || len(b.byAgent) == 0 {
		return nil, nil
	}
	bySess = make(map[string][]string, len(b.byAgent))
	byAgent = make(map[string]string, len(b.byAgent))
	for low, subs := range b.byAgent {
		if low == "" || len(subs) == 0 {
			continue
		}
		var bestSess string
		var bestConn int64 = -1
		var seenSess map[string]struct{}
		for _, sub := range subs {
			if sub.AgentLower == "" || !isCanonicalSessionID(sub.SessionID) {
				continue
			}
			sessLow := strings.ToLower(strings.TrimSpace(sub.SessionID))
			if sub.ConnectedAt >= bestConn {
				bestConn = sub.ConnectedAt
				bestSess = sessLow
			}
			if seenSess == nil {
				seenSess = make(map[string]struct{}, 2)
			}
			if _, dup := seenSess[sessLow]; !dup {
				seenSess[sessLow] = struct{}{}
				bySess[sessLow] = append(bySess[sessLow], low)
			}
		}
		if bestSess != "" {
			byAgent[low] = bestSess
		}
	}
	return bySess, byAgent
}

// LiveTargetsFor returns the deduplicated agent IDs that currently have at
// least one live push subscriber matching a message to toLower/broadcast/repoLower.
func (b *pushBroker) LiveTargetsFor(toLower, fromLower, repoLower string, broadcast bool) []string {
	return b.LiveTargetsForIdentity(toLower, "", nil, fromLower, "", nil, repoLower, broadcast)
}

// LiveTargetsForIdentity returns deduplicated live subscriber agent IDs matching
// a message while respecting canonical session aliases and self-broadcast suppression.
func (b *pushBroker) LiveTargetsForIdentity(
	toLower, targetSessionLower string,
	targetAliases map[string]struct{},
	fromLower, senderSessionLower string,
	senderAliases map[string]struct{},
	repoLower string,
	broadcast bool,
) []string {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed || len(b.byAgent) == 0 {
		return nil
	}
	toLow := strings.ToLower(strings.TrimSpace(toLower))
	fromLow := strings.ToLower(strings.TrimSpace(fromLower))
	repoLow := strings.ToLower(strings.TrimSpace(repoLower))

	effSenderSess := ""
	if isCanonicalSessionID(senderSessionLower) {
		effSenderSess = strings.ToLower(strings.TrimSpace(senderSessionLower))
	} else if fromLow != "" {
		effSenderSess = b.canonicalSessionForAgentLocked(fromLow)
	}
	effTargetSess := ""
	if isCanonicalSessionID(targetSessionLower) {
		effTargetSess = strings.ToLower(strings.TrimSpace(targetSessionLower))
	} else if !broadcast && toLow != "" {
		if isCanonicalSessionID(toLow) {
			effTargetSess = toLow
		} else {
			effTargetSess = b.canonicalSessionForAgentLocked(toLow)
		}
	}

	subMatchesRepo := func(sub *PushSubscription) bool {
		if repoLow == "" || sub.Repo == "" {
			return true
		}
		return strings.ToLower(sub.Repo) == repoLow
	}
	isSenderSub := func(low string, sub *PushSubscription) bool {
		subSess := strings.ToLower(strings.TrimSpace(sub.SessionID))
		if effSenderSess != "" && isCanonicalSessionID(subSess) {
			return subSess == effSenderSess
		}
		if low != "" && low == fromLow {
			return true
		}
		if _, ok := senderAliases[low]; ok {
			return true
		}
		return false
	}

	matched := make(map[string]string)
	if broadcast {
		for low, subs := range b.byAgent {
			for _, sub := range subs {
				if isSenderSub(low, sub) || !subMatchesRepo(sub) {
					continue
				}
				if _, exists := matched[low]; !exists {
					matched[low] = sub.AgentID
				}
				break
			}
		}
	} else {
		for low, subs := range b.byAgent {
			isAlias := low == toLow
			if !isAlias && len(targetAliases) > 0 {
				_, isAlias = targetAliases[low]
			}
			for _, sub := range subs {
				subSess := strings.ToLower(strings.TrimSpace(sub.SessionID))
				subCanon := isCanonicalSessionID(subSess)
				if effTargetSess != "" && subCanon && subSess != effTargetSess {
					continue
				}
				sessionMatch := effTargetSess != "" && subCanon && subSess == effTargetSess
				if !isAlias && !sessionMatch {
					continue
				}
				if !subMatchesRepo(sub) {
					continue
				}
				if _, exists := matched[low]; !exists {
					matched[low] = sub.AgentID
				}
				break
			}
		}
	}
	if len(matched) == 0 {
		return nil
	}
	out := make([]string, 0, len(matched))
	for _, aid := range matched {
		out = append(out, aid)
	}
	sort.Strings(out)
	return out
}

// Publish fans out rec to all matching live push subscribers without blocking,
// respecting each subscriber's repo filter and channel capacity.
// Returns the deduplicated agent IDs that actually accepted rec into their stream buffer.
func (b *pushBroker) Publish(rec MessageRecord) []string {
	accepted, _, _ := b.PublishWithIdentity(rec, rec.FromSessionLower, nil, "", nil)
	return accepted
}

// transportSuppressesPiggyback reports whether live push delivery over
// transport should stamp DeliveredBy / DeliveredBySession and suppress
// subsequent MCP tool-response piggyback delivery.
//
// Passive "mcp-sse" (GET /mcp JSON-RPC notifications/message) streams are
// logging notifications that MCP clients (AGY, Codex, Claude Code, Cursor) do
// not inject into model context or wake idle turns on; marking them delivered
// silently drops messages before the agent's next tool call. Active consumers
// ("sse", "watch", "longpoll") still mark delivered normally.
func transportSuppressesPiggyback(transport string) bool {
	return !strings.EqualFold(strings.TrimSpace(transport), "mcp-sse")
}

// transportMarksDeliveredOnPublish reports whether delivering to a live
// subscriber on transport can safely mark the message delivered immediately at
// publish time. Long-poll waiters (mcp-wait, longpoll) and mcp-sse defer
// marking delivered until the message is actually returned; dashboard SSE
// explicitly sets SubscribeSessionOptions.DeferMarkDelivered = true so marking
// happens strictly after Flush succeeds.
func transportMarksDeliveredOnPublish(transport string) bool {
	switch strings.ToLower(strings.TrimSpace(transport)) {
	case "mcp-sse", "mcp-wait", "longpoll":
		return false
	default:
		return true
	}
}

// PublishWithIdentity fans out rec to all matching live push subscribers across
// canonical session aliases while suppressing self-broadcasts to the sender's
// own aliases/session. Returns deduplicated accepted agent IDs (for live-push
// observability), sessionless accepted agent IDs (for DeliveredBy), and
// accepted canonical lowercase session IDs (for DeliveredBySession).
func (b *pushBroker) PublishWithIdentity(
	rec MessageRecord,
	senderSessionLower string,
	senderAliases map[string]struct{},
	targetSessionLower string,
	targetAliases map[string]struct{},
) ([]string, []string, []string) {
	if b == nil {
		return nil, nil, nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed || len(b.byAgent) == 0 {
		return nil, nil, nil
	}
	fromLow := strings.ToLower(strings.TrimSpace(rec.FromAgentID))
	if rec.FromLower != "" {
		fromLow = rec.FromLower
	}
	toLow := strings.ToLower(strings.TrimSpace(rec.ToAgentID))
	if rec.ToLower != "" {
		toLow = rec.ToLower
	}
	repoLow := strings.ToLower(strings.TrimSpace(rec.Repo))
	if rec.RepoLower != "" {
		repoLow = rec.RepoLower
	}
	isBcast := rec.Broadcast || isBroadcastTarget(rec.ToAgentID)

	effSenderSess := ""
	if isCanonicalSessionID(senderSessionLower) {
		effSenderSess = strings.ToLower(strings.TrimSpace(senderSessionLower))
	} else if isCanonicalSessionID(rec.FromSessionID) {
		effSenderSess = strings.ToLower(strings.TrimSpace(rec.FromSessionID))
	} else if isCanonicalSessionID(rec.FromSessionLower) {
		effSenderSess = strings.ToLower(strings.TrimSpace(rec.FromSessionLower))
	} else if fromLow != "" {
		effSenderSess = b.canonicalSessionForAgentLocked(fromLow)
	}

	effTargetSess := ""
	if !isBcast {
		if isCanonicalSessionID(targetSessionLower) {
			effTargetSess = strings.ToLower(strings.TrimSpace(targetSessionLower))
		} else if isCanonicalSessionID(toLow) {
			effTargetSess = toLow
		} else if toLow != "" {
			effTargetSess = b.canonicalSessionForAgentLocked(toLow)
		}
	}

	subMatchesRepo := func(sub *PushSubscription) bool {
		if repoLow == "" || sub.Repo == "" {
			return true
		}
		return strings.ToLower(sub.Repo) == repoLow
	}
	isSenderSub := func(low string, sub *PushSubscription) bool {
		subSess := strings.ToLower(strings.TrimSpace(sub.SessionID))
		if effSenderSess != "" && isCanonicalSessionID(subSess) {
			return subSess == effSenderSess
		}
		if low != "" && low == fromLow {
			return true
		}
		if _, ok := senderAliases[low]; ok {
			return true
		}
		return false
	}

	acceptedAgents := make(map[string]string)
	acceptedSessionless := make(map[string]string)
	acceptedSessions := make(map[string]struct{})
	seenSubID := make(map[uint64]struct{})
	trySend := func(low string, sub *PushSubscription) {
		if _, dup := seenSubID[sub.ID]; dup {
			return
		}
		seenSubID[sub.ID] = struct{}{}
		if !subMatchesRepo(sub) {
			return
		}
		if sub.ThreadID != "" && !strings.EqualFold(rec.ThreadID, sub.ThreadID) {
			return
		}
		if sub.Priority != "" && !strings.EqualFold(rec.Priority, sub.Priority) {
			return
		}
		select {
		case sub.Ch <- rec:
			if _, exists := acceptedAgents[low]; !exists {
				acceptedAgents[low] = sub.AgentID
			}
			if !sub.deferMarkDelivered && transportMarksDeliveredOnPublish(sub.Transport) {
				if isCanonicalSessionID(sub.SessionID) {
					acceptedSessions[strings.ToLower(strings.TrimSpace(sub.SessionID))] = struct{}{}
				} else if _, exists := acceptedSessionless[low]; !exists {
					acceptedSessionless[low] = sub.AgentID
				}
			}
		default:
			// Subscriber buffer full; do not mark delivered so piggyback/catch-up recovers it.
			sub.markBacklogPending()
		}
	}

	if isBcast {
		for low, subs := range b.byAgent {
			for _, sub := range subs {
				if isSenderSub(low, sub) {
					continue
				}
				trySend(low, sub)
			}
		}
	} else {
		explicitSess := strings.ToLower(strings.TrimSpace(rec.ToSessionID))
		for low, subs := range b.byAgent {
			isAlias := low == toLow
			if !isAlias && len(targetAliases) > 0 {
				_, isAlias = targetAliases[low]
			}
			for _, sub := range subs {
				subSess := strings.ToLower(strings.TrimSpace(sub.SessionID))
				subCanon := isCanonicalSessionID(subSess)
				if explicitSess != "" {
					// When the message pins an explicit destination session, require an
					// exact canonical session match; never fall back to the shared agent alias.
					if !subCanon || subSess != explicitSess {
						continue
					}
					trySend(low, sub)
					continue
				}
				if effTargetSess != "" && subCanon && subSess != effTargetSess {
					continue
				}
				sessionMatch := effTargetSess != "" && subCanon && subSess == effTargetSess
				if !isAlias && !sessionMatch {
					continue
				}
				trySend(low, sub)
			}
		}
	}

	if len(acceptedAgents) == 0 {
		return nil, nil, nil
	}
	out := make([]string, 0, len(acceptedAgents))
	for _, aid := range acceptedAgents {
		out = append(out, aid)
	}
	sort.Strings(out)
	var sessionlessOut []string
	if len(acceptedSessionless) > 0 {
		sessionlessOut = make([]string, 0, len(acceptedSessionless))
		for _, aid := range acceptedSessionless {
			sessionlessOut = append(sessionlessOut, aid)
		}
		sort.Strings(sessionlessOut)
	}
	var sessOut []string
	if len(acceptedSessions) > 0 {
		sessOut = make([]string, 0, len(acceptedSessions))
		for sess := range acceptedSessions {
			sessOut = append(sessOut, sess)
		}
		sort.Strings(sessOut)
	}
	return out, sessionlessOut, sessOut
}

func (b *pushBroker) StreamCount(agentLower string) int {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.byAgent[agentLower])
}

func (b *pushBroker) SessionStreamCount(mcpSessionLower string) int {
	if b == nil {
		return 0
	}
	key := strings.ToLower(strings.TrimSpace(mcpSessionLower))
	if key == "" {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.bySession[key])
}

// HasActiveWatch reports whether at least one live active-consumer push
// subscription (watch, sse, longpoll — NOT passive mcp-sse) is connected for
// agentLower, any alias in aliases, or sessionLower.
func (b *pushBroker) HasActiveWatch(agentLower, sessionLower string, aliases map[string]struct{}) bool {
	return b.HasActiveWatchForRepo(agentLower, sessionLower, aliases, "")
}

// HasActiveWatchForRepo reports whether at least one live active-consumer
// push subscription (watch, sse, longpoll — NOT passive mcp-sse) is connected
// for agentLower, any alias in aliases, or sessionLower and its repo filter
// accepts repo.
func (b *pushBroker) HasActiveWatchForRepo(agentLower, sessionLower string, aliases map[string]struct{}, repo string) bool {
	if b == nil {
		return false
	}
	agentLow := strings.ToLower(strings.TrimSpace(agentLower))
	sessLow := strings.ToLower(strings.TrimSpace(sessionLower))
	repoLow := strings.ToLower(strings.TrimSpace(repo))
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return false
	}
	subMatchesRepo := func(sub *PushSubscription) bool {
		if sub == nil || !transportSuppressesPiggyback(sub.Transport) {
			return false
		}
		if sub.ThreadID != "" || sub.Priority != "" {
			return false
		}
		if repoLow == "" || strings.TrimSpace(sub.Repo) == "" {
			return true
		}
		return strings.ToLower(strings.TrimSpace(sub.Repo)) == repoLow
	}
	// When a canonical session is resolved, require a live watch bound to that
	// exact session; otherwise only accept unpinned (sessionless) watches so a
	// sibling session's watcher never suppresses another session's offline nudge.
	if sessLow != "" {
		for _, sub := range b.bySession[sessLow] {
			if subMatchesRepo(sub) {
				return true
			}
		}
		for _, sub := range b.byAgent[sessLow] {
			if subMatchesRepo(sub) {
				return true
			}
		}
		for _, subs := range b.byAgent {
			for _, sub := range subs {
				if subMatchesRepo(sub) &&
					strings.ToLower(strings.TrimSpace(sub.SessionID)) == sessLow {
					return true
				}
			}
		}
		return false
	}
	hasUnpinnedWatchIn := func(subs map[uint64]*PushSubscription) bool {
		for _, sub := range subs {
			if subMatchesRepo(sub) && strings.TrimSpace(sub.SessionID) == "" {
				return true
			}
		}
		return false
	}
	if agentLow != "" && hasUnpinnedWatchIn(b.byAgent[agentLow]) {
		return true
	}
	for al := range aliases {
		alLow := strings.ToLower(strings.TrimSpace(al))
		if alLow != "" && hasUnpinnedWatchIn(b.byAgent[alLow]) {
			return true
		}
	}
	return false
}

func (b *pushBroker) Snapshot() map[string]brokerAgentSnapshot {
	out := make(map[string]brokerAgentSnapshot)
	if b == nil {
		return out
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for low, subs := range b.byAgent {
		if low == "" || len(subs) == 0 {
			continue
		}
		var snap brokerAgentSnapshot
		seenT := make(map[string]struct{}, 3)
		for _, sub := range subs {
			if sub.AgentLower == "" || sub.AgentID == "" {
				continue
			}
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
		if snap.Streams == 0 || snap.AgentID == "" {
			continue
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
	cacheMu           sync.Mutex
	cache             map[string]presenceCacheEntry
	sessionLastActive map[string]int64 // bounded by maxPresenceCacheEntries; key = agentLower + "\x00" + sessionLower

	msgSeq        atomic.Uint64
	lastAutoPrune atomic.Int64
	piggyMu       sync.Mutex
	piggyLastSeq  map[string]uint64
}

func newPresenceState() *presenceState {
	p := &presenceState{
		cache:             make(map[string]presenceCacheEntry),
		sessionLastActive: make(map[string]int64),
		piggyLastSeq:      make(map[string]uint64),
	}
	p.msgSeq.Store(1)
	return p
}

func presenceSessionActivityKey(agentLower, sessionID string) string {
	return agentLower + "\x00" + strings.ToLower(strings.TrimSpace(sessionID))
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
	sl := strings.ToLower(strings.TrimSpace(rec.SessionID))
	if rec.AgentLower != al {
		rec.AgentLower = al
		changed = true
	}
	if rec.RepoLower != rl {
		rec.RepoLower = rl
		changed = true
	}
	if rec.SessionLower != sl {
		rec.SessionLower = sl
		changed = true
	}
	return changed
}

// cachedCanonicalSessionLower inspects only bounded in-memory presence cache
// and active push subscriptions (zero TreeDB I/O) to discover an agent's
// canonical lowercase session ID for the O(1) piggyback sequence fast path.
func (s *Service) cachedCanonicalSessionLower(agentLower string) string {
	if s == nil || agentLower == "" {
		return ""
	}
	if s.presence != nil {
		s.presence.cacheMu.Lock()
		entry, ok := s.presence.cache[agentLower]
		s.presence.cacheMu.Unlock()
		if ok && isCanonicalSessionID(entry.rec.SessionID) {
			return strings.ToLower(strings.TrimSpace(entry.rec.SessionID))
		}
	}
	if s.broker != nil {
		if sess := s.broker.canonicalSessionForAgent(agentLower); sess != "" {
			return sess
		}
	}
	return ""
}

// ResolveSessionIdentity resolves (agentID, sessionID) into a canonical
// lowercase session ID (empty if non-canonical) and the deduplicated set of
// lowercase agent IDs bound to that canonical session.
func (s *Service) ResolveSessionIdentity(agentID, sessionID string) (canonSessionLower string, aliasLowers map[string]struct{}) {
	if s == nil {
		return s.resolveSessionIdentityLocked(agentID, sessionID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resolveSessionIdentityLocked(agentID, sessionID)
}

// resolveSessionIdentityLocked resolves (agentID, sessionID) into a canonical
// lowercase session ID (empty unless isCanonicalSessionID is true!) and the
// deduplicated set of lowercase agent IDs bound to that canonical session.
// Non-canonical placeholder session IDs ("sess-1", "default", "local", etc.)
// are NEVER expanded across agents. Caller must hold s.mu (RLock or Lock).
func (s *Service) resolveSessionIdentityLocked(agentID, sessionID string) (canonSessionLower string, aliasLowers map[string]struct{}) {
	agentLower := strings.ToLower(strings.TrimSpace(agentID))
	aliasLowers = make(map[string]struct{}, 4)
	if agentLower != "" {
		aliasLowers[agentLower] = struct{}{}
	}
	if s == nil {
		if isCanonicalSessionID(sessionID) {
			canonSessionLower = strings.ToLower(strings.TrimSpace(sessionID))
		}
		return canonSessionLower, aliasLowers
	}

	if isCanonicalSessionID(sessionID) {
		canonSessionLower = strings.ToLower(strings.TrimSpace(sessionID))
	} else if agentLower != "" {
		if s.presence != nil {
			s.presence.cacheMu.Lock()
			if entry, ok := s.presence.cache[agentLower]; ok && isCanonicalSessionID(entry.rec.SessionID) {
				canonSessionLower = strings.ToLower(strings.TrimSpace(entry.rec.SessionID))
			}
			s.presence.cacheMu.Unlock()
		}
		if canonSessionLower == "" && s.broker != nil {
			canonSessionLower = s.broker.canonicalSessionForAgent(agentLower)
		}
		if canonSessionLower == "" && s.presenceCol != nil && !s.closed {
			if raw, err := doccodec.GetJSON(s.presenceCol, []byte(agentLower)); err == nil && len(raw) > 0 {
				var rec AgentPresenceRecord
				if DecodeAgentPresenceRecord(raw, &rec) == nil && isCanonicalSessionID(rec.SessionID) {
					canonSessionLower = strings.ToLower(strings.TrimSpace(rec.SessionID))
				}
			}
		}
	}

	if canonSessionLower == "" {
		return "", aliasLowers
	}

	// Collect all agent_lower identities bound to this exact canonical session
	// from bounded presence cache, active push subscriptions, and TreeDB's
	// agent_presence.session_lower secondary index (zero full scans).
	if s.presence != nil {
		s.presence.cacheMu.Lock()
		for low, entry := range s.presence.cache {
			if isCanonicalSessionID(entry.rec.SessionID) &&
				strings.ToLower(strings.TrimSpace(entry.rec.SessionID)) == canonSessionLower {
				aliasLowers[low] = struct{}{}
			}
		}
		s.presence.cacheMu.Unlock()
	}
	if s.broker != nil {
		s.broker.collectAliasesForSession(canonSessionLower, aliasLowers)
	}
	if s.presenceCol != nil && !s.closed {
		canUseIdx := !s.readOnly || collectionHasIndex(s.presenceCol, "session_lower")
		if canUseIdx {
			if ids, err := s.presenceCol.FindByIndexValue("session_lower", canonSessionLower); err == nil {
				s.stats.recordIndexed(ColAgentPresence, "session_lower")
				for _, id := range ids {
					if low := strings.ToLower(strings.TrimSpace(string(id))); low != "" {
						aliasLowers[low] = struct{}{}
					}
				}
			}
		} else {
			s.stats.recordFullScan()
			_ = forEachDoc(s.presenceCol, func(id, doc []byte) error {
				var rec AgentPresenceRecord
				if DecodeAgentPresenceRecord(doc, &rec) == nil &&
					isCanonicalSessionID(rec.SessionID) &&
					strings.ToLower(strings.TrimSpace(rec.SessionID)) == canonSessionLower {
					low := rec.AgentLower
					if low == "" {
						low = strings.ToLower(strings.TrimSpace(string(id)))
					}
					if low != "" {
						aliasLowers[low] = struct{}{}
					}
				}
				return nil
			})
		}
	}
	return canonSessionLower, aliasLowers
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
	return s.SubscribeSessionMessages("", aid, transport, sessionID, host, repo)
}

// SubscribeSessionMessages opens a live push subscription bound to mcpSessionID
// and optionally agentID. When agentID is empty (unbound GET /mcp Streamable HTTP
// SSE stream), ZERO presence records are written and no synthetic agent row is
// inserted until RebindSessionPush binds a real agent identity.
func (s *Service) SubscribeSessionMessages(mcpSessionID, agentID, transport, sessionID, host, repo string) (*PushSubscription, func(), error) {
	return s.SubscribeSessionWithOptions(SubscribeSessionOptions{
		MCPSessionID: mcpSessionID,
		AgentID:      agentID,
		Transport:    transport,
		SessionID:    sessionID,
		Host:         host,
		Repo:         repo,
	})
}

// SubscribeSessionWithOptions opens a session-bound live push subscription with
// explicit replay controls (DeliverUnread, AfterID) preserved across deferred
// RebindSessionPush calls.
func (s *Service) SubscribeSessionWithOptions(opts SubscribeSessionOptions) (*PushSubscription, func(), error) {
	if s == nil {
		return nil, nil, errors.New("coord: service not initialized")
	}
	aid := trimRunes(opts.AgentID, 120)
	mcpSess := trimRunes(opts.MCPSessionID, 120)
	sid := trimRunes(opts.SessionID, 120)
	if mcpSess == "" && aid == "" {
		mcpSess = sid
	}
	if aid == "" && mcpSess == "" {
		return nil, nil, errors.New("agent_id or session_id is required to subscribe")
	}
	deliverUnread := true
	if opts.DeliverUnread != nil {
		deliverUnread = *opts.DeliverUnread
	}
	canonRepo := trimRunes(s.canonicalizeRepo(opts.Repo), 160)
	now := s.now()
	sub, rawUnsub := s.broker.subscribeSessionWithOptions(mcpSess, aid, opts.Transport, sid, opts.Host, canonRepo, deliverUnread, opts.AfterID, opts.ThreadID, opts.Priority, opts.DeferMarkDelivered, opts.ServerBindSeq, now.Unix())
	if aid != "" {
		if s.presence != nil && isCanonicalSessionID(sid) {
			s.presence.msgSeq.Add(1)
		}
		if !s.readOnly {
			s.TouchPresencePassive(TouchPresenceInput{
				AgentID:      aid,
				SessionID:    sid,
				Host:         opts.Host,
				Repo:         canonRepo,
				Status:       "online",
				Client:       opts.Transport,
				Capabilities: []string{opts.Transport},
			})
		}
	}
	var once sync.Once
	unsub := func() {
		once.Do(func() {
			finalAgentID, finalAgentLower, _ := rawUnsub()
			if s.readOnly || s.broker == nil || finalAgentID == "" || finalAgentLower == "" {
				return
			}
			// When the last live push stream for this (possibly rebound) agent
			// disconnects, mark stream-driven "online" presence as "offline" so
			// disconnected watchers immediately move to the Inactive partition.
			if s.broker.StreamCount(finalAgentLower) == 0 {
				s.presence.cacheMu.Lock()
				cur, hasCur := s.presence.cache[finalAgentLower]
				s.presence.cacheMu.Unlock()
				if !hasCur || cur.rec.Status == "" || cur.rec.Status == "online" {
					_, _ = s.upsertPresence(TouchPresenceInput{
						AgentID: finalAgentID,
						Status:  "offline",
					}, true, false)
				}
			}
		})
	}
	return sub, unsub, nil
}

// HasSessionPush reports whether at least one live push stream is registered
// under sessionID in the push broker.
func (s *Service) HasSessionPush(sessionID string) bool {
	if s == nil || s.broker == nil {
		return false
	}
	return s.broker.SessionStreamCount(sessionID) > 0
}

// HasActiveWatchForSession reports whether at least one live active-consumer
// push subscription is bound to sessionLower and its repo filter accepts repo.
func (b *pushBroker) HasActiveWatchForSession(sessionLower, repo string) bool {
	if b == nil {
		return false
	}
	sessLow := strings.ToLower(strings.TrimSpace(sessionLower))
	if sessLow == "" {
		return false
	}
	repoLow := strings.ToLower(strings.TrimSpace(repo))
	subMatches := func(sub *PushSubscription) bool {
		if sub == nil || !transportSuppressesPiggyback(sub.Transport) {
			return false
		}
		if sub.ThreadID != "" || sub.Priority != "" {
			return false
		}
		if repoLow == "" || strings.TrimSpace(sub.Repo) == "" {
			return true
		}
		return strings.ToLower(strings.TrimSpace(sub.Repo)) == repoLow
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return false
	}
	for _, sub := range b.bySession[sessLow] {
		if subMatches(sub) {
			return true
		}
	}
	for _, subs := range b.byAgent {
		for _, sub := range subs {
			if subMatches(sub) &&
				strings.ToLower(strings.TrimSpace(sub.SessionID)) == sessLow {
				return true
			}
		}
	}
	return false
}

// HasActiveWatchSubscriberForSession reports whether at least one live
// active-consumer push subscription is bound to sessionID (exact session match,
// never satisfied by a sibling session sharing only the same agent_id) and its
// repository filter accepts repo.
func (s *Service) HasActiveWatchSubscriberForSession(sessionID, repo string) bool {
	if s == nil || s.broker == nil {
		return false
	}
	sessLow := strings.ToLower(strings.TrimSpace(sessionID))
	if sessLow == "" {
		return false
	}
	return s.broker.HasActiveWatchForSession(sessLow, s.canonicalizeRepo(repo))
}

// HasActiveWatchSubscriberForRepo reports whether at least one live
// active-consumer push subscription is connected for agentID, sessionID, or
// any canonical session alias and its repository filter accepts repo.
func (s *Service) HasActiveWatchSubscriberForRepo(agentID, sessionID, repo string) bool {
	if s == nil || s.broker == nil {
		return false
	}
	agentLow := strings.ToLower(strings.TrimSpace(agentID))
	sessLow := strings.ToLower(strings.TrimSpace(sessionID))
	if agentLow == "" && sessLow == "" {
		return false
	}
	s.mu.RLock()
	canonSess, aliases := s.resolveSessionIdentityLocked(agentID, sessionID)
	s.mu.RUnlock()
	effSess := canonSess
	if effSess == "" {
		effSess = sessLow
	}
	return s.broker.HasActiveWatchForRepo(agentLow, effSess, aliases, s.canonicalizeRepo(repo))
}

// HasActiveWatchSubscriber reports whether at least one live active-consumer
// push subscription (watch, sse, longpoll — NOT passive mcp-sse) is connected
// for agentID, sessionID, or any canonical session alias.
func (s *Service) HasActiveWatchSubscriber(agentID, sessionID string) bool {
	return s.HasActiveWatchSubscriberForRepo(agentID, sessionID, "")
}

// SubscriptionSnapshot returns the current bound identity, repo filter, and
// BindGen for a live subscription so callers draining durable backlog stay
// strictly aligned with concurrent RebindSession calls.
func (s *Service) SubscriptionSnapshot(mcpSessionID, agentID string, subID uint64) (curAgent, curSess, curRepo string, bindGen uint64, ok bool) {
	if s == nil || s.broker == nil || subID == 0 {
		return "", "", "", 0, false
	}
	mcpLow := strings.ToLower(strings.TrimSpace(mcpSessionID))
	agentLow := strings.ToLower(strings.TrimSpace(agentID))
	s.broker.mu.RLock()
	defer s.broker.mu.RUnlock()
	if s.broker.closed {
		return "", "", "", 0, false
	}
	var sub *PushSubscription
	if mcpLow != "" {
		sub = s.broker.bySession[mcpLow][subID]
	}
	if sub == nil && agentLow != "" {
		sub = s.broker.byAgent[agentLow][subID]
	}
	if sub == nil {
		return "", "", "", 0, false
	}
	return sub.AgentID, sub.SessionID, sub.Repo, sub.BindGen, true
}

// SubscriptionMatchesBindGen reports whether the live push subscription subID
// still belongs to agentID at expectedBindGen (i.e., has not been concurrently
// rebound or closed).
func (s *Service) SubscriptionMatchesBindGen(mcpSessionID, agentID string, subID, expectedBindGen uint64) bool {
	if s == nil || s.broker == nil {
		return false
	}
	return s.broker.SubscriptionMatchesBindGen(mcpSessionID, agentID, subID, expectedBindGen)
}

// SubscriptionAcceptsMessage reports whether msg still matches the current
// bound identity and repo filter of live subscription subID, preventing
// messages popped from sub.Ch right before a concurrent RebindSession from
// leaking onto a newly bound agent/session.
func (s *Service) SubscriptionAcceptsMessage(mcpSessionID, agentID string, subID uint64, msg MessageRecord) bool {
	if s == nil || s.broker == nil || subID == 0 {
		return false
	}
	curAgentLow, curSessID, curRepo, superseded, ok := s.broker.subscriptionIdentity(mcpSessionID, agentID, subID)
	if !ok {
		return false
	}
	if curRepo != "" && msg.Repo != "" {
		if !s.repoMatchesKeys(msg.Repo, s.repoMatchKeys(curRepo)) {
			return false
		}
	}
	s.mu.RLock()
	canonSess, aliasLowers := s.resolveSessionIdentityLocked(curAgentLow, curSessID)
	s.mu.RUnlock()
	if msg.Broadcast || isBroadcastTarget(msg.ToAgentID) {
		return !isFromSameIdentity(msg, canonSess, aliasLowers)
	}
	if targetSess := strings.ToLower(strings.TrimSpace(msg.ToSessionID)); targetSess != "" {
		return isCanonicalSessionID(curSessID) && strings.ToLower(strings.TrimSpace(curSessID)) == targetSess
	}
	toLow := strings.ToLower(strings.TrimSpace(msg.ToAgentID))
	if toLow == curAgentLow {
		return true
	}
	if canonSess != "" && toLow == canonSess {
		return true
	}
	if len(superseded) > 0 {
		if _, stale := superseded[toLow]; stale {
			return false
		}
	}
	return messageMatchesIdentity(msg, canonSess, aliasLowers)
}

// RebindSessionPush dynamically binds any live push streams registered under
// mcpSessionID to agentID, records "online" presence, and performs non-blocking
// unread catch-up replay onto the rebound streams.
func (s *Service) RebindSessionPush(ctx context.Context, mcpSessionID, agentID, sessionID, host, repo string) {
	s.RebindSessionPushVersioned(ctx, mcpSessionID, agentID, sessionID, host, repo, 0)
}

// RebindSessionPushVersioned dynamically binds live push streams registered
// under mcpSessionID to agentID using a monotonic server bindSeq so out-of-order
// concurrent rebinds can never overwrite a newer binding.
func (s *Service) RebindSessionPushVersioned(ctx context.Context, mcpSessionID, agentID, sessionID, host, repo string, bindSeq uint64) {
	if s == nil || s.broker == nil {
		return
	}
	mcpSess := trimRunes(mcpSessionID, 120)
	aid := trimRunes(agentID, 120)
	if mcpSess == "" || aid == "" {
		return
	}
	canonRepo := trimRunes(s.canonicalizeRepo(repo), 160)
	rebound := s.broker.RebindSessionVersioned(mcpSess, aid, sessionID, host, canonRepo, bindSeq)
	if len(rebound) == 0 {
		return
	}
	var transitioned []reboundSubInfo
	for _, r := range rebound {
		if r.WasUnbound || r.AgentChanged || r.SessionChanged {
			transitioned = append(transitioned, r)
		}
	}
	if len(transitioned) == 0 {
		return
	}

	rep := transitioned[0]
	effSess := rep.SessionID
	if effSess == "" {
		effSess = trimRunes(sessionID, 120)
	}
	effHost := rep.Host
	if effHost == "" {
		effHost = trimRunes(host, 120)
	}
	effRepo := canonRepo
	if effRepo == "" {
		effRepo = rep.Repo
	}
	effTransport := rep.Transport
	if effTransport == "" {
		effTransport = "mcp-sse"
	}
	if s.presence != nil && isCanonicalSessionID(effSess) {
		s.presence.msgSeq.Add(1)
	}
	if !s.readOnly {
		// If a live stream moved away from a previous agent_id whose status was
		// stream-driven "online" and it has no remaining live streams, mark it
		// "offline" so coalesced presence does not retain stale "online" status.
		seenOld := make(map[string]struct{})
		for _, r := range transitioned {
			if !r.AgentChanged || r.OldAgentLower == "" || r.OldAgentID == "" {
				continue
			}
			if _, dup := seenOld[r.OldAgentLower]; dup {
				continue
			}
			seenOld[r.OldAgentLower] = struct{}{}
			if s.broker.StreamCount(r.OldAgentLower) == 0 {
				s.presence.cacheMu.Lock()
				cur, hasCur := s.presence.cache[r.OldAgentLower]
				s.presence.cacheMu.Unlock()
				if !hasCur || cur.rec.Status == "" || cur.rec.Status == "online" {
					_, _ = s.upsertPresence(TouchPresenceInput{
						AgentID: r.OldAgentID,
						Status:  "offline",
					}, true, false)
				}
			}
		}
		s.TouchPresencePassive(TouchPresenceInput{
			AgentID:      aid,
			SessionID:    effSess,
			Host:         effHost,
			Repo:         effRepo,
			Status:       "online",
			Client:       effTransport,
			Capabilities: []string{effTransport},
		})
	}

	if ctx == nil {
		ctx = context.Background()
	}
	unreadOnly := true
	seenDelivered := make(map[string]struct{})
	var deliveredIDs []string
	for _, r := range transitioned {
		if !r.DeliverUnread {
			continue
		}
		inbox, complete, err := s.InboxDetailed(ctx, InboxOptions{
			AgentID:         r.AgentID,
			SessionID:       r.SessionID,
			Repo:            r.Repo,
			ThreadID:        r.ThreadID,
			Priority:        r.Priority,
			AfterID:         r.AfterID,
			OldestFirst:     true,
			SkipUnreadCount: true,
			UnreadOnly:      &unreadOnly,
			UndeliveredOnly: true,
			Limit:           50,
		})
		if err != nil || !complete {
			s.broker.markSubscriptionBacklogPending(r.MCPSessionLower, r.AgentLower, r.ID, r.BindGen)
			continue
		}
		if len(inbox.Messages) == 0 {
			continue
		}
		ordered := inbox.Messages
		for _, m := range ordered {
			if r.AfterID != "" && m.ID <= r.AfterID {
				continue
			}
			if s.broker.TryDeliverToSubscription(r.MCPSessionLower, r.AgentLower, r.ID, r.BindGen, m) {
				if _, dup := seenDelivered[m.ID]; !dup {
					seenDelivered[m.ID] = struct{}{}
					deliveredIDs = append(deliveredIDs, m.ID)
				}
			} else {
				break
			}
		}
		if len(inbox.Messages) >= 50 {
			s.broker.markSubscriptionBacklogPending(r.MCPSessionLower, r.AgentLower, r.ID, r.BindGen)
		}
	}
	if len(deliveredIDs) > 0 && !s.readOnly && transportSuppressesPiggyback(effTransport) {
		s.MarkDeliveredForSession(ctx, aid, effSess, deliveredIDs, effTransport)
	}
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
	if err := memory.ScanSecrets(in.Summary, in.Lane, in.CurrentWork, in.WorkSummary, strings.Join(in.NextSteps, " "), in.TaskRef, in.Branch); err != nil {
		return AgentPresenceRecord{}, err
	}
	rec, err := s.upsertPresence(in, true, true)
	if err == nil {
		st := strings.ToLower(strings.TrimSpace(in.Status))
		if st != "offline" && st != "done" && st != "idle" {
			s.ExtendAgentLeasesPassive(in.AgentID, in.SessionID)
		}
	}
	return rec, err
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
	} else {
		s.mu.RLock()
		if !s.closed && s.presenceCol != nil {
			if raw, err := doccodec.GetJSON(s.presenceCol, []byte(low)); err == nil && len(raw) > 0 {
				_ = DecodeAgentPresenceRecord(raw, &rec)
			}
		}
		s.mu.RUnlock()
	}

	prevRepo := rec.RepoLower
	prevRegisteredRepo := rec.RegisteredRepo
	prevStatus := rec.Status
	prevSession := rec.SessionID
	prevTask := rec.TaskRef
	prevSummary := rec.Summary
	prevLane := rec.Lane
	prevCurrentWork := rec.CurrentWork
	prevWorkSummary := rec.WorkSummary
	prevNextSteps := append([]string(nil), rec.NextSteps...)
	prevDisplayName := rec.DisplayName
	prevPromptPreview := rec.LatestPromptPreview
	prevActiveRepo := rec.ActiveRepo
	prevResumeCommand := rec.ResumeCommand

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
		if normalizePresenceSessionKey(v) != normalizePresenceSessionKey(rec.SessionID) {
			rec.SessionSinceAt = nowUnix
			rec.RegisteredRepo = ""
		}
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
	explicitReg := forcePersist || in.IncTurns
	if v := trimRunes(s.canonicalizeRepo(in.Repo), 160); v != "" {
		rec.Repo = v
		rec.RepoLower = strings.ToLower(v)
		if explicitReg {
			rec.RegisteredRepo = v
		}
	} else if rec.Repo != "" {
		if canon := trimRunes(s.canonicalizeRepo(rec.Repo), 160); canon != "" {
			rec.Repo = canon
			rec.RepoLower = strings.ToLower(canon)
		}
	}
	if rec.RegisteredRepo != "" {
		if canon := trimRunes(s.canonicalizeRepo(rec.RegisteredRepo), 160); canon != "" {
			rec.RegisteredRepo = canon
		}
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
	if strings.TrimSpace(in.Lane) != "" {
		cleaned, _ := memory.RedactSecrets(in.Lane)
		if v := trimRunes(cleaned, 180); v != "" {
			rec.Lane = v
		}
	}
	if strings.TrimSpace(in.CurrentWork) != "" {
		cleaned, _ := memory.RedactSecrets(in.CurrentWork)
		if v := trimRunes(cleaned, 300); v != "" {
			rec.CurrentWork, rec.WorkUpdatedAt = v, nowUnix
		}
	} else if strings.TrimSpace(in.Status) != "" && (rec.Status == "done" || rec.Status == "idle" || rec.Status == "offline") {
		rec.CurrentWork, rec.WorkUpdatedAt = "", 0
	}
	if strings.TrimSpace(in.WorkSummary) != "" {
		cleaned, _ := memory.RedactSecrets(in.WorkSummary)
		if v := trimRunes(cleaned, 600); v != "" {
			rec.WorkSummary = v
		}
	}
	if len(in.NextSteps) > 0 {
		redacted := make([]string, 0, len(in.NextSteps))
		for _, step := range in.NextSteps {
			if strings.TrimSpace(step) == "" {
				continue
			}
			cleaned, _ := memory.RedactSecrets(step)
			if v := strings.TrimSpace(cleaned); v != "" {
				redacted = append(redacted, v)
			}
		}
		rec.NextSteps = capStringSlice(redacted, 12, 240)
	} else if in.NextStepsSet {
		rec.NextSteps = nil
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
		inTotal := in.TokenTotal
		if inTotal < 0 {
			inTotal = 0
		}
		normInput, _, normTotal, normPct := normalizePresenceTokens(rec.TokenInputTotal, rec.TokenCacheRead, rec.TokenOutputTotal, inTotal)
		rec.TokenInputTotal = normInput
		rec.TokenTotal = normTotal
		rec.TokenCacheHitPct = normPct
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
	if strings.TrimSpace(in.DisplayName) != "" {
		cleaned, _ := memory.RedactSecrets(in.DisplayName)
		if v := trimRunes(cleaned, 160); v != "" {
			rec.DisplayName = v
		}
	}
	if strings.TrimSpace(in.LatestPromptPreview) != "" {
		cleaned, _ := memory.RedactSecrets(in.LatestPromptPreview)
		if v := trimRunes(cleaned, 240); v != "" {
			rec.LatestPromptPreview = v
		}
	}
	if v := trimRunes(s.canonicalizeRepo(in.ActiveRepo), 160); v != "" {
		rec.ActiveRepo = v
	}
	if strings.TrimSpace(in.ResumeCommand) != "" {
		cleaned, _ := memory.RedactSecrets(in.ResumeCommand)
		if v := trimRunes(cleaned, 240); v != "" {
			rec.ResumeCommand = v
		}
	}
	rec.LastSeenAt = nowUnix
	rec.LastSeenISO = nowISO
	populatePresenceLowerFields(&rec)

	metaChanged := !hasCached ||
		rec.RepoLower != prevRepo ||
		rec.RegisteredRepo != prevRegisteredRepo ||
		rec.Status != prevStatus ||
		rec.SessionID != prevSession ||
		rec.TaskRef != prevTask ||
		rec.Summary != prevSummary ||
		rec.Lane != prevLane ||
		rec.CurrentWork != prevCurrentWork ||
		rec.WorkSummary != prevWorkSummary ||
		!stringSlicesEqual(rec.NextSteps, prevNextSteps) ||
		rec.DisplayName != prevDisplayName ||
		rec.LatestPromptPreview != prevPromptPreview ||
		rec.ActiveRepo != prevActiveRepo ||
		rec.ResumeCommand != prevResumeCommand
	dueForPersist := forcePersist || metaChanged || (nowUnix-cached.lastPersisted) >= int64(passivePersistInterval.Seconds())

	persistedAt := cached.lastPersisted
	if dueForPersist && !s.readOnly {
		raw, err := jsoncodec.Marshal(rec)
		if err != nil {
			return rec, err
		}
		var (
			inserted bool
			pErr     error
		)
		s.presenceWriteMu.Lock()
		const maxPresenceWriteAttempts = 16
		for attempt := 0; attempt < maxPresenceWriteAttempts; attempt++ {
			var unlock func()
			if attempt >= 2 {
				unlock = s.lockWriteExclusive()
			} else {
				unlock = s.lockWrite()
			}
			if s.closed {
				unlock()
				s.presenceWriteMu.Unlock()
				return rec, errors.New("coord: service closed")
			}
			if s.presenceCol == nil {
				unlock()
				pErr = nil
				break
			}
			if attempt > 0 && s.manager != nil {
				if reopened, rErr := s.manager.OpenCollection(ColAgentPresence); rErr == nil && reopened != nil {
					s.presenceCol = reopened
				}
			}
			inserted, pErr = doccodec.UpsertJSON(s.presenceCol, []byte(low), raw)
			if pErr == nil && inserted {
				s.presenceCount.Add(1)
			}
			unlock()
			if pErr == nil || !isRetriableRootPublishErr(pErr) {
				break
			}
			if attempt+1 < maxPresenceWriteAttempts {
				time.Sleep(retryBackoff(attempt))
			}
		}
		s.presenceWriteMu.Unlock()
		err = pErr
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
	if rec.SessionID != prevSession && isCanonicalSessionID(rec.SessionID) {
		s.presence.msgSeq.Add(1)
	}
	return rec, nil
}

func (p *presenceState) putCacheLocked(low string, entry presenceCacheEntry, nowUnix int64) {
	if p.cache == nil {
		p.cache = make(map[string]presenceCacheEntry)
	}
	p.cache[low] = entry
	p.recordSessionActivityLocked(low, entry.rec, nowUnix)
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

func (p *presenceState) recordSessionActivityLocked(agentLower string, rec AgentPresenceRecord, nowUnix int64) {
	if agentLower == "" || !isCanonicalSessionID(rec.SessionID) {
		return
	}
	if p.sessionLastActive == nil {
		p.sessionLastActive = make(map[string]int64)
	}
	key := presenceSessionActivityKey(agentLower, rec.SessionID)
	st := strings.ToLower(strings.TrimSpace(rec.Status))
	if st != "working" && st != "online" && st != "active" {
		delete(p.sessionLastActive, key)
		return
	}
	p.sessionLastActive[key] = rec.LastSeenAt
	if len(p.sessionLastActive) <= maxPresenceCacheEntries {
		return
	}
	cutoff := nowUnix - waiterActivePresenceWindowSec
	for k, ts := range p.sessionLastActive {
		if k != key && ts < cutoff {
			delete(p.sessionLastActive, k)
		}
	}
	for len(p.sessionLastActive) > maxPresenceCacheEntries {
		oldestKey := ""
		var oldestAt int64 = 1<<62 - 1
		for k, ts := range p.sessionLastActive {
			if k == key {
				continue
			}
			if ts < oldestAt {
				oldestAt = ts
				oldestKey = k
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.sessionLastActive, oldestKey)
	}
}

func (p *presenceState) pruneExpiredCacheLocked(nowUnix int64) {
	cutoff := nowUnix - presenceCacheTTLSec
	for k, v := range p.cache {
		if v.rec.LastSeenAt < cutoff {
			delete(p.cache, k)
		}
	}
	sessCutoff := nowUnix - waiterActivePresenceWindowSec
	for k, ts := range p.sessionLastActive {
		if ts < sessCutoff {
			delete(p.sessionLastActive, k)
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
	res, _, err := s.waitForMessages(ctx, opts, false)
	return res, err
}

// WaitForMessagesWithClaim behaves like WaitForMessages except that when
// opts.MarkDelivered is true it reserves returned messages strictly in memory
// inside inFlightClaims and returns a DeliveryBatchHandle. Callers must call
// Commit once the response is confirmed written/encoded, or Rollback on
// failure/cancellation so undelivered messages are never suppressed.
func (s *Service) WaitForMessagesWithClaim(ctx context.Context, opts WaitMessagesOptions) (WaitMessagesResult, *DeliveryBatchHandle, error) {
	return s.waitForMessages(ctx, opts, true)
}

func (s *Service) waitForMessages(ctx context.Context, opts WaitMessagesOptions, deferCommit bool) (WaitMessagesResult, *DeliveryBatchHandle, error) {
	if s == nil {
		return WaitMessagesResult{}, nil, errors.New("coord: service not initialized")
	}
	aid := trimRunes(opts.AgentID, 120)
	if aid == "" {
		return WaitMessagesResult{}, nil, errors.New("agent_id is required")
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

	canonRepo := trimRunes(s.canonicalizeRepo(opts.Repo), 160)
	repoKeys := s.repoMatchKeys(opts.Repo)

	// Subscribe BEFORE checking inbox so no message published during the check is lost.
	// Pass ThreadID/Priority filters so PublishWithIdentity does not mark a
	// filtered-out message as delivered to this session.
	sub, unsub, err := s.SubscribeSessionWithOptions(SubscribeSessionOptions{
		AgentID:            aid,
		Transport:          transport,
		SessionID:          opts.SessionID,
		Host:               opts.Host,
		Repo:               canonRepo,
		ThreadID:           opts.ThreadID,
		Priority:           opts.Priority,
		DeferMarkDelivered: opts.MarkDelivered,
	})
	if err != nil {
		return WaitMessagesResult{}, nil, err
	}
	defer unsub()

	unreadOnly := true
	undeliveredOnly := opts.MarkDelivered && !s.readOnly
	deadline := time.Now().Add(timeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var drainedLive []MessageRecord
	var livePushedIDs map[string]struct{}

	threadLow := strings.ToLower(strings.TrimSpace(opts.ThreadID))
	prioLow := strings.ToLower(strings.TrimSpace(opts.Priority))
	selfCheck := func(msg MessageRecord) bool {
		if !(msg.Broadcast || isBroadcastTarget(msg.ToAgentID)) {
			return false
		}
		s.mu.RLock()
		canonSess, aliasLowers := s.resolveSessionIdentityLocked(aid, opts.SessionID)
		s.mu.RUnlock()
		return isFromSameIdentity(msg, canonSess, aliasLowers)
	}
	eligible := func(msg MessageRecord) bool {
		if selfCheck(msg) {
			return false
		}
		if len(repoKeys) > 0 && msg.Repo != "" && !s.repoMatchesKeys(msg.Repo, repoKeys) {
			return false
		}
		if threadLow != "" && strings.ToLower(msg.ThreadID) != threadLow {
			return false
		}
		if prioLow != "" && strings.ToLower(msg.Priority) != prioLow {
			return false
		}
		if opts.AfterID != "" && msg.ID <= opts.AfterID {
			return false
		}
		return true
	}

	for {
		var rollbackCh <-chan struct{}
		var rollbackGen uint64
		var targetRollbackGen uint64
		for {
			s.retryPendingClaimRollbacks()
			rollbackCh, rollbackGen = s.deliveryRollbackSignal()
			targetRollbackGen = s.DeliveryRollbackGenForSession(aid, opts.SessionID)
			if ctx.Err() != nil {
				return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, nil, ctx.Err()
			}
			if !time.Now().Before(deadline) {
				return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
			}
			inbox, inboxComplete, err := s.inboxDetailed(ctx, InboxOptions{
				AgentID:          aid,
				SessionID:        opts.SessionID,
				Repo:             canonRepo,
				ThreadID:         opts.ThreadID,
				Priority:         opts.Priority,
				AfterID:          opts.AfterID,
				UnreadOnly:       &unreadOnly,
				UndeliveredOnly:  undeliveredOnly,
				IncludeEmptyRepo: true,
				SkipUnreadCount:  true,
				Limit:            limit,
			})
			if opts.AfterID != "" && (err != nil || !inboxComplete) {
				if err == nil {
					err = errors.New("coord: incomplete inbox read; refusing to advance wait cursor")
				}
				return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, nil, err
			}
			if err != nil || len(inbox.Messages) == 0 {
				break
			}
			filtered := filterMessagesAfterID(inbox.Messages, opts.AfterID)
			if len(filtered) == 0 {
				break
			}
			if s.waitAfterInboxFn != nil {
				s.waitAfterInboxFn()
			}
			// Because SubscribeMessages runs before Inbox, a message sent right
			// after subscribing may already be persisted AND buffered on sub.Ch
			// (SendMessage holds s.mu across insertDoc + broker.Publish). Drain
			// sub.Ch non-blockingly so live pushes during setup report Pushed: true
			// while pre-existing unread mail still reports Pushed: false. Retain
			// drained messages absent from the snapshot so a lost claim race never
			// drops them before the blocking receive loop.
			filteredIDs := make(map[string]struct{}, len(filtered))
			for _, m := range filtered {
				filteredIDs[m.ID] = struct{}{}
			}
			var pushedIDs map[string]struct{}
			for {
				select {
				case pushedMsg, open := <-sub.Ch:
					if !open {
						goto doneDrainInbox
					}
					if pushedIDs == nil {
						pushedIDs = make(map[string]struct{})
					}
					pushedIDs[pushedMsg.ID] = struct{}{}
					if _, inSnap := filteredIDs[pushedMsg.ID]; !inSnap {
						drainedLive = append(drainedLive, pushedMsg)
					}
				default:
					goto doneDrainInbox
				}
			}
		doneDrainInbox:
			pushed := false
			if len(pushedIDs) > 0 || len(livePushedIDs) > 0 {
				for _, m := range filtered {
					if _, ok := pushedIDs[m.ID]; ok {
						pushed = true
						break
					}
					if _, ok := livePushedIDs[m.ID]; ok {
						pushed = true
						break
					}
				}
			}
			var batchHandle *DeliveryBatchHandle
			if opts.MarkDelivered && !s.readOnly {
				var claimErr error
				var inFlightWaitCh <-chan struct{}
				var staleSnapshot bool
				filter := s.buildInFlightClaimFilter(opts.Repo, opts.ThreadID, opts.Priority)
				if deferCommit {
					filtered, batchHandle, inFlightWaitCh, staleSnapshot, claimErr = s.reserveBatchForWait(ctx, aid, opts.SessionID, opts.AfterID, rollbackGen, filter, filtered, transport)
				} else {
					filtered, inFlightWaitCh, staleSnapshot, claimErr = s.claimDeliveredWithRetryAfterGenFilteredCtx(ctx, aid, opts.SessionID, opts.AfterID, rollbackGen, filter, filtered, transport)
				}
				if claimErr != nil {
					return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, nil, claimErr
				}
				if staleSnapshot {
					// A concurrent delivery rollback restored an earlier message after
					// our Inbox snapshot; re-read Inbox before advancing the cursor.
					continue
				}
				if inFlightWaitCh != nil {
					select {
					case <-inFlightWaitCh:
						continue
					case <-rollbackCh:
						continue
					case <-timer.C:
						return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
					case <-s.BrokerClosedCh():
						return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
					case <-ctx.Done():
						return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, nil, ctx.Err()
					}
				}
				if len(filtered) == 0 {
					// Another concurrent consumer claimed the returned batch between
					// Inbox and claim; retry Inbox while before deadline to pick up
					// any remaining undelivered rows.
					continue
				}
			}
			if len(filtered) > 0 {
				return WaitMessagesResult{
					AgentID:  aid,
					Messages: filtered,
					Pushed:   pushed,
				}, batchHandle, nil
			}
		}

		recheckInbox := false
		for !recheckInbox {
			var msg MessageRecord
			if len(drainedLive) > 0 {
				msg = drainedLive[0]
				drainedLive = drainedLive[1:]
			} else {
				if s.waitBeforeLiveRecvFn != nil {
					s.waitBeforeLiveRecvFn()
				}
				var ok bool
				select {
				case msg, ok = <-sub.Ch:
					if !ok {
						return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
					}
				case <-rollbackCh:
					newCh, newGen := s.deliveryRollbackSignal()
					rollbackCh = newCh
					rollbackGen = newGen
					newTargetGen := s.DeliveryRollbackGenForSession(aid, opts.SessionID)
					if newTargetGen == targetRollbackGen {
						continue
					}
					targetRollbackGen = newTargetGen
					recheckInbox = true
					continue
				case <-timer.C:
					return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
				case <-s.BrokerClosedCh():
					return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
				case <-ctx.Done():
					return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, nil, ctx.Err()
				}
			}
			if !eligible(msg) {
				continue
			}
			msgs := []MessageRecord{msg}
			// Drain any additional immediately queued messages without blocking.
			for len(msgs) < limit {
				if len(drainedLive) > 0 {
					next := drainedLive[0]
					drainedLive = drainedLive[1:]
					if eligible(next) {
						msgs = append(msgs, next)
					}
					continue
				}
				select {
				case next, ok := <-sub.Ch:
					if !ok {
						goto doneDrain
					}
					if selfCheck(next) {
						continue
					}
					if len(repoKeys) > 0 && next.Repo != "" && !s.repoMatchesKeys(next.Repo, repoKeys) {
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
			if opts.AfterID != "" {
				// For cursor-based waits, reconcile live arrivals against the
				// ordered durable inbox before claiming so intermediate messages
				// dropped during a full sub.Ch burst can never be skipped.
				if livePushedIDs == nil {
					livePushedIDs = make(map[string]struct{}, len(msgs))
				}
				for _, m := range msgs {
					if len(livePushedIDs) < 256 {
						livePushedIDs[m.ID] = struct{}{}
					}
				}
				recheckInbox = true
				continue
			}
			var batchHandle *DeliveryBatchHandle
			if opts.MarkDelivered && !s.readOnly {
				if s.waitBeforeClaimMsgsFn != nil {
					s.waitBeforeClaimMsgsFn(msgs)
				}
				if s.waitBeforeClaimFn != nil {
					s.waitBeforeClaimFn()
				}
				var claimErr error
				var inFlightWaitCh <-chan struct{}
				var staleSnapshot bool
				filter := s.buildInFlightClaimFilter(opts.Repo, opts.ThreadID, opts.Priority)
				if deferCommit {
					msgs, batchHandle, inFlightWaitCh, staleSnapshot, claimErr = s.reserveBatchForWait(ctx, aid, opts.SessionID, opts.AfterID, rollbackGen, filter, msgs, transport)
				} else {
					msgs, inFlightWaitCh, staleSnapshot, claimErr = s.claimDeliveredWithRetryAfterGenFilteredCtx(ctx, aid, opts.SessionID, opts.AfterID, rollbackGen, filter, msgs, transport)
				}
				if claimErr != nil {
					return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, nil, claimErr
				}
				if staleSnapshot {
					recheckInbox = true
					continue
				}
				if inFlightWaitCh != nil {
					select {
					case <-inFlightWaitCh:
						recheckInbox = true
						continue
					case <-rollbackCh:
						recheckInbox = true
						continue
					case <-timer.C:
						return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
					case <-s.BrokerClosedCh():
						return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}, TimedOut: true}, nil, nil
					case <-ctx.Done():
						return WaitMessagesResult{AgentID: aid, Messages: []MessageRecord{}}, nil, ctx.Err()
					}
				}
				if len(msgs) == 0 {
					// Lost live claim race: recheck durable inbox before blocking
					// again so arrivals dropped when sub.Ch filled (>32) recover.
					recheckInbox = true
					continue
				}
			}
			return WaitMessagesResult{
				AgentID:  aid,
				Messages: msgs,
				Pushed:   true,
			}, batchHandle, nil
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
// delivered to agentID (and any canonical session aliases discovered from
// presence/subscriptions), using an O(1) atomic sequence fast path so idle calls
// do zero TreeDB reads.
func (s *Service) PopPiggybackMessages(ctx context.Context, agentID string, limit int) []MessageRecord {
	return s.PopPiggybackMessagesForSession(ctx, agentID, "", limit)
}

// PopPiggybackMessagesForSession checks for unread messages that have not yet
// been delivered to (agentID, sessionID) or any alias sharing its canonical
// session_id, using an O(1) atomic sequence fast path keyed by
// "session:"+canonSessionLower when canonical so switching aliases mid-session
// neither re-scans nor drops messages.
func (s *Service) PopPiggybackMessagesForSession(ctx context.Context, agentID, sessionID string, limit int) []MessageRecord {
	msgs, _ := s.popPiggybackMessagesForSession(ctx, agentID, sessionID, limit, false)
	return msgs
}

// PopPiggybackMessagesForSessionWithClaim behaves like
// PopPiggybackMessagesForSession except that it reserves returned messages
// strictly in memory and returns a DeliveryBatchHandle so transports (HTTP/stdio)
// can commit markers and advance piggyLastSeq only after the response write
// succeeds, or roll back on write/flush failure.
func (s *Service) PopPiggybackMessagesForSessionWithClaim(ctx context.Context, agentID, sessionID string, limit int) ([]MessageRecord, *DeliveryBatchHandle) {
	return s.popPiggybackMessagesForSession(ctx, agentID, sessionID, limit, true)
}

func (s *Service) popPiggybackMessagesForSession(ctx context.Context, agentID, sessionID string, limit int, deferCommit bool) ([]MessageRecord, *DeliveryBatchHandle) {
	if s == nil {
		return nil, nil
	}
	s.retryPendingClaimRollbacks()
	aid := trimRunes(agentID, 120)
	if aid == "" {
		return nil, nil
	}
	low := strings.ToLower(aid)
	explicitReqSess := ""
	if isCanonicalSessionID(sessionID) {
		explicitReqSess = strings.ToLower(strings.TrimSpace(sessionID))
	}
	// Keep a dedicated idle fast-path watermark for sessionless callers so they
	// return in O(1) after skipping session-pinned messages without advancing the
	// canonical session's watermark (which would hide pinned messages from it).
	fastPiggyKey := "sessionless:" + low
	if explicitReqSess != "" {
		fastPiggyKey = sessionMarkerKey(explicitReqSess)
	}
	curSeq := s.presence.msgSeq.Load()

	s.presence.piggyMu.Lock()
	lastSeq := s.presence.piggyLastSeq[fastPiggyKey]
	s.presence.piggyMu.Unlock()
	if lastSeq == curSeq {
		return nil, nil
	}

	if limit <= 0 {
		limit = 5
	}

	// Query candidate messages across all canonical session aliases via TreeDB's
	// to_lower + broadcast secondary indexes, filtering undelivered unread BEFORE limit.
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, nil
	}
	nowUnix := s.now().Unix()
	canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(aid, sessionID)
	var candidates []MessageRecord
	readComplete := true
	if ids, ok := s.findMessageIDsForIdentityLocked(aliasLowers, canonSessionLower); ok {
		candidates, readComplete = s.loadMessagesByIDsLocked(ids)
	} else {
		s.stats.recordFullScan()
		if err := forEachDoc(s.msgCol, func(_, doc []byte) error {
			var rec MessageRecord
			if DecodeMessageRecord(doc, &rec) != nil {
				readComplete = false
				return nil
			}
			candidates = append(candidates, rec)
			return nil
		}); err != nil {
			readComplete = false
		}
	}
	var pendingDeliveredIDs map[string]struct{}
	if len(s.pendingLiveDelivered) > 0 || len(s.inFlightClaims) > 0 {
		for _, m := range candidates {
			if s.isPendingLiveDeliveredLocked(m.ID, canonSessionLower, aliasLowers, nowUnix) || s.isInFlightClaimedLocked(m.ID, canonSessionLower, aliasLowers) {
				if pendingDeliveredIDs == nil {
					pendingDeliveredIDs = make(map[string]struct{})
				}
				pendingDeliveredIDs[m.ID] = struct{}{}
			}
		}
	}
	s.mu.RUnlock()

	var undelivered []MessageRecord
	skippedSessionPinned := false
	for _, m := range candidates {
		if m.ExpiresAt > 0 && nowUnix > m.ExpiresAt {
			continue
		}
		if targetSess := strings.ToLower(strings.TrimSpace(m.ToSessionID)); targetSess != "" {
			if explicitReqSess == "" || explicitReqSess != targetSess {
				skippedSessionPinned = true
				continue
			}
		}
		if !messageMatchesIdentity(m, canonSessionLower, aliasLowers) || !isUnreadForIdentity(m, canonSessionLower, aliasLowers) {
			continue
		}
		if isDeliveredForIdentity(m, canonSessionLower, aliasLowers) {
			continue
		}
		if _, pending := pendingDeliveredIDs[m.ID]; pending {
			continue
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
	claimComplete := true
	var batchHandle *DeliveryBatchHandle
	advancePiggyWatermark := func() {
		s.presence.piggyMu.Lock()
		if explicitReqSess != "" {
			s.presence.setPiggySeqLocked(sessionMarkerKey(explicitReqSess), curSeq)
		} else {
			s.presence.setPiggySeqLocked(fastPiggyKey, curSeq)
			if canonSessionLower != "" && !skippedSessionPinned {
				s.presence.setPiggySeqLocked(sessionMarkerKey(canonSessionLower), curSeq)
			}
		}
		s.presence.piggyMu.Unlock()
	}
	if len(undelivered) > 0 && !s.readOnly {
		effSess := sessionID
		if effSess == "" && canonSessionLower != "" {
			effSess = canonSessionLower
		}
		if deferCommit {
			var rErr error
			undelivered, batchHandle, _, _, rErr = s.reserveBatchForWait(ctx, aid, effSess, "", 0, inFlightClaimFilter{}, undelivered, "piggyback")
			if rErr != nil {
				claimComplete = false
				undelivered = nil
				batchHandle = nil
			}
		} else {
			ids := make([]string, 0, len(undelivered))
			for _, m := range undelivered {
				ids = append(ids, m.ID)
			}
			claimed, ok := s.markDeliveredForSessionInternal(aid, effSess, ids, "piggyback", true)
			claimComplete = ok
			if len(claimed) < len(undelivered) {
				filtered := undelivered[:0]
				for _, m := range undelivered {
					if _, won := claimed[m.ID]; won {
						filtered = append(filtered, m)
					}
				}
				undelivered = filtered
			}
		}
	}
	// Advance bounded piggyLastSeq to curSeq only when no undelivered messages
	// remain AND the read + delivery claim completed without errors. When
	// deferCommit is true and a handle is returned, defer advancing the
	// watermark until Commit() succeeds so a failed transport write never hides
	// rolled-back messages behind piggyLastSeq.
	if !hasMore && readComplete && claimComplete {
		if batchHandle != nil {
			batchHandle.onCommit = advancePiggyWatermark
		} else {
			advancePiggyWatermark()
		}
	}
	return undelivered, batchHandle
}

// MarkDelivered records that messageIDs were pushed/delivered to agentID
// (without marking them acked).
func (s *Service) MarkDelivered(ctx context.Context, agentID string, messageIDs []string, mode string) {
	s.MarkDeliveredForSession(ctx, agentID, "", messageIDs, mode)
}

// MarkDeliveredForSession records that messageIDs were pushed/delivered to
// agentID (and its canonical session marker when bound), without marking them acked.
func (s *Service) MarkDeliveredForSession(_ context.Context, agentID, sessionID string, messageIDs []string, mode string) {
	_, _ = s.markDeliveredForSessionInternal(agentID, sessionID, messageIDs, mode, false)
}

func (s *Service) claimDeliveredWithRetry(aid, sessionID string, candidates []MessageRecord, transport string) []MessageRecord {
	msgs, _ := s.claimDeliveredWithRetryCtx(context.Background(), aid, sessionID, candidates, transport)
	return msgs
}

type claimedDeliveryTarget struct {
	sessionKey string
	agentKey   string
}

func (s *Service) claimDeliveredWithRetryCtx(ctx context.Context, aid, sessionID string, candidates []MessageRecord, transport string) ([]MessageRecord, error) {
	msgs, _, _, err := s.claimDeliveredWithRetryAfterGenCtx(ctx, aid, sessionID, "", 0, candidates, transport)
	return msgs, err
}

func (s *Service) claimDeliveredWithRetryAfterGenCtx(ctx context.Context, aid, sessionID, afterID string, expectedRollbackGen uint64, candidates []MessageRecord, transport string) ([]MessageRecord, <-chan struct{}, bool, error) {
	return s.claimDeliveredWithRetryAfterGenFilteredCtx(ctx, aid, sessionID, afterID, expectedRollbackGen, inFlightClaimFilter{}, candidates, transport)
}

func (s *Service) claimDeliveredWithRetryAfterGenFilteredCtx(ctx context.Context, aid, sessionID, afterID string, expectedRollbackGen uint64, filter inFlightClaimFilter, candidates []MessageRecord, transport string) ([]MessageRecord, <-chan struct{}, bool, error) {
	if len(candidates) == 0 {
		return nil, nil, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, false, ctx.Err()
	}
	ids := make([]string, 0, len(candidates))
	for _, m := range candidates {
		ids = append(ids, m.ID)
	}
	allClaimed := make(map[string]struct{}, len(ids))
	allClaimedTargets := make(map[string]claimedDeliveryTarget, len(ids))
	registeredTargets := make(map[string]claimedDeliveryTarget, len(ids))
	defer func() {
		if len(registeredTargets) > 0 {
			s.mu.Lock()
			s.unregisterInFlightClaimsLocked(registeredTargets)
			s.mu.Unlock()
		}
	}()
	claimed, claimedTargets, failed, complete, waitCh, stale, cancelErr := s.markDeliveredForSessionDetailedWithTargetsAfterGenFilteredCtx(ctx, aid, sessionID, afterID, expectedRollbackGen, filter, nil, ids, transport, true, true)
	if cancelErr != nil {
		return nil, nil, false, cancelErr
	}
	if stale {
		return nil, nil, true, nil
	}
	for id := range claimed {
		allClaimed[id] = struct{}{}
	}
	for id, target := range claimedTargets {
		allClaimedTargets[id] = target
		registeredTargets[id] = target
	}
	if !complete && waitCh == nil {
		retryIDs := ids
		if len(failed) > 0 {
			retryIDs = make([]string, 0, len(failed))
			for _, id := range ids {
				if _, isFailed := failed[id]; isFailed {
					retryIDs = append(retryIDs, id)
				}
			}
		}
		// Pass registeredTargets as ownClaims so this caller's own pass-1 claim
		// does not block its pass-2 retry while still blocking concurrent waiters.
		claimed2, claimedTargets2, failed2, complete2, waitCh2, stale2, cancelErr2 := s.markDeliveredForSessionDetailedWithTargetsAfterGenFilteredCtx(ctx, aid, sessionID, afterID, expectedRollbackGen, filter, registeredTargets, retryIDs, transport, true, true)
		if cancelErr2 != nil {
			if len(registeredTargets) > 0 {
				toRollback := registeredTargets
				registeredTargets = nil
				s.rollbackDeliveredTargetsWithUnregister(toRollback, true)
			}
			return nil, nil, false, cancelErr2
		}
		if stale2 && len(allClaimedTargets) == 0 {
			return nil, nil, true, nil
		}
		for id := range claimed2 {
			allClaimed[id] = struct{}{}
		}
		for id, target := range claimedTargets2 {
			allClaimedTargets[id] = target
			registeredTargets[id] = target
		}
		if len(failed2) > 0 || complete2 {
			failed = failed2
		}
		complete = complete2
		waitCh = waitCh2
	}
	if waitCh != nil && len(allClaimed) == 0 {
		return nil, waitCh, false, nil
	}
	checkBarrier := func(batch []MessageRecord) (<-chan struct{}, bool) {
		if afterID == "" || len(batch) == 0 {
			return nil, false
		}
		maxID := batch[0].ID
		for _, m := range batch[1:] {
			if m.ID > maxID {
				maxID = m.ID
			}
		}
		wCh, isStale := s.checkCursorReturnBarrierFiltered(aid, sessionID, afterID, expectedRollbackGen, filter, maxID, registeredTargets)
		if wCh != nil || isStale {
			if len(registeredTargets) > 0 {
				toRollback := registeredTargets
				registeredTargets = nil
				s.rollbackDeliveredTargetsWithUnregister(toRollback, true)
			}
			return wCh, isStale
		}
		return nil, false
	}
	if !complete {
		if len(failed) == 0 {
			// Service-level failure (e.g. closed or nil msgCol): preserve all
			// candidates rather than dropping them to timeout.
			return candidates, nil, false, nil
		}
		// Preserve both successfully claimed IDs and any unresolved failed IDs,
		// while skipping confirmed competing-consumer claims.
		out := make([]MessageRecord, 0, len(allClaimed)+len(failed))
		for _, m := range candidates {
			if _, ok := allClaimed[m.ID]; ok {
				out = append(out, m)
				continue
			}
			if _, unresolved := failed[m.ID]; unresolved {
				out = append(out, m)
			}
		}
		if wCh, isStale := checkBarrier(out); wCh != nil || isStale {
			return nil, wCh, isStale, nil
		}
		return out, nil, false, nil
	}
	if len(allClaimed) == 0 {
		return nil, nil, false, nil
	}
	out := make([]MessageRecord, 0, len(allClaimed))
	for _, m := range candidates {
		if _, ok := allClaimed[m.ID]; ok {
			out = append(out, m)
		}
	}
	if wCh, isStale := checkBarrier(out); wCh != nil || isStale {
		return nil, wCh, isStale, nil
	}
	return out, nil, false, nil
}

func (s *Service) checkCursorReturnBarrier(aid, sessionID, afterID string, expectedRollbackGen uint64, maxReturnedID string, ownClaims map[string]claimedDeliveryTarget) (<-chan struct{}, bool) {
	return s.checkCursorReturnBarrierFiltered(aid, sessionID, afterID, expectedRollbackGen, inFlightClaimFilter{}, maxReturnedID, ownClaims)
}

func (s *Service) checkCursorReturnBarrierFiltered(aid, sessionID, afterID string, expectedRollbackGen uint64, filter inFlightClaimFilter, maxReturnedID string, ownClaims map[string]claimedDeliveryTarget) (<-chan struct{}, bool) {
	if afterID == "" || maxReturnedID == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, false
	}
	canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(aid, sessionID)
	if s.hasTargetRollbackSinceLocked(canonSessionLower, aliasLowers, expectedRollbackGen) {
		return nil, true
	}
	if ch := s.earlierInFlightClaimWaitChFilteredLocked(canonSessionLower, aliasLowers, afterID, maxReturnedID, filter, ownClaims, false); ch != nil {
		return ch, false
	}
	return nil, false
}

// DeliveryClaimHandle represents an exclusive in-memory provisional delivery
// reservation held while a streaming transport (such as SSE) writes and flushes
// a message. No durable delivery marker is written until Commit is called.
// Callers must call either Commit (after confirmed write+flush) or Rollback
// (on write/flush error or disconnect). Both methods are idempotent.
type DeliveryClaimHandle struct {
	mu        sync.Mutex
	svc       *Service
	msgID     string
	expiresAt int64
	transport string
	targets   map[string]claimedDeliveryTarget
	done      bool
}

// Commit persists the durable delivery marker for a provisionally claimed
// message using the exact target identity reserved at claim time, and then
// releases its in-memory reservation. If persisting the durable marker fails,
// the delivery state is retained in pendingLiveDelivered before releasing
// inFlightClaims so competing consumers do not double-deliver.
func (h *DeliveryClaimHandle) Commit() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.done || h.svc == nil || len(h.targets) == 0 {
		h.done = true
		h.mu.Unlock()
		return
	}
	h.done = true
	targets := h.targets
	h.targets = nil
	svc := h.svc
	msgID := h.msgID
	expiresAt := h.expiresAt
	transport := h.transport
	h.mu.Unlock()

	defer func() {
		svc.mu.Lock()
		if svc.activeSSEClaims > 0 {
			svc.activeSSEClaims--
		}
		svc.unregisterInFlightClaimsLocked(targets)
		svc.mu.Unlock()
	}()
	target := targets[msgID]
	ok := svc.commitDeliveredTarget(msgID, target, transport)
	if !ok {
		nowUnix := svc.now().Unix()
		marker := MessageRecord{
			ID:        msgID,
			ExpiresAt: expiresAt,
		}
		if target.sessionKey != "" {
			marker.DeliveredBySession = map[string]int64{target.sessionKey: nowUnix}
		} else if target.agentKey != "" {
			marker.DeliveredBy = map[string]int64{target.agentKey: nowUnix}
		}
		svc.mu.Lock()
		svc.recordPendingLiveDeliveredLocked(marker)
		svc.mu.Unlock()
	}
}

// DeliveryBatchHandle represents an exclusive in-memory provisional delivery
// reservation for a batch of messages returned by WaitForMessagesWithClaim.
// Callers must call Commit once the response is confirmed encoded/written, or
// Rollback on failure/cancellation. Both methods are idempotent.
type DeliveryBatchHandle struct {
	mu          sync.Mutex
	svc         *Service
	targets     map[string]claimedDeliveryTarget
	expiresByID map[string]int64
	transport   string
	onCommit    func()
	done        bool
}

// Commit persists durable delivery markers for every message in the batch
// using the exact target identities reserved at claim time, then releases the
// in-memory reservations. Any message whose durable write fails is recorded in
// pendingLiveDelivered before releasing inFlightClaims.
func (h *DeliveryBatchHandle) Commit() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.done || h.svc == nil || len(h.targets) == 0 {
		h.done = true
		h.mu.Unlock()
		return
	}
	h.done = true
	targets := h.targets
	expiresByID := h.expiresByID
	onCommit := h.onCommit
	h.targets = nil
	h.expiresByID = nil
	h.onCommit = nil
	svc := h.svc
	transport := h.transport
	h.mu.Unlock()

	defer func() {
		svc.mu.Lock()
		svc.activeSSEClaims -= len(targets)
		if svc.activeSSEClaims < 0 {
			svc.activeSSEClaims = 0
		}
		svc.unregisterInFlightClaimsLocked(targets)
		svc.mu.Unlock()
	}()
	failed := svc.commitDeliveredTargets(targets, transport)
	if len(failed) > 0 {
		nowUnix := svc.now().Unix()
		svc.mu.Lock()
		for id, target := range failed {
			marker := MessageRecord{
				ID:        id,
				ExpiresAt: expiresByID[id],
			}
			if target.sessionKey != "" {
				marker.DeliveredBySession = map[string]int64{target.sessionKey: nowUnix}
			} else if target.agentKey != "" {
				marker.DeliveredBy = map[string]int64{target.agentKey: nowUnix}
			}
			svc.recordPendingLiveDeliveredLocked(marker)
		}
		svc.mu.Unlock()
	}
	if onCommit != nil {
		onCommit()
	}
}

// Rollback releases all in-memory provisional reservations in the batch with
// zero durable writes, restoring eligibility and waking blocked waiters.
func (h *DeliveryBatchHandle) Rollback() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.done || h.svc == nil || len(h.targets) == 0 {
		h.done = true
		h.mu.Unlock()
		return
	}
	h.done = true
	targets := h.targets
	h.targets = nil
	h.expiresByID = nil
	svc := h.svc
	h.mu.Unlock()

	var rolledBackTargets []claimedDeliveryTarget
	for _, t := range targets {
		if t.sessionKey != "" || t.agentKey != "" {
			rolledBackTargets = append(rolledBackTargets, t)
		}
	}
	svc.mu.Lock()
	svc.activeSSEClaims -= len(targets)
	if svc.activeSSEClaims < 0 {
		svc.activeSSEClaims = 0
	}
	svc.unregisterInFlightClaimsLocked(targets)
	if len(rolledBackTargets) > 0 {
		svc.recordTargetRollbackLocked(rolledBackTargets)
		if svc.presence != nil {
			svc.presence.msgSeq.Add(1)
		}
		if svc.deliveryRollbackCh != nil {
			close(svc.deliveryRollbackCh)
			svc.deliveryRollbackCh = make(chan struct{})
		}
	}
	svc.mu.Unlock()
}

func (s *Service) commitDeliveredTargets(targets map[string]claimedDeliveryTarget, mode string) map[string]claimedDeliveryTarget {
	if s == nil || s.readOnly || len(targets) == 0 {
		return nil
	}
	var failed map[string]claimedDeliveryTarget
	markFail := func(id string, target claimedDeliveryTarget) {
		if failed == nil {
			failed = make(map[string]claimedDeliveryTarget)
		}
		failed[id] = target
	}
	var changedTargets map[string]claimedDeliveryTarget
	changed := false
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed || s.msgCol == nil {
			for id, target := range targets {
				if target.sessionKey != "" || target.agentKey != "" {
					markFail(id, target)
				}
			}
			return
		}
		nowUnix := s.now().Unix()
		for id, target := range targets {
			if id == "" || (target.sessionKey == "" && target.agentKey == "") {
				continue
			}
			raw, err := doccodec.GetJSON(s.msgCol, []byte(id))
			if err != nil {
				markFail(id, target)
				continue
			}
			if len(raw) == 0 {
				continue
			}
			var rec MessageRecord
			if DecodeMessageRecord(raw, &rec) != nil {
				markFail(id, target)
				continue
			}
			recChanged := false
			if target.sessionKey != "" {
				if rec.DeliveredBySession == nil {
					rec.DeliveredBySession = make(map[string]int64, 1)
				}
				if _, already := rec.DeliveredBySession[target.sessionKey]; !already {
					rec.DeliveredBySession[target.sessionKey] = nowUnix
					recChanged = true
				}
			} else {
				if rec.DeliveredBy == nil {
					rec.DeliveredBy = make(map[string]int64, 1)
				}
				if _, already := rec.DeliveredBy[target.agentKey]; !already {
					rec.DeliveredBy[target.agentKey] = nowUnix
					recChanged = true
				}
			}
			if !recChanged {
				continue
			}
			rec.DeliveredCount = countIdentityMarkers(rec.DeliveredBy, rec.DeliveredBySession)
			if rec.DeliveryMode == "" || rec.DeliveryMode == "queued" {
				if mode != "" {
					rec.DeliveryMode = mode
				} else {
					rec.DeliveryMode = "delivered"
				}
			}
			updated, mErr := jsoncodec.Marshal(rec)
			if mErr != nil {
				markFail(id, target)
				continue
			}
			var pErr error
			if s.markDeliveredPutFn != nil {
				pErr = s.markDeliveredPutFn([]byte(id), updated)
			} else {
				pErr = s.putDoc(s.msgCol, []byte(id), updated)
			}
			if pErr != nil {
				markFail(id, target)
				continue
			}
			if changedTargets == nil {
				changedTargets = make(map[string]claimedDeliveryTarget)
			}
			changedTargets[id] = target
			changed = true
		}
	}()
	if changed {
		if fErr := s.flushManagerOnlyUnlocked(); fErr != nil {
			for id, target := range changedTargets {
				markFail(id, target)
			}
		}
	}
	return failed
}

func (s *Service) reserveBatchForWait(ctx context.Context, aid, sessionID, afterID string, expectedRollbackGen uint64, filter inFlightClaimFilter, candidates []MessageRecord, transport string) ([]MessageRecord, *DeliveryBatchHandle, <-chan struct{}, bool, error) {
	if s == nil || s.readOnly || len(candidates) == 0 {
		return candidates, nil, nil, false, nil
	}
	low := strings.ToLower(strings.TrimSpace(aid))
	if low == "" {
		return candidates, nil, nil, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, nil, false, ctx.Err()
	}
	unlock := s.lockWrite()
	defer unlock()
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, nil, false, ctx.Err()
	}
	if s.closed || s.msgCol == nil {
		return nil, nil, nil, false, errors.New("coord: coordination service closed")
	}
	nowUnix := s.now().Unix()
	canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(aid, sessionID)
	if afterID != "" && s.hasTargetRollbackSinceLocked(canonSessionLower, aliasLowers, expectedRollbackGen) {
		return nil, nil, nil, true, nil
	}
	s.prunePendingLiveDeliveredLocked(nowUnix)
	var reserved []MessageRecord
	var reservedTargets map[string]claimedDeliveryTarget
	var reservedMeta map[string]inFlightClaimEntry
	var expiresByID map[string]int64
	var blockedWaitCh <-chan struct{}
	for _, m := range candidates {
		if ctx != nil && ctx.Err() != nil {
			return nil, nil, nil, false, ctx.Err()
		}
		if afterID != "" {
			if waitCh := s.earlierInFlightClaimWaitChFilteredLocked(canonSessionLower, aliasLowers, afterID, m.ID, filter, reservedTargets, false); waitCh != nil {
				blockedWaitCh = waitCh
				continue
			}
		}
		if waitCh := s.inFlightClaimWaitChLocked(m.ID, canonSessionLower, aliasLowers); waitCh != nil {
			blockedWaitCh = waitCh
			continue
		}
		raw, err := doccodec.GetJSON(s.msgCol, []byte(m.ID))
		if err != nil {
			return nil, nil, nil, false, err
		}
		if len(raw) == 0 {
			continue
		}
		var rec MessageRecord
		if DecodeMessageRecord(raw, &rec) != nil {
			return nil, nil, nil, false, errors.New("coord: failed to decode message record")
		}
		if rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			continue
		}
		if isDeliveredForIdentity(rec, canonSessionLower, aliasLowers) || s.isPendingLiveDeliveredLocked(m.ID, canonSessionLower, aliasLowers, nowUnix) || !isUnreadForIdentity(rec, canonSessionLower, aliasLowers) {
			continue
		}
		if s.pendingLiveDeliveryCapacityFullLocked(len(reservedTargets)) {
			return nil, nil, nil, false, fmt.Errorf("coord: pending live-delivery marker cache full (%d); deferring wait delivery claim", maxPendingLiveDelivered)
		}
		target := claimedDeliveryTarget{agentKey: low}
		if canonSessionLower != "" {
			target = claimedDeliveryTarget{sessionKey: canonSessionLower}
		}
		if reservedTargets == nil {
			reservedTargets = make(map[string]claimedDeliveryTarget, len(candidates))
			reservedMeta = make(map[string]inFlightClaimEntry, len(candidates))
			expiresByID = make(map[string]int64, len(candidates))
		}
		reservedTargets[m.ID] = target
		reservedMeta[m.ID] = inFlightClaimEntry{
			repo:        rec.Repo,
			threadLower: strings.ToLower(strings.TrimSpace(rec.ThreadID)),
			priority:    strings.ToLower(strings.TrimSpace(rec.Priority)),
		}
		expiresByID[m.ID] = rec.ExpiresAt
		reserved = append(reserved, m)
	}
	if len(reserved) == 0 {
		return nil, nil, blockedWaitCh, false, nil
	}
	if afterID != "" {
		maxID := reserved[0].ID
		for _, m := range reserved[1:] {
			if m.ID > maxID {
				maxID = m.ID
			}
		}
		if waitCh := s.earlierInFlightClaimWaitChFilteredLocked(canonSessionLower, aliasLowers, afterID, maxID, filter, reservedTargets, false); waitCh != nil {
			return nil, nil, waitCh, false, nil
		}
	}
	s.activeSSEClaims += len(reservedTargets)
	s.registerInFlightClaimsWithMetaLocked(reservedTargets, reservedMeta)
	return reserved, &DeliveryBatchHandle{
		svc:         s,
		targets:     reservedTargets,
		expiresByID: expiresByID,
		transport:   transport,
	}, nil, false, nil
}

func (s *Service) commitDeliveredTarget(msgID string, target claimedDeliveryTarget, mode string) bool {
	if s == nil || s.readOnly || msgID == "" || (target.sessionKey == "" && target.agentKey == "") {
		return true
	}
	failed := s.commitDeliveredTargets(map[string]claimedDeliveryTarget{msgID: target}, mode)
	return len(failed) == 0
}

// Rollback releases an in-memory provisional delivery reservation with zero
// durable writes, restoring eligibility and waking any blocked waiters.
func (h *DeliveryClaimHandle) Rollback() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.done || h.svc == nil || len(h.targets) == 0 {
		h.done = true
		h.mu.Unlock()
		return
	}
	h.done = true
	targets := h.targets
	h.targets = nil
	svc := h.svc
	h.mu.Unlock()

	var rolledBackTargets []claimedDeliveryTarget
	for _, t := range targets {
		if t.sessionKey != "" || t.agentKey != "" {
			rolledBackTargets = append(rolledBackTargets, t)
		}
	}
	svc.mu.Lock()
	if svc.activeSSEClaims > 0 {
		svc.activeSSEClaims--
	}
	svc.unregisterInFlightClaimsLocked(targets)
	if len(rolledBackTargets) > 0 {
		svc.recordTargetRollbackLocked(rolledBackTargets)
		if svc.presence != nil {
			svc.presence.msgSeq.Add(1)
		}
		if svc.deliveryRollbackCh != nil {
			close(svc.deliveryRollbackCh)
			svc.deliveryRollbackCh = make(chan struct{})
		}
	}
	svc.mu.Unlock()
}

// ClaimMessageForSession atomically reserves msgID strictly in memory inside
// inFlightClaims for exclusive delivery by (agentID, sessionID). No durable
// delivery marker is written until Commit is called on the returned handle.
// Returns claimed=false, nil, nil if another consumer already reserved,
// delivered, or acknowledged msgID.
func (s *Service) ClaimMessageForSession(ctx context.Context, agentID, sessionID, msgID, transport string) (bool, *DeliveryClaimHandle, error) {
	claimed, handle, _, err := s.ClaimMessageForSessionAfter(ctx, agentID, sessionID, msgID, "", transport)
	return claimed, handle, err
}

// DeliveryRollbackGenForSession returns the current target-scoped rollback
// generation used to detect whether any competing delivery claim for
// (agentID, sessionID) rolled back between reading a replay snapshot and
// claiming a message from it (or since the previous rollback wakeup check).
func (s *Service) DeliveryRollbackGenForSession(agentID, sessionID string) uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	canonSess, aliasLowers := s.resolveSessionIdentityLocked(agentID, sessionID)
	gen := s.deliveryRollbackEvictedGen
	if canonSess != "" {
		if g := s.deliveryRollbackGenByTarget[claimedDeliveryTarget{sessionKey: canonSess}]; g > gen {
			gen = g
		}
	}
	for low := range aliasLowers {
		if g := s.deliveryRollbackGenByTarget[claimedDeliveryTarget{agentKey: low}]; g > gen {
			gen = g
		}
	}
	return gen
}

// ClaimMessageForSessionAfter reserves msgID strictly in memory like
// ClaimMessageForSession, and prevents cursor advancement past any earlier
// provisional claim (id < msgID, and id > afterID when afterID != "") for the
// same identity by returning waitCh != nil with claimed=false.
func (s *Service) ClaimMessageForSessionAfter(ctx context.Context, agentID, sessionID, msgID, afterID, transport string) (bool, *DeliveryClaimHandle, <-chan struct{}, error) {
	claimed, handle, waitCh, _, err := s.claimMessageForSessionLocked(ctx, agentID, sessionID, msgID, afterID, "", false, 0, false, transport)
	return claimed, handle, waitCh, err
}

// ClaimMessageForSessionAfterGen reserves msgID strictly in memory like
// ClaimMessageForSessionAfter, and additionally returns staleSnapshot=true
// (without reserving) if any competing claim for the same identity rolled back
// since expectedRollbackGen.
func (s *Service) ClaimMessageForSessionAfterGen(ctx context.Context, agentID, sessionID, msgID, afterID string, expectedRollbackGen uint64, transport string) (bool, *DeliveryClaimHandle, <-chan struct{}, bool, error) {
	return s.claimMessageForSessionLocked(ctx, agentID, sessionID, msgID, afterID, "", true, expectedRollbackGen, false, transport)
}

// ClaimMessageForSessionAfterGenReplay reserves msgID strictly in memory like
// ClaimMessageForSessionAfterGen, and when allowAlreadyDelivered is true
// permits replaying unread messages that were previously delivered (for
// explicit client cursor reconnects), while still respecting active
// inFlightClaims and acked/read state.
func (s *Service) ClaimMessageForSessionAfterGenReplay(ctx context.Context, agentID, sessionID, msgID, afterID string, expectedRollbackGen uint64, allowAlreadyDelivered bool, transport string) (bool, *DeliveryClaimHandle, <-chan struct{}, bool, error) {
	return s.claimMessageForSessionLocked(ctx, agentID, sessionID, msgID, afterID, "", true, expectedRollbackGen, allowAlreadyDelivered, transport)
}

// ClaimMessageForSessionAfterGenReplayForRepo is like
// ClaimMessageForSessionAfterGenReplay but scopes earlier in-flight ordering
// barriers to messages eligible for repo (including unscoped messages).
func (s *Service) ClaimMessageForSessionAfterGenReplayForRepo(ctx context.Context, agentID, sessionID, msgID, afterID, repo string, expectedRollbackGen uint64, allowAlreadyDelivered bool, transport string) (bool, *DeliveryClaimHandle, <-chan struct{}, bool, error) {
	return s.claimMessageForSessionLocked(ctx, agentID, sessionID, msgID, afterID, repo, true, expectedRollbackGen, allowAlreadyDelivered, transport)
}

func (s *Service) claimMessageForSessionLocked(ctx context.Context, agentID, sessionID, msgID, afterID, repo string, checkRollbackGen bool, expectedRollbackGen uint64, allowAlreadyDelivered bool, transport string) (bool, *DeliveryClaimHandle, <-chan struct{}, bool, error) {
	if s == nil || s.readOnly || strings.TrimSpace(msgID) == "" {
		return true, nil, nil, false, nil
	}
	low := strings.ToLower(strings.TrimSpace(agentID))
	if low == "" {
		return true, nil, nil, false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return false, nil, nil, false, ctx.Err()
	}
	unlock := s.lockWrite()
	defer unlock()
	if ctx != nil && ctx.Err() != nil {
		return false, nil, nil, false, ctx.Err()
	}
	if s.closed || s.msgCol == nil {
		return false, nil, nil, false, errors.New("coord: coordination service closed")
	}
	nowUnix := s.now().Unix()
	canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(agentID, sessionID)
	if checkRollbackGen && s.hasTargetRollbackSinceLocked(canonSessionLower, aliasLowers, expectedRollbackGen) {
		return false, nil, nil, true, nil
	}
	filter := s.buildInFlightClaimFilter(repo, "", "")
	if waitCh := s.earlierInFlightClaimWaitChFilteredLocked(canonSessionLower, aliasLowers, afterID, msgID, filter, nil, true); waitCh != nil {
		return false, nil, waitCh, false, nil
	}
	if waitCh := s.inFlightClaimWaitChLocked(msgID, canonSessionLower, aliasLowers); waitCh != nil {
		return false, nil, waitCh, false, nil
	}
	raw, err := doccodec.GetJSON(s.msgCol, []byte(msgID))
	if err != nil {
		return false, nil, nil, false, err
	}
	if len(raw) == 0 {
		return false, nil, nil, false, nil
	}
	var rec MessageRecord
	if DecodeMessageRecord(raw, &rec) != nil {
		return false, nil, nil, false, errors.New("coord: failed to decode message record")
	}
	if rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
		return false, nil, nil, false, nil
	}
	if !isUnreadForIdentity(rec, canonSessionLower, aliasLowers) {
		return false, nil, nil, false, nil
	}
	if !allowAlreadyDelivered && (isDeliveredForIdentity(rec, canonSessionLower, aliasLowers) || s.isPendingLiveDeliveredLocked(msgID, canonSessionLower, aliasLowers, nowUnix)) {
		return false, nil, nil, false, nil
	}
	s.prunePendingLiveDeliveredLocked(nowUnix)
	if s.pendingLiveDeliveryCapacityFullLocked(0) {
		return false, nil, nil, false, fmt.Errorf("coord: pending live-delivery marker cache full (%d); deferring SSE delivery claim", maxPendingLiveDelivered)
	}
	target := claimedDeliveryTarget{agentKey: low}
	if canonSessionLower != "" {
		target = claimedDeliveryTarget{sessionKey: canonSessionLower}
	}
	targets := map[string]claimedDeliveryTarget{msgID: target}
	meta := map[string]inFlightClaimEntry{
		msgID: {
			repo:        rec.Repo,
			threadLower: strings.ToLower(strings.TrimSpace(rec.ThreadID)),
			priority:    strings.ToLower(strings.TrimSpace(rec.Priority)),
		},
	}
	s.activeSSEClaims++
	s.registerInFlightClaimsWithMetaLocked(targets, meta)
	return true, &DeliveryClaimHandle{
		svc:       s,
		msgID:     msgID,
		expiresAt: rec.ExpiresAt,
		transport: transport,
		targets:   targets,
	}, nil, false, nil
}

func (s *Service) markDeliveredForSessionInternal(agentID, sessionID string, messageIDs []string, mode string, claimOnly bool) (map[string]struct{}, bool) {
	claimed, _, complete, _ := s.markDeliveredForSessionDetailedCtx(context.Background(), agentID, sessionID, messageIDs, mode, claimOnly)
	return claimed, complete
}

func (s *Service) markDeliveredForSessionDetailed(agentID, sessionID string, messageIDs []string, mode string, claimOnly bool) (map[string]struct{}, map[string]struct{}, bool) {
	claimed, failed, complete, _ := s.markDeliveredForSessionDetailedCtx(context.Background(), agentID, sessionID, messageIDs, mode, claimOnly)
	return claimed, failed, complete
}

func (s *Service) markDeliveredForSessionDetailedCtx(ctx context.Context, agentID, sessionID string, messageIDs []string, mode string, claimOnly bool) (map[string]struct{}, map[string]struct{}, bool, error) {
	claimed, _, failed, complete, _, _, cancelErr := s.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(ctx, agentID, sessionID, "", 0, nil, messageIDs, mode, claimOnly, false)
	return claimed, failed, complete, cancelErr
}

func (s *Service) markDeliveredForSessionDetailedWithTargetsAfterGenCtx(ctx context.Context, agentID, sessionID, afterID string, expectedRollbackGen uint64, ownClaims map[string]claimedDeliveryTarget, messageIDs []string, mode string, claimOnly, deferUnregister bool) (map[string]struct{}, map[string]claimedDeliveryTarget, map[string]struct{}, bool, <-chan struct{}, bool, error) {
	return s.markDeliveredForSessionDetailedWithTargetsAfterGenFilteredCtx(ctx, agentID, sessionID, afterID, expectedRollbackGen, inFlightClaimFilter{}, ownClaims, messageIDs, mode, claimOnly, deferUnregister)
}

func (s *Service) markDeliveredForSessionDetailedWithTargetsAfterGenFilteredCtx(ctx context.Context, agentID, sessionID, afterID string, expectedRollbackGen uint64, filter inFlightClaimFilter, ownClaims map[string]claimedDeliveryTarget, messageIDs []string, mode string, claimOnly, deferUnregister bool) (map[string]struct{}, map[string]claimedDeliveryTarget, map[string]struct{}, bool, <-chan struct{}, bool, error) {
	if s == nil || s.readOnly || len(messageIDs) == 0 {
		return nil, nil, nil, true, nil, false, nil
	}
	low := strings.ToLower(strings.TrimSpace(agentID))
	if low == "" {
		return nil, nil, nil, true, nil, false, nil
	}
	changed := false
	complete := true
	staleSnapshot := false
	var blockedWaitCh <-chan struct{}
	var cancelErr error
	var claimed map[string]struct{}
	var claimedTargets map[string]claimedDeliveryTarget
	var claimedMeta map[string]inFlightClaimEntry
	var failed map[string]struct{}
	type priorClaimDoc struct {
		id     string
		raw    []byte
		target claimedDeliveryTarget
		meta   inFlightClaimEntry
	}
	var priors []priorClaimDoc
	inlineRollbackChanged := false
	recordFail := func(id string) {
		complete = false
		if failed == nil {
			failed = make(map[string]struct{})
		}
		failed[id] = struct{}{}
	}
	if claimOnly {
		claimed = make(map[string]struct{}, len(messageIDs))
		claimedTargets = make(map[string]claimedDeliveryTarget, len(messageIDs))
		claimedMeta = make(map[string]inFlightClaimEntry, len(messageIDs))
	}
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if ctx != nil && ctx.Err() != nil {
			cancelErr = ctx.Err()
			return
		}
		if s.closed || s.msgCol == nil {
			complete = false
			return
		}
		nowUnix := s.now().Unix()
		canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(agentID, sessionID)
		if claimOnly && afterID != "" && s.hasTargetRollbackSinceLocked(canonSessionLower, aliasLowers, expectedRollbackGen) {
			staleSnapshot = true
			return
		}
		rollback := func() {
			var rolledBackTargets []claimedDeliveryTarget
			var failedTargets map[string]claimedDeliveryTarget
			var failedMeta map[string]inFlightClaimEntry
			for i := len(priors) - 1; i >= 0; i-- {
				var rErr error
				if s.rollbackPutFn != nil {
					rErr = s.rollbackPutFn([]byte(priors[i].id), priors[i].raw)
				} else {
					rErr = s.putDoc(s.msgCol, []byte(priors[i].id), priors[i].raw)
				}
				if rErr != nil {
					if failedTargets == nil {
						failedTargets = make(map[string]claimedDeliveryTarget)
						failedMeta = make(map[string]inFlightClaimEntry)
					}
					failedTargets[priors[i].id] = priors[i].target
					failedMeta[priors[i].id] = priors[i].meta
					continue
				}
				inlineRollbackChanged = true
				rolledBackTargets = append(rolledBackTargets, priors[i].target)
			}
			if len(failedTargets) > 0 {
				s.registerInFlightClaimsWithMetaLocked(failedTargets, failedMeta)
				s.recordPendingClaimRollbacksLocked(failedTargets)
			}
			if len(rolledBackTargets) > 0 {
				s.recordTargetRollbackLocked(rolledBackTargets)
				if s.presence != nil {
					s.presence.msgSeq.Add(1)
				}
				if s.deliveryRollbackCh != nil {
					close(s.deliveryRollbackCh)
					s.deliveryRollbackCh = make(chan struct{})
				}
			}
			priors = nil
			claimed = nil
			claimedTargets = nil
			failed = nil
			changed = false
		}
		for _, id := range messageIDs {
			if ctx != nil && ctx.Err() != nil {
				rollback()
				cancelErr = ctx.Err()
				return
			}
			if claimOnly && afterID != "" {
				if waitCh := s.earlierInFlightClaimWaitChFilteredLocked(canonSessionLower, aliasLowers, afterID, id, filter, ownClaims, false); waitCh != nil {
					blockedWaitCh = waitCh
					continue
				}
			}
			raw, err := doccodec.GetJSON(s.msgCol, []byte(id))
			if err != nil {
				recordFail(id)
				continue
			}
			if len(raw) == 0 {
				continue
			}
			var rec MessageRecord
			if DecodeMessageRecord(raw, &rec) != nil {
				recordFail(id)
				continue
			}
			if claimOnly {
				// Atomic delivery claim: skip any message already delivered,
				// pending live-delivery marker repair, or acked by another
				// concurrent consumer of this identity.
				if isDeliveredForIdentity(rec, canonSessionLower, aliasLowers) || s.isPendingLiveDeliveredLocked(id, canonSessionLower, aliasLowers, nowUnix) || s.isInFlightClaimedLocked(id, canonSessionLower, aliasLowers) || !isUnreadForIdentity(rec, canonSessionLower, aliasLowers) {
					continue
				}
			}
			recChanged := false
			if canonSessionLower != "" {
				if rec.DeliveredBySession == nil {
					rec.DeliveredBySession = make(map[string]int64, 1)
				}
				if _, already := rec.DeliveredBySession[canonSessionLower]; !already {
					rec.DeliveredBySession[canonSessionLower] = nowUnix
					recChanged = true
				}
			} else {
				if rec.DeliveredBy == nil {
					rec.DeliveredBy = make(map[string]int64, 1)
				}
				if _, already := rec.DeliveredBy[low]; !already {
					rec.DeliveredBy[low] = nowUnix
					recChanged = true
				}
			}
			if recChanged {
				rec.DeliveredCount = countIdentityMarkers(rec.DeliveredBy, rec.DeliveredBySession)
				if rec.DeliveryMode == "" || rec.DeliveryMode == "queued" {
					if mode != "" {
						rec.DeliveryMode = mode
					} else {
						rec.DeliveryMode = "delivered"
					}
				}
				updated, mErr := jsoncodec.Marshal(rec)
				if mErr != nil {
					recordFail(id)
					continue
				}
				var pErr error
				if s.markDeliveredPutFn != nil {
					pErr = s.markDeliveredPutFn([]byte(id), updated)
				} else {
					pErr = s.putDoc(s.msgCol, []byte(id), updated)
				}
				if pErr != nil {
					recordFail(id)
					continue
				}
				target := claimedDeliveryTarget{agentKey: low}
				if canonSessionLower != "" {
					target = claimedDeliveryTarget{sessionKey: canonSessionLower}
				}
				meta := inFlightClaimEntry{
					repo:        rec.Repo,
					threadLower: strings.ToLower(strings.TrimSpace(rec.ThreadID)),
					priority:    strings.ToLower(strings.TrimSpace(rec.Priority)),
				}
				if claimOnly && ctx != nil {
					cp := make([]byte, len(raw))
					copy(cp, raw)
					priors = append(priors, priorClaimDoc{id: id, raw: cp, target: target, meta: meta})
				}
				changed = true
				if claimOnly {
					claimed[id] = struct{}{}
					claimedTargets[id] = target
					claimedMeta[id] = meta
				}
			}
		}
		if claimOnly && ctx != nil && ctx.Err() != nil && len(priors) > 0 {
			rollback()
			cancelErr = ctx.Err()
		} else if claimOnly && changed && len(claimedTargets) > 0 {
			s.registerInFlightClaimsWithMetaLocked(claimedTargets, claimedMeta)
		}
	}()
	if inlineRollbackChanged {
		_ = s.flushManagerOnlyUnlocked()
	}
	if changed {
		// Flush without forcing a full heavy checkpoint on every passive delivery
		// and without holding s.mu so readers are never stalled.
		_ = s.flushManagerOnlyUnlocked()
		if claimOnly && ctx != nil && ctx.Err() != nil && len(claimedTargets) > 0 {
			s.rollbackDeliveredTargetsWithUnregister(claimedTargets, true)
			claimed = nil
			claimedTargets = nil
			failed = nil
			cancelErr = ctx.Err()
		} else if !deferUnregister && claimOnly && len(claimedTargets) > 0 {
			s.mu.Lock()
			s.unregisterInFlightClaimsLocked(claimedTargets)
			s.mu.Unlock()
		}
	}
	return claimed, claimedTargets, failed, complete, blockedWaitCh, staleSnapshot, cancelErr
}

type inFlightClaimEntry struct {
	count       int
	repo        string
	threadLower string
	priority    string
}

type inFlightClaimFilter struct {
	repoKeys []string
	thread   string
	priority string
}

func (s *Service) buildInFlightClaimFilter(repo, thread, priority string) inFlightClaimFilter {
	return inFlightClaimFilter{
		repoKeys: s.repoMatchKeys(repo),
		thread:   strings.ToLower(strings.TrimSpace(thread)),
		priority: strings.ToLower(strings.TrimSpace(priority)),
	}
}

func (s *Service) inFlightClaimMatchesFilterLocked(entry inFlightClaimEntry, f inFlightClaimFilter) bool {
	if len(f.repoKeys) > 0 && strings.TrimSpace(entry.repo) != "" && !s.repoMatchesKeys(entry.repo, f.repoKeys) {
		return false
	}
	if f.thread != "" && entry.threadLower != f.thread {
		return false
	}
	if f.priority != "" && entry.priority != f.priority {
		return false
	}
	return true
}

func (s *Service) registerInFlightClaimsLocked(targets map[string]claimedDeliveryTarget) {
	s.registerInFlightClaimsWithMetaLocked(targets, nil)
}

func (s *Service) registerInFlightClaimsWithMetaLocked(targets map[string]claimedDeliveryTarget, meta map[string]inFlightClaimEntry) {
	if len(targets) == 0 {
		return
	}
	if s.inFlightClaims == nil {
		s.inFlightClaims = make(map[claimedDeliveryTarget]map[string]inFlightClaimEntry)
	}
	for id, target := range targets {
		if target.sessionKey == "" && target.agentKey == "" {
			continue
		}
		m := s.inFlightClaims[target]
		if m == nil {
			m = make(map[string]inFlightClaimEntry, 1)
			s.inFlightClaims[target] = m
		}
		entry := m[id]
		if entry.count == 0 && meta != nil {
			if pm, ok := meta[id]; ok {
				entry.repo = pm.repo
				entry.threadLower = pm.threadLower
				entry.priority = pm.priority
			}
		}
		entry.count++
		m[id] = entry
	}
}

func (s *Service) unregisterInFlightClaimsLocked(targets map[string]claimedDeliveryTarget) {
	if len(targets) == 0 || len(s.inFlightClaims) == 0 {
		return
	}
	for id, target := range targets {
		m := s.inFlightClaims[target]
		if m == nil {
			continue
		}
		entry := m[id]
		if entry.count-1 <= 0 {
			delete(m, id)
		} else {
			entry.count--
			m[id] = entry
		}
		if len(m) == 0 {
			delete(s.inFlightClaims, target)
		}
		if ch := s.inFlightWaitCh[target]; ch != nil {
			close(ch)
			delete(s.inFlightWaitCh, target)
		}
	}
	if len(s.inFlightClaims) == 0 {
		s.inFlightClaims = nil
	}
	if len(s.inFlightWaitCh) == 0 {
		s.inFlightWaitCh = nil
	}
}

func (s *Service) isInFlightClaimedLocked(id, canonSessionLower string, aliasLowers map[string]struct{}) bool {
	if len(s.inFlightClaims) == 0 {
		return false
	}
	if canonSessionLower != "" {
		if s.inFlightClaims[claimedDeliveryTarget{sessionKey: canonSessionLower}][id].count > 0 {
			return true
		}
	}
	for low := range aliasLowers {
		if s.inFlightClaims[claimedDeliveryTarget{agentKey: low}][id].count > 0 {
			return true
		}
	}
	return false
}

func (s *Service) inFlightClaimWaitChLocked(id, canonSessionLower string, aliasLowers map[string]struct{}) <-chan struct{} {
	if len(s.inFlightClaims) == 0 {
		return nil
	}
	ensureWaitCh := func(target claimedDeliveryTarget) <-chan struct{} {
		if s.inFlightClaims[target][id].count <= 0 {
			return nil
		}
		if s.inFlightWaitCh == nil {
			s.inFlightWaitCh = make(map[claimedDeliveryTarget]chan struct{})
		}
		ch := s.inFlightWaitCh[target]
		if ch == nil {
			ch = make(chan struct{})
			s.inFlightWaitCh[target] = ch
		}
		return ch
	}
	if canonSessionLower != "" {
		if ch := ensureWaitCh(claimedDeliveryTarget{sessionKey: canonSessionLower}); ch != nil {
			return ch
		}
	}
	for low := range aliasLowers {
		if ch := ensureWaitCh(claimedDeliveryTarget{agentKey: low}); ch != nil {
			return ch
		}
	}
	return nil
}

func (s *Service) earlierInFlightClaimWaitChLocked(canonSessionLower string, aliasLowers map[string]struct{}, afterID, candidateID string, ownClaims map[string]claimedDeliveryTarget) <-chan struct{} {
	return s.earlierInFlightClaimWaitChFilteredLocked(canonSessionLower, aliasLowers, afterID, candidateID, inFlightClaimFilter{}, ownClaims, false)
}

func (s *Service) earlierInFlightClaimWaitChFilteredLocked(canonSessionLower string, aliasLowers map[string]struct{}, afterID, candidateID string, filter inFlightClaimFilter, ownClaims map[string]claimedDeliveryTarget, checkEmptyAfter bool) <-chan struct{} {
	if (!checkEmptyAfter && afterID == "") || len(s.inFlightClaims) == 0 {
		return nil
	}
	checkTarget := func(target claimedDeliveryTarget) <-chan struct{} {
		for id, entry := range s.inFlightClaims[target] {
			if entry.count <= 0 {
				continue
			}
			if afterID != "" && id <= afterID {
				continue
			}
			if id >= candidateID {
				continue
			}
			if !s.inFlightClaimMatchesFilterLocked(entry, filter) {
				continue
			}
			if entry.count == 1 {
				if ownTarget, isOwn := ownClaims[id]; isOwn && ownTarget == target {
					continue
				}
			}
			if s.inFlightWaitCh == nil {
				s.inFlightWaitCh = make(map[claimedDeliveryTarget]chan struct{})
			}
			ch := s.inFlightWaitCh[target]
			if ch == nil {
				ch = make(chan struct{})
				s.inFlightWaitCh[target] = ch
			}
			return ch
		}
		return nil
	}
	if canonSessionLower != "" {
		if ch := checkTarget(claimedDeliveryTarget{sessionKey: canonSessionLower}); ch != nil {
			return ch
		}
	}
	for low := range aliasLowers {
		if ch := checkTarget(claimedDeliveryTarget{agentKey: low}); ch != nil {
			return ch
		}
	}
	return nil
}

func (s *Service) recordPendingClaimRollbacksLocked(failed map[string]claimedDeliveryTarget) {
	if len(failed) == 0 {
		return
	}
	if s.pendingClaimRollbacks == nil {
		s.pendingClaimRollbacks = make(map[claimedDeliveryTarget]map[string]struct{})
	}
	for id, target := range failed {
		if id == "" || (target.sessionKey == "" && target.agentKey == "") {
			continue
		}
		m := s.pendingClaimRollbacks[target]
		if m == nil {
			m = make(map[string]struct{}, 1)
			s.pendingClaimRollbacks[target] = m
		}
		m[id] = struct{}{}
	}
}

func (s *Service) clearPendingClaimRollbacksLocked(succeeded map[string]claimedDeliveryTarget) {
	if len(succeeded) == 0 || len(s.pendingClaimRollbacks) == 0 {
		return
	}
	for id, target := range succeeded {
		m := s.pendingClaimRollbacks[target]
		if m == nil {
			continue
		}
		delete(m, id)
		if len(m) == 0 {
			delete(s.pendingClaimRollbacks, target)
		}
	}
	if len(s.pendingClaimRollbacks) == 0 {
		s.pendingClaimRollbacks = nil
	}
}

func (s *Service) retryPendingClaimRollbacks() {
	if s == nil || s.readOnly {
		return
	}
	// Fast O(1) bailout on the healthy path without touching writeFence.
	s.mu.RLock()
	empty := s.closed || len(s.pendingClaimRollbacks) == 0
	s.mu.RUnlock()
	if empty {
		return
	}
	changed := false
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed || len(s.pendingClaimRollbacks) == 0 {
			return
		}
		// Atomically claim ownership of all pending rollback entries under
		// the write lock so two concurrent callers can never retry the same
		// rollback and undo a newer consumer's claim. Process each recipient
		// target separately so duplicate message IDs (e.g. broadcasts) never
		// overwrite one another.
		pending := s.pendingClaimRollbacks
		s.pendingClaimRollbacks = nil
		for target, ids := range pending {
			if len(ids) == 0 {
				continue
			}
			batch := make(map[string]claimedDeliveryTarget, len(ids))
			for id := range ids {
				batch[id] = target
			}
			if s.rollbackDeliveredTargetsLocked(batch, true) {
				changed = true
			}
		}
	}()
	if changed {
		_ = s.flushManagerOnlyUnlocked()
	}
}

func (s *Service) rollbackDeliveredTargets(targets map[string]claimedDeliveryTarget) {
	s.rollbackDeliveredTargetsWithUnregister(targets, false)
}

func (s *Service) rollbackDeliveredTargetsWithUnregister(targets map[string]claimedDeliveryTarget, unregister bool) {
	if s == nil || s.readOnly || len(targets) == 0 {
		return
	}
	changed := false
	func() {
		unlock := s.lockWrite()
		defer unlock()
		changed = s.rollbackDeliveredTargetsLocked(targets, unregister)
	}()
	if changed {
		_ = s.flushManagerOnlyUnlocked()
	}
}

func (s *Service) rollbackDeliveredTargetsLocked(targets map[string]claimedDeliveryTarget, unregister bool) bool {
	changed := false
	var rolledBackTargets []claimedDeliveryTarget
	succeeded := make(map[string]claimedDeliveryTarget, len(targets))
	var failed map[string]claimedDeliveryTarget
	recordFail := func(id string, target claimedDeliveryTarget) {
		if failed == nil {
			failed = make(map[string]claimedDeliveryTarget)
		}
		failed[id] = target
	}
	if s.closed || s.msgCol == nil {
		for id, target := range targets {
			if target.sessionKey != "" || target.agentKey != "" {
				recordFail(id, target)
			}
		}
		s.recordPendingClaimRollbacksLocked(failed)
		return false
	}
	for id, target := range targets {
		if target.sessionKey == "" && target.agentKey == "" {
			continue
		}
		raw, err := doccodec.GetJSON(s.msgCol, []byte(id))
		if err != nil {
			recordFail(id, target)
			continue
		}
		if len(raw) == 0 {
			succeeded[id] = target
			continue
		}
		var rec MessageRecord
		if DecodeMessageRecord(raw, &rec) != nil {
			recordFail(id, target)
			continue
		}
		recChanged := false
		if target.sessionKey != "" {
			if _, exists := rec.DeliveredBySession[target.sessionKey]; exists {
				delete(rec.DeliveredBySession, target.sessionKey)
				recChanged = true
			}
		} else if _, exists := rec.DeliveredBy[target.agentKey]; exists {
			delete(rec.DeliveredBy, target.agentKey)
			recChanged = true
		}
		if !recChanged {
			succeeded[id] = target
			continue
		}
		rec.DeliveredCount = countIdentityMarkers(rec.DeliveredBy, rec.DeliveredBySession)
		updated, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			recordFail(id, target)
			continue
		}
		var pErr error
		if s.rollbackPutFn != nil {
			pErr = s.rollbackPutFn([]byte(id), updated)
		} else {
			pErr = s.putDoc(s.msgCol, []byte(id), updated)
		}
		if pErr != nil {
			recordFail(id, target)
			continue
		}
		changed = true
		rolledBackTargets = append(rolledBackTargets, target)
		succeeded[id] = target
	}
	if len(succeeded) > 0 {
		s.clearPendingClaimRollbacksLocked(succeeded)
		if unregister {
			s.unregisterInFlightClaimsLocked(succeeded)
		}
	}
	if len(failed) > 0 {
		s.recordPendingClaimRollbacksLocked(failed)
	}
	if changed {
		s.recordTargetRollbackLocked(rolledBackTargets)
		if s.presence != nil {
			s.presence.msgSeq.Add(1)
		}
		if s.deliveryRollbackCh != nil {
			close(s.deliveryRollbackCh)
			s.deliveryRollbackCh = make(chan struct{})
		}
	}
	return changed
}

const maxDeliveryRollbackGenTargets = 4096

func (s *Service) recordTargetRollbackLocked(targets []claimedDeliveryTarget) {
	s.deliveryRollbackGen++
	if len(targets) == 0 {
		return
	}
	if s.deliveryRollbackGenByTarget == nil {
		s.deliveryRollbackGenByTarget = make(map[claimedDeliveryTarget]uint64, len(targets))
	}
	for _, t := range targets {
		if _, exists := s.deliveryRollbackGenByTarget[t]; !exists && len(s.deliveryRollbackGenByTarget) >= maxDeliveryRollbackGenTargets {
			var maxGen uint64
			for _, g := range s.deliveryRollbackGenByTarget {
				if g > maxGen {
					maxGen = g
				}
			}
			if maxGen > s.deliveryRollbackEvictedGen {
				s.deliveryRollbackEvictedGen = maxGen
			}
			clear(s.deliveryRollbackGenByTarget)
		}
		s.deliveryRollbackGenByTarget[t] = s.deliveryRollbackGen
	}
}

func (s *Service) hasTargetRollbackSinceLocked(canonSessionLower string, aliasLowers map[string]struct{}, expectedGen uint64) bool {
	if s.deliveryRollbackGen == expectedGen {
		return false
	}
	if s.deliveryRollbackEvictedGen > expectedGen {
		return true
	}
	if len(s.deliveryRollbackGenByTarget) == 0 {
		return false
	}
	if canonSessionLower != "" {
		if s.deliveryRollbackGenByTarget[claimedDeliveryTarget{sessionKey: canonSessionLower}] > expectedGen {
			return true
		}
	}
	for low := range aliasLowers {
		if s.deliveryRollbackGenByTarget[claimedDeliveryTarget{agentKey: low}] > expectedGen {
			return true
		}
	}
	return false
}

// DeliveryRollbackSignal returns a channel closed whenever any provisional
// delivery claim rolls back. Callers should sample it before reading an inbox
// snapshot and refresh it after each wakeup.
func (s *Service) DeliveryRollbackSignal() <-chan struct{} {
	ch, _ := s.deliveryRollbackSignal()
	return ch
}

func (s *Service) deliveryRollbackSignal() (<-chan struct{}, uint64) {
	if s == nil {
		return nil, 0
	}
	s.mu.RLock()
	ch := s.deliveryRollbackCh
	gen := s.deliveryRollbackGen
	s.mu.RUnlock()
	if ch != nil {
		return ch, gen
	}
	s.mu.Lock()
	if s.deliveryRollbackCh == nil {
		s.deliveryRollbackCh = make(chan struct{})
	}
	ch = s.deliveryRollbackCh
	gen = s.deliveryRollbackGen
	s.mu.Unlock()
	return ch, gen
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
	repoKeys := s.repoMatchKeys(opts.Repo)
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
	if !s.readOnly && !opts.PresenceOnly {
		lastPrune := s.presence.lastAutoPrune.Load()
		if nowUnix-lastPrune >= autoPruneIntervalSec && s.presence.lastAutoPrune.CompareAndSwap(lastPrune, nowUnix) {
			_, _ = s.PruneStalePresence(ctx, presenceExpirySec, true)
		}
	}

	liveSnaps := s.broker.Snapshot()
	openLeases := s.ListLeases(ctx, LeaseFilter{
		Repo:   opts.Repo,
		Status: "open",
		Limit:  200,
	})

	// Live subscriptions and leases can outlast a heartbeat. Fetch only the
	// missing identities by primary key to preserve task and session metadata.
	liveIDs := map[string]bool{}
	if opts.PresenceOnly {
		for _, snap := range liveSnaps {
			liveIDs[strings.ToLower(snap.AgentID)] = true
		}
		for _, lease := range openLeases {
			if lease.State == "active" {
				liveIDs[strings.ToLower(lease.HolderAgentID)] = true
			}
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
			if len(repoKeys) > 0 {
				if ids, err := findByRepoLowerKeys(s.presenceCol, repoKeys); err == nil {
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
		if len(liveIDs) > 0 {
			for _, rec := range presRecords {
				delete(liveIDs, strings.ToLower(rec.AgentID))
			}
			ids := make([][]byte, 0, len(liveIDs))
			for id := range liveIDs {
				ids = append(ids, []byte(id))
			}
			for _, rec := range s.loadPresenceByIDsLocked(ids) {
				if len(repoKeys) == 0 || s.repoMatchesKeys(rec.Repo, repoKeys) {
					presRecords = append(presRecords, rec)
				}
			}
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
		a.Repo = s.canonicalizeRepo(rec.Repo)
		a.Branch = rec.Branch
		a.TaskRef = rec.TaskRef
		a.Status = rec.Status
		a.Summary = rec.Summary
		a.Lane = rec.Lane
		a.CurrentWork, a.WorkUpdatedAt = rec.CurrentWork, rec.WorkUpdatedAt
		a.WorkSummary = rec.WorkSummary
		if len(rec.NextSteps) > 0 {
			a.NextSteps = append([]string(nil), rec.NextSteps...)
		}
		a.LastTool = rec.LastTool
		a.CallCount = rec.CallCount
		a.TurnCount = int(rec.TurnCount)
		normInput, normUncached, normTotal, normPct := normalizePresenceTokens(rec.TokenInputTotal, rec.TokenCacheRead, rec.TokenOutputTotal, rec.TokenTotal)
		a.TokenInputTotal = normInput
		a.TokenUncachedInput = normUncached
		a.TokenCacheRead = max(int64(0), rec.TokenCacheRead)
		a.TokenCacheWrite = max(int64(0), rec.TokenCacheWrite)
		a.TokenOutputTotal = max(int64(0), rec.TokenOutputTotal)
		a.TokenTotal = normTotal
		a.TokenCacheHitPct = normPct
		a.LLMCalls = rec.LLMCalls
		a.LLMCacheHits = rec.LLMCacheHits
		a.LLMCacheHitPct = rec.LLMCacheHitPct
		a.ParentSessionID = rec.ParentSessionID
		a.ParentAgentID = rec.ParentAgentID
		a.SubagentRole = rec.SubagentRole
		a.SubagentChildren = mergeSubagentLinks(a.SubagentChildren, rec.SubagentChildren)
		a.DisplayName = rec.DisplayName
		a.LatestPromptPreview = rec.LatestPromptPreview
		a.ActiveRepo = s.canonicalizeRepo(rec.ActiveRepo)
		a.ResumeCommand = rec.ResumeCommand
		a.LastSeenAt = rec.LastSeenAt
		a.LastSeenISO = rec.LastSeenISO
		a.FirstSeenAt = cmp.Or(rec.SessionSinceAt, rec.FirstSeenAt)
	}

	// 1b. Overlay freshest entries from bounded ephemeral passive-throttle buffer.
	s.presence.cacheMu.Lock()
	s.presence.pruneExpiredCacheLocked(nowUnix)
	for _, entry := range s.presence.cache {
		rec := entry.rec
		if opts.SinceUnix > 0 && rec.LastSeenAt < opts.SinceUnix {
			continue
		}
		if len(repoKeys) > 0 && !s.repoMatchesKeys(rec.Repo, repoKeys) {
			continue
		}
		a := ensure(rec.AgentID)
		if a == nil {
			continue
		}
		if a.FirstSeenAt == 0 {
			a.FirstSeenAt = cmp.Or(rec.SessionSinceAt, rec.FirstSeenAt)
		}
		if rec.LastSeenAt >= a.LastSeenAt {
			a.FirstSeenAt = cmp.Or(rec.SessionSinceAt, rec.FirstSeenAt)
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
			if recRepo := s.canonicalizeRepo(rec.Repo); recRepo != "" {
				a.Repo = recRepo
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
			if rec.Lane != "" {
				a.Lane = rec.Lane
			}
			if rec.CurrentWork != "" {
				a.CurrentWork, a.WorkUpdatedAt = rec.CurrentWork, rec.WorkUpdatedAt
			} else if rec.Status == "done" || rec.Status == "idle" || rec.Status == "offline" {
				a.CurrentWork, a.WorkUpdatedAt = "", 0
			}
			if rec.WorkSummary != "" {
				a.WorkSummary = rec.WorkSummary
			}
			if len(rec.NextSteps) > 0 {
				a.NextSteps = append([]string(nil), rec.NextSteps...)
			} else {
				a.NextSteps = nil
			}
			if rec.LastTool != "" {
				a.LastTool = rec.LastTool
			}
			if rec.TokenTotal > 0 || rec.TokenInputTotal > 0 || rec.TokenCacheRead > 0 || rec.TokenCacheWrite > 0 || rec.TokenOutputTotal > 0 {
				normInput, normUncached, normTotal, normPct := normalizePresenceTokens(rec.TokenInputTotal, rec.TokenCacheRead, rec.TokenOutputTotal, rec.TokenTotal)
				a.TokenInputTotal = normInput
				a.TokenUncachedInput = normUncached
				a.TokenCacheRead = max(int64(0), rec.TokenCacheRead)
				a.TokenCacheWrite = max(int64(0), rec.TokenCacheWrite)
				a.TokenOutputTotal = max(int64(0), rec.TokenOutputTotal)
				a.TokenTotal = normTotal
				a.TokenCacheHitPct = normPct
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
			if rec.DisplayName != "" {
				a.DisplayName = rec.DisplayName
			}
			if rec.LatestPromptPreview != "" {
				a.LatestPromptPreview = rec.LatestPromptPreview
			}
			if ar := s.canonicalizeRepo(rec.ActiveRepo); ar != "" {
				a.ActiveRepo = ar
			}
			if rec.ResumeCommand != "" {
				a.ResumeCommand = rec.ResumeCommand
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
	for _, snap := range liveSnaps {
		if len(repoKeys) > 0 && snap.Repo != "" && !s.repoMatchesKeys(snap.Repo, repoKeys) {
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
		for _, tr := range snap.Transports {
			if transportSuppressesPiggyback(tr) {
				a.WatchConnected = true
				break
			}
		}
		if a.SessionID == "" && snap.SessionID != "" {
			a.SessionID = snap.SessionID
		}
		if a.Host == "" && snap.Host != "" {
			a.Host = snap.Host
		}
		if a.Repo == "" && snap.Repo != "" {
			a.Repo = s.canonicalizeRepo(snap.Repo)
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
		extRepo := s.canonicalizeRepo(ext.Repo)
		if len(repoKeys) > 0 && !s.repoMatchesKeys(extRepo, repoKeys) {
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
			if extRepo != "" {
				a.Repo = extRepo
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
			a.Repo = s.canonicalizeRepo(l.Repo)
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

	if opts.AllowRepo != nil {
		for id, a := range byAgent {
			if !opts.AllowRepo(a.Repo) {
				delete(byAgent, id)
			}
		}
	}

	// 5. Coalesce duplicate identities sharing a canonical session_id BEFORE
	//    computing unread counts so unified session mailboxes do not N× double-count.
	coalesced := coalesceAgentsBySession(byAgent)

	// 6. Compute unread / urgent mail counts per coalesced agent using its unified
	//    (AgentID, SessionID, AliasIDs) identity.
	var recentMsgs []MessageRecord
	if !opts.PresenceOnly {
		recentMsgs = s.ListMessages(ctx, MessageListOptions{Repo: opts.Repo, Limit: 200})
	}
	if len(recentMsgs) > 0 && len(coalesced) > 0 {
		type coalescedIdentity struct {
			canonSessionLower string
			aliasLowers       map[string]struct{}
		}
		// Build O(N) session -> aliases snapshots ONCE outside the per-agent loop
		// so large fleets do not trigger O(N^2) broker/cache scans.
		brokerBySess, brokerAgentSess := s.broker.identitySnapshot()
		var cacheBySess map[string][]string
		var cacheAgentSess map[string]string
		if s.presence != nil {
			s.presence.cacheMu.Lock()
			if len(s.presence.cache) > 0 {
				cacheBySess = make(map[string][]string, len(s.presence.cache))
				cacheAgentSess = make(map[string]string, len(s.presence.cache))
				for low, entry := range s.presence.cache {
					if isCanonicalSessionID(entry.rec.SessionID) {
						sessLow := strings.ToLower(strings.TrimSpace(entry.rec.SessionID))
						cacheBySess[sessLow] = append(cacheBySess[sessLow], low)
						cacheAgentSess[low] = sessLow
					}
				}
			}
			s.presence.cacheMu.Unlock()
		}

		identities := make([]coalescedIdentity, len(coalesced))
		dbSessAliases := make(map[string][]string)
		s.mu.RLock()
		canUseSessIdx := !s.closed && s.presenceCol != nil && (!s.readOnly || collectionHasIndex(s.presenceCol, "session_lower"))
		for i, a := range coalesced {
			agentLow := strings.ToLower(strings.TrimSpace(a.AgentID))
			aliasLowers := make(map[string]struct{}, 2+len(a.AliasIDs))
			if agentLow != "" {
				aliasLowers[agentLow] = struct{}{}
			}
			for _, al := range a.AliasIDs {
				if low := strings.ToLower(strings.TrimSpace(al)); low != "" {
					aliasLowers[low] = struct{}{}
				}
			}
			canonSess := ""
			if isCanonicalSessionID(a.SessionID) {
				canonSess = strings.ToLower(strings.TrimSpace(a.SessionID))
			} else if agentLow != "" {
				if cs := cacheAgentSess[agentLow]; cs != "" {
					canonSess = cs
				} else if cs := brokerAgentSess[agentLow]; cs != "" {
					canonSess = cs
				} else if !s.closed && s.presenceCol != nil {
					if raw, err := doccodec.GetJSON(s.presenceCol, []byte(agentLow)); err == nil && len(raw) > 0 {
						var rec AgentPresenceRecord
						if DecodeAgentPresenceRecord(raw, &rec) == nil && isCanonicalSessionID(rec.SessionID) {
							canonSess = strings.ToLower(strings.TrimSpace(rec.SessionID))
						}
					}
				}
			}
			if canonSess != "" {
				for _, low := range cacheBySess[canonSess] {
					aliasLowers[low] = struct{}{}
				}
				for _, low := range brokerBySess[canonSess] {
					aliasLowers[low] = struct{}{}
				}
				if canUseSessIdx {
					cached, seen := dbSessAliases[canonSess]
					if !seen {
						if ids, err := s.presenceCol.FindByIndexValue("session_lower", canonSess); err == nil {
							s.stats.recordIndexed(ColAgentPresence, "session_lower")
							for _, id := range ids {
								if low := strings.ToLower(strings.TrimSpace(string(id))); low != "" {
									cached = append(cached, low)
								}
							}
						}
						dbSessAliases[canonSess] = cached
					}
					for _, low := range cached {
						aliasLowers[low] = struct{}{}
					}
				}
			}
			identities[i] = coalescedIdentity{
				canonSessionLower: canonSess,
				aliasLowers:       aliasLowers,
			}
		}
		s.mu.RUnlock()
		for _, m := range recentMsgs {
			if m.ExpiresAt > 0 && nowUnix > m.ExpiresAt {
				continue
			}
			for i, a := range coalesced {
				id := identities[i]
				if messageMatchesIdentity(m, id.canonSessionLower, id.aliasLowers) &&
					isUnreadForIdentity(m, id.canonSessionLower, id.aliasLowers) {
					a.UnreadCount++
					if m.Priority == "urgent" {
						a.UrgentUnreadCount++
					}
				}
			}
		}
	}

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
	resolveSubagentLinks(coalesced, opts.IncludeSubagentChildren)

	for _, a := range coalesced {
		a.HasFollowUps = len(a.NextSteps) > 0
		a.ActivityState = computeActivityState(a)
	}

	var summary AgentListSummary
	var out []AgentSummary
	for _, a := range coalesced {
		if len(repoKeys) > 0 && !s.repoMatchesKeys(a.Repo, repoKeys) && !a.PushConnected && a.ActiveLeaseCount == 0 && a.StaleLeaseCount == 0 && a.ActiveSubagentCount == 0 {
			continue
		}
		if opts.SinceUnix > 0 && a.LastSeenAt > 0 && a.LastSeenAt < opts.SinceUnix && !a.PushConnected && a.ActiveLeaseCount == 0 && a.ActiveSubagentCount == 0 {
			continue
		}

		summary.TotalCount++
		summary.TokenInputTotal += a.TokenInputTotal
		summary.TokenUncachedInput += a.TokenUncachedInput
		summary.TokenCacheRead += a.TokenCacheRead
		summary.TokenCacheWrite += a.TokenCacheWrite
		summary.TokenOutputTotal += a.TokenOutputTotal
		summary.TokenTotal += a.TokenTotal
		summary.LLMCalls += a.LLMCalls
		summary.LLMCacheHits += a.LLMCacheHits
		if a.PushConnected {
			summary.PushConnectedCount++
		}
		if a.IsActive && a.WatchConnected {
			summary.WatchConnectedCount++
		}
		if a.IsActive {
			summary.ActiveTotalCount++
		} else {
			summary.InactiveCount++
		}
		if a.HasFollowUps {
			summary.FollowUpsCount++
		}
		switch a.ActivityState {
		case "working":
			summary.WorkingCount++
		case "blocked":
			summary.BlockedCount++
		case "done":
			summary.DoneCount++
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
			hay := strings.ToLower(a.AgentID + " " + strings.Join(a.AliasIDs, " ") + " " + a.Host + " " + a.Repo + " " + a.TaskRef + " " + a.Branch + " " + a.Summary + " " + a.Lane + " " + a.CurrentWork + " " + a.WorkSummary + " " + strings.Join(a.NextSteps, " ") + " " + a.Client + " " + a.Model + " " + a.LastTool + " " + a.SubagentRole + " " + a.ParentAgentID)
			if !strings.Contains(hay, qLow) && !(opts.PresenceOnly && s.currentAliasMatches(a.SessionID, qLow, repoKeys)) {
				continue
			}
		}
		out = append(out, *a)
	}
	if summary.TokenInputTotal > 0 {
		pct := math.Round(float64(summary.TokenCacheRead)*1000.0/float64(summary.TokenInputTotal)) / 10.0
		if pct > 100.0 {
			pct = 100.0
		}
		summary.TokenCacheHitPct = pct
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
	if !opts.Unlimited && len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []AgentSummary{}
	}
	return out, summary
}

// normalizePresenceTokens normalizes agent presence token counters and derives
// uncached input, total tokens, and prompt cache hit percentage.
//
// Some tailers (and legacy persisted records) report disjoint uncached input
// tokens in inInput while reporting cached input tokens in inCacheRead
// (causing inCacheRead > inInput). When inCacheRead > inInput, inInput is
// treated as uncached input and combined with inCacheRead so total input is
// inInput + inCacheRead instead of falsely clamping cache hit rate to 100.0%.
func normalizePresenceTokens(inInput, inCacheRead, inOutput, inTotal int64) (inputTotal, uncachedInput, total int64, cacheHitPct float64) {
	if inInput < 0 {
		inInput = 0
	}
	if inCacheRead < 0 {
		inCacheRead = 0
	}
	if inOutput < 0 {
		inOutput = 0
	}
	if inTotal < 0 {
		inTotal = 0
	}
	if inCacheRead > inInput {
		inputTotal = inInput + inCacheRead
	} else {
		inputTotal = inInput
	}
	if inputTotal > inCacheRead {
		uncachedInput = inputTotal - inCacheRead
	}
	total = inputTotal + inOutput
	if inTotal > total {
		total = inTotal
	}
	if inputTotal > 0 {
		pct := math.Round(float64(inCacheRead)*1000.0/float64(inputTotal)) / 10.0
		if pct > 100.0 {
			pct = 100.0
		}
		cacheHitPct = pct
	}
	return inputTotal, uncachedInput, total, cacheHitPct
}

func computeActivityState(a *AgentSummary) string {
	if a == nil {
		return "inactive"
	}
	st := strings.ToLower(strings.TrimSpace(a.Status))
	if st == "blocked" || st == "failed" {
		return "blocked"
	}
	if st == "done" {
		return "done"
	}
	if st == "idle" {
		return "idle"
	}
	if a.IsActive {
		return "working"
	}
	return "inactive"
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
