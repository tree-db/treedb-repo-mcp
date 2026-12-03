package coord

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	ColAgentMessages = "agent_messages"
	ColAgentLeases   = "agent_leases"
	ColCoordTurns    = "coord_turns"

	DefaultLeaseTTLSec   = 300        // 5 minutes
	MinLeaseTTLSec       = 15         // 15 seconds
	MaxLeaseTTLSec       = 24 * 3600  // 24 hours
	DefaultMessageTTLSec = 7 * 86400  // 7 days
	MaxMessageTTLSec     = 30 * 86400 // 30 days
	maxOverrideHistory   = 20
)

// SendMessageInput is the request payload for agent_message(action="send").
type SendMessageInput struct {
	FromAgentID string `json:"from_agent_id"`
	ToAgentID   string `json:"to_agent_id"` // target agent ID, "*" or "all" for broadcast, or topic
	Subject     string `json:"subject,omitempty"`
	Body        string `json:"body"`
	Repo        string `json:"repo,omitempty"`
	TaskRef     string `json:"task_ref,omitempty"`
	ThreadID    string `json:"thread_id,omitempty"`
	Priority    string `json:"priority,omitempty"` // normal | high | urgent
	TTLSec      int64  `json:"ttl_sec,omitempty"`
}

// MessageRecord is a persisted agent-to-agent message stored in TreeDB.
type MessageRecord struct {
	ID              string           `json:"id"`
	FromAgentID     string           `json:"from_agent_id"`
	FromLower       string           `json:"from_lower,omitempty"`
	ToAgentID       string           `json:"to_agent_id"`
	ToLower         string           `json:"to_lower,omitempty"`
	Broadcast       bool             `json:"broadcast,omitempty"`
	Subject         string           `json:"subject,omitempty"`
	Body            string           `json:"body"`
	Repo            string           `json:"repo,omitempty"`
	RepoLower       string           `json:"repo_lower,omitempty"`
	TaskRef         string           `json:"task_ref,omitempty"`
	ThreadID        string           `json:"thread_id,omitempty"`
	ThreadLower     string           `json:"thread_lower,omitempty"`
	Priority        string           `json:"priority"`
	CreatedAt       int64            `json:"created_at"`
	CreatedAtISO    string           `json:"created_at_iso"`
	ExpiresAt       int64            `json:"expires_at"`
	ExpiresAtISO    string           `json:"expires_at_iso"`
	AckBy           map[string]int64 `json:"ack_by,omitempty"`
	AckCount        int              `json:"ack_count"`
	Unread          bool             `json:"unread,omitempty"`
	DeliveredBy     map[string]int64 `json:"delivered_by,omitempty"`
	DeliveredCount  int              `json:"delivered_count,omitempty"`
	PushedLiveTo    []string         `json:"pushed_live_to,omitempty"`
	PushedLiveCount int              `json:"pushed_live_count,omitempty"`
	DeliveryMode    string           `json:"delivery_mode,omitempty"` // live_push | piggyback | queued
}

// InboxOptions filters agent_message(action="inbox").
type InboxOptions struct {
	AgentID        string `json:"agent_id"`
	Repo           string `json:"repo,omitempty"`
	TaskRef        string `json:"task_ref,omitempty"`
	ThreadID       string `json:"thread_id,omitempty"`
	Priority       string `json:"priority,omitempty"`
	UnreadOnly     *bool  `json:"unread_only,omitempty"` // default true
	IncludeExpired bool   `json:"include_expired,omitempty"`
	Limit          int    `json:"limit,omitempty"`
}

// InboxResponse is returned by Inbox.
type InboxResponse struct {
	AgentID     string          `json:"agent_id"`
	UnreadCount int             `json:"unread_count"`
	Messages    []MessageRecord `json:"messages"`
}

// MessageListOptions filters ListMessages (owner dashboard / fleet inspection).
type MessageListOptions struct {
	AgentID        string
	Repo           string
	TaskRef        string
	ThreadID       string
	Priority       string
	Query          string
	SinceUnix      int64
	IncludeExpired bool
	Limit          int
}

// AckInput marks one or more messages read by AgentID.
type AckInput struct {
	AgentID    string   `json:"agent_id"`
	MessageID  string   `json:"message_id,omitempty"`
	MessageIDs []string `json:"message_ids,omitempty"`
}

// AckResult reports acknowledged message IDs.
type AckResult struct {
	AgentID string   `json:"agent_id"`
	Acked   []string `json:"acked"`
	Missing []string `json:"missing,omitempty"`
}

// LeaseOverrideEvent records an audited stale takeover or explicit override.
type LeaseOverrideEvent struct {
	Kind            string `json:"kind"` // explicit_override | explicit_retire | stale_takeover
	PreviousHolder  string `json:"previous_holder"`
	PreviousLeaseID string `json:"previous_lease_id"`
	PreviousState   string `json:"previous_state"` // active | stale
	OverriddenBy    string `json:"overridden_by"`
	Reason          string `json:"reason"`
	At              int64  `json:"at"`
	AtISO           string `json:"at_iso"`
}

// LeaseRecord is a persisted cooperative heartbeat lease stored in TreeDB.
type LeaseRecord struct {
	Resource         string               `json:"resource"`
	Repo             string               `json:"repo,omitempty"`
	RepoLower        string               `json:"repo_lower,omitempty"`
	LeaseID          string               `json:"lease_id"`
	FenceToken       int64                `json:"fence_token"`
	HolderAgentID    string               `json:"holder_agent_id"`
	HolderLower      string               `json:"holder_lower,omitempty"`
	HolderSessionID  string               `json:"holder_session_id,omitempty"`
	HolderHost       string               `json:"holder_host,omitempty"`
	Branch           string               `json:"branch,omitempty"`
	TaskRef          string               `json:"task_ref,omitempty"`
	Summary          string               `json:"summary,omitempty"`
	OwnedPaths       []string             `json:"owned_paths,omitempty"`
	State            string               `json:"state"` // active | stale | released | overridden
	IsStale          bool                 `json:"is_stale,omitempty"`
	TTLSec           int64                `json:"ttl_sec"`
	AcquiredAt       int64                `json:"acquired_at"`
	AcquiredAtISO    string               `json:"acquired_at_iso"`
	LastHeartbeatAt  int64                `json:"last_heartbeat_at"`
	LastHeartbeatISO string               `json:"last_heartbeat_iso"`
	ExpiresAt        int64                `json:"expires_at"`
	ExpiresAtISO     string               `json:"expires_at_iso"`
	ExpiresInSec     int64                `json:"expires_in_sec"`
	StaleForSec      int64                `json:"stale_for_sec,omitempty"`
	HeartbeatCount   int64                `json:"heartbeat_count"`
	ReleasedAt       int64                `json:"released_at,omitempty"`
	ReleasedAtISO    string               `json:"released_at_iso,omitempty"`
	ReleaseReason    string               `json:"release_reason,omitempty"`
	ReleaseHeadSHA   string               `json:"release_head_sha,omitempty"`
	OverrideHistory  []LeaseOverrideEvent `json:"override_history,omitempty"`
}

// AcquireLeaseInput requests a cooperative heartbeat lease on a resource.
type AcquireLeaseInput struct {
	Resource   string   `json:"resource"`
	Repo       string   `json:"repo,omitempty"`
	AgentID    string   `json:"agent_id"`
	SessionID  string   `json:"session_id,omitempty"`
	Host       string   `json:"host,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	TaskRef    string   `json:"task_ref,omitempty"`
	Summary    string   `json:"summary,omitempty"`
	OwnedPaths []string `json:"owned_paths,omitempty"`
	TTLSec     int64    `json:"ttl_sec,omitempty"`
}

// HeartbeatLeaseInput renews an active lease and updates optional metadata.
type HeartbeatLeaseInput struct {
	Resource   string   `json:"resource"`
	AgentID    string   `json:"agent_id"`
	LeaseID    string   `json:"lease_id,omitempty"`
	SessionID  string   `json:"session_id,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	TaskRef    string   `json:"task_ref,omitempty"`
	Summary    string   `json:"summary,omitempty"`
	OwnedPaths []string `json:"owned_paths,omitempty"`
	TTLSec     int64    `json:"ttl_sec,omitempty"`
}

// ReleaseLeaseInput releases a held lease cleanly.
type ReleaseLeaseInput struct {
	Resource string `json:"resource"`
	AgentID  string `json:"agent_id"`
	LeaseID  string `json:"lease_id,omitempty"`
	Reason   string `json:"reason,omitempty"`
	HeadSHA  string `json:"head_sha,omitempty"`
}

// OverrideLeaseInput explicitly takes over or retires an existing lease.
type OverrideLeaseInput struct {
	Resource    string   `json:"resource"`
	Repo        string   `json:"repo,omitempty"`
	AgentID     string   `json:"agent_id"`
	SessionID   string   `json:"session_id,omitempty"`
	Host        string   `json:"host,omitempty"`
	Branch      string   `json:"branch,omitempty"`
	TaskRef     string   `json:"task_ref,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	OwnedPaths  []string `json:"owned_paths,omitempty"`
	TTLSec      int64    `json:"ttl_sec,omitempty"`
	Reason      string   `json:"reason"`
	Force       bool     `json:"force,omitempty"`        // required when overriding an active (non-stale) lease
	ReleaseOnly bool     `json:"release_only,omitempty"` // revoke/retire without acquiring for AgentID
}

// LeaseFilter filters ListLeases queries.
type LeaseFilter struct {
	Repo    string `json:"repo,omitempty"`
	AgentID string `json:"agent_id,omitempty"`
	Status  string `json:"status,omitempty"` // active | stale | open (active+stale) | released | overridden | all
	Query   string `json:"query,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

// LeaseResult is returned by AcquireLease, HeartbeatLease, ReleaseLease, and OverrideLease.
type LeaseResult struct {
	OK                bool          `json:"ok"`
	Acquired          bool          `json:"acquired,omitempty"`
	Renewed           bool          `json:"renewed,omitempty"`
	Released          bool          `json:"released,omitempty"`
	Overridden        bool          `json:"overridden,omitempty"`
	TookOverStale     bool          `json:"took_over_stale,omitempty"`
	PreviousHolder    string        `json:"previous_holder,omitempty"`
	Conflict          string        `json:"conflict,omitempty"`
	Guidance          string        `json:"guidance,omitempty"`
	Lease             *LeaseRecord  `json:"lease,omitempty"`
	CurrentHolder     *LeaseRecord  `json:"current_holder,omitempty"`
	ConflictingLeases []LeaseRecord `json:"conflicting_leases,omitempty"`
	UnreadMessages    int           `json:"unread_messages,omitempty"`
}

// TurnInput records agent activity in standalone / single-repo / memory-serve mode.
type TurnInput struct {
	AgentID      string   `json:"agent_id"`
	SessionID    string   `json:"session_id"`
	Host         string   `json:"host,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	TaskRef      string   `json:"task_ref,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	Status       string   `json:"status,omitempty"`
	Summary      string   `json:"summary"`
	ToolsUsed    []string `json:"tools_used,omitempty"`
	FilesTouched []string `json:"files_touched,omitempty"`
	NextAction   string   `json:"next_action,omitempty"`
}

// TurnRecord is a persisted activity turn in coord_turns.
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
	CreatedAt    int64    `json:"created_at"`
	CreatedAtISO string   `json:"created_at_iso"`
}

// SessionSummary summarizes one active/recent agent session in standalone mode.
type SessionSummary struct {
	AgentID      string   `json:"agent_id"`
	SessionID    string   `json:"session_id"`
	Host         string   `json:"host,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	TaskRef      string   `json:"task_ref,omitempty"`
	Status       string   `json:"status"`
	Summary      string   `json:"summary,omitempty"`
	NextAction   string   `json:"next_action,omitempty"`
	FilesTouched []string `json:"files_touched,omitempty"`
	LastSeenAt   int64    `json:"last_seen_at"`
	LastSeenISO  string   `json:"last_seen_iso"`
	TurnCount    int      `json:"turn_count"`
}

// Service implements durable agent messaging, cooperative heartbeat leases,
// override auditing, and standalone activity tracking on top of TreeDB collections.
type Service struct {
	manager  *collections.CollectionManager
	flushFn  func() error
	readOnly bool

	msgCol      *collections.Collection
	leaseCol    *collections.Collection
	turnCol     *collections.Collection
	presenceCol *collections.Collection

	broker   *pushBroker
	presence *presenceState

	closeMu       sync.RWMutex  // RLock for flushes; Lock ONLY for Close()
	flushMu       sync.Mutex    // serializes flushFn() / manager.FlushAll() outside s.mu
	mu            sync.RWMutex  // guards in-memory state & atomic RMW mutations; NEVER held across disk flush
	writeFence    *sync.RWMutex // optional external writer-only fence (RLock around collection mutations / manager-only flush)
	closed        bool          // mutated only under closeMu.Lock() + mu.Lock()
	nowFn         func() time.Time
	stats         indexStatsTracker
	msgCount      atomic.Int64
	leaseCount    atomic.Int64
	turnCount     atomic.Int64
	presenceCount atomic.Int64
}

// OpenOnManager attaches the coordination collections to an existing TreeDB CollectionManager.
func OpenOnManager(mgr *collections.CollectionManager, flushFn func() error, readOnly bool) (*Service, error) {
	if mgr == nil {
		return nil, errors.New("coord: collection manager is required")
	}
	s := &Service{
		manager:  mgr,
		flushFn:  flushFn,
		readOnly: readOnly,
		broker:   newPushBroker(),
		presence: newPresenceState(),
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
	if err := s.ensureCollections(); err != nil {
		return nil, err
	}
	return s, nil
}

// SetWriteFence attaches an optional external writer-only RWMutex (such as
// ControlStore.writeMu) so coordination collection mutations acquire RLock
// while storage compaction holds Lock, preventing concurrent buffered-root
// mutations without blocking dashboard readers. Must be called during setup
// before concurrent operations start.
func (s *Service) SetWriteFence(mu *sync.RWMutex) {
	if s == nil {
		return
	}
	s.writeFence = mu
}

func (s *Service) lockWrite() func() {
	if s == nil {
		return func() {}
	}
	// Acquire closeMu.RLock -> writeFence.RLock -> mu.Lock in strict order so
	// a coord writer waiting behind storage compaction never holds s.mu.Lock()
	// and never stalls coord readers (ListLeases, ListMessages, InspectCollections).
	s.closeMu.RLock()
	if s.writeFence != nil {
		s.writeFence.RLock()
	}
	s.mu.Lock()
	return func() {
		s.mu.Unlock()
		if s.writeFence != nil {
			s.writeFence.RUnlock()
		}
		s.closeMu.RUnlock()
	}
}

func (s *Service) lockWriteFence() func() {
	if s == nil || s.writeFence == nil {
		return func() {}
	}
	s.writeFence.RLock()
	return s.writeFence.RUnlock
}

// SetNowFunc overrides the clock (intended for deterministic tests).
func (s *Service) SetNowFunc(fn func() time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil {
		s.nowFn = func() time.Time { return time.Now().UTC() }
		return
	}
	s.nowFn = fn
}

func (s *Service) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) ensureCollections() error {
	metas := []*collections.CollectionMeta{
		{
			Name: ColAgentMessages,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "to_agent_id", Field: "to_agent_id", ValueType: collections.IndexValueString},
				{Name: "to_lower", Field: "to_lower", ValueType: collections.IndexValueString},
				{Name: "from_agent_id", Field: "from_agent_id", ValueType: collections.IndexValueString},
				{Name: "from_lower", Field: "from_lower", ValueType: collections.IndexValueString},
				{Name: "broadcast", Field: "broadcast", ValueType: collections.IndexValueBool},
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
				{Name: "priority", Field: "priority", ValueType: collections.IndexValueString},
				{Name: "thread_id", Field: "thread_id", ValueType: collections.IndexValueString},
				{Name: "thread_lower", Field: "thread_lower", ValueType: collections.IndexValueString},
				{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColAgentLeases,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
				{Name: "holder_agent_id", Field: "holder_agent_id", ValueType: collections.IndexValueString},
				{Name: "holder_lower", Field: "holder_lower", ValueType: collections.IndexValueString},
				{Name: "state", Field: "state", ValueType: collections.IndexValueString},
				{Name: "expires_at", Field: "expires_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColCoordTurns,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "status", Field: "status", ValueType: collections.IndexValueString},
				{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColAgentPresence,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
				{Name: "status", Field: "status", ValueType: collections.IndexValueString},
				{Name: "last_seen_at", Field: "last_seen_at", ValueType: collections.IndexValueInt64},
			},
		},
	}

	opened := make(map[string]*collections.Collection, len(metas))
	for _, meta := range metas {
		col, err := s.manager.OpenCollection(meta.Name)
		if errors.Is(err, collections.ErrCollectionNotFound) {
			if s.readOnly {
				continue
			}
			if _, err := s.manager.CreateCollection(meta); err != nil {
				return fmt.Errorf("coord: create collection %q: %w", meta.Name, err)
			}
			col, err = s.manager.OpenCollection(meta.Name)
		}
		if err != nil {
			return fmt.Errorf("coord: open collection %q: %w", meta.Name, err)
		}
		if err := ensureCollectionIndexes(col, meta.Name, meta.Indexes, s.readOnly, &s.stats); err != nil {
			return fmt.Errorf("coord: reconcile indexes for %q: %w", meta.Name, err)
		}
		opened[meta.Name] = col
	}
	s.msgCol = opened[ColAgentMessages]
	s.leaseCol = opened[ColAgentLeases]
	s.turnCol = opened[ColCoordTurns]
	s.presenceCol = opened[ColAgentPresence]
	if !s.readOnly {
		if err := s.backfillNormalizedFieldsLocked(); err != nil {
			return fmt.Errorf("coord: backfill normalized index fields: %w", err)
		}
		s.msgCount.Store(countColDocs(s.msgCol))
		s.leaseCount.Store(countColDocs(s.leaseCol))
		s.turnCount.Store(countColDocs(s.turnCol))
		s.presenceCount.Store(countColDocs(s.presenceCol))
	}
	return nil
}

func countColDocs(col *collections.Collection) int64 {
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

func isRetriableRootPublishErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "concurrent modification detected during ordered root publish") ||
		strings.Contains(msg, "concurrent modification detected during ordered root group publish") ||
		strings.Contains(msg, "durable-root candidate base changed:")
}

func (s *Service) flushManagerAllWithRetry() error {
	if s.manager == nil {
		return nil
	}
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		err = s.manager.FlushAll()
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(time.Duration(1<<min(attempt, 6)) * time.Microsecond)
	}
	return err
}

// flushUnlocked persists buffered writes via flushFn (or manager.FlushAll)
// without holding s.mu so concurrent readers and writers are never stalled
// behind disk checkpoints.
func (s *Service) flushUnlocked() error {
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	if s.flushFn != nil {
		var err error
		for attempt := 0; attempt < 32; attempt++ {
			err = s.flushFn()
			if err == nil || !isRetriableRootPublishErr(err) {
				return err
			}
			time.Sleep(time.Duration(1<<min(attempt, 6)) * time.Microsecond)
		}
		return err
	}
	return s.flushManagerAllWithRetry()
}

// flushManagerOnlyUnlocked flushes TreeDB collections without running a full
// checkpoint callback and without holding s.mu.
func (s *Service) flushManagerOnlyUnlocked() error {
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed || s.manager == nil {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	unlockFence := s.lockWriteFence()
	defer unlockFence()
	return s.flushManagerAllWithRetry()
}

func newID(prefix string, now time.Time) string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s_%016x_%s", prefix, now.UTC().UnixNano(), hex.EncodeToString(rnd[:]))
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

func capStringSlice(items []string, maxItems, maxRunes int) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		v := trimRunes(item, maxRunes)
		if v == "" {
			continue
		}
		k := strings.ToLower(v)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, v)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

func normalizePriority(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "high", "urgent":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "normal"
	}
}

func clampLeaseTTL(sec int64) int64 {
	if sec <= 0 {
		return DefaultLeaseTTLSec
	}
	if sec < MinLeaseTTLSec {
		return MinLeaseTTLSec
	}
	if sec > MaxLeaseTTLSec {
		return MaxLeaseTTLSec
	}
	return sec
}

func clampMessageTTL(sec int64) int64 {
	if sec <= 0 {
		return DefaultMessageTTLSec
	}
	if sec < 60 {
		return 60
	}
	if sec > MaxMessageTTLSec {
		return MaxMessageTTLSec
	}
	return sec
}

func normalizeResourceKey(resource string) string {
	return strings.ToLower(strings.TrimSpace(resource))
}

func isBroadcastTarget(to string) bool {
	low := strings.ToLower(strings.TrimSpace(to))
	return low == "*" || low == "all" || low == "broadcast"
}

func normalizeOwnedPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	return p
}

func normalizeOwnedPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, raw := range paths {
		p := normalizeOwnedPath(trimRunes(raw, 260))
		if p == "" {
			continue
		}
		k := strings.ToLower(p)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, p)
		if len(out) >= 32 {
			break
		}
	}
	return out
}

func pathsOverlap(a, b string) bool {
	na := strings.ToLower(normalizeOwnedPath(a))
	nb := strings.ToLower(normalizeOwnedPath(b))
	if na == "" || nb == "" {
		return false
	}
	if na == nb {
		return true
	}
	return strings.HasPrefix(na, nb+"/") || strings.HasPrefix(nb, na+"/")
}

func pathSlicesOverlap(a, b []string) bool {
	for _, pa := range a {
		for _, pb := range b {
			if pathsOverlap(pa, pb) {
				return true
			}
		}
	}
	return false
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

func (s *Service) putDoc(col *collections.Collection, key []byte, raw []byte) error {
	_, err := s.putDocTrack(col, key, raw)
	return err
}

func (s *Service) putDocTrack(col *collections.Collection, key []byte, raw []byte) (inserted bool, err error) {
	return doccodec.UpsertJSON(col, key, raw)
}

func (s *Service) insertDoc(col *collections.Collection, key []byte, raw []byte) ([]byte, error) {
	return doccodec.InsertJSON(col, key, raw)
}

func (s *Service) deleteDoc(col *collections.Collection, key []byte) (bool, error) {
	return col.DeleteDocument(key)
}

func hydrateLease(rec LeaseRecord, now time.Time) LeaseRecord {
	nowUnix := now.Unix()
	if rec.State == "active" {
		if nowUnix > rec.ExpiresAt {
			rec.State = "stale"
			rec.IsStale = true
			rec.ExpiresInSec = 0
			rec.StaleForSec = nowUnix - rec.ExpiresAt
		} else {
			rec.IsStale = false
			rec.ExpiresInSec = rec.ExpiresAt - nowUnix
			rec.StaleForSec = 0
		}
	} else {
		rec.IsStale = rec.State == "stale"
		rec.ExpiresInSec = 0
	}
	return rec
}

// SendMessage persists a secret-scanned agent-to-agent message.
func (s *Service) SendMessage(_ context.Context, in SendMessageInput) (MessageRecord, error) {
	if s == nil {
		return MessageRecord{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return MessageRecord{}, errors.New("coord: store is read-only")
	}
	from := trimRunes(in.FromAgentID, 120)
	to := trimRunes(in.ToAgentID, 120)
	subject := trimRunes(in.Subject, 200)
	body := trimRunes(in.Body, 4000)
	if from == "" {
		return MessageRecord{}, errors.New("from_agent_id is required")
	}
	if to == "" {
		return MessageRecord{}, errors.New("to_agent_id is required (pass an agent_id or \"*\" for broadcast)")
	}
	if body == "" {
		return MessageRecord{}, errors.New("body is required")
	}
	if err := memory.ScanSecrets(subject, body, in.TaskRef, in.ThreadID); err != nil {
		return MessageRecord{}, err
	}

	var (
		rec MessageRecord
		err error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		rec, err = s.sendMessageLocked(SendMessageInput{
			FromAgentID: from,
			ToAgentID:   to,
			Subject:     subject,
			Body:        body,
			Repo:        trimRunes(in.Repo, 160),
			TaskRef:     trimRunes(in.TaskRef, 160),
			ThreadID:    trimRunes(in.ThreadID, 120),
			Priority:    normalizePriority(in.Priority),
			TTLSec:      clampMessageTTL(in.TTLSec),
		})
	}()
	if err != nil {
		return rec, err
	}
	if err := s.flushUnlocked(); err != nil {
		return rec, err
	}
	return rec, nil
}

func (s *Service) sendMessageLocked(in SendMessageInput) (MessageRecord, error) {
	now := s.now()
	ttl := clampMessageTTL(in.TTLSec)
	exp := now.Add(time.Duration(ttl) * time.Second)
	rec := MessageRecord{
		ID:           newID("msg", now),
		FromAgentID:  in.FromAgentID,
		ToAgentID:    in.ToAgentID,
		Broadcast:    isBroadcastTarget(in.ToAgentID),
		Subject:      in.Subject,
		Body:         in.Body,
		Repo:         in.Repo,
		TaskRef:      in.TaskRef,
		ThreadID:     in.ThreadID,
		Priority:     normalizePriority(in.Priority),
		CreatedAt:    now.Unix(),
		CreatedAtISO: now.Format(time.RFC3339),
		ExpiresAt:    exp.Unix(),
		ExpiresAtISO: exp.Format(time.RFC3339),
		DeliveryMode: "queued",
	}
	populateMessageLowerFields(&rec)

	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return MessageRecord{}, err
	}
	if _, err := s.insertDoc(s.msgCol, []byte(rec.ID), raw); err != nil {
		return MessageRecord{}, fmt.Errorf("coord: insert message: %w", err)
	}
	s.msgCount.Add(1)
	// Attempt non-blocking live push first and record delivery ONLY for
	// subscribers whose stream actually accepted the message (respecting repo
	// filter and channel buffer capacity).
	if s.broker != nil {
		if accepted := s.broker.Publish(rec); len(accepted) > 0 {
			rec.PushedLiveTo = accepted
			rec.PushedLiveCount = len(accepted)
			rec.DeliveryMode = "live_push"
			rec.DeliveredBy = make(map[string]int64, len(accepted))
			for _, target := range accepted {
				rec.DeliveredBy[strings.ToLower(target)] = now.Unix()
			}
			rec.DeliveredCount = len(rec.DeliveredBy)
			if updated, mErr := jsoncodec.Marshal(rec); mErr == nil {
				_ = s.putDoc(s.msgCol, []byte(rec.ID), updated)
			}
		}
	}
	// Bump sequence for O(1) piggyback push fast-path.
	if s.presence != nil {
		s.presence.msgSeq.Add(1)
	}
	return rec, nil
}

func messageMatchesAgent(rec MessageRecord, agentLower string) bool {
	if agentLower == "" {
		return true
	}
	if rec.Broadcast || isBroadcastTarget(rec.ToAgentID) {
		// Don't deliver an agent's own broadcast back to itself as unread inbox mail.
		return strings.ToLower(rec.FromAgentID) != agentLower
	}
	return strings.ToLower(rec.ToAgentID) == agentLower
}

func isUnreadForAgent(rec MessageRecord, agentLower string) bool {
	if agentLower == "" {
		return rec.AckCount == 0
	}
	if len(rec.AckBy) == 0 {
		return true
	}
	_, acked := rec.AckBy[agentLower]
	return !acked
}

// Inbox returns messages addressed to opts.AgentID (including broadcasts).
func (s *Service) Inbox(_ context.Context, opts InboxOptions) (InboxResponse, error) {
	if s == nil {
		return InboxResponse{}, nil
	}
	agentID := trimRunes(opts.AgentID, 120)
	if agentID == "" {
		return InboxResponse{}, errors.New("agent_id is required for inbox")
	}
	unreadOnly := true
	if opts.UnreadOnly != nil {
		unreadOnly = *opts.UnreadOnly
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	agentLower := strings.ToLower(agentID)
	repoLower := strings.ToLower(strings.TrimSpace(opts.Repo))
	taskLower := strings.ToLower(strings.TrimSpace(opts.TaskRef))
	threadLower := strings.ToLower(strings.TrimSpace(opts.ThreadID))
	prioLower := strings.ToLower(strings.TrimSpace(opts.Priority))

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return InboxResponse{AgentID: agentID}, nil
	}
	nowUnix := s.now().Unix()

	var all []MessageRecord
	unreadTotal := 0
	var candidates []MessageRecord
	if ids, ok := s.findMessageIDsForAgentLocked(agentID); ok {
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
	for _, rec := range candidates {
		if !opts.IncludeExpired && rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			continue
		}
		if !messageMatchesAgent(rec, agentLower) {
			continue
		}
		if repoLower != "" && strings.ToLower(rec.Repo) != repoLower {
			continue
		}
		if taskLower != "" && strings.ToLower(rec.TaskRef) != taskLower {
			continue
		}
		if threadLower != "" && strings.ToLower(rec.ThreadID) != threadLower {
			continue
		}
		if prioLower != "" && strings.ToLower(rec.Priority) != prioLower {
			continue
		}
		unread := isUnreadForAgent(rec, agentLower)
		rec.Unread = unread
		if unread {
			unreadTotal++
		}
		if unreadOnly && !unread {
			continue
		}
		all = append(all, rec)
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
	return InboxResponse{
		AgentID:     agentID,
		UnreadCount: unreadTotal,
		Messages:    all,
	}, nil
}

func (s *Service) countUnreadLocked(agentID string, nowUnix int64) int {
	agentLower := strings.ToLower(strings.TrimSpace(agentID))
	if agentLower == "" || s.msgCol == nil {
		return 0
	}
	count := 0
	var candidates []MessageRecord
	if ids, ok := s.findMessageIDsForAgentLocked(agentID); ok {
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
	for _, rec := range candidates {
		if rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			continue
		}
		if messageMatchesAgent(rec, agentLower) && isUnreadForAgent(rec, agentLower) {
			count++
		}
	}
	return count
}

// ListMessages returns recent messages across all agents for dashboard / owner inspection.
func (s *Service) ListMessages(_ context.Context, opts MessageListOptions) []MessageRecord {
	if s == nil || s.msgCol == nil {
		return nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	agentLower := strings.ToLower(strings.TrimSpace(opts.AgentID))
	repoLower := strings.ToLower(strings.TrimSpace(opts.Repo))
	taskLower := strings.ToLower(strings.TrimSpace(opts.TaskRef))
	threadLower := strings.ToLower(strings.TrimSpace(opts.ThreadID))
	prioLower := strings.ToLower(strings.TrimSpace(opts.Priority))
	queryLower := strings.ToLower(strings.TrimSpace(opts.Query))

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil
	}
	nowUnix := s.now().Unix()

	// Build candidate ID sets using normalized TreeDB secondary indexes (intersection).
	var idSets [][][]byte
	var usedIdx []string
	canUseNormalized := !s.readOnly || (collectionHasIndex(s.msgCol, "repo_lower") && collectionHasIndex(s.msgCol, "to_lower") && collectionHasIndex(s.msgCol, "from_lower") && collectionHasIndex(s.msgCol, "thread_lower"))
	if canUseNormalized {
		if threadLower != "" {
			if ids, err := s.msgCol.FindByIndexValue("thread_lower", threadLower); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "thread_lower")
			}
		}
		if repoLower != "" {
			if ids, err := s.msgCol.FindByIndexValue("repo_lower", repoLower); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "repo_lower")
			}
		}
		if prioLower != "" {
			if ids, err := s.msgCol.FindByIndexValue("priority", prioLower); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "priority")
			}
		}
		if agentLower != "" {
			toIDs, err1 := s.msgCol.FindByIndexValue("to_lower", agentLower)
			fromIDs, err2 := s.msgCol.FindByIndexValue("from_lower", agentLower)
			bcastIDs, err3 := s.msgCol.FindByIndexValue("broadcast", true)
			if err1 == nil && err2 == nil && err3 == nil {
				idSets = append(idSets, unionIDSets(toIDs, fromIDs, bcastIDs))
				usedIdx = append(usedIdx, "to_lower", "from_lower", "broadcast")
			}
		}
	}
	if opts.SinceUnix > 0 {
		if ids, _, err := s.msgCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: opts.SinceUnix, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "created_at")
		}
	}

	var candidates []MessageRecord
	if len(idSets) > 0 {
		s.stats.recordIndexed(ColAgentMessages, usedIdx...)
		candidates = s.loadMessagesByIDsLocked(intersectIDSets(idSets))
	} else {
		// Unfiltered list: bound by recent 30d created_at range first via TreeDB index.
		if ids, _, err := s.msgCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: nowUnix - MaxMessageTTLSec, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil && (len(ids) > 0 || !opts.IncludeExpired) {
			s.stats.recordIndexed(ColAgentMessages, "created_at")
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
	}
	s.mu.RUnlock()

	var out []MessageRecord
	for _, rec := range candidates {
		if !opts.IncludeExpired && rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			continue
		}
		if opts.SinceUnix > 0 && rec.CreatedAt < opts.SinceUnix {
			continue
		}
		if agentLower != "" &&
			strings.ToLower(rec.FromAgentID) != agentLower &&
			strings.ToLower(rec.ToAgentID) != agentLower &&
			!rec.Broadcast {
			continue
		}
		if repoLower != "" && strings.ToLower(rec.Repo) != repoLower {
			continue
		}
		if taskLower != "" && strings.ToLower(rec.TaskRef) != taskLower {
			continue
		}
		if threadLower != "" && strings.ToLower(rec.ThreadID) != threadLower {
			continue
		}
		if prioLower != "" && strings.ToLower(rec.Priority) != prioLower {
			continue
		}
		if queryLower != "" {
			hay := strings.ToLower(rec.Subject + " " + rec.Body + " " + rec.FromAgentID + " " + rec.ToAgentID + " " + rec.TaskRef + " " + rec.ThreadID)
			if !strings.Contains(hay, queryLower) {
				continue
			}
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// AckMessages marks messages as acknowledged/read by in.AgentID.
func (s *Service) AckMessages(_ context.Context, in AckInput) (AckResult, error) {
	if s == nil {
		return AckResult{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return AckResult{}, errors.New("coord: store is read-only")
	}
	agentID := trimRunes(in.AgentID, 120)
	if agentID == "" {
		return AckResult{}, errors.New("agent_id is required for ack")
	}
	ids := make([]string, 0, len(in.MessageIDs)+1)
	if strings.TrimSpace(in.MessageID) != "" {
		ids = append(ids, strings.TrimSpace(in.MessageID))
	}
	for _, id := range in.MessageIDs {
		if strings.TrimSpace(id) != "" {
			ids = append(ids, strings.TrimSpace(id))
		}
	}
	if len(ids) == 0 {
		return AckResult{}, errors.New("message_id or message_ids is required")
	}

	agentLower := strings.ToLower(agentID)
	var (
		res     AckResult
		changed bool
		err     error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		nowUnix := s.now().Unix()

		res = AckResult{AgentID: agentID}
		for _, id := range ids {
			raw, gErr := doccodec.GetJSON(s.msgCol, []byte(id))
			if gErr != nil {
				res = AckResult{}
				err = fmt.Errorf("coord: read message %q: %w", id, gErr)
				return
			}
			if len(raw) == 0 {
				res.Missing = append(res.Missing, id)
				continue
			}
			var rec MessageRecord
			if dErr := DecodeMessageRecord(raw, &rec); dErr != nil {
				res.Missing = append(res.Missing, id)
				continue
			}
			if rec.AckBy == nil {
				rec.AckBy = make(map[string]int64, 1)
			}
			if _, already := rec.AckBy[agentLower]; !already {
				rec.AckBy[agentLower] = nowUnix
				rec.AckCount = len(rec.AckBy)
				updated, mErr := jsoncodec.Marshal(rec)
				if mErr != nil {
					err = mErr
					return
				}
				if pErr := s.putDoc(s.msgCol, []byte(id), updated); pErr != nil {
					err = pErr
					return
				}
				changed = true
			}
			res.Acked = append(res.Acked, id)
		}
		if changed && s.presence != nil {
			s.presence.msgSeq.Add(1)
		}
	}()
	if err != nil {
		return res, err
	}
	if changed {
		if err := s.flushUnlocked(); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (s *Service) findPathConflictsLocked(excludeKey, repo, agentID string, ownedPaths []string, now time.Time) []LeaseRecord {
	if len(ownedPaths) == 0 || strings.TrimSpace(repo) == "" {
		return nil
	}
	repoLower := strings.ToLower(strings.TrimSpace(repo))
	var conflicts []LeaseRecord

	// Use normalized TreeDB repo_lower ∩ state="active" indexes for exact,
	// case-insensitive conflict detection across mixed-case repo spellings.
	var candidates []LeaseRecord
	canUseNormalized := !s.readOnly || collectionHasIndex(s.leaseCol, "repo_lower")
	if canUseNormalized {
		repoIDs, err1 := s.leaseCol.FindByIndexValue("repo_lower", repoLower)
		activeIDs, err2 := s.leaseCol.FindByIndexValue("state", "active")
		if err1 == nil && err2 == nil {
			s.stats.recordIndexed(ColAgentLeases, "repo_lower", "state")
			candidates = s.loadLeasesByIDsLocked(intersectIDSets([][][]byte{repoIDs, activeIDs}))
		} else {
			canUseNormalized = false
		}
	}
	if !canUseNormalized {
		s.stats.recordFullScan()
		_ = forEachDoc(s.leaseCol, func(_, doc []byte) error {
			var other LeaseRecord
			if DecodeLeaseRecord(doc, &other) == nil {
				candidates = append(candidates, other)
			}
			return nil
		})
	}
	for _, other := range candidates {
		if normalizeResourceKey(other.Resource) == excludeKey {
			continue
		}
		other = hydrateLease(other, now)
		if other.State != "active" {
			continue
		}
		if strings.ToLower(strings.TrimSpace(other.Repo)) != repoLower {
			continue
		}
		if strings.EqualFold(other.HolderAgentID, agentID) {
			continue
		}
		if pathSlicesOverlap(ownedPaths, other.OwnedPaths) {
			conflicts = append(conflicts, other)
		}
	}
	return conflicts
}

// AcquireLease atomically acquires (or renews for the same holder, or takes over a stale) lease.
func (s *Service) AcquireLease(_ context.Context, in AcquireLeaseInput) (LeaseResult, error) {
	if s == nil {
		return LeaseResult{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return LeaseResult{}, errors.New("coord: store is read-only")
	}
	resource := trimRunes(in.Resource, 200)
	agentID := trimRunes(in.AgentID, 120)
	if resource == "" {
		return LeaseResult{}, errors.New("resource is required (e.g. \"snissn/gomap#PR-3848\" or \"issue:412\")")
	}
	if agentID == "" {
		return LeaseResult{}, errors.New("agent_id is required")
	}
	summary := trimRunes(in.Summary, 400)
	repo := trimRunes(in.Repo, 160)
	branch := trimRunes(in.Branch, 160)
	taskRef := trimRunes(in.TaskRef, 160)
	ownedPaths := normalizeOwnedPaths(in.OwnedPaths)
	if err := memory.ScanSecrets(resource, summary, branch, taskRef, strings.Join(ownedPaths, " ")); err != nil {
		return LeaseResult{}, err
	}

	key := normalizeResourceKey(resource)
	ttl := clampLeaseTTL(in.TTLSec)

	var (
		res       LeaseResult
		needFlush bool
		err       error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		nowUnix := now.Unix()

		var existing LeaseRecord
		hasExisting := false
		raw, gErr := doccodec.GetJSON(s.leaseCol, []byte(key))
		if gErr != nil {
			err = fmt.Errorf("coord: read lease %q: %w", resource, gErr)
			return
		}
		if len(raw) > 0 {
			if dErr := DecodeLeaseRecord(raw, &existing); dErr != nil {
				err = fmt.Errorf("coord: decode lease %q: %w", resource, dErr)
				return
			}
			existing = hydrateLease(existing, now)
			hasExisting = true
		}

		// 1. Check exact resource collision or idempotent same-holder renewal.
		if hasExisting && existing.State == "active" {
			sameAgent := strings.EqualFold(existing.HolderAgentID, agentID)
			sameSession := in.SessionID == "" || existing.HolderSessionID == "" || strings.EqualFold(existing.HolderSessionID, strings.TrimSpace(in.SessionID))
			if sameAgent && sameSession {
				effRepo := existing.Repo
				if effRepo == "" {
					effRepo = repo
				}
				nextPaths := existing.OwnedPaths
				if len(ownedPaths) > 0 {
					nextPaths = ownedPaths
				}
				if conflicts := s.findPathConflictsLocked(key, effRepo, agentID, nextPaths, now); len(conflicts) > 0 {
					res = LeaseResult{
						OK:                false,
						Acquired:          false,
						Conflict:          "OVERLAPPING_PATH_LEASE",
						ConflictingLeases: conflicts,
						Guidance: fmt.Sprintf(
							"Requested owned_paths overlap with %d active lease(s) in %s. Message the holder(s) or choose disjoint paths before renewing.",
							len(conflicts), effRepo,
						),
						UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
					}
					return
				}
				existing.LastHeartbeatAt = nowUnix
				existing.LastHeartbeatISO = now.Format(time.RFC3339)
				existing.TTLSec = ttl
				existing.ExpiresAt = nowUnix + ttl
				existing.ExpiresAtISO = now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339)
				existing.HeartbeatCount++
				if existing.Repo == "" && repo != "" {
					existing.Repo = repo
				}
				if summary != "" {
					existing.Summary = summary
				}
				if branch != "" {
					existing.Branch = branch
				}
				if taskRef != "" {
					existing.TaskRef = taskRef
				}
				if len(ownedPaths) > 0 {
					existing.OwnedPaths = ownedPaths
				}
				populateLeaseLowerFields(&existing)
				raw, mErr := jsoncodec.Marshal(existing)
				if mErr != nil {
					err = mErr
					return
				}
				if pErr := s.putDoc(s.leaseCol, []byte(key), raw); pErr != nil {
					err = pErr
					return
				}
				hydrated := hydrateLease(existing, now)
				res = LeaseResult{
					OK:             true,
					Acquired:       true,
					Renewed:        true,
					Lease:          &hydrated,
					UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
				}
				needFlush = true
				return
			}
			res = LeaseResult{
				OK:            false,
				Acquired:      false,
				Conflict:      "ACTIVE_LEASE_HELD",
				CurrentHolder: &existing,
				Guidance: fmt.Sprintf(
					"Resource %q is actively leased by %s (expires in %ds). Coordinate via agent_message(action=\"send\", to_agent_id=%q), wait for release/expiry, or call agent_lease(action=\"override\", resource=%q, force=true, reason=\"...\") if authorized.",
					existing.Resource, existing.HolderAgentID, existing.ExpiresInSec, existing.HolderAgentID, existing.Resource,
				),
				UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
			}
			return
		}

		// 2. Check overlapping active path leases in the same repo.
		if conflicts := s.findPathConflictsLocked(key, repo, agentID, ownedPaths, now); len(conflicts) > 0 {
			res = LeaseResult{
				OK:                false,
				Acquired:          false,
				Conflict:          "OVERLAPPING_PATH_LEASE",
				ConflictingLeases: conflicts,
				Guidance: fmt.Sprintf(
					"Requested owned_paths overlap with %d active lease(s) in %s. Message the holder(s) or choose disjoint paths before writing.",
					len(conflicts), repo,
				),
				UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
			}
			return
		}

		// 3. Acquire fresh lease (or take over a stale/expired one).
		var nextFence int64 = 1
		var history []LeaseOverrideEvent
		tookOverStale := false
		prevHolder := ""
		if hasExisting {
			nextFence = existing.FenceToken + 1
			history = append(history, existing.OverrideHistory...)
			if existing.State == "stale" && !strings.EqualFold(existing.HolderAgentID, agentID) {
				tookOverStale = true
				prevHolder = existing.HolderAgentID
				history = append(history, LeaseOverrideEvent{
					Kind:            "stale_takeover",
					PreviousHolder:  existing.HolderAgentID,
					PreviousLeaseID: existing.LeaseID,
					PreviousState:   "stale",
					OverriddenBy:    agentID,
					Reason:          fmt.Sprintf("lease expired %ds ago without heartbeat", existing.StaleForSec),
					At:              nowUnix,
					AtISO:           now.Format(time.RFC3339),
				})
				if len(history) > maxOverrideHistory {
					history = history[len(history)-maxOverrideHistory:]
				}
			}
		}

		rec := LeaseRecord{
			Resource:         resource,
			Repo:             repo,
			LeaseID:          newID("lease", now),
			FenceToken:       nextFence,
			HolderAgentID:    agentID,
			HolderSessionID:  trimRunes(in.SessionID, 120),
			HolderHost:       trimRunes(in.Host, 120),
			Branch:           branch,
			TaskRef:          taskRef,
			Summary:          summary,
			OwnedPaths:       ownedPaths,
			State:            "active",
			TTLSec:           ttl,
			AcquiredAt:       nowUnix,
			AcquiredAtISO:    now.Format(time.RFC3339),
			LastHeartbeatAt:  nowUnix,
			LastHeartbeatISO: now.Format(time.RFC3339),
			ExpiresAt:        nowUnix + ttl,
			ExpiresAtISO:     now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339),
			HeartbeatCount:   1,
			OverrideHistory:  history,
		}
		populateLeaseLowerFields(&rec)
		raw, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			err = mErr
			return
		}
		if inserted, pErr := s.putDocTrack(s.leaseCol, []byte(key), raw); pErr != nil {
			err = pErr
			return
		} else if inserted {
			s.leaseCount.Add(1)
		}
		if tookOverStale && prevHolder != "" {
			_, _ = s.sendMessageLocked(SendMessageInput{
				FromAgentID: agentID,
				ToAgentID:   prevHolder,
				Subject:     fmt.Sprintf("Stale lease taken over: %s", resource),
				Body:        fmt.Sprintf("Your lease (%s) on %s expired without heartbeat and was acquired by %s (new fence_token=%d).", existing.LeaseID, resource, agentID, nextFence),
				Repo:        repo,
				TaskRef:     taskRef,
				Priority:    "high",
			})
		}
		hydrated := hydrateLease(rec, now)
		res = LeaseResult{
			OK:             true,
			Acquired:       true,
			TookOverStale:  tookOverStale,
			PreviousHolder: prevHolder,
			Lease:          &hydrated,
			UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
		}
		needFlush = true
	}()
	if err != nil {
		return LeaseResult{}, err
	}
	if needFlush {
		if err := s.flushUnlocked(); err != nil {
			return LeaseResult{}, err
		}
	}
	return res, nil
}

// HeartbeatLease extends an active lease and verifies the caller still owns it.
func (s *Service) HeartbeatLease(_ context.Context, in HeartbeatLeaseInput) (LeaseResult, error) {
	if s == nil {
		return LeaseResult{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return LeaseResult{}, errors.New("coord: store is read-only")
	}
	resource := trimRunes(in.Resource, 200)
	agentID := trimRunes(in.AgentID, 120)
	if resource == "" {
		return LeaseResult{}, errors.New("resource is required")
	}
	if agentID == "" {
		return LeaseResult{}, errors.New("agent_id is required")
	}
	summary := trimRunes(in.Summary, 400)
	branch := trimRunes(in.Branch, 160)
	taskRef := trimRunes(in.TaskRef, 160)
	ownedPaths := normalizeOwnedPaths(in.OwnedPaths)
	if err := memory.ScanSecrets(summary, branch, taskRef, strings.Join(ownedPaths, " ")); err != nil {
		return LeaseResult{}, err
	}

	key := normalizeResourceKey(resource)
	var (
		res       LeaseResult
		needFlush bool
		err       error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		nowUnix := now.Unix()

		raw, gErr := doccodec.GetJSON(s.leaseCol, []byte(key))
		if gErr != nil {
			err = fmt.Errorf("coord: read lease %q: %w", resource, gErr)
			return
		}
		if len(raw) == 0 {
			res = LeaseResult{
				OK:       false,
				Conflict: "LEASE_NOT_FOUND",
				Guidance: fmt.Sprintf("No lease exists for %q. Call agent_lease(action=\"acquire\") first.", resource),
			}
			return
		}
		var rec LeaseRecord
		if dErr := DecodeLeaseRecord(raw, &rec); dErr != nil {
			err = dErr
			return
		}
		rec = hydrateLease(rec, now)

		if rec.State == "released" || rec.State == "overridden" {
			res = LeaseResult{
				OK:             false,
				Conflict:       "LEASE_" + strings.ToUpper(rec.State),
				CurrentHolder:  &rec,
				Guidance:       fmt.Sprintf("Lease on %q is %s; stop writing or re-acquire before proceeding.", rec.Resource, rec.State),
				UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
			}
			return
		}
		if !strings.EqualFold(rec.HolderAgentID, agentID) || (strings.TrimSpace(in.LeaseID) != "" && rec.LeaseID != strings.TrimSpace(in.LeaseID)) {
			res = LeaseResult{
				OK:             false,
				Conflict:       "LEASE_SUPERSEDED",
				CurrentHolder:  &rec,
				Guidance:       fmt.Sprintf("Your lease on %q was superseded by %s (lease_id=%s, fence_token=%d). Stop writing and check agent_message(action=\"inbox\").", rec.Resource, rec.HolderAgentID, rec.LeaseID, rec.FenceToken),
				UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
			}
			return
		}

		nextPaths := rec.OwnedPaths
		if len(ownedPaths) > 0 {
			nextPaths = ownedPaths
		}
		if conflicts := s.findPathConflictsLocked(key, rec.Repo, agentID, nextPaths, now); len(conflicts) > 0 {
			res = LeaseResult{
				OK:                false,
				Renewed:           false,
				Conflict:          "OVERLAPPING_PATH_LEASE",
				ConflictingLeases: conflicts,
				Guidance: fmt.Sprintf(
					"Requested owned_paths overlap with %d active lease(s) in %s. Message the holder(s) or choose disjoint paths before renewing.",
					len(conflicts), rec.Repo,
				),
				UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
			}
			return
		}

		ttl := rec.TTLSec
		if in.TTLSec > 0 {
			ttl = clampLeaseTTL(in.TTLSec)
		}
		rec.State = "active"
		rec.IsStale = false
		rec.TTLSec = ttl
		rec.LastHeartbeatAt = nowUnix
		rec.LastHeartbeatISO = now.Format(time.RFC3339)
		rec.ExpiresAt = nowUnix + ttl
		rec.ExpiresAtISO = now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339)
		rec.HeartbeatCount++
		if summary != "" {
			rec.Summary = summary
		}
		if branch != "" {
			rec.Branch = branch
		}
		if taskRef != "" {
			rec.TaskRef = taskRef
		}
		if len(ownedPaths) > 0 {
			rec.OwnedPaths = ownedPaths
		}
		populateLeaseLowerFields(&rec)

		updated, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			err = mErr
			return
		}
		if pErr := s.putDoc(s.leaseCol, []byte(key), updated); pErr != nil {
			err = pErr
			return
		}
		hydrated := hydrateLease(rec, now)
		res = LeaseResult{
			OK:             true,
			Renewed:        true,
			Lease:          &hydrated,
			UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
		}
		needFlush = true
	}()
	if err != nil {
		return LeaseResult{}, err
	}
	if needFlush {
		if err := s.flushUnlocked(); err != nil {
			return LeaseResult{}, err
		}
	}
	return res, nil
}

// ReleaseLease cleanly releases a lease held by in.AgentID.
func (s *Service) ReleaseLease(_ context.Context, in ReleaseLeaseInput) (LeaseResult, error) {
	if s == nil {
		return LeaseResult{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return LeaseResult{}, errors.New("coord: store is read-only")
	}
	resource := trimRunes(in.Resource, 200)
	agentID := trimRunes(in.AgentID, 120)
	if resource == "" {
		return LeaseResult{}, errors.New("resource is required")
	}
	if agentID == "" {
		return LeaseResult{}, errors.New("agent_id is required")
	}
	reason := trimRunes(in.Reason, 300)
	headSHA := trimRunes(in.HeadSHA, 64)
	if err := memory.ScanSecrets(reason, headSHA); err != nil {
		return LeaseResult{}, err
	}

	key := normalizeResourceKey(resource)
	var (
		res       LeaseResult
		needFlush bool
		err       error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		nowUnix := now.Unix()

		raw, gErr := doccodec.GetJSON(s.leaseCol, []byte(key))
		if gErr != nil {
			err = fmt.Errorf("coord: read lease %q: %w", resource, gErr)
			return
		}
		if len(raw) == 0 {
			res = LeaseResult{
				OK:       false,
				Conflict: "LEASE_NOT_FOUND",
			}
			return
		}
		var rec LeaseRecord
		if dErr := DecodeLeaseRecord(raw, &rec); dErr != nil {
			err = dErr
			return
		}
		rec = hydrateLease(rec, now)
		if rec.State == "released" {
			res = LeaseResult{OK: true, Released: true, Lease: &rec}
			return
		}
		if !strings.EqualFold(rec.HolderAgentID, agentID) || (strings.TrimSpace(in.LeaseID) != "" && rec.LeaseID != strings.TrimSpace(in.LeaseID)) {
			res = LeaseResult{
				OK:            false,
				Conflict:      "NOT_LEASE_HOLDER",
				CurrentHolder: &rec,
				Guidance:      fmt.Sprintf("Lease on %q is held by %s; use agent_lease(action=\"override\", force=true, reason=\"...\") to revoke another agent's lease.", rec.Resource, rec.HolderAgentID),
			}
			return
		}

		rec.State = "released"
		rec.IsStale = false
		rec.ExpiresInSec = 0
		rec.ReleasedAt = nowUnix
		rec.ReleasedAtISO = now.Format(time.RFC3339)
		rec.ReleaseReason = reason
		rec.ReleaseHeadSHA = headSHA

		updated, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			err = mErr
			return
		}
		if pErr := s.putDoc(s.leaseCol, []byte(key), updated); pErr != nil {
			err = pErr
			return
		}
		res = LeaseResult{
			OK:             true,
			Released:       true,
			Lease:          &rec,
			UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
		}
		needFlush = true
	}()
	if err != nil {
		return LeaseResult{}, err
	}
	if needFlush {
		if err := s.flushUnlocked(); err != nil {
			return LeaseResult{}, err
		}
	}
	return res, nil
}

// OverrideLease explicitly takes over or retires an existing lease with an audited reason
// and automatically notifies the displaced holder via agent_messages.
func (s *Service) OverrideLease(_ context.Context, in OverrideLeaseInput) (LeaseResult, error) {
	if s == nil {
		return LeaseResult{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return LeaseResult{}, errors.New("coord: store is read-only")
	}
	resource := trimRunes(in.Resource, 200)
	agentID := trimRunes(in.AgentID, 120)
	reason := trimRunes(in.Reason, 400)
	if resource == "" {
		return LeaseResult{}, errors.New("resource is required")
	}
	if agentID == "" {
		return LeaseResult{}, errors.New("agent_id is required")
	}
	if reason == "" {
		return LeaseResult{}, errors.New("reason is required for lease override (audited)")
	}
	summary := trimRunes(in.Summary, 400)
	repo := trimRunes(in.Repo, 160)
	branch := trimRunes(in.Branch, 160)
	taskRef := trimRunes(in.TaskRef, 160)
	ownedPaths := normalizeOwnedPaths(in.OwnedPaths)
	if err := memory.ScanSecrets(resource, reason, summary, branch, taskRef, strings.Join(ownedPaths, " ")); err != nil {
		return LeaseResult{}, err
	}

	key := normalizeResourceKey(resource)
	ttl := clampLeaseTTL(in.TTLSec)

	var (
		res       LeaseResult
		needFlush bool
		err       error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		nowUnix := now.Unix()

		var existing LeaseRecord
		hasExisting := false
		raw, gErr := doccodec.GetJSON(s.leaseCol, []byte(key))
		if gErr != nil {
			err = fmt.Errorf("coord: read lease %q: %w", resource, gErr)
			return
		}
		if len(raw) > 0 {
			if dErr := DecodeLeaseRecord(raw, &existing); dErr != nil {
				err = fmt.Errorf("coord: decode lease %q: %w", resource, dErr)
				return
			}
			existing = hydrateLease(existing, now)
			hasExisting = true
		}

		if hasExisting && existing.State == "active" && !in.Force {
			res = LeaseResult{
				OK:            false,
				Overridden:    false,
				Conflict:      "OVERRIDE_REQUIRES_FORCE",
				CurrentHolder: &existing,
				Guidance: fmt.Sprintf(
					"Lease on %q is still ACTIVE (held by %s, expires in %ds). Re-call with force=true and an explicit reason to override an actively heartbeating agent.",
					existing.Resource, existing.HolderAgentID, existing.ExpiresInSec,
				),
			}
			return
		}

		var nextFence int64 = 1
		var history []LeaseOverrideEvent
		prevHolder := ""
		prevLeaseID := ""
		prevState := "none"
		if hasExisting {
			nextFence = existing.FenceToken + 1
			history = append(history, existing.OverrideHistory...)
			prevHolder = existing.HolderAgentID
			prevLeaseID = existing.LeaseID
			prevState = existing.State
			if repo == "" {
				repo = existing.Repo
			}
			if taskRef == "" {
				taskRef = existing.TaskRef
			}
		}

		kind := "explicit_override"
		if in.ReleaseOnly {
			kind = "explicit_retire"
		}
		history = append(history, LeaseOverrideEvent{
			Kind:            kind,
			PreviousHolder:  prevHolder,
			PreviousLeaseID: prevLeaseID,
			PreviousState:   prevState,
			OverriddenBy:    agentID,
			Reason:          reason,
			At:              nowUnix,
			AtISO:           now.Format(time.RFC3339),
		})
		if len(history) > maxOverrideHistory {
			history = history[len(history)-maxOverrideHistory:]
		}

		var rec LeaseRecord
		if in.ReleaseOnly {
			rec = existing
			if !hasExisting {
				rec.Resource = resource
				rec.Repo = repo
			}
			rec.FenceToken = nextFence
			rec.State = "overridden"
			rec.IsStale = false
			rec.ExpiresInSec = 0
			rec.ReleasedAt = nowUnix
			rec.ReleasedAtISO = now.Format(time.RFC3339)
			rec.ReleaseReason = fmt.Sprintf("overridden/retired by %s: %s", agentID, reason)
			rec.OverrideHistory = history
		} else {
			rec = LeaseRecord{
				Resource:         resource,
				Repo:             repo,
				LeaseID:          newID("lease", now),
				FenceToken:       nextFence,
				HolderAgentID:    agentID,
				HolderSessionID:  trimRunes(in.SessionID, 120),
				HolderHost:       trimRunes(in.Host, 120),
				Branch:           branch,
				TaskRef:          taskRef,
				Summary:          summary,
				OwnedPaths:       ownedPaths,
				State:            "active",
				TTLSec:           ttl,
				AcquiredAt:       nowUnix,
				AcquiredAtISO:    now.Format(time.RFC3339),
				LastHeartbeatAt:  nowUnix,
				LastHeartbeatISO: now.Format(time.RFC3339),
				ExpiresAt:        nowUnix + ttl,
				ExpiresAtISO:     now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339),
				HeartbeatCount:   1,
				OverrideHistory:  history,
			}
		}
		populateLeaseLowerFields(&rec)

		raw, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			err = mErr
			return
		}
		if inserted, pErr := s.putDocTrack(s.leaseCol, []byte(key), raw); pErr != nil {
			err = pErr
			return
		} else if inserted {
			s.leaseCount.Add(1)
		}
		if prevHolder != "" && !strings.EqualFold(prevHolder, agentID) {
			actionDesc := "overridden and taken over"
			if in.ReleaseOnly {
				actionDesc = "retired/revoked"
			}
			_, _ = s.sendMessageLocked(SendMessageInput{
				FromAgentID: agentID,
				ToAgentID:   prevHolder,
				Subject:     fmt.Sprintf("Lease overridden: %s", resource),
				Body:        fmt.Sprintf("Your lease (%s) on %s was %s by %s (new fence_token=%d). Reason: %s", prevLeaseID, resource, actionDesc, agentID, nextFence, reason),
				Repo:        repo,
				TaskRef:     taskRef,
				Priority:    "urgent",
			})
		}
		hydrated := hydrateLease(rec, now)
		res = LeaseResult{
			OK:             true,
			Acquired:       !in.ReleaseOnly,
			Released:       in.ReleaseOnly,
			Overridden:     true,
			PreviousHolder: prevHolder,
			Lease:          &hydrated,
			UnreadMessages: s.countUnreadLocked(agentID, nowUnix),
		}
		needFlush = true
	}()
	if err != nil {
		return LeaseResult{}, err
	}
	if needFlush {
		if err := s.flushUnlocked(); err != nil {
			return LeaseResult{}, err
		}
	}
	return res, nil
}

// InspectLease returns the current hydrated lease record for resource, or nil if none.
func (s *Service) InspectLease(_ context.Context, resource string) (*LeaseRecord, error) {
	if s == nil || s.leaseCol == nil {
		return nil, nil
	}
	key := normalizeResourceKey(resource)
	if key == "" {
		return nil, errors.New("resource is required")
	}
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, nil
	}
	raw, err := doccodec.GetJSON(s.leaseCol, []byte(key))
	now := s.now()
	s.mu.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("coord: read lease %q: %w", resource, err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var rec LeaseRecord
	if err := DecodeLeaseRecord(raw, &rec); err != nil {
		return nil, err
	}
	hydrated := hydrateLease(rec, now)
	return &hydrated, nil
}

// ListLeases returns leases matching f, with live active/stale state hydrated against now.
func (s *Service) ListLeases(_ context.Context, f LeaseFilter) []LeaseRecord {
	if s == nil || s.leaseCol == nil {
		return nil
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	repoLower := strings.ToLower(strings.TrimSpace(f.Repo))
	agentLower := strings.ToLower(strings.TrimSpace(f.AgentID))
	statusLower := strings.ToLower(strings.TrimSpace(f.Status))
	queryLower := strings.ToLower(strings.TrimSpace(f.Query))
	if statusLower == "" {
		statusLower = "open"
	}

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil
	}
	now := s.now()

	var idSets [][][]byte
	var usedIdx []string
	canUseNormalized := !s.readOnly || (collectionHasIndex(s.leaseCol, "repo_lower") && collectionHasIndex(s.leaseCol, "holder_lower"))
	if canUseNormalized {
		if repoLower != "" {
			if ids, err := s.leaseCol.FindByIndexValue("repo_lower", repoLower); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "repo_lower")
			}
		}
		if agentLower != "" {
			if ids, err := s.leaseCol.FindByIndexValue("holder_lower", agentLower); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "holder_lower")
			}
		}
	}
	switch statusLower {
	case "open", "active", "stale":
		// Open/stale leases are persisted with state="active" until release/override;
		// hydrateLease computes live staleness from expires_at.
		activeIDs, err1 := s.leaseCol.FindByIndexValue("state", "active")
		staleIDs, err2 := s.leaseCol.FindByIndexValue("state", "stale")
		if err1 == nil && err2 == nil {
			idSets = append(idSets, unionIDSets(activeIDs, staleIDs))
			usedIdx = append(usedIdx, "state")
		}
	case "released", "overridden":
		if ids, err := s.leaseCol.FindByIndexValue("state", statusLower); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "state")
		}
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

	var out []LeaseRecord
	for _, rec := range candidates {
		rec = hydrateLease(rec, now)
		if repoLower != "" && strings.ToLower(rec.Repo) != repoLower {
			continue
		}
		if agentLower != "" && strings.ToLower(rec.HolderAgentID) != agentLower {
			continue
		}
		switch statusLower {
		case "all":
		case "open":
			if rec.State != "active" && rec.State != "stale" {
				continue
			}
		default:
			if rec.State != statusLower {
				continue
			}
		}
		if queryLower != "" {
			hay := strings.ToLower(rec.Resource + " " + rec.Repo + " " + rec.HolderAgentID + " " + rec.Branch + " " + rec.TaskRef + " " + rec.Summary + " " + strings.Join(rec.OwnedPaths, " "))
			if !strings.Contains(hay, queryLower) {
				continue
			}
		}
		out = append(out, rec)
	}

	stateRank := func(st string) int {
		switch st {
		case "active":
			return 0
		case "stale":
			return 1
		case "overridden":
			return 2
		default:
			return 3
		}
	}
	sort.Slice(out, func(i, j int) bool {
		ri, rj := stateRank(out[i].State), stateRank(out[j].State)
		if ri != rj {
			return ri < rj
		}
		if out[i].LastHeartbeatAt != out[j].LastHeartbeatAt {
			return out[i].LastHeartbeatAt > out[j].LastHeartbeatAt
		}
		return out[i].Resource < out[j].Resource
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// RecordTurn persists a standalone activity turn (used when ControlStore is not present).
func (s *Service) RecordTurn(_ context.Context, in TurnInput) (TurnRecord, error) {
	if s == nil {
		return TurnRecord{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return TurnRecord{}, errors.New("coord: store is read-only")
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

	status := strings.ToLower(strings.TrimSpace(in.Status))
	switch status {
	case "working", "blocked", "done", "failed", "idle":
	default:
		status = "working"
	}

	var (
		rec TurnRecord
		err error
	)
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		rec = TurnRecord{
			ID:           newID("turn", now),
			AgentID:      agentID,
			SessionID:    sessionID,
			Host:         trimRunes(in.Host, 120),
			Repo:         trimRunes(in.Repo, 160),
			TaskRef:      trimRunes(in.TaskRef, 160),
			Branch:       trimRunes(in.Branch, 160),
			HeadSHA:      trimRunes(in.HeadSHA, 64),
			Status:       status,
			Summary:      summary,
			ToolsUsed:    capStringSlice(in.ToolsUsed, 24, 80),
			FilesTouched: capStringSlice(in.FilesTouched, 40, 240),
			NextAction:   trimRunes(in.NextAction, 300),
			CreatedAt:    now.Unix(),
			CreatedAtISO: now.Format(time.RFC3339),
		}
		raw, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			err = mErr
			return
		}
		if _, iErr := s.insertDoc(s.turnCol, []byte(rec.ID), raw); iErr != nil {
			err = fmt.Errorf("coord: insert turn: %w", iErr)
			return
		}
		s.turnCount.Add(1)
	}()
	if err != nil {
		return TurnRecord{}, err
	}
	if err := s.flushUnlocked(); err != nil {
		return rec, err
	}

	s.TouchPresencePassive(TouchPresenceInput{
		AgentID:   rec.AgentID,
		SessionID: rec.SessionID,
		Host:      rec.Host,
		Repo:      rec.Repo,
		Branch:    rec.Branch,
		TaskRef:   rec.TaskRef,
		Status:    rec.Status,
		Summary:   rec.Summary,
		LastTool:  "register_turn",
		IncTurns:  true,
	})
	return rec, nil
}

// ListTurnsAndSessions returns recent turns and per-session summaries from coord_turns.
func (s *Service) ListTurnsAndSessions(repo, agentID, status string, sinceMinutes, limit int) ([]SessionSummary, []TurnRecord) {
	if s == nil || s.turnCol == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	repoLower := strings.ToLower(strings.TrimSpace(repo))
	agentLower := strings.ToLower(strings.TrimSpace(agentID))
	statusLower := strings.ToLower(strings.TrimSpace(status))

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return nil, nil
	}
	var cutoff int64
	if sinceMinutes > 0 {
		cutoff = s.now().Add(-time.Duration(sinceMinutes) * time.Minute).Unix()
	}

	var turns []TurnRecord
	sessMap := make(map[string]*SessionSummary)
	_ = forEachDoc(s.turnCol, func(_, doc []byte) error {
		var rec TurnRecord
		if err := DecodeTurnRecord(doc, &rec); err != nil {
			return nil
		}
		if cutoff > 0 && rec.CreatedAt < cutoff {
			return nil
		}
		if repoLower != "" && strings.ToLower(rec.Repo) != repoLower {
			return nil
		}
		if agentLower != "" && strings.ToLower(rec.AgentID) != agentLower {
			return nil
		}
		if statusLower != "" && strings.ToLower(rec.Status) != statusLower {
			return nil
		}
		turns = append(turns, rec)

		sk := strings.ToLower(rec.AgentID) + "|" + rec.SessionID
		ss := sessMap[sk]
		if ss == nil {
			ss = &SessionSummary{
				AgentID:   rec.AgentID,
				SessionID: rec.SessionID,
			}
			sessMap[sk] = ss
		}
		ss.TurnCount++
		if rec.CreatedAt >= ss.LastSeenAt {
			ss.LastSeenAt = rec.CreatedAt
			ss.LastSeenISO = rec.CreatedAtISO
			ss.Host = rec.Host
			ss.Repo = rec.Repo
			ss.Branch = rec.Branch
			ss.TaskRef = rec.TaskRef
			ss.Status = rec.Status
			ss.Summary = rec.Summary
			ss.NextAction = rec.NextAction
			ss.FilesTouched = rec.FilesTouched
		}
		return nil
	})
	s.mu.RUnlock()

	sort.Slice(turns, func(i, j int) bool {
		if turns[i].CreatedAt != turns[j].CreatedAt {
			return turns[i].CreatedAt > turns[j].CreatedAt
		}
		return turns[i].ID > turns[j].ID
	})
	if len(turns) > limit {
		turns = turns[:limit]
	}

	sessions := make([]SessionSummary, 0, len(sessMap))
	for _, ss := range sessMap {
		sessions = append(sessions, *ss)
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].LastSeenAt > sessions[j].LastSeenAt
	})
	return sessions, turns
}
