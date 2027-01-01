package coord

import (
	"bytes"
	"container/heap"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	randv2 "math/rand/v2"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

const (
	ColAgentMessages  = "agent_messages"
	ColAgentLeases    = "agent_leases"
	ColCoordTurns     = "coord_turns"
	ColComputeHosts   = "compute_hosts"
	ColComputeLeases  = "compute_leases"
	ColComputeWaiters = "compute_waiters"

	DefaultLeaseTTLSec   = 1800       // 30 minutes
	MinLeaseTTLSec       = 15         // 15 seconds
	MaxLeaseTTLSec       = 24 * 3600  // 24 hours
	DefaultMessageTTLSec = 7 * 86400  // 7 days
	MaxMessageTTLSec     = 30 * 86400 // 30 days
	maxOverrideHistory   = 20

	leaseAutoRenewThrottleSec = 60  // at most 1 passive renewal write per 60s per agent
	leaseMinAutoLifecycleTTL  = 120 // skip passive auto-renew & expiry pings for tiny test leases
	leaseMonitorAgentID       = "treedb-lease-monitor"
)

// SendMessageInput is the request payload for agent_message(action="send").
type SendMessageInput struct {
	FromAgentID           string `json:"from_agent_id"`
	FromSessionID         string `json:"from_session_id,omitempty"`
	ToAgentID             string `json:"to_agent_id"` // target agent ID, "*" or "all" for broadcast, or topic
	Subject               string `json:"subject,omitempty"`
	Body                  string `json:"body"`
	Truncated             bool   `json:"-"`
	OriginalRunes         int    `json:"-"`
	Repo                  string `json:"repo,omitempty"`
	TaskRef               string `json:"task_ref,omitempty"`
	ThreadID              string `json:"thread_id,omitempty"`
	Priority              string `json:"priority,omitempty"` // normal | high | urgent
	TTLSec                int64  `json:"ttl_sec,omitempty"`
	ExpectedCanonicalRepo string `json:"expected_canonical_repo,omitempty"`
}

// ErrCanonicalRepoMismatch is returned when SendMessageInput.ExpectedCanonicalRepo
// does not match the server's current canonical resolution for SendMessageInput.Repo.
var ErrCanonicalRepoMismatch = errors.New("coord: canonical repository mismatch")

// CanonicalRepoMismatchError carries both the caller-confirmed canonical repo
// and the server's current canonical resolution.
type CanonicalRepoMismatchError struct {
	Expected string
	Actual   string
}

func (e *CanonicalRepoMismatchError) Error() string {
	return fmt.Sprintf("coord: repository %q now resolves to %q (expected %q)", e.Expected, e.Actual, e.Expected)
}

func (e *CanonicalRepoMismatchError) Unwrap() error {
	return ErrCanonicalRepoMismatch
}

// MessageRecord is a persisted agent-to-agent message stored in TreeDB.
type MessageRecord struct {
	ID                 string           `json:"id"`
	FromAgentID        string           `json:"from_agent_id"`
	FromLower          string           `json:"from_lower,omitempty"`
	FromSessionID      string           `json:"from_session_id,omitempty"`
	FromSessionLower   string           `json:"from_session_lower,omitempty"`
	ToAgentID          string           `json:"to_agent_id"`
	ToLower            string           `json:"to_lower,omitempty"`
	ToSessionID        string           `json:"to_session_id,omitempty"`
	ToSessionLower     string           `json:"to_session_lower,omitempty"`
	Broadcast          bool             `json:"broadcast,omitempty"`
	RecipientIDKeys    []string         `json:"recipient_id_keys,omitempty"`
	Subject            string           `json:"subject,omitempty"`
	Body               string           `json:"body"`
	Truncated          bool             `json:"truncated,omitempty"`
	OriginalRunes      int              `json:"original_runes,omitempty"`
	Repo               string           `json:"repo,omitempty"`
	RepoLower          string           `json:"repo_lower,omitempty"`
	RepoEmpty          bool             `json:"repo_empty,omitempty"`
	TaskRef            string           `json:"task_ref,omitempty"`
	ThreadID           string           `json:"thread_id,omitempty"`
	ThreadLower        string           `json:"thread_lower,omitempty"`
	Priority           string           `json:"priority"`
	CreatedAt          int64            `json:"created_at"`
	CreatedAtISO       string           `json:"created_at_iso"`
	ExpiresAt          int64            `json:"expires_at"`
	ExpiresAtISO       string           `json:"expires_at_iso"`
	AckBy              map[string]int64 `json:"ack_by,omitempty"`
	AckBySession       map[string]int64 `json:"ack_by_session,omitempty"`
	AckCount           int              `json:"ack_count"`
	Unread             bool             `json:"unread,omitempty"`
	DeliveredBy        map[string]int64 `json:"delivered_by,omitempty"`
	DeliveredBySession map[string]int64 `json:"delivered_by_session,omitempty"`
	DeliveredCount     int              `json:"delivered_count,omitempty"`
	PushedLiveTo       []string         `json:"pushed_live_to,omitempty"`
	PushedLiveCount    int              `json:"pushed_live_count,omitempty"`
	DeliveryMode       string           `json:"delivery_mode,omitempty"` // live_push | piggyback | queued
}

// InboxOptions filters agent_message(action="inbox").
type InboxOptions struct {
	AgentID          string `json:"agent_id"`
	SessionID        string `json:"session_id,omitempty"`
	Repo             string `json:"repo,omitempty"`
	TaskRef          string `json:"task_ref,omitempty"`
	ThreadID         string `json:"thread_id,omitempty"`
	Priority         string `json:"priority,omitempty"`
	AfterID          string `json:"after_id,omitempty"`
	OldestFirst      bool   `json:"oldest_first,omitempty"`
	UnreadOnly       *bool  `json:"unread_only,omitempty"` // default true
	UndeliveredOnly  bool   `json:"undelivered_only,omitempty"`
	IncludeExpired   bool   `json:"include_expired,omitempty"`
	IncludeEmptyRepo bool   `json:"include_empty_repo,omitempty"`
	SkipUnreadCount  bool   `json:"skip_unread_count,omitempty"`
	Limit            int    `json:"limit,omitempty"`
}

// InboxResponse is returned by Inbox.
type InboxResponse struct {
	AgentID     string          `json:"agent_id"`
	UnreadCount int             `json:"unread_count"`
	Messages    []MessageRecord `json:"messages"`
}

// MessageListOptions filters ListMessages and ListMessagesPage (owner dashboard / fleet inspection).
type MessageListOptions struct {
	AgentID              string
	Sender               string
	Participant          string
	BroadcastOnly        bool
	Repo                 string
	RepoEmptyOnly        bool
	TaskRef              string
	ThreadID             string
	Priority             string
	Query                string
	SinceUnix            int64
	IncludeExpired       bool
	ExcludeSessionPinned bool
	PreserveRoot         bool
	ExcludeRoot          bool
	BeforeCreatedAt      int64
	BeforeID             string
	Offset               int
	Limit                int
}

// MessageListPage is a paginated slice of messages returned by ListMessagesPage.
type MessageListPage struct {
	Messages              []MessageRecord `json:"messages"`
	Total                 int             `json:"total"`
	Offset                int             `json:"offset"`
	Limit                 int             `json:"limit"`
	HasMore               bool            `json:"has_more"`
	RepoSamples           []MessageRecord `json:"repo_samples,omitempty"`
	RepoDiscoveryComplete *bool           `json:"repo_discovery_complete,omitempty"`
}

// ErrInvalidThreadDiscovery is returned when DiscoverThreadMessages is called
// with invalid or conflicting filter parameters (e.g. missing thread_id, non-zero
// offset, or an explicit repo/no_repo scope).
var ErrInvalidThreadDiscovery = errors.New("coord: invalid thread repo discovery options")

// AckInput marks one or more messages read by AgentID.
type AckInput struct {
	AgentID    string   `json:"agent_id"`
	SessionID  string   `json:"session_id,omitempty"`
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
	ExpiryNotifiedAt int64                `json:"expiry_notified_at,omitempty"`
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
	Resource  string `json:"resource"`
	AgentID   string `json:"agent_id"`
	LeaseID   string `json:"lease_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Reason    string `json:"reason,omitempty"`
	HeadSHA   string `json:"head_sha,omitempty"`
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

	// The lease that the caller has seen, both optional. When the resource has another one by now, or
	// when this one has ended, nothing changes and the result is a LEASE_CHANGED conflict.
	// An empty value is an error: it must not turn the check off.
	ExpectedLeaseID    *string `json:"expected_lease_id,omitempty"`
	ExpectedFenceToken *int64  `json:"expected_fence_token,omitempty"`
}

// leaseChanged says whether a lease is not, or not any more, the open one that the caller has seen.
func (in OverrideLeaseInput) leaseChanged(rec LeaseRecord, exists bool) bool {
	if in.ExpectedLeaseID == nil && in.ExpectedFenceToken == nil {
		return false
	}
	return !exists || (rec.State != "active" && rec.State != "stale") ||
		(in.ExpectedLeaseID != nil && rec.LeaseID != strings.TrimSpace(*in.ExpectedLeaseID)) ||
		(in.ExpectedFenceToken != nil && rec.FenceToken != *in.ExpectedFenceToken)
}

// LeaseFilter filters ListLeases queries.
type LeaseFilter struct {
	Repo         string `json:"repo,omitempty"`
	AgentID      string `json:"agent_id,omitempty"`
	Status       string `json:"status,omitempty"` // active | stale | open (active+stale) | released | overridden | all
	Query        string `json:"query,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	ExcludeStale bool   `json:"exclude_stale,omitempty"` // omit stale rows from open results while still counting them in ListLeasesWithStaleCount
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

// TurnRecord is a persisted activity turn in coord_turns.
type TurnRecord struct {
	ID           string   `json:"id"`
	AgentID      string   `json:"agent_id"`
	SessionID    string   `json:"session_id"`
	Host         string   `json:"host,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	RepoLower    string   `json:"repo_lower,omitempty"`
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

const maxPendingLiveDelivered = 4096

type liveDeliveryMarker struct {
	expiresAt int64
	byAgent   map[string]int64
	bySession map[string]int64
}

// Service implements durable agent messaging, cooperative heartbeat leases,
// override auditing, and standalone activity tracking on top of TreeDB collections.
type Service struct {
	manager                        *collections.CollectionManager
	flushFn                        func() error
	prGatePutMarkerFn              func(key, raw []byte) error
	markDeliveredPutFn             func(key, raw []byte) error
	rollbackPutFn                  func(key, raw []byte) error
	flushManagerFn                 func() error
	inboxDecodedCount              atomic.Int64
	inboxIndexVisitedCount         atomic.Int64
	waitBeforeClaimFn              func()
	waitBeforeClaimMsgsFn          func([]MessageRecord)
	waitBeforeLiveRecvFn           func()
	waitAfterInboxFn               func()
	deliveryRollbackCh             chan struct{}
	deliveryRollbackGen            uint64
	deliveryRollbackEvictedGen     uint64
	deliveryRollbackGenByTarget    map[claimedDeliveryTarget]uint64
	inFlightClaims                 map[claimedDeliveryTarget]map[string]inFlightClaimEntry
	inFlightWaitCh                 map[claimedDeliveryTarget]chan struct{}
	pendingClaimRollbacks          map[claimedDeliveryTarget]map[string]struct{}
	activeSSEClaims                int
	pendingLiveDelivered           map[string]liveDeliveryMarker
	pendingLiveDeliveredRecipients int
	readOnly                       bool

	msgCol                            *collections.Collection
	recipientIDKeysBackfillIncomplete atomic.Bool
	leaseCol                          *collections.Collection
	turnCol                           *collections.Collection
	presenceCol                       *collections.Collection
	computeHostCol                    *collections.Collection
	computeLeaseCol                   *collections.Collection
	computeWaiterCol                  *collections.Collection
	ratingCol                         *collections.Collection // nil until the first rating

	computePressure                 map[string]ComputePressureSnapshot
	computeShadows                  map[string][]computeShadowEntry
	computeProbeHealth              map[string]computeProbeHealthState
	lastTerminalComputeLeasePruneAt int64
	waiterSeq                       int64

	broker   *pushBroker
	presence *presenceState

	closeMu              sync.RWMutex  // RLock for flushes; Lock ONLY for Close()
	flushMu              sync.Mutex    // serializes flushFn() / manager.FlushAll() outside s.mu
	presenceWriteMu      sync.Mutex    // serializes agent_presence mutations across upsertPresence / PruneStalePresence
	mu                   sync.RWMutex  // guards in-memory state & atomic RMW mutations; NEVER held across disk flush
	writeFence           *sync.RWMutex // optional external writer-only fence (RLock around collection mutations / manager-only flush)
	exclusiveWriteLocker func() func() // optional exclusive external write locker (e.g., ControlStore.writeMu.Lock/Unlock)
	closed               bool          // mutated only under closeMu.Lock() + mu.Lock()
	nowFn                func() time.Time
	stats                indexStatsTracker
	msgCount             atomic.Int64
	mutationTracker      atomic.Pointer[func() func()]
	leaseCount           atomic.Int64
	turnCount            atomic.Int64
	presenceCount        atomic.Int64
	repoCanonicalizer    atomic.Pointer[func(string) string]
	repoAliasesResolver  atomic.Pointer[func(string) []string]

	leaseRenewMu       sync.Mutex
	lastLeaseAutoRenew map[string]int64

	testReadMessageErr          func(id []byte) error
	testCorruptTemplatePayload  func(id []byte) bool
	testAfterCreatedAtCountHook func()
	testOnCreatedAtRangeScan    func()
	testOnRetainedCandidates    func(n int)
	testOnIndexPostingVisit     func(index string)
	testPostingCursorErr        func(index string, visits int) error
	testOnStreamPass            func()
	testOnSelectorMaterialize   func(n int)
	testMaxIndexedCandidates    int
	testMaxTimeOrderSelectorIDs int
	testSelectionWindowCap      int
	testDiscoverMaxScanRows     int
	testDiscoverMaxRepos        int
	testOnFallbackRawRow        func()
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

// SetExclusiveWriteLocker registers an optional exclusive external write locker
// (such as ControlStore.writeMu.Lock/Unlock) used when escalating retriable
// buffered-root conflicts without blocking dashboard readers. Must be called
// during setup before concurrent operations start.
func (s *Service) SetExclusiveWriteLocker(fn func() func()) {
	if s == nil {
		return
	}
	s.exclusiveWriteLocker = fn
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

func (s *Service) lockWriteExclusive() func() {
	if s == nil {
		return func() {}
	}
	// Acquire closeMu.RLock -> exclusiveWriteLocker (or writeFence.Lock) -> mu.Lock
	// in strict lock order so escalated retries never deadlock against Close() or
	// CompactIfNeeded() and never block dashboard readers.
	s.closeMu.RLock()
	var unlockExt func()
	if s.exclusiveWriteLocker != nil {
		unlockExt = s.exclusiveWriteLocker()
	} else if s.writeFence != nil {
		s.writeFence.Lock()
		unlockExt = s.writeFence.Unlock
	}
	s.mu.Lock()
	return func() {
		s.mu.Unlock()
		if unlockExt != nil {
			unlockExt()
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

// SetRepoCanonicalizer registers a thread-safe function that maps any repository
// alias/spelling to its canonical repository name (returning "" for empty input).
func (s *Service) SetRepoCanonicalizer(fn func(string) string) {
	if s == nil {
		return
	}
	if fn == nil {
		s.repoCanonicalizer.Store(nil)
		return
	}
	s.repoCanonicalizer.Store(&fn)
}

// SetRepoAliasesResolver registers a thread-safe function that returns all known
// spellings (canonical name + aliases) for a repository so indexed TreeDB queries
// union canonical and legacy alias records without full scans.
func (s *Service) SetRepoAliasesResolver(fn func(string) []string) {
	if s == nil {
		return
	}
	if fn == nil {
		s.repoAliasesResolver.Store(nil)
		return
	}
	s.repoAliasesResolver.Store(&fn)
}

func (s *Service) canonicalizeRepo(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if s != nil {
		if fnPtr := s.repoCanonicalizer.Load(); fnPtr != nil && *fnPtr != nil {
			if canon := strings.TrimSpace((*fnPtr)(trimmed)); canon != "" {
				return canon
			}
		}
	}
	return trimmed
}

func (s *Service) repoMatchKeys(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	canon := s.canonicalizeRepo(trimmed)
	seen := make(map[string]struct{}, 4)
	out := make([]string, 0, 4)
	add := func(v string) {
		low := strings.ToLower(strings.TrimSpace(v))
		if low == "" {
			return
		}
		if _, dup := seen[low]; dup {
			return
		}
		seen[low] = struct{}{}
		out = append(out, low)
	}
	add(canon)
	add(trimmed)
	if s != nil {
		if fnPtr := s.repoAliasesResolver.Load(); fnPtr != nil && *fnPtr != nil {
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

func (s *Service) repoMatchesKeys(recordRepo string, matchKeys []string) bool {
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
	if canonLow := strings.ToLower(s.canonicalizeRepo(recordRepo)); canonLow != "" && canonLow != recLow {
		for _, k := range matchKeys {
			if canonLow == k {
				return true
			}
		}
	}
	return false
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

// SetMessageReadErrorHookForTest injects a per-document storage read error on the
// indexed message read path (intended for tests verifying strict store error propagation).
func (s *Service) SetMessageReadErrorHookForTest(fn func(id []byte) error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.testReadMessageErr = fn
}

// SetIndexPostingErrorHookForTest injects an index-scan error on the indexed
// message query path (intended for tests verifying strict store error propagation).
func (s *Service) SetIndexPostingErrorHookForTest(fn func(index string, visits int) error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.testPostingCursorErr = fn
}

// SetCorruptTemplatePayloadForTest injects deterministic TemplateV1 payload
// corruption for matching message IDs (intended for tests only).
func (s *Service) SetCorruptTemplatePayloadForTest(fn func(id []byte) bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.testCorruptTemplatePayload = fn
}

// SetThreadDiscoveryCapsForTest overrides the row-scan and distinct-repo caps used
// by DiscoverThreadMessages (intended for deterministic cap-exhaustion tests).
func (s *Service) SetThreadDiscoveryCapsForTest(maxScanRows, maxRepos int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.testDiscoverMaxScanRows = maxScanRows
	s.testDiscoverMaxRepos = maxRepos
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
				{Name: "to_session_lower", Field: "to_session_lower", ValueType: collections.IndexValueString},
				{Name: "from_agent_id", Field: "from_agent_id", ValueType: collections.IndexValueString},
				{Name: "from_lower", Field: "from_lower", ValueType: collections.IndexValueString},
				{Name: "broadcast", Field: "broadcast", ValueType: collections.IndexValueBool},
				{Name: "recipient_id_keys", Field: "recipient_id_keys", ValueType: collections.IndexValueString, MultiKey: true},
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
				{Name: "repo_empty", Field: "repo_empty", ValueType: collections.IndexValueBool},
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
				{Name: "lease_id", Field: "lease_id", ValueType: collections.IndexValueString},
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
				{Name: "repo_lower", Field: "repo_lower", ValueType: collections.IndexValueString},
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
				{Name: "session_lower", Field: "session_lower", ValueType: collections.IndexValueString},
				{Name: "status", Field: "status", ValueType: collections.IndexValueString},
				{Name: "last_seen_at", Field: "last_seen_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColComputeHosts,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "kind", Field: "kind", ValueType: collections.IndexValueString},
				{Name: "status", Field: "status", ValueType: collections.IndexValueString},
			},
		},
		{
			Name: ColComputeLeases,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "host_id", Field: "host_id", ValueType: collections.IndexValueString},
				{Name: "holder_lower", Field: "holder_lower", ValueType: collections.IndexValueString},
				{Name: "state", Field: "state", ValueType: collections.IndexValueString},
				{Name: "expires_at", Field: "expires_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColComputeWaiters,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "agent_lower", Field: "agent_lower", ValueType: collections.IndexValueString},
				{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
				{Name: "expires_at", Field: "expires_at", ValueType: collections.IndexValueInt64},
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
	s.computeHostCol = opened[ColComputeHosts]
	s.computeLeaseCol = opened[ColComputeLeases]
	s.computeWaiterCol = opened[ColComputeWaiters]
	if err := s.openRunRatings(); err != nil {
		return err
	}
	if s.computePressure == nil {
		s.computePressure = make(map[string]ComputePressureSnapshot)
	}
	if s.computeShadows == nil {
		s.computeShadows = make(map[string][]computeShadowEntry)
	}
	if s.computeProbeHealth == nil {
		s.computeProbeHealth = make(map[string]computeProbeHealthState)
	}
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
	if errors.Is(err, collections.ErrConcurrentMutation) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "concurrent modification detected during ordered root publish") ||
		strings.Contains(msg, "concurrent modification detected during ordered root group publish") ||
		strings.Contains(msg, "durable-root candidate base changed:") ||
		strings.Contains(msg, "buffered root base mismatch")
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
	if s != nil && s.flushManagerFn != nil {
		return s.flushManagerFn()
	}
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

// ReadOnly reports whether the coordination service is backed by a read-only store.
func (s *Service) ReadOnly() bool {
	return s != nil && s.readOnly
}

func newID(prefix string, now time.Time) string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s_%016x_%s", prefix, now.UTC().UnixNano(), hex.EncodeToString(rnd[:]))
}

// MessageCursorAt returns a monotonic message-ID floor cursor for now.
// Any message generated at or after now has ID > MessageCursorAt(now), while
// messages generated before now have ID <= MessageCursorAt(now).
func MessageCursorAt(now time.Time) string {
	ns := now.UTC().UnixNano()
	if ns <= 0 {
		return "msg_0000000000000000_00000000"
	}
	return fmt.Sprintf("msg_%016x_ffffffff", ns-1)
}

// MessageCursor returns a monotonic message-ID floor cursor for the service's current clock.
func (s *Service) MessageCursor() string {
	now := time.Now().UTC()
	if s != nil {
		s.mu.RLock()
		fn := s.nowFn
		s.mu.RUnlock()
		if fn != nil {
			now = fn().UTC()
		}
	}
	return MessageCursorAt(now)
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

// NormalizeResourceKey returns the canonical lowercase trimmed key for a lease resource.
func NormalizeResourceKey(resource string) string {
	return normalizeResourceKey(resource)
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

// scanMessageDocsLocked performs a message-specific full scan of s.msgCol using
// ScanDocumentsAfterFunc + doccodec.Reader, charging every raw row against maxRows
// (unlimited when <= 0) before TemplateV1 materialization and routing single-record
// materialization errors to onMaterializeErr. Caller must hold s.mu.RLock().
func (s *Service) scanMessageDocsLocked(
	ctx context.Context,
	maxRows int,
	onMaterializeErr func(id []byte, err error) error,
	fn func(id, doc []byte) error,
) (bool, error) {
	if s.msgCol == nil {
		return false, nil
	}
	singleSnapshot := maxRows > 0
	pageSize := 4096
	if singleSnapshot {
		pageSize = maxRows + 1
	}
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		emitted := false
		seen := 0
		truncated := false
		err = func() error {
			reader, rErr := doccodec.NewReader(s.msgCol)
			if rErr != nil {
				return rErr
			}
			defer reader.Close()
			var afterID []byte
			for {
				var lastID []byte
				more, sErr := s.msgCol.ScanDocumentsAfterFunc(afterID, pageSize, func(rec collections.DocumentRecord) (bool, error) {
					if cErr := ctx.Err(); cErr != nil {
						return false, cErr
					}
					if maxRows > 0 && seen >= maxRows {
						truncated = true
						return false, errStopThreadDiscover
					}
					seen++
					emitted = true
					if s.testOnFallbackRawRow != nil {
						s.testOnFallbackRawRow()
					}
					lastID = append(lastID[:0], rec.ID...)
					rawDoc := rec.Document
					if s.testCorruptTemplatePayload != nil && s.testCorruptTemplatePayload(rec.ID) {
						rawDoc = []byte("TD1D\xff\xff\xff\xff")
					}
					doc, mErr := reader.JSON(rawDoc)
					if mErr != nil {
						if onMaterializeErr != nil {
							if hErr := onMaterializeErr(rec.ID, mErr); hErr != nil {
								return false, hErr
							}
							return true, nil
						}
						return false, mErr
					}
					if fErr := fn(rec.ID, doc); fErr != nil {
						return false, fErr
					}
					return true, nil
				})
				if errors.Is(sErr, errStopThreadDiscover) {
					return nil
				}
				if sErr != nil {
					return sErr
				}
				if singleSnapshot {
					if more {
						truncated = true
					}
					return nil
				}
				if !more || len(lastID) == 0 {
					return nil
				}
				afterID = append(afterID[:0], lastID...)
			}
		}()
		if err == nil || emitted || !isRetriableRootPublishErr(err) {
			return truncated, err
		}
		time.Sleep(time.Duration(1<<min(attempt, 6)) * time.Microsecond)
	}
	return false, err
}

func retryBackoff(attempt int) time.Duration {
	base := time.Duration(1<<min(attempt, 6)) * 100 * time.Microsecond
	jitter := time.Duration(randv2.Int64N(int64(base/2) + int64(50*time.Microsecond)))
	return base + jitter
}

func (s *Service) reopenCollectionLocked(col *collections.Collection) *collections.Collection {
	if s == nil || s.manager == nil || col == nil {
		return col
	}
	var name string
	switch col {
	case s.msgCol:
		name = ColAgentMessages
	case s.leaseCol:
		name = ColAgentLeases
	case s.turnCol:
		name = ColCoordTurns
	case s.presenceCol:
		name = ColAgentPresence
	case s.computeHostCol:
		name = ColComputeHosts
	case s.computeLeaseCol:
		name = ColComputeLeases
	case s.computeWaiterCol:
		name = ColComputeWaiters
	case s.ratingCol:
		name = ColRunRatings
	default:
		return col
	}
	reopened, err := s.manager.OpenCollection(name)
	if err != nil || reopened == nil {
		return col
	}
	switch name {
	case ColAgentMessages:
		s.msgCol = reopened
	case ColAgentLeases:
		s.leaseCol = reopened
	case ColCoordTurns:
		s.turnCol = reopened
	case ColAgentPresence:
		s.presenceCol = reopened
	case ColComputeHosts:
		s.computeHostCol = reopened
	case ColComputeLeases:
		s.computeLeaseCol = reopened
	case ColComputeWaiters:
		s.computeWaiterCol = reopened
	case ColRunRatings:
		s.ratingCol = reopened
	}
	return reopened
}

func (s *Service) putDoc(col *collections.Collection, key []byte, raw []byte) error {
	_, err := s.putDocTrack(col, key, raw)
	return err
}

func (s *Service) putDocTrack(col *collections.Collection, key []byte, raw []byte) (inserted bool, err error) {
	for attempt := 0; attempt < 16; attempt++ {
		if attempt > 0 {
			col = s.reopenCollectionLocked(col)
		}
		inserted, err = doccodec.UpsertJSON(col, key, raw)
		if err == nil || !isRetriableRootPublishErr(err) {
			return inserted, err
		}
		time.Sleep(retryBackoff(attempt))
	}
	return inserted, err
}

func (s *Service) insertDoc(col *collections.Collection, key []byte, raw []byte) ([]byte, error) {
	var id []byte
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		if attempt > 0 {
			col = s.reopenCollectionLocked(col)
		}
		id, err = doccodec.InsertJSON(col, key, raw)
		if err == nil || !isRetriableRootPublishErr(err) {
			return id, err
		}
		time.Sleep(retryBackoff(attempt))
	}
	return id, err
}

func (s *Service) deleteDoc(col *collections.Collection, key []byte) (bool, error) {
	var deleted bool
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		if attempt > 0 {
			col = s.reopenCollectionLocked(col)
		}
		deleted, err = col.DeleteDocument(key)
		if err == nil || !isRetriableRootPublishErr(err) {
			return deleted, err
		}
		time.Sleep(retryBackoff(attempt))
	}
	return deleted, err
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
// SetMutationTracker registers an optional begin/end tracker invoked around
// mutating coordination operations so background maintenance can observe
// in-flight writes and post-write quiet windows from any caller.
func (s *Service) SetMutationTracker(begin func() func()) {
	if s == nil {
		return
	}
	if begin == nil {
		s.mutationTracker.Store(nil)
		return
	}
	s.mutationTracker.Store(&begin)
}

func (s *Service) beginMutation() func() {
	if s == nil {
		return func() {}
	}
	if tracker := s.mutationTracker.Load(); tracker != nil && *tracker != nil {
		if done := (*tracker)(); done != nil {
			return done
		}
	}
	return func() {}
}

func (s *Service) SendMessage(_ context.Context, in SendMessageInput) (MessageRecord, error) {
	defer s.beginMutation()()
	if s == nil {
		return MessageRecord{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return MessageRecord{}, errors.New("coord: store is read-only")
	}
	from := trimRunes(in.FromAgentID, 120)
	to := trimRunes(in.ToAgentID, 120)
	subject := trimRunes(in.Subject, 200)
	const maxMessageBodyRunes = 16000
	origBodyRunes := utf8.RuneCountInString(strings.TrimSpace(in.Body))
	body := trimRunes(in.Body, maxMessageBodyRunes)
	bodyTruncated := origBodyRunes > maxMessageBodyRunes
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
		canonRepo := trimRunes(s.canonicalizeRepo(in.Repo), 160)
		if expected := strings.TrimSpace(in.ExpectedCanonicalRepo); expected != "" {
			if !strings.EqualFold(expected, canonRepo) {
				err = &CanonicalRepoMismatchError{Expected: expected, Actual: canonRepo}
				return
			}
		}
		rec, err = s.sendMessageLocked(SendMessageInput{
			FromAgentID:   from,
			FromSessionID: trimRunes(in.FromSessionID, 120),
			ToAgentID:     to,
			Subject:       subject,
			Body:          body,
			Truncated:     bodyTruncated,
			OriginalRunes: origBodyRunes,
			Repo:          canonRepo,
			TaskRef:       trimRunes(in.TaskRef, 160),
			ThreadID:      trimRunes(in.ThreadID, 120),
			Priority:      normalizePriority(in.Priority),
			TTLSec:        clampMessageTTL(in.TTLSec),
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
	canonRepo := trimRunes(s.canonicalizeRepo(in.Repo), 160)
	fromSessInput := trimRunes(in.FromSessionID, 120)
	senderSessionLower, senderAliases := s.resolveSessionIdentityLocked(in.FromAgentID, fromSessInput)
	fromSess := fromSessInput
	if fromSess == "" && senderSessionLower != "" {
		fromSess = senderSessionLower
	}
	rec := MessageRecord{
		ID:            newID("msg", now),
		FromAgentID:   in.FromAgentID,
		FromSessionID: fromSess,
		ToAgentID:     in.ToAgentID,
		Broadcast:     isBroadcastTarget(in.ToAgentID),
		Subject:       in.Subject,
		Body:          in.Body,
		Truncated:     in.Truncated,
		OriginalRunes: func() int {
			if in.Truncated {
				return in.OriginalRunes
			}
			return 0
		}(),
		Repo:         canonRepo,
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
	// filter, canonical session aliases, self-broadcast suppression, and buffer capacity).
	if s.broker != nil {
		var targetSessionLower string
		var targetAliases map[string]struct{}
		if !rec.Broadcast {
			targetSessionLower, targetAliases = s.resolveSessionIdentityLocked(rec.ToAgentID, "")
			if targetSessionLower == "" && isCanonicalSessionID(rec.ToAgentID) {
				targetSessionLower, targetAliases = s.resolveSessionIdentityLocked("", rec.ToAgentID)
			}
		}
		if accepted, acceptedSessionless, acceptedSessions := s.broker.PublishWithIdentity(rec, senderSessionLower, senderAliases, targetSessionLower, targetAliases); len(accepted) > 0 {
			rec.PushedLiveTo = accepted
			rec.PushedLiveCount = len(accepted)
			rec.DeliveryMode = "live_push"
			if len(acceptedSessionless) > 0 {
				rec.DeliveredBy = make(map[string]int64, len(acceptedSessionless))
				for _, target := range acceptedSessionless {
					rec.DeliveredBy[strings.ToLower(target)] = now.Unix()
				}
			}
			if len(acceptedSessions) > 0 {
				rec.DeliveredBySession = make(map[string]int64, len(acceptedSessions))
				for _, sessLow := range acceptedSessions {
					if sessLow != "" {
						rec.DeliveredBySession[sessLow] = now.Unix()
					}
				}
			}
			rec.DeliveredCount = countIdentityMarkers(rec.DeliveredBy, rec.DeliveredBySession)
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

func sessionMarkerKey(canonSessionLower string) string {
	if canonSessionLower == "" {
		return ""
	}
	return "session:" + canonSessionLower
}

func countIdentityMarkers(agentMarkers, sessionMarkers map[string]int64) int {
	agents := 0
	for k := range agentMarkers {
		if !strings.HasPrefix(k, "session:") {
			agents++
		}
	}
	total := agents + len(sessionMarkers)
	if total > 0 {
		return total
	}
	return len(agentMarkers)
}

func isFromSameIdentity(rec MessageRecord, canonSessionLower string, aliasLowers map[string]struct{}) bool {
	fromSess := strings.ToLower(strings.TrimSpace(rec.FromSessionID))
	if fromSess == "" {
		fromSess = strings.ToLower(strings.TrimSpace(rec.FromSessionLower))
	}
	if isCanonicalSessionID(fromSess) && canonSessionLower != "" {
		// When both sender and recipient have canonical sessions, compare
		// canonical sessions directly BEFORE bare agent aliases so an agent
		// moving from S1 to S2 does not suppress S1's broadcast in S2.
		return fromSess == canonSessionLower
	}
	fromLow := strings.ToLower(strings.TrimSpace(rec.FromAgentID))
	if fromLow != "" {
		if _, ok := aliasLowers[fromLow]; ok {
			return true
		}
	}
	return false
}

func messageMatchesIdentity(rec MessageRecord, canonSessionLower string, aliasLowers map[string]struct{}) bool {
	if len(aliasLowers) == 0 && canonSessionLower == "" {
		return true
	}
	if rec.Broadcast || isBroadcastTarget(rec.ToAgentID) {
		// Suppress self-broadcasts from the same agent or any alias sharing the same canonical session.
		return !isFromSameIdentity(rec, canonSessionLower, aliasLowers)
	}
	if targetSess := strings.ToLower(strings.TrimSpace(rec.ToSessionID)); targetSess != "" {
		return canonSessionLower != "" && canonSessionLower == targetSess
	}
	toLow := strings.ToLower(strings.TrimSpace(rec.ToAgentID))
	if _, ok := aliasLowers[toLow]; ok {
		return true
	}
	if canonSessionLower != "" && toLow == canonSessionLower {
		return true
	}
	return false
}

// messageMatchesSessionRequest enforces explicit canonical session matching for
// session-pinned messages (e.g. pr_gate notifications) so sessionless callers
// sharing an agent_id neither read nor count another session's pinned messages.
func messageMatchesSessionRequest(rec MessageRecord, explicitReqSess, canonSessionLower string, aliasLowers map[string]struct{}) bool {
	if targetSess := strings.ToLower(strings.TrimSpace(rec.ToSessionID)); targetSess != "" {
		if explicitReqSess == "" || explicitReqSess != targetSess {
			return false
		}
	}
	return messageMatchesIdentity(rec, canonSessionLower, aliasLowers)
}

func isUnreadForIdentity(rec MessageRecord, canonSessionLower string, aliasLowers map[string]struct{}) bool {
	if len(aliasLowers) == 0 && canonSessionLower == "" {
		return rec.AckCount == 0
	}
	if len(rec.AckBy) == 0 && len(rec.AckBySession) == 0 {
		return true
	}
	if canonSessionLower != "" {
		if _, acked := rec.AckBySession[canonSessionLower]; acked {
			return false
		}
		// Backward-compatibility check for legacy records written with "session:" prefix in AckBy.
		if _, acked := rec.AckBy[sessionMarkerKey(canonSessionLower)]; acked {
			return false
		}
	}
	for low := range aliasLowers {
		if _, acked := rec.AckBy[low]; acked {
			return false
		}
	}
	return true
}

func isDeliveredForIdentity(rec MessageRecord, canonSessionLower string, aliasLowers map[string]struct{}) bool {
	if len(rec.DeliveredBy) == 0 && len(rec.DeliveredBySession) == 0 {
		return false
	}
	if canonSessionLower != "" {
		if _, ok := rec.DeliveredBySession[canonSessionLower]; ok {
			return true
		}
		// Backward-compatibility check for legacy records written with "session:" prefix in DeliveredBy.
		if _, ok := rec.DeliveredBy[sessionMarkerKey(canonSessionLower)]; ok {
			return true
		}
	}
	for low := range aliasLowers {
		if _, ok := rec.DeliveredBy[low]; ok {
			return true
		}
	}
	return false
}

func messageMatchesAgent(rec MessageRecord, agentLower string) bool {
	if agentLower == "" {
		return true
	}
	return messageMatchesIdentity(rec, "", map[string]struct{}{agentLower: {}})
}

func isUnreadForAgent(rec MessageRecord, agentLower string) bool {
	if agentLower == "" {
		return rec.AckCount == 0
	}
	return isUnreadForIdentity(rec, "", map[string]struct{}{agentLower: {}})
}

// Inbox returns messages addressed to opts.AgentID (and any canonical session aliases, including broadcasts).
func (s *Service) Inbox(ctx context.Context, opts InboxOptions) (InboxResponse, error) {
	res, _, err := s.inboxDetailed(ctx, opts)
	return res, err
}

// InboxDetailed returns the inbox response together with a completeness flag
// indicating whether every scanned message record was read and decoded without error.
func (s *Service) InboxDetailed(ctx context.Context, opts InboxOptions) (InboxResponse, bool, error) {
	return s.inboxDetailed(ctx, opts)
}

func (s *Service) inboxDetailed(ctx context.Context, opts InboxOptions) (InboxResponse, bool, error) {
	if s == nil {
		return InboxResponse{}, true, nil
	}
	s.retryPendingClaimRollbacks()
	agentID := trimRunes(opts.AgentID, 120)
	if agentID == "" {
		return InboxResponse{}, false, errors.New("agent_id is required for inbox")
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
	repoKeys := s.repoMatchKeys(opts.Repo)
	taskLower := strings.ToLower(strings.TrimSpace(opts.TaskRef))
	threadLower := strings.ToLower(strings.TrimSpace(opts.ThreadID))
	prioLower := strings.ToLower(strings.TrimSpace(opts.Priority))
	afterID := strings.TrimSpace(opts.AfterID)

	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return InboxResponse{AgentID: agentID}, false, nil
	}
	nowUnix := s.now().Unix()
	canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(agentID, opts.SessionID)

	var all []MessageRecord
	unreadTotal := 0
	var candidates []MessageRecord
	complete := true
	oldestFirst := opts.OldestFirst || afterID != ""
	explicitReqSess := ""
	if isCanonicalSessionID(opts.SessionID) {
		explicitReqSess = strings.ToLower(strings.TrimSpace(opts.SessionID))
	}
	matchAndAppend := func(rec MessageRecord, checkPendingInLocked bool) {
		if !opts.IncludeExpired && rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			return
		}
		if !messageMatchesSessionRequest(rec, explicitReqSess, canonSessionLower, aliasLowers) {
			return
		}
		if len(repoKeys) > 0 && !(opts.IncludeEmptyRepo && strings.TrimSpace(rec.Repo) == "") && !s.repoMatchesKeys(rec.Repo, repoKeys) {
			return
		}
		if taskLower != "" && strings.ToLower(rec.TaskRef) != taskLower {
			return
		}
		if threadLower != "" && strings.ToLower(rec.ThreadID) != threadLower {
			return
		}
		if prioLower != "" && strings.ToLower(rec.Priority) != prioLower {
			return
		}
		unread := isUnreadForIdentity(rec, canonSessionLower, aliasLowers)
		rec.Unread = unread
		if unread {
			unreadTotal++
		}
		if unreadOnly && !unread {
			return
		}
		if afterID != "" && rec.ID <= afterID {
			return
		}
		if opts.UndeliveredOnly {
			if isDeliveredForIdentity(rec, canonSessionLower, aliasLowers) {
				return
			}
			if checkPendingInLocked && (s.isPendingLiveDeliveredLocked(rec.ID, canonSessionLower, aliasLowers, nowUnix) || s.isInFlightClaimedLocked(rec.ID, canonSessionLower, aliasLowers)) {
				return
			}
		}
		all = append(all, rec)
	}

	if opts.SkipUnreadCount && oldestFirst && limit > 0 && s.msgCol != nil && len(aliasLowers)+len(canonSessionLower) > 0 && !s.recipientIDKeysBackfillIncomplete.Load() && collectionHasIndex(s.msgCol, "recipient_id_keys") {
		if resp, ok, c := s.inboxOldestFirstBoundedLocked(agentID, opts, explicitReqSess, canonSessionLower, aliasLowers, repoKeys, taskLower, threadLower, prioLower, unreadOnly, afterID, nowUnix, limit); ok {
			s.mu.RUnlock()
			return resp, c, nil
		}
	}
	if ids, ok := s.findMessageIDsForIdentityLocked(aliasLowers, canonSessionLower); ok {
		if afterID != "" {
			filtered := make([][]byte, 0, len(ids))
			for _, id := range ids {
				if string(id) <= afterID {
					continue
				}
				filtered = append(filtered, id)
			}
			ids = filtered
		}
		if opts.SkipUnreadCount && oldestFirst && limit > 0 {
			// Message IDs are monotonic unix-nano hex strings, so sorting IDs
			// before decoding lets oldest-first paging stop at limit in O(limit)
			// instead of decoding the entire remaining backlog.
			sort.Slice(ids, func(i, j int) bool {
				return bytes.Compare(ids[i], ids[j]) < 0
			})
			if s.msgCol == nil {
				complete = false
			} else if len(ids) > 0 {
				reader, rErr := doccodec.NewReader(s.msgCol)
				if rErr != nil {
					complete = false
				} else {
					var buf []byte
					for _, id := range ids {
						raw, nextBuf, found, gErr := reader.GetIntoJSON(id, buf)
						buf = nextBuf
						if gErr != nil {
							complete = false
							continue
						}
						if !found || len(raw) == 0 {
							continue
						}
						s.inboxDecodedCount.Add(1)
						var rec MessageRecord
						if DecodeMessageRecord(raw, &rec) != nil {
							complete = false
							continue
						}
						matchAndAppend(rec, true)
						if len(all) >= limit {
							break
						}
					}
					_ = reader.Close()
				}
			}
			s.mu.RUnlock()
			sort.Slice(all, func(i, j int) bool {
				if all[i].CreatedAt != all[j].CreatedAt {
					return all[i].CreatedAt < all[j].CreatedAt
				}
				return all[i].ID < all[j].ID
			})
			if len(all) > limit {
				all = all[:limit]
			}
			return InboxResponse{
				AgentID:     agentID,
				UnreadCount: unreadTotal,
				Messages:    all,
			}, complete, nil
		}
		candidates, complete = s.loadMessagesByIDsLocked(ids)
		s.inboxDecodedCount.Add(int64(len(candidates)))
	} else {
		s.stats.recordFullScan()
		scanErr := forEachDoc(s.msgCol, func(key, doc []byte) error {
			if afterID != "" && string(key) <= afterID {
				return nil
			}
			s.inboxDecodedCount.Add(1)
			var rec MessageRecord
			if DecodeMessageRecord(doc, &rec) != nil {
				complete = false
				return nil
			}
			candidates = append(candidates, rec)
			return nil
		})
		if scanErr != nil {
			complete = false
		}
	}
	var pendingDeliveredIDs map[string]struct{}
	if opts.UndeliveredOnly && (len(s.pendingLiveDelivered) > 0 || len(s.inFlightClaims) > 0) {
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
	for _, rec := range candidates {
		if opts.UndeliveredOnly {
			if _, pending := pendingDeliveredIDs[rec.ID]; pending {
				continue
			}
		}
		matchAndAppend(rec, false)
	}

	sort.Slice(all, func(i, j int) bool {
		if oldestFirst {
			if all[i].CreatedAt != all[j].CreatedAt {
				return all[i].CreatedAt < all[j].CreatedAt
			}
			return all[i].ID < all[j].ID
		}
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
	}, complete, nil
}

func (s *Service) countUnreadLocked(agentID string, nowUnix int64) int {
	return s.countUnreadForSessionLocked(agentID, "", nowUnix)
}

func (s *Service) countUnreadForSessionLocked(agentID, sessionID string, nowUnix int64) int {
	return s.countUnreadForCallerSessionLocked(agentID, sessionID, sessionID, nowUnix)
}

func (s *Service) countUnreadForCallerSessionLocked(agentID, effectiveSessionID, explicitSessionID string, nowUnix int64) int {
	agentLower := strings.ToLower(strings.TrimSpace(agentID))
	if agentLower == "" || s.msgCol == nil {
		return 0
	}
	canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(agentID, effectiveSessionID)
	explicitReqSess := ""
	if isCanonicalSessionID(explicitSessionID) {
		explicitReqSess = strings.ToLower(strings.TrimSpace(explicitSessionID))
	}
	count := 0
	var candidates []MessageRecord
	if ids, ok := s.findMessageIDsForIdentityLocked(aliasLowers, canonSessionLower); ok {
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
	for _, rec := range candidates {
		if rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			continue
		}
		if messageMatchesSessionRequest(rec, explicitReqSess, canonSessionLower, aliasLowers) && isUnreadForIdentity(rec, canonSessionLower, aliasLowers) {
			count++
		}
	}
	return count
}

func messageMatchesQuery(rec MessageRecord, queryLower string) bool {
	return strings.Contains(strings.ToLower(rec.ID), queryLower) ||
		strings.Contains(strings.ToLower(rec.FromAgentID), queryLower) ||
		strings.Contains(strings.ToLower(rec.ToAgentID), queryLower) ||
		strings.Contains(strings.ToLower(rec.Subject), queryLower) ||
		strings.Contains(strings.ToLower(rec.Body), queryLower) ||
		strings.Contains(strings.ToLower(rec.Repo), queryLower) ||
		strings.Contains(strings.ToLower(rec.TaskRef), queryLower) ||
		strings.Contains(strings.ToLower(rec.ThreadID), queryLower) ||
		strings.Contains(strings.ToLower(rec.Priority), queryLower)
}

const defaultMaxDirectIndexedCandidates = 512
const defaultMaxTimeOrderSelectorIDs = 4096
const maxNonMonotonicHeapPasses = 4

// ErrDeepOffsetBudgetExceeded is returned when a non-monotonic filtered query
// exceeds both the time-ordered selector/window cap and the bounded rescan pass
// budget, preventing unbounded lock-holding rescans for arbitrary user offsets.
var ErrDeepOffsetBudgetExceeded = errors.New("coord: requested offset exceeds bounded non-monotonic rescan budget; narrow filters or use a smaller offset")

var (
	errAllCandidatesMatched    = errors.New("coord: all candidates matched")
	errStopPostingCursor       = errors.New("coord: stop posting cursor")
	errStopPageScan            = errors.New("coord: stop page scan")
	errStopSelectorCap         = errors.New("coord: stop selector cap")
	errLegacyTimeOrderFallback = errors.New("coord: legacy time-order fallback")
)

type messageIndexLookup struct {
	index string
	value any
}

type messageIndexSelector struct {
	indexes []string
	seedIDs [][]byte
	lookups []messageIndexLookup
}

func messageIsNewer(a, b MessageRecord) bool {
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return a.ID > b.ID
}

type messageMinHeap []MessageRecord

func (h messageMinHeap) Len() int           { return len(h) }
func (h messageMinHeap) Less(i, j int) bool { return messageIsNewer(h[j], h[i]) }
func (h messageMinHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *messageMinHeap) Push(x any)        { *h = append(*h, x.(MessageRecord)) }
func (h *messageMinHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func isIndexMissingErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errStopPostingCursor) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, collections.ErrIndexNotFound) {
		return true
	}
	return errors.Is(err, collections.ErrHybridSearchIndexUnavailable) && strings.Contains(err.Error(), "is unavailable")
}

// sortedIDCursor streams document IDs in strictly ascending byte order using
// cooperative single-threaded iter.Pull coroutines (zero goroutines, O(1) memory).
type sortedIDCursor struct {
	cur   string
	valid bool
	err   error
	next  func() (string, bool)
	stop  func()
}

func (c *sortedIDCursor) advance() {
	if c == nil || c.next == nil {
		if c != nil {
			c.valid = false
		}
		return
	}
	id, ok := c.next()
	c.cur = id
	c.valid = ok
}

func (c *sortedIDCursor) close() {
	if c != nil && c.stop != nil {
		c.stop()
		c.stop = nil
		c.next = nil
	}
}

func newIndexLookupCursor(
	ctx context.Context,
	view *collections.CollectionReadView,
	index string,
	value any,
	onVisit func(index string),
	injectErr func(index string, visits int) error,
) *sortedIDCursor {
	c := &sortedIDCursor{}
	next, stop := iter.Pull(func(yield func(string) bool) {
		var prev string
		hasPrev := false
		visits := 0
		err := view.VisitIndexValueIDs(index, value, func(id []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(id) == 0 {
				return nil
			}
			visits++
			if onVisit != nil {
				onVisit(index)
			}
			if injectErr != nil {
				if iErr := injectErr(index, visits); iErr != nil {
					return iErr
				}
			}
			s := string(id)
			if hasPrev && s == prev {
				return nil
			}
			prev = s
			hasPrev = true
			if !yield(s) {
				return errStopPostingCursor
			}
			return nil
		})
		if err != nil && !errors.Is(err, errStopPostingCursor) {
			c.err = err
		}
	})
	c.next = next
	c.stop = stop
	c.advance()
	return c
}

func newSeedIDsCursor(seedIDs [][]byte) *sortedIDCursor {
	sorted := make([]string, 0, len(seedIDs))
	for _, seed := range seedIDs {
		if len(seed) > 0 {
			sorted = append(sorted, string(seed))
		}
	}
	if len(sorted) == 0 {
		return &sortedIDCursor{}
	}
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	idx := 0
	c := &sortedIDCursor{}
	c.next = func() (string, bool) {
		if idx >= len(sorted) {
			return "", false
		}
		v := sorted[idx]
		idx++
		return v, true
	}
	c.stop = func() { idx = len(sorted) }
	c.advance()
	return c
}

// newSelectorUnionCursor merges a selector's seedIDs and lookups into one
// strictly ascending, duplicate-free sortedIDCursor in O(len(lookups)) memory.
func newSelectorUnionCursor(
	ctx context.Context,
	view *collections.CollectionReadView,
	sel messageIndexSelector,
	onVisit func(index string),
	injectErr func(index string, visits int) error,
) (*sortedIDCursor, bool, error) {
	subs := make([]*sortedIDCursor, 0, len(sel.lookups)+1)
	closeAll := func() {
		for _, sub := range subs {
			sub.close()
		}
	}
	if len(sel.seedIDs) > 0 {
		sc := newSeedIDsCursor(sel.seedIDs)
		if sc.valid {
			subs = append(subs, sc)
		} else {
			sc.close()
		}
	}
	for _, lk := range sel.lookups {
		sub := newIndexLookupCursor(ctx, view, lk.index, lk.value, onVisit, injectErr)
		if sub.err != nil {
			err := sub.err
			sub.close()
			closeAll()
			if isIndexMissingErr(err) {
				return nil, true, nil
			}
			return nil, false, err
		}
		subs = append(subs, sub)
	}
	if len(subs) == 0 {
		return &sortedIDCursor{}, false, nil
	}
	if len(subs) == 1 {
		return subs[0], false, nil
	}

	u := &sortedIDCursor{}
	hasCur := false
	u.next = func() (string, bool) {
		if hasCur {
			for _, sub := range subs {
				if sub.valid && sub.cur == u.cur {
					sub.advance()
				}
			}
		}
		var minID string
		found := false
		for _, sub := range subs {
			if sub.err != nil {
				u.err = sub.err
				return "", false
			}
			if !sub.valid {
				continue
			}
			if !found || sub.cur < minID {
				minID = sub.cur
				found = true
			}
		}
		if !found {
			return "", false
		}
		hasCur = true
		return minID, true
	}
	u.stop = closeAll
	u.advance()
	if u.err != nil {
		err := u.err
		u.close()
		if isIndexMissingErr(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return u, false, nil
}

// streamIntersectedSelectorsOnReadView performs a single-pass, O(len(selectors))-memory
// K-way sorted merge-intersection across all usable indexed selectors on view. Every
// posting cursor advances strictly forward without restarts and stops immediately once
// any cursor exhausts. Posting traversal errors are always returned (never treated as
// normal cursor exhaustion) so strict callers propagate them and best-effort callers
// fall back to full-scan rather than returning an incomplete prefix.
func streamIntersectedSelectorsOnReadView(
	ctx context.Context,
	view *collections.CollectionReadView,
	selectors []messageIndexSelector,
	onVisit func(index string),
	injectErr func(index string, visits int) error,
	emit func(id string) error,
) ([]string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	if len(selectors) == 0 {
		return nil, false, nil
	}

	cursors := make([]*sortedIDCursor, 0, len(selectors))
	defer func() {
		for _, c := range cursors {
			c.close()
		}
	}()

	usedSeen := make(map[string]struct{}, 4)
	var usedIndexes []string
	recordUsed := func(names ...string) {
		for _, n := range names {
			if n == "" {
				continue
			}
			if _, ok := usedSeen[n]; !ok {
				usedSeen[n] = struct{}{}
				usedIndexes = append(usedIndexes, n)
			}
		}
	}

	for _, sel := range selectors {
		c, missing, err := newSelectorUnionCursor(ctx, view, sel, onVisit, injectErr)
		if err != nil {
			return append(usedIndexes, sel.indexes...), true, err
		}
		if missing {
			continue
		}
		recordUsed(sel.indexes...)
		cursors = append(cursors, c)
		// Empty posting list short-circuits the entire intersection without opening
		// subsequent broader selectors.
		if !c.valid {
			return usedIndexes, true, nil
		}
	}
	if len(cursors) == 0 {
		return nil, false, nil
	}

	if len(cursors) == 1 {
		c := cursors[0]
		for c.valid {
			if err := ctx.Err(); err != nil {
				return usedIndexes, true, err
			}
			if err := emit(c.cur); err != nil {
				return usedIndexes, true, err
			}
			c.advance()
		}
		if c.err != nil {
			return usedIndexes, true, c.err
		}
		return usedIndexes, true, ctx.Err()
	}

	for {
		if err := ctx.Err(); err != nil {
			return usedIndexes, true, err
		}
		maxID := ""
		for _, c := range cursors {
			if c.err != nil {
				return usedIndexes, true, c.err
			}
			if !c.valid {
				return usedIndexes, true, ctx.Err()
			}
			if c.cur > maxID {
				maxID = c.cur
			}
		}
		allEqual := true
		for _, c := range cursors {
			for c.valid && c.cur < maxID {
				c.advance()
			}
			if c.err != nil {
				return usedIndexes, true, c.err
			}
			if !c.valid {
				return usedIndexes, true, ctx.Err()
			}
			if c.cur > maxID {
				allEqual = false
				break
			}
		}
		if !allEqual {
			continue
		}
		if err := emit(maxID); err != nil {
			return usedIndexes, true, err
		}
		for _, c := range cursors {
			c.advance()
		}
	}
}

func createdAtBoundsMatch(ts int64, lower, upper collections.IndexRangeBound) bool {
	if !lower.Unbounded {
		if minCreatedAt, ok := lower.Value.(int64); ok {
			if ts < minCreatedAt || (!lower.Inclusive && ts == minCreatedAt) {
				return false
			}
		}
	}
	if !upper.Unbounded {
		if maxCreatedAt, ok := upper.Value.(int64); ok {
			if ts > maxCreatedAt || (!upper.Inclusive && ts == maxCreatedAt) {
				return false
			}
		}
	}
	return true
}

func createdAtBoundsEmpty(lower, upper collections.IndexRangeBound) bool {
	if lower.Unbounded || upper.Unbounded {
		return false
	}
	lv, ok1 := lower.Value.(int64)
	uv, ok2 := upper.Value.(int64)
	if !ok1 || !ok2 {
		return false
	}
	return lv > uv || (lv == uv && (!lower.Inclusive || !upper.Inclusive))
}

// visitCreatedAtWindowIDs walks the created_at index in ascending (timestamp, id)
// order across [lower, upper], and when beforeCreatedAt > 0 && beforeID != "" it
// skips boundary-second IDs >= beforeID using the verified created_at == beforeCreatedAt
// posting list before any document read or decode.
func visitCreatedAtWindowIDs(
	ctx context.Context,
	view *collections.CollectionReadView,
	lower, upper collections.IndexRangeBound,
	beforeCreatedAt int64,
	beforeID string,
	fn func(id []byte) (bool, error),
) error {
	if beforeCreatedAt <= 0 || beforeID == "" || !createdAtBoundsMatch(beforeCreatedAt, lower, upper) {
		_, err := view.VisitIndexRangeIDs("created_at", collections.IndexRangeOptions{
			Lower:     lower,
			Upper:     upper,
			BorrowIDs: true,
		}, fn)
		return err
	}
	rangeUpper := collections.IndexRangeBound{Value: beforeCreatedAt, Inclusive: false}
	if !createdAtBoundsEmpty(lower, rangeUpper) {
		stopped := false
		if _, err := view.VisitIndexRangeIDs("created_at", collections.IndexRangeOptions{
			Lower:     lower,
			Upper:     rangeUpper,
			BorrowIDs: true,
		}, func(id []byte) (bool, error) {
			cont, cErr := fn(id)
			if cErr != nil {
				return false, cErr
			}
			if !cont {
				stopped = true
				return false, nil
			}
			return true, nil
		}); err != nil {
			return err
		}
		if stopped {
			return nil
		}
	}
	err := view.VisitIndexValueIDs("created_at", beforeCreatedAt, func(id []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if onBoundaryVisit := testOnCreatedAtBoundaryVisit; onBoundaryVisit != nil {
			onBoundaryVisit()
		}
		if string(id) >= beforeID {
			return errAllCandidatesMatched
		}
		cont, cErr := fn(id)
		if cErr != nil {
			return cErr
		}
		if !cont {
			return errAllCandidatesMatched
		}
		return nil
	})
	if errors.Is(err, errAllCandidatesMatched) {
		return nil
	}
	return err
}

var testOnCreatedAtBoundaryVisit func()

var errBroadSelectorTimeFirst = errors.New("coord: broad selector exceeded out-of-window created_at lookup budget")

// createdAtSecondVerifier verifies standard SendMessage IDs against the created_at
// secondary index using a single forward-only streaming cursor per timestamp second.
// Because standard "msg_<16-lowercase-hex-ns>_<rand>" IDs arrive in strictly ascending
// byte order from the K-way intersection, candidates sharing a second are contiguous
// and ascending — verifying N same-second messages traverses that second's posting list
// at most once (O(N) total instead of O(N^2) per-ID restarts).
type createdAtSecondVerifier struct {
	ctx                context.Context
	view               *collections.CollectionReadView
	lower              collections.IndexRangeBound
	upper              collections.IndexRangeBound
	beforeCreatedAt    int64
	beforeID           string
	maxOutOfWindowSecs int
	outOfWindowSecs    int
	lastOutOfWindowSec int64
	hasOutOfWindowSec  bool
	onVisit            func(index string)
	injectErr          func(index string, visits int) error

	hasSec  bool
	curSec  int64
	cursor  *sortedIDCursor
	missing bool
}

func (v *createdAtSecondVerifier) close() {
	if v != nil && v.cursor != nil {
		v.cursor.close()
		v.cursor = nil
	}
}

func (v *createdAtSecondVerifier) check(id string) (inWindow bool, resolved bool, err error) {
	if err := v.ctx.Err(); err != nil {
		return false, false, err
	}
	if v.missing {
		return true, true, nil
	}
	if v.lower.Unbounded && v.upper.Unbounded {
		return true, true, nil
	}
	if !v.lower.Unbounded {
		if _, ok := v.lower.Value.(int64); !ok {
			return false, false, nil
		}
	}
	if !v.upper.Unbounded {
		if _, ok := v.upper.Value.(int64); !ok {
			return false, false, nil
		}
	}
	ts, parsed := parseMessageIDCreatedAtSec(id)
	if !parsed {
		return false, false, nil
	}
	if v.hasSec && ts == v.curSec && v.cursor != nil && v.cursor.valid && v.cursor.cur > id {
		return false, false, nil
	}
	if !v.hasSec || ts != v.curSec {
		if v.cursor != nil {
			v.cursor.close()
		}
		v.curSec = ts
		v.hasSec = true
		v.cursor = newIndexLookupCursor(v.ctx, v.view, "created_at", ts, v.onVisit, v.injectErr)
		if v.cursor.err != nil {
			cErr := v.cursor.err
			v.cursor.close()
			v.cursor = nil
			if isIndexMissingErr(cErr) {
				v.missing = true
				return true, true, nil
			}
			return false, false, cErr
		}
	}
	for v.cursor != nil && v.cursor.valid && v.cursor.cur < id {
		v.cursor.advance()
	}
	if v.cursor != nil && v.cursor.err != nil {
		cErr := v.cursor.err
		v.cursor.close()
		v.cursor = nil
		if isIndexMissingErr(cErr) {
			v.missing = true
			return true, true, nil
		}
		return false, false, cErr
	}
	if v.cursor == nil || !v.cursor.valid || v.cursor.cur != id {
		return false, false, nil
	}
	v.cursor.advance()
	if v.cursor.err != nil {
		cErr := v.cursor.err
		v.cursor.close()
		v.cursor = nil
		if isIndexMissingErr(cErr) {
			v.missing = true
		} else {
			return false, false, cErr
		}
	}
	inWin := createdAtBoundsMatch(ts, v.lower, v.upper)
	if inWin && v.beforeCreatedAt > 0 && ts == v.beforeCreatedAt && (v.beforeID == "" || id >= v.beforeID) {
		inWin = false
	}
	if !inWin && v.maxOutOfWindowSecs > 0 {
		if !v.hasOutOfWindowSec || ts != v.lastOutOfWindowSec {
			v.hasOutOfWindowSec = true
			v.lastOutOfWindowSec = ts
			v.outOfWindowSecs++
			if v.outOfWindowSecs > v.maxOutOfWindowSecs {
				return false, false, errBroadSelectorTimeFirst
			}
		}
	}
	return inWin, true, nil
}

func parseMessageIDCreatedAtSec(id string) (int64, bool) {
	// Standard SendMessage IDs have format "msg_<16-lowercase-hex-unix-nano>_<8-hex-rand>".
	if !strings.HasPrefix(id, "msg_") {
		return 0, false
	}
	rest := id[len("msg_"):]
	sep := strings.IndexByte(rest, '_')
	if sep != 16 {
		return 0, false
	}
	hexPart := rest[:16]
	for i := 0; i < 16; i++ {
		ch := hexPart[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return 0, false
		}
	}
	ns, err := strconv.ParseInt(hexPart, 16, 64)
	if err != nil || ns <= 0 {
		return 0, false
	}
	return ns / int64(time.Second), true
}

func filterIDSetByCreatedAt(
	ctx context.Context,
	view *collections.CollectionReadView,
	cur map[string]string,
	lower collections.IndexRangeBound,
	upper collections.IndexRangeBound,
	beforeCreatedAt int64,
	beforeID string,
	onRangeScan func(),
) (map[string]string, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if len(cur) == 0 || (lower.Unbounded && upper.Unbounded) {
		return cur, true, nil
	}
	keep := make(map[string]string, len(cur))
	unknown := make(map[string]string)

	validBounds := true
	if !lower.Unbounded {
		_, validBounds = lower.Value.(int64)
	}
	if validBounds && !upper.Unbounded {
		_, validBounds = upper.Value.(int64)
	}
	if validBounds {
		bySec := make(map[int64]map[string]string, len(cur))
		for id := range cur {
			if ts, parsed := parseMessageIDCreatedAtSec(id); parsed {
				bucket := bySec[ts]
				if bucket == nil {
					bucket = make(map[string]string, 1)
					bySec[ts] = bucket
				}
				bucket[id] = id
			} else {
				unknown[id] = id
			}
		}
		for ts, bucket := range bySec {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			inWindow := createdAtBoundsMatch(ts, lower, upper)
			err := view.VisitIndexValueIDs("created_at", ts, func(id []byte) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if orig, found := bucket[string(id)]; found {
					delete(bucket, orig)
					if inWindow && !(beforeCreatedAt > 0 && ts == beforeCreatedAt && (beforeID == "" || orig >= beforeID)) {
						keep[orig] = orig
					}
					if len(bucket) == 0 {
						return errAllCandidatesMatched
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, errAllCandidatesMatched) {
				if isIndexMissingErr(err) {
					return nil, false, nil
				}
				return nil, false, err
			}
			for orig := range bucket {
				unknown[orig] = orig
			}
		}
		// Drop nonexistent seed IDs (e.g. synthetic thread IDs with no root doc)
		// before falling back to a range scan so narrow queries stay candidate-local.
		for id := range unknown {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if _, _, found, gErr := view.GetIntoWithFormat([]byte(id), nil); gErr == nil && !found {
				delete(unknown, id)
			}
		}
		if len(unknown) == 0 {
			return keep, true, nil
		}
	} else {
		unknown = cur
	}

	if onRangeScan != nil {
		onRangeScan()
	}
	matchedUnknown := 0
	err := visitCreatedAtWindowIDs(ctx, view, lower, upper, beforeCreatedAt, beforeID, func(id []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if orig, ok := unknown[string(id)]; ok {
			keep[orig] = orig
			matchedUnknown++
			if matchedUnknown >= len(unknown) {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		if isIndexMissingErr(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return keep, true, nil
}

// sortedIDSet stores strictly ascending document IDs in a flat byte arena so
// time-ordered fallback scans can verify secondary-index selector membership
// with zero per-lookup allocations before reading or decoding any document.
type sortedIDSet struct {
	buf  []byte
	ends []int
}

func (s *sortedIDSet) appendSorted(id string) {
	s.buf = append(s.buf, id...)
	s.ends = append(s.ends, len(s.buf))
}

func (s *sortedIDSet) contains(id []byte) bool {
	n := len(s.ends)
	idx := sort.Search(n, func(i int) bool {
		start := 0
		if i > 0 {
			start = s.ends[i-1]
		}
		return bytes.Compare(s.buf[start:s.ends[i]], id) >= 0
	})
	if idx >= n {
		return false
	}
	start := 0
	if idx > 0 {
		start = s.ends[idx-1]
	}
	return bytes.Equal(s.buf[start:s.ends[idx]], id)
}

// selectPageFromIDStream selects page [offset : offset+limit] (ordered newest-first,
// with preserveRootID promoted to index 0) from a repeatable ID stream using bounded
// O(limit) memory.
//   - At offset == 0 or when offset+limit <= windowCap, it completes in 1 single pass.
//   - At deep offsets (offset+limit > windowCap), Pass 1 counts matches and checks whether
//     non-root records arrive deterministically in ascending (CreatedAt, ID) order (always
//     true for standard msg_<16-hex-ns>_<rand> IDs); when monotonic and deterministic, Pass 2
//     seeks directly to [wantStart, wantEnd) with early stop — guaranteeing at most 2 passes
//     total and O(limit) memory at ANY offset.
//   - For deep non-monotonic offsets when a selector-filtered time-ordered scan is available
//     and repeated heap passes would exceed 2 passes, tryTimeOrdered resolves the page on the
//     same pinned read view while preserving selector exclusions before decoding.
func selectPageFromIDStream(
	ctx context.Context,
	offset, limit int,
	preserveRootID string,
	windowCap int,
	onRetained func(int),
	onStreamPass func(),
	stream func(emit func(id string) error) (handled bool, deterministic bool, err error),
	tryTimeOrdered func(expectedNonRootTotal int, expectedHasRoot bool) (MessageListPage, bool, error),
	readAndMatch func([]byte) (MessageRecord, bool, error),
) (MessageListPage, bool, error) {
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	if windowCap <= 0 {
		windowCap = max(limit*4, 32)
	}
	if limit > 0 && windowCap < limit {
		windowCap = limit
	}

	var (
		rootRec       MessageRecord
		hasRoot       bool
		nonRootTotal  int
		total         int
		nonRootOffset = offset
		page          []MessageRecord
		hasUpper      bool
		upperBound    MessageRecord
		skipped       int
		idBuf         []byte
	)

	// Pass 1: count matches, capture root, detect monotonic ascending (CreatedAt, ID) order,
	// and directly capture the page when offset == 0 or offset+limit <= windowCap.
	deepOffset := offset > 0 && limit > 0 && offset+limit > windowCap
	pass1Cap := 0
	if limit > 0 && !deepOffset {
		pass1Cap = limit
		if offset > 0 {
			pass1Cap = offset + limit
		}
	}
	var top messageMinHeap
	if pass1Cap > 0 {
		top = make(messageMinHeap, 0, pass1Cap)
	}
	var (
		prevNonRoot    MessageRecord
		hasPrevNonRoot bool
		isMonotonic    = true
	)
	pushTop := func(h *messageMinHeap, capLim int, rec MessageRecord) {
		if capLim <= 0 {
			return
		}
		if len(*h) < capLim {
			heap.Push(h, rec)
		} else if messageIsNewer(rec, (*h)[0]) {
			(*h)[0] = rec
			heap.Fix(h, 0)
		}
	}

	if onStreamPass != nil {
		onStreamPass()
	}
	handled, deterministic, sErr := stream(func(id string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		idBuf = append(idBuf[:0], id...)
		rec, ok, rErr := readAndMatch(idBuf)
		if rErr != nil {
			return rErr
		}
		if !ok {
			return nil
		}
		if preserveRootID != "" && strings.ToLower(strings.TrimSpace(rec.ID)) == preserveRootID {
			if !hasRoot {
				rootRec = rec
				hasRoot = true
				return nil
			}
			if messageIsNewer(rec, rootRec) {
				old := rootRec
				rootRec = rec
				rec = old
			}
		}
		if hasPrevNonRoot && !messageIsNewer(rec, prevNonRoot) {
			isMonotonic = false
		}
		prevNonRoot = rec
		hasPrevNonRoot = true
		nonRootTotal++
		pushTop(&top, pass1Cap, rec)
		return nil
	})
	if !handled {
		return MessageListPage{}, false, nil
	}
	if sErr != nil {
		return MessageListPage{}, true, sErr
	}
	if !deterministic {
		isMonotonic = false
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	if onRetained != nil && len(top) > 0 {
		onRetained(len(top))
	}

	total = nonRootTotal
	if hasRoot {
		total++
	}
	if total == 0 || offset >= total {
		return MessageListPage{Total: total, Offset: offset, Limit: limit}, true, nil
	}
	if limit <= 0 {
		return MessageListPage{Total: total, Offset: offset, Limit: limit, HasMore: offset < total}, true, nil
	}
	if offset == 0 {
		sort.Slice(top, func(i, j int) bool { return messageIsNewer(top[i], top[j]) })
		page = make([]MessageRecord, 0, min(total, limit))
		rem := limit
		if hasRoot {
			page = append(page, rootRec)
			rem--
		}
		if rem > 0 && len(top) > 0 {
			page = append(page, top[:min(len(top), rem)]...)
		}
		return MessageListPage{
			Messages: page,
			Total:    total,
			Offset:   0,
			Limit:    limit,
			HasMore:  len(page) < total,
		}, true, nil
	}

	nonRootOffset = offset
	if hasRoot {
		nonRootOffset = offset - 1
	}

	// Single-pass completion when offset+limit fit within windowCap.
	if !deepOffset {
		sort.Slice(top, func(i, j int) bool { return messageIsNewer(top[i], top[j]) })
		end := min(len(top), nonRootOffset+limit)
		if nonRootOffset < end {
			page = slices.Clone(top[nonRootOffset:end])
		}
		return MessageListPage{
			Messages: page,
			Total:    total,
			Offset:   offset,
			Limit:    limit,
			HasMore:  offset+len(page) < total,
		}, true, nil
	}

	// Deep offset with monotonic ascending (CreatedAt, ID) stream: exactly 1 more pass
	// (2 passes total regardless of offset depth) with early stop at wantEnd and O(limit) memory.
	if isMonotonic {
		wantEnd := nonRootTotal - nonRootOffset
		wantStart := max(0, wantEnd-limit)
		page = make([]MessageRecord, 0, wantEnd-wantStart)
		seen := 0
		if onStreamPass != nil {
			onStreamPass()
		}
		_, _, sErr = stream(func(id string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			idBuf = append(idBuf[:0], id...)
			rec, ok, rErr := readAndMatch(idBuf)
			if rErr != nil {
				return rErr
			}
			if !ok {
				return nil
			}
			if hasRoot && rec.ID == rootRec.ID {
				return nil
			}
			if seen >= wantStart && seen < wantEnd {
				page = append(page, rec)
			}
			seen++
			if seen >= wantEnd {
				return errStopPageScan
			}
			return nil
		})
		if sErr != nil && !errors.Is(sErr, errStopPageScan) {
			return MessageListPage{}, true, sErr
		}
		if err := ctx.Err(); err != nil {
			return MessageListPage{}, true, err
		}
		if onRetained != nil && len(page) > 0 {
			onRetained(len(page))
		}
		slices.Reverse(page)
		return MessageListPage{
			Messages: page,
			Total:    total,
			Offset:   offset,
			Limit:    limit,
			HasMore:  offset+len(page) < total,
		}, true, nil
	}

	// Deep non-monotonic offset: prefer constant-pass time-ordered scan on the same pinned
	// read view (preserving secondary-index selector exclusions before decoding) when
	// repeated upper-bound heap windows would take more than 2 passes. Base the estimate
	// on actual remaining matches (min(nonRootOffset+limit, nonRootTotal)) so final partial
	// pages that fit the budget are not over-rejected.
	targetEnd := min(nonRootOffset+limit, nonRootTotal)
	neededHeapPasses := (targetEnd + windowCap - 1) / windowCap
	if tryTimeOrdered != nil && neededHeapPasses > 2 {
		if tPage, ok, tErr := tryTimeOrdered(nonRootTotal, hasRoot); ok {
			return tPage, true, tErr
		}
	}
	if neededHeapPasses > maxNonMonotonicHeapPasses {
		return MessageListPage{}, true, ErrDeepOffsetBudgetExceeded
	}

	// Rare non-monotonic deep-offset fallback: bounded-memory upper-bound min-heap passes.
	page = make([]MessageRecord, 0, min(total-offset, limit))
	for skipped < nonRootOffset+limit && len(page) < limit && skipped < nonRootTotal {
		if err := ctx.Err(); err != nil {
			return MessageListPage{}, true, err
		}
		remNeed := (nonRootOffset + limit) - skipped
		passCap := min(remNeed, windowCap)
		passTop := make(messageMinHeap, 0, passCap)
		if onStreamPass != nil {
			onStreamPass()
		}
		_, _, sErr = stream(func(id string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			idBuf = append(idBuf[:0], id...)
			rec, ok, rErr := readAndMatch(idBuf)
			if rErr != nil {
				return rErr
			}
			if !ok || (hasRoot && rec.ID == rootRec.ID) {
				return nil
			}
			if hasUpper && !messageIsNewer(upperBound, rec) {
				return nil
			}
			pushTop(&passTop, passCap, rec)
			return nil
		})
		if sErr != nil {
			return MessageListPage{}, true, sErr
		}
		if err := ctx.Err(); err != nil {
			return MessageListPage{}, true, err
		}
		if onRetained != nil && len(passTop) > 0 {
			onRetained(len(passTop))
		}
		if len(passTop) == 0 {
			break
		}
		sort.Slice(passTop, func(i, j int) bool { return messageIsNewer(passTop[i], passTop[j]) })
		overlapStart := max(0, nonRootOffset-skipped)
		overlapEnd := min(len(passTop), nonRootOffset+limit-skipped)
		if overlapStart < overlapEnd {
			page = append(page, passTop[overlapStart:overlapEnd]...)
		}
		skipped += len(passTop)
		upperBound = passTop[len(passTop)-1]
		hasUpper = true
	}

	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	return MessageListPage{
		Messages: page,
		Total:    total,
		Offset:   offset,
		Limit:    limit,
		HasMore:  offset+len(page) < total,
	}, true, nil
}

func paginateMatchedMessages(
	ctx context.Context,
	matched []MessageRecord,
	offset, limit int,
	preserveRootID string,
) (MessageListPage, error) {
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, err
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].CreatedAt != matched[j].CreatedAt {
			return matched[i].CreatedAt > matched[j].CreatedAt
		}
		return matched[i].ID > matched[j].ID
	})
	if preserveRootID != "" {
		for i := 1; i < len(matched); i++ {
			if strings.ToLower(strings.TrimSpace(matched[i].ID)) == preserveRootID {
				// Promote the thread root to index 0 before pagination so page 0
				// always includes the root while subsequent pages remain complete.
				root := matched[i]
				copy(matched[1:i+1], matched[:i])
				matched[0] = root
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, err
	}
	total := len(matched)
	if offset >= total {
		return MessageListPage{
			Messages: nil,
			Total:    total,
			Offset:   offset,
			Limit:    limit,
			HasMore:  false,
		}, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := slices.Clone(matched[offset:end])
	return MessageListPage{
		Messages: page,
		Total:    total,
		Offset:   offset,
		Limit:    limit,
		HasMore:  offset+len(page) < total,
	}, nil
}

// queryMessagesPageOnReadViewLocked evaluates message pagination against a single
// pinned CollectionReadView snapshot. It first attempts selective secondary indexes
// (ordered most-selective first, hard-capped at maxCandidates IDs via streaming
// VisitIndexValueIDs) so opening a thread or narrow filter reads only matching rows.
// When no equality selector fits within maxCandidates (or none are set), it streams
// TreeDB's created_at index in bounded O(limit) memory (single-pass ring at offset 0).
// Caller must hold s.mu.RLock().
func (s *Service) queryMessagesPageOnReadViewLocked(
	ctx context.Context,
	selectors []messageIndexSelector,
	hasCreatedAtIdx bool,
	lower collections.IndexRangeBound,
	upper collections.IndexRangeBound,
	beforeCreatedAt int64,
	beforeID string,
	nowUnix int64,
	offset, limit int,
	preserveRootID string,
	excludeRootID string,
	strictStoreErr bool,
	strictRecordDecode bool,
	needTotal bool,
	checkHasMore bool,
	matches func(MessageRecord) bool,
) (MessageListPage, []string, bool, error) {
	if s.msgCol == nil {
		return MessageListPage{}, nil, true, nil
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, nil, true, err
	}
	view, err := s.msgCol.OpenCollectionReadViewContext(ctx)
	if err != nil {
		return MessageListPage{}, nil, true, err
	}
	defer func() { _ = view.Close() }()

	// Open the TemplateV1 materializer AFTER pinning view so every template
	// referenced by documents visible in view already exists in mat, avoiding
	// any collection re-entry / refresh inside VisitIndex* callbacks.
	var mat *collections.StoredDocumentJSONMaterializer
	if doccodec.IsTemplateV1(s.msgCol) {
		mat, err = s.msgCol.NewStoredDocumentJSONMaterializer()
		if err != nil {
			return MessageListPage{}, nil, true, err
		}
		defer func() { _ = mat.Close() }()
	}

	var (
		rawBuf  []byte
		jsonBuf []byte
	)
	readAndMatch := func(id []byte) (MessageRecord, bool, error) {
		var zero MessageRecord
		if err := ctx.Err(); err != nil {
			return zero, false, err
		}
		if excludeRootID != "" && strings.ToLower(strings.TrimSpace(string(id))) == excludeRootID {
			return zero, false, nil
		}
		var (
			raw    []byte
			format collections.DocumentFormat
			found  bool
			gErr   error
		)
		if s.testReadMessageErr != nil {
			gErr = s.testReadMessageErr(id)
		}
		if gErr == nil {
			raw, format, found, gErr = view.GetIntoWithFormat(id, rawBuf[:0])
			if raw != nil {
				rawBuf = raw
			}
		}
		if gErr != nil {
			if strictRecordDecode || (strictStoreErr && (ctx.Err() != nil || isStoreWideErr(gErr))) {
				return zero, false, gErr
			}
			return zero, false, nil
		}
		if !found || len(raw) == 0 {
			return zero, false, nil
		}
		jsonDoc := raw
		if format == collections.DocumentFormatTemplateV1 {
			if mat == nil {
				if strictRecordDecode {
					return zero, false, fmt.Errorf("coord: template-v1 document without materializer for message %q", string(id))
				}
				return zero, false, nil
			}
			inRaw := raw
			if s.testCorruptTemplatePayload != nil && s.testCorruptTemplatePayload(id) {
				inRaw = []byte("TD1D\xff\xff\xff\xff")
			}
			out, mErr := mat.MaterializeJSONInto(jsonBuf[:0], inRaw)
			if mErr != nil {
				if strictRecordDecode {
					return zero, false, mErr
				}
				return zero, false, nil
			}
			if len(out) == 0 {
				return zero, false, nil
			}
			jsonBuf = out
			jsonDoc = out
		}
		var rec MessageRecord
		if dErr := DecodeMessageRecord(jsonDoc, &rec); dErr != nil {
			if strictRecordDecode {
				return zero, false, fmt.Errorf("coord: decode message %q: %w", string(id), dErr)
			}
			return zero, false, nil
		}
		if !matches(rec) {
			return zero, false, nil
		}
		return rec, true, nil
	}

	// 1. Streaming K-way sorted merge-intersection across ALL applicable secondary
	// indexes (thread_lower, from_lower, participant, repo_lower, repo_empty,
	// priority, broadcast, agent) plus pre-read created_at window filtering and
	// bounded O(limit) page selection. Every posting list is read at most once per
	// pass without restarts, excluded rows are never passed to readAndMatch, and
	// retained memory stays strictly bounded by O(limit).
	if len(selectors) > 0 {
		// For first-page no-total feeds (ListMessages / ListMessagesFeed) that do not
		// preserve a root, probe narrow backward created_at windows with a small document
		// read budget BEFORE entering the selector counting pass so busy repositories
		// return O(limit) recent matches instead of decoding their full history. Sparse
		// repositories or overflowing bursts fall back immediately to the selector path.
		if !needTotal && offset == 0 && limit > 0 && preserveRootID == "" && hasCreatedAtIdx {
			target := limit
			if checkHasMore {
				target = limit + 1
			}
			maxRecentReads := min(max(target*8, 256), 512)
			rPage, rOK, rErr := s.scanCreatedAtRecentSliceOnReadView(
				ctx, view, lower, upper, beforeCreatedAt, beforeID, nowUnix, limit, checkHasMore, maxRecentReads, readAndMatch,
			)
			if rErr != nil {
				return MessageListPage{}, []string{"created_at"}, true, rErr
			}
			if rOK {
				return rPage, []string{"created_at"}, true, nil
			}
		}

		// For narrow bounded [lower, upper] windows (<= 1h) paired with selectors,
		// try a single row-capped created_at scan first so broad selectors do not open
		// posting cursors across unrelated historical seconds. For open-ended recent
		// SinceUnix windows on broad (non-thread/non-sender) selectors, start
		// selector-first (zero range scans on selective repos) and switch once to
		// the row-capped time-first scan if > 8 out-of-window seconds are hit.
		maxTimeAllowed := defaultMaxTimeOrderSelectorIDs
		if s.testMaxTimeOrderSelectorIDs > 0 {
			maxTimeAllowed = s.testMaxTimeOrderSelectorIDs
		}
		if hasCreatedAtIdx && !lower.Unbounded && !upper.Unbounded {
			if lv, ok1 := lower.Value.(int64); ok1 {
				if uv, ok2 := upper.Value.(int64); ok2 && uv >= lv && uv-lv <= 3600 {
					nPage, nOK, nErr := s.scanCreatedAtSingleWindowWithSelectorsOnReadView(
						ctx, view, selectors, lower, upper, beforeCreatedAt, beforeID,
						offset, limit, preserveRootID, maxTimeAllowed, false, 0, false, readAndMatch,
					)
					if nOK {
						nUsed := []string{"created_at"}
						for _, sel := range selectors {
							for _, idx := range sel.indexes {
								if !slices.Contains(nUsed, idx) {
									nUsed = append(nUsed, idx)
								}
							}
						}
						return nPage, nUsed, true, nErr
					}
				}
			}
		}

		allowOpenShortTimeFirst := false
		if hasCreatedAtIdx && !lower.Unbounded && upper.Unbounded {
			if lv, ok1 := lower.Value.(int64); ok1 && nowUnix >= lv && nowUnix-lv <= 3600 {
				isSelective := false
				for _, sel := range selectors {
					for _, idx := range sel.indexes {
						if idx == "thread_lower" || idx == "from_lower" || idx == "to_lower" {
							isSelective = true
							break
						}
					}
					if isSelective {
						break
					}
				}
				allowOpenShortTimeFirst = !isSelective
			}
		}

		legacyCap := defaultMaxDirectIndexedCandidates
		if s.testMaxIndexedCandidates > 0 {
			legacyCap = s.testMaxIndexedCandidates
		}
		var (
			usedIndexes    []string
			usedCreatedAt  bool
			legacyOverflow bool
			timeFirstTried bool
		)
		stream := func(emit func(id string) error) (bool, bool, error) {
			var legacyBatch map[string]string
			maxOOW := 0
			if allowOpenShortTimeFirst && !timeFirstTried {
				maxOOW = 8
			}
			secVerifier := &createdAtSecondVerifier{
				ctx:                ctx,
				view:               view,
				lower:              lower,
				upper:              upper,
				beforeCreatedAt:    beforeCreatedAt,
				beforeID:           beforeID,
				maxOutOfWindowSecs: maxOOW,
				onVisit:            s.testOnIndexPostingVisit,
				injectErr:          s.testPostingCursorErr,
			}
			defer secVerifier.close()
			flushLegacy := func() error {
				if len(legacyBatch) == 0 {
					return nil
				}
				filtered, ok, fErr := filterIDSetByCreatedAt(ctx, view, legacyBatch, lower, upper, beforeCreatedAt, beforeID, s.testOnCreatedAtRangeScan)
				if fErr != nil {
					clear(legacyBatch)
					return fErr
				}
				if ok {
					usedCreatedAt = true
				} else {
					filtered = legacyBatch
				}
				if len(filtered) > 0 {
					legacyIDs := make([]string, 0, len(filtered))
					for id := range filtered {
						legacyIDs = append(legacyIDs, id)
					}
					slices.Sort(legacyIDs)
					for _, id := range legacyIDs {
						if err := emit(id); err != nil {
							return err
						}
					}
				}
				clear(legacyBatch)
				return nil
			}

			used, handled, iErr := streamIntersectedSelectorsOnReadView(
				ctx, view, selectors, s.testOnIndexPostingVisit, s.testPostingCursorErr,
				func(id string) error {
					if excludeRootID != "" && strings.ToLower(strings.TrimSpace(id)) == excludeRootID {
						return nil
					}
					if !hasCreatedAtIdx || (lower.Unbounded && upper.Unbounded) {
						return emit(id)
					}
					inWin, resolved, cErr := secVerifier.check(id)
					if cErr != nil {
						return cErr
					}
					if resolved {
						usedCreatedAt = true
						if !inWin {
							return nil
						}
						return emit(id)
					}
					// Drop nonexistent seed IDs (e.g. synthetic thread IDs with no root doc)
					// before counting toward the single-batch legacy cap.
					if _, _, found, gErr := view.GetIntoWithFormat([]byte(id), nil); gErr == nil && !found {
						return nil
					}
					if legacyBatch == nil {
						legacyBatch = make(map[string]string, min(legacyCap, 16))
					}
					legacyBatch[id] = id
					// Never restart fleet-wide created_at range scans per legacy batch:
					// if real legacy IDs exceed the single-batch cap, fall back once to
					// the selector-filtered time-ordered created_at scan on this view.
					if len(legacyBatch) > legacyCap {
						return errLegacyTimeOrderFallback
					}
					return nil
				},
			)
			if errors.Is(iErr, errLegacyTimeOrderFallback) {
				legacyOverflow = true
				return false, false, nil
			}
			if errors.Is(iErr, errBroadSelectorTimeFirst) {
				timeFirstTried = true
				return false, false, nil
			}
			if len(usedIndexes) == 0 && len(used) > 0 {
				usedIndexes = used
			}
			if !handled {
				return false, false, nil
			}
			if iErr != nil {
				return true, false, iErr
			}
			if err := flushLegacy(); err != nil {
				return true, false, err
			}
			// Both the primary selector stream and the sorted legacy tail read the same
			// pinned read view deterministically; let selectPageFromIDStream's Pass-1
			// observed monotonicity check decide whether positional paging is safe.
			return true, true, nil
		}

		var tryTimeOrdered func(expectedNonRootTotal int, expectedHasRoot bool) (MessageListPage, bool, error)
		if hasCreatedAtIdx {
			tryTimeOrdered = func(expectedNonRootTotal int, expectedHasRoot bool) (MessageListPage, bool, error) {
				tPage, tUsed, ok, tErr := s.selectTimeOrderedPageWithSelectorsOnReadView(
					ctx, view, selectors, lower, upper, beforeCreatedAt, beforeID, offset, limit, preserveRootID,
					true, expectedNonRootTotal, expectedHasRoot, readAndMatch,
				)
				if !ok {
					return MessageListPage{}, false, nil
				}
				for _, idx := range tUsed {
					if !slices.Contains(usedIndexes, idx) {
						usedIndexes = append(usedIndexes, idx)
					}
				}
				usedCreatedAt = true
				return tPage, true, tErr
			}
		}

		page, handled, sErr := selectPageFromIDStream(
			ctx, offset, limit, preserveRootID, s.testSelectionWindowCap,
			s.testOnRetainedCandidates, s.testOnStreamPass, stream, tryTimeOrdered, readAndMatch,
		)
		if handled {
			if usedCreatedAt && !slices.Contains(usedIndexes, "created_at") {
				usedIndexes = append(usedIndexes, "created_at")
			}
			return page, usedIndexes, true, sErr
		}
		if timeFirstTried && hasCreatedAtIdx {
			nPage, nOK, nErr := s.scanCreatedAtSingleWindowWithSelectorsOnReadView(
				ctx, view, selectors, lower, upper, beforeCreatedAt, beforeID,
				offset, limit, preserveRootID, maxTimeAllowed, false, 0, false, readAndMatch,
			)
			if nOK {
				nUsed := []string{"created_at"}
				for _, sel := range selectors {
					for _, idx := range sel.indexes {
						if !slices.Contains(nUsed, idx) {
							nUsed = append(nUsed, idx)
						}
					}
				}
				return nPage, nUsed, true, nErr
			}
			page, handled, sErr = selectPageFromIDStream(
				ctx, offset, limit, preserveRootID, s.testSelectionWindowCap,
				s.testOnRetainedCandidates, s.testOnStreamPass, stream, tryTimeOrdered, readAndMatch,
			)
			if handled {
				if usedCreatedAt && !slices.Contains(usedIndexes, "created_at") {
					usedIndexes = append(usedIndexes, "created_at")
				}
				return page, usedIndexes, true, sErr
			}
		}
		if legacyOverflow && hasCreatedAtIdx {
			page, used, ok, err := s.selectTimeOrderedPageWithSelectorsOnReadView(
				ctx, view, selectors, lower, upper, beforeCreatedAt, beforeID, offset, limit, preserveRootID,
				false, 0, false, readAndMatch,
			)
			if ok {
				return page, used, true, err
			}
			// Both selector cardinality and time-window cardinality exceeded maxAllowed:
			// stream selectors directly in O(limit) memory while retaining index-side
			// timestamp and keyset-cursor filtering via secVerifier. For strict
			// record-decode callers with an explicit upper bound, cap nonstandard legacy
			// IDs to a single bounded flush (never restarting range scans per batch);
			// best-effort callers stream unresolved legacy IDs directly so emitted
			// cursors remain usable at any history size.
			directUsed := []string(nil)
			directStream := func(emit func(id string) error) (bool, bool, error) {
				secVerifier := &createdAtSecondVerifier{
					ctx:             ctx,
					view:            view,
					lower:           lower,
					upper:           upper,
					beforeCreatedAt: beforeCreatedAt,
					beforeID:        beforeID,
					onVisit:         s.testOnIndexPostingVisit,
					injectErr:       s.testPostingCursorErr,
				}
				defer secVerifier.close()
				var (
					nonStdBatch      map[string]string
					nonStdOverflowed bool
				)
				flushNonStd := func() error {
					if len(nonStdBatch) == 0 {
						return nil
					}
					filtered, ok, fErr := filterIDSetByCreatedAt(ctx, view, nonStdBatch, lower, upper, beforeCreatedAt, beforeID, s.testOnCreatedAtRangeScan)
					if fErr != nil {
						clear(nonStdBatch)
						return fErr
					}
					if !ok {
						filtered = nonStdBatch
					}
					if len(filtered) > 0 {
						ids := make([]string, 0, len(filtered))
						for id := range filtered {
							ids = append(ids, id)
						}
						slices.Sort(ids)
						for _, id := range ids {
							if err := emit(id); err != nil {
								clear(nonStdBatch)
								return err
							}
						}
					}
					clear(nonStdBatch)
					return nil
				}
				drainNonStdDirect := func() error {
					if len(nonStdBatch) == 0 {
						return nil
					}
					ids := make([]string, 0, len(nonStdBatch))
					for id := range nonStdBatch {
						ids = append(ids, id)
					}
					clear(nonStdBatch)
					slices.Sort(ids)
					for _, id := range ids {
						if err := emit(id); err != nil {
							return err
						}
					}
					return nil
				}
				u, h, iErr := streamIntersectedSelectorsOnReadView(
					ctx, view, selectors, s.testOnIndexPostingVisit, s.testPostingCursorErr,
					func(id string) error {
						if excludeRootID != "" && strings.ToLower(strings.TrimSpace(id)) == excludeRootID {
							return nil
						}
						if lower.Unbounded && upper.Unbounded {
							return emit(id)
						}
						inWin, resolved, cErr := secVerifier.check(id)
						if cErr != nil {
							return cErr
						}
						if resolved {
							if !inWin {
								return nil
							}
							return emit(id)
						}
						if upper.Unbounded || !strictRecordDecode || nonStdOverflowed {
							// Open-ended, best-effort, or post-overflow continuation: stream
							// unresolved legacy IDs directly in O(limit) memory with zero
							// timestamp range rescans (matches(rec) enforces bounds and strict
							// callers still propagate decode/read errors).
							return emit(id)
						}
						if nonStdBatch == nil {
							nonStdBatch = make(map[string]string, min(legacyCap, 16))
						}
						if len(nonStdBatch) >= legacyCap {
							// Overflowed the single-pass legacy pre-filter buffer: drain what
							// we buffered without restarting range scans and stream remaining
							// unresolved legacy IDs directly so emitted strict cursors remain
							// usable at any legacy history size.
							nonStdOverflowed = true
							if err := drainNonStdDirect(); err != nil {
								return err
							}
							return emit(id)
						}
						nonStdBatch[id] = id
						return nil
					},
				)
				if len(directUsed) == 0 && len(u) > 0 {
					directUsed = u
				}
				if iErr != nil {
					return h, false, iErr
				}
				if err := flushNonStd(); err != nil {
					return h, false, err
				}
				return h, true, nil
			}
			dPage, dHandled, dErr := selectPageFromIDStream(
				ctx, offset, limit, preserveRootID, s.testSelectionWindowCap,
				s.testOnRetainedCandidates, s.testOnStreamPass, directStream, nil, readAndMatch,
			)
			if dHandled {
				return dPage, directUsed, true, dErr
			}
		}
	}

	if !hasCreatedAtIdx {
		return MessageListPage{}, nil, false, nil
	}

	// 2. Unfiltered bounded O(limit) created_at index streaming on the same pinned snapshot.
	// Slice-only callers (ListMessages and ListMessagesFeed, which omit Total) walk disjoint
	// backward recency windows so recent-message reads stop after Limit (or Limit+1 when
	// checkHasMore is set) matches without scanning the entire archive, while still widening
	// past MaxMessageTTLSec for older non-expiring rows.
	if !needTotal && offset == 0 && limit > 0 && preserveRootID == "" {
		page, ok, scanErr := s.scanCreatedAtRecentSliceOnReadView(
			ctx, view, lower, upper, beforeCreatedAt, beforeID, nowUnix, limit, checkHasMore, 0, readAndMatch,
		)
		if !ok {
			return MessageListPage{}, nil, false, nil
		}
		return page, []string{"created_at"}, true, scanErr
	}

	page, ok, scanErr := s.scanCreatedAtPageOnReadView(
		ctx, view, lower, upper, beforeCreatedAt, beforeID, offset, limit, preserveRootID, nil, false, 0, false, readAndMatch,
	)
	if !ok {
		return MessageListPage{}, nil, false, nil
	}
	return page, []string{"created_at"}, true, scanErr
}

// scanCreatedAtRecentSliceOnReadView serves unfiltered ListMessages / ListMessagesFeed calls
// (needTotal == false, offset == 0) by probing disjoint backward time windows on the pinned
// created_at index ([now-1h, +inf), [now-24h, now-1h), [now-7d, now-24h), [now-30d, now-7d),
// [lower, now-30d)). When checkHasMore is true, it probes for limit+1 matches to compute exact
// HasMore without scanning the rest of the archive.
func (s *Service) scanCreatedAtRecentSliceOnReadView(
	ctx context.Context,
	view *collections.CollectionReadView,
	lower collections.IndexRangeBound,
	upperBound collections.IndexRangeBound,
	beforeCreatedAt int64,
	beforeID string,
	nowUnix int64,
	limit int,
	checkHasMore bool,
	maxRecentReads int,
	readAndMatch func([]byte) (MessageRecord, bool, error),
) (MessageListPage, bool, error) {
	if limit <= 0 {
		return MessageListPage{Limit: limit}, true, nil
	}
	target := limit
	if checkHasMore {
		target = limit + 1
	}
	docsRead := 0
	anchor := nowUnix
	if !upperBound.Unbounded {
		if uv, ok := upperBound.Value.(int64); ok && uv > 0 && uv < anchor {
			anchor = uv
		}
	}
	// Because TreeDB's VisitIndexRangeIDs iterates ascending (rejects Desc),
	// probe narrow recent windows first so busy fleets stop once limit+1
	// matches are collected instead of decoding a full hour of messages.
	cutoffs := [...]int64{
		anchor - 1,
		anchor - 5,
		anchor - 15,
		anchor - 60,
		anchor - 300,
		anchor - 900,
		anchor - 3600,
		anchor - 86400,
		anchor - 7*86400,
		anchor - MaxMessageTTLSec,
	}
	var minVal int64
	hasLower := false
	if !lower.Unbounded {
		if v, ok := lower.Value.(int64); ok {
			minVal = v
			hasLower = true
		}
	}

	collected := make([]MessageRecord, 0, target)
	prevLower := int64(0)
	for i := 0; i <= len(cutoffs) && len(collected) < target; i++ {
		if err := ctx.Err(); err != nil {
			return MessageListPage{}, true, err
		}
		upper := upperBound
		if i > 0 {
			upper = collections.IndexRangeBound{Value: prevLower, Inclusive: false}
		}
		var wLower collections.IndexRangeBound
		isFinal := false
		if i < len(cutoffs) && cutoffs[i] > 0 {
			if hasLower && cutoffs[i] <= minVal {
				wLower = lower
				isFinal = true
			} else {
				wLower = collections.IndexRangeBound{Value: cutoffs[i], Inclusive: true}
			}
		} else {
			wLower = lower
			isFinal = true
		}
		if !upper.Unbounded && !wLower.Unbounded {
			if lv, ok := wLower.Value.(int64); ok {
				if uv, ok2 := upper.Value.(int64); ok2 {
					if lv > uv || (lv == uv && (!wLower.Inclusive || !upper.Inclusive)) {
						break
					}
				}
			}
		}

		rem := target - len(collected)
		if s.testOnCreatedAtRangeScan != nil {
			s.testOnCreatedAtRangeScan()
		}
		// TreeDB's VisitIndexRangeIDs iterates ascending (rejects Desc). Collect up to
		// maxWinIDs raw IDs for this window (zero document reads), then walk backwards
		// newest-first stopping immediately after rem matches so a dense same-second
		// burst only decodes limit+1 documents instead of the entire burst. If a window
		// exceeds maxWinIDs, fall back cleanly to the bounded O(rem) ring buffer.
		const maxWinIDs = defaultMaxTimeOrderSelectorIDs
		winIDs := make([]string, 0, min(rem*4, 256))
		overflowed := false
		var ring []MessageRecord
		winCount := 0
		var idBuf []byte
		rangeVisits := 0
		if err := visitCreatedAtWindowIDs(ctx, view, wLower, upper, beforeCreatedAt, beforeID, func(id []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			rangeVisits++
			if s.testPostingCursorErr != nil {
				if pErr := s.testPostingCursorErr("created_at", rangeVisits); pErr != nil {
					return false, pErr
				}
			}
			if !overflowed {
				if len(winIDs) < maxWinIDs {
					winIDs = append(winIDs, string(id))
					return true, nil
				}
				if maxRecentReads > 0 {
					overflowed = true
					return false, nil
				}
				overflowed = true
				ring = make([]MessageRecord, rem)
				for _, prevID := range winIDs {
					idBuf = append(idBuf[:0], prevID...)
					rec, ok, rErr := readAndMatch(idBuf)
					if rErr != nil {
						return false, rErr
					}
					if ok {
						ring[winCount%rem] = rec
						winCount++
					}
				}
				winIDs = nil
			}
			rec, ok, rErr := readAndMatch(id)
			if rErr != nil {
				return false, rErr
			}
			if ok {
				ring[winCount%rem] = rec
				winCount++
			}
			return true, nil
		}); err != nil {
			if errors.Is(err, collections.ErrIndexNotFound) {
				return MessageListPage{}, false, nil
			}
			return MessageListPage{}, true, err
		}
		if err := ctx.Err(); err != nil {
			return MessageListPage{}, true, err
		}
		if overflowed && maxRecentReads > 0 {
			return MessageListPage{}, false, nil
		}
		if !overflowed {
			for j := len(winIDs) - 1; j >= 0 && len(collected) < target; j-- {
				if err := ctx.Err(); err != nil {
					return MessageListPage{}, true, err
				}
				if maxRecentReads > 0 && docsRead >= maxRecentReads {
					return MessageListPage{}, false, nil
				}
				docsRead++
				idBuf = append(idBuf[:0], winIDs[j]...)
				rec, ok, rErr := readAndMatch(idBuf)
				if rErr != nil {
					return MessageListPage{}, true, rErr
				}
				if ok {
					collected = append(collected, rec)
				}
			}
		} else {
			n := min(winCount, rem)
			for j := 0; j < n; j++ {
				collected = append(collected, ring[(winCount-1-j)%rem])
			}
		}
		if isFinal {
			break
		}
		prevLower = cutoffs[i]
	}

	hasMore := false
	if checkHasMore && len(collected) > limit {
		hasMore = true
		collected = collected[:limit]
	}
	return MessageListPage{
		Messages: collected,
		Total:    len(collected),
		Offset:   0,
		Limit:    limit,
		HasMore:  hasMore,
	}, true, nil
}

// selectTimeOrderedPageWithSelectorsOnReadView resolves a selector-filtered page
// in ascending (CreatedAt, ID) order on the pinned read view while strictly bounding
// materialized ID memory to maxAllowed (default defaultMaxTimeOrderSelectorIDs) and
// NEVER restarting selector postings across multiple timestamp chunks:
//   - Branch 1 (|S| <= maxAllowed): collects exact sortedIDSet once and scans created_at.
//   - Branch 2 (|S| > maxAllowed && |T| <= maxAllowed): collects the narrow created_at window
//     in one bounded chunk and intersects it with a single early-stopping selector pass.
//   - Branch 3 (|S| > maxAllowed && |T| > maxAllowed): aborts immediately and returns ok=false
//     so callers stream selectors directly in O(limit) memory with zero chunked restarts
//     (until upstream TreeDB adds a CollectionReadView point-membership/compound-range API).
func (s *Service) selectTimeOrderedPageWithSelectorsOnReadView(
	ctx context.Context,
	view *collections.CollectionReadView,
	selectors []messageIndexSelector,
	lower collections.IndexRangeBound,
	upper collections.IndexRangeBound,
	beforeCreatedAt int64,
	beforeID string,
	offset, limit int,
	preserveRootID string,
	expectExactTotal bool,
	expectedNonRootTotal int,
	expectedHasRoot bool,
	readAndMatch func([]byte) (MessageRecord, bool, error),
) (MessageListPage, []string, bool, error) {
	maxAllowed := defaultMaxTimeOrderSelectorIDs
	if s.testMaxTimeOrderSelectorIDs > 0 {
		maxAllowed = s.testMaxTimeOrderSelectorIDs
	}
	var allowed sortedIDSet
	capped := false
	used, handled, err := streamIntersectedSelectorsOnReadView(
		ctx, view, selectors, s.testOnIndexPostingVisit, s.testPostingCursorErr,
		func(id string) error {
			if len(allowed.ends) >= maxAllowed {
				capped = true
				return errStopSelectorCap
			}
			allowed.appendSorted(id)
			return nil
		},
	)
	if !handled {
		return MessageListPage{}, nil, false, nil
	}
	if err != nil && !errors.Is(err, errStopSelectorCap) {
		return MessageListPage{}, used, true, err
	}
	if s.testOnSelectorMaterialize != nil && len(allowed.ends) > 0 {
		s.testOnSelectorMaterialize(len(allowed.ends))
	}
	if capped {
		allowed = sortedIDSet{}
		page, ok, scanErr := s.scanCreatedAtSingleWindowWithSelectorsOnReadView(
			ctx, view, selectors, lower, upper, beforeCreatedAt, beforeID, offset, limit, preserveRootID, maxAllowed,
			expectExactTotal, expectedNonRootTotal, expectedHasRoot, readAndMatch,
		)
		if !ok {
			return MessageListPage{}, nil, false, nil
		}
		if !slices.Contains(used, "created_at") {
			used = append(used, "created_at")
		}
		return page, used, true, scanErr
	}
	if len(allowed.ends) == 0 {
		return MessageListPage{Offset: offset, Limit: limit}, used, true, nil
	}
	page, ok, scanErr := s.scanCreatedAtPageOnReadView(
		ctx, view, lower, upper, beforeCreatedAt, beforeID, offset, limit, preserveRootID,
		&allowed, expectExactTotal, expectedNonRootTotal, expectedHasRoot, readAndMatch,
	)
	if !ok {
		return MessageListPage{}, nil, false, nil
	}
	if !slices.Contains(used, "created_at") {
		used = append(used, "created_at")
	}
	return page, used, true, scanErr
}

// scanCreatedAtSingleWindowWithSelectorsOnReadView handles broad selectors paired with
// a narrow SinceUnix window (<= maxWindowIDs rows in created_at >= lower) using at most
// ONE bounded created_at scan and ONE early-stopping selector pass. If the created_at
// window exceeds maxWindowIDs, it stops immediately and returns ok=false instead of
// restarting selector cursors across multiple chunks.
func (s *Service) scanCreatedAtSingleWindowWithSelectorsOnReadView(
	ctx context.Context,
	view *collections.CollectionReadView,
	selectors []messageIndexSelector,
	lower collections.IndexRangeBound,
	upper collections.IndexRangeBound,
	beforeCreatedAt int64,
	beforeID string,
	offset, limit int,
	preserveRootID string,
	maxWindowIDs int,
	expectExactTotal bool,
	expectedNonRootTotal int,
	expectedHasRoot bool,
	readAndMatch func([]byte) (MessageRecord, bool, error),
) (MessageListPage, bool, error) {
	if maxWindowIDs <= 0 {
		maxWindowIDs = defaultMaxTimeOrderSelectorIDs
	}
	chunk := make([]string, 0, min(maxWindowIDs, 256))
	chunkSet := make(map[string]bool, min(maxWindowIDs, 256))
	maxChunkID := ""
	overflowed := false

	if s.testOnCreatedAtRangeScan != nil {
		s.testOnCreatedAtRangeScan()
	}
	if err := visitCreatedAtWindowIDs(ctx, view, lower, upper, beforeCreatedAt, beforeID, func(id []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		idStr := string(id)
		if _, exists := chunkSet[idStr]; !exists {
			if len(chunk) >= maxWindowIDs {
				overflowed = true
				return false, nil
			}
			chunk = append(chunk, idStr)
			chunkSet[idStr] = false
			if idStr > maxChunkID {
				maxChunkID = idStr
			}
		}
		return true, nil
	}); err != nil {
		if errors.Is(err, collections.ErrIndexNotFound) {
			return MessageListPage{}, false, nil
		}
		return MessageListPage{}, true, err
	}
	if overflowed {
		return MessageListPage{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	if len(chunk) == 0 {
		if expectExactTotal && (expectedNonRootTotal != 0 || expectedHasRoot) {
			return MessageListPage{}, false, nil
		}
		return MessageListPage{Offset: offset, Limit: limit}, true, nil
	}
	if s.testOnSelectorMaterialize != nil {
		s.testOnSelectorMaterialize(len(chunk))
	}

	// Single early-stopping selector pass: stops as soon as all window IDs are matched
	// or the ascending selector stream moves strictly past maxChunkID.
	matchedIDs := 0
	_, handled, selErr := streamIntersectedSelectorsOnReadView(
		ctx, view, selectors, s.testOnIndexPostingVisit, s.testPostingCursorErr,
		func(id string) error {
			if id > maxChunkID {
				return errStopSelectorCap
			}
			if seen, ok := chunkSet[id]; ok && !seen {
				chunkSet[id] = true
				matchedIDs++
				if matchedIDs >= len(chunkSet) {
					return errStopSelectorCap
				}
			}
			return nil
		},
	)
	if !handled {
		return MessageListPage{}, false, nil
	}
	if selErr != nil && !errors.Is(selErr, errStopSelectorCap) {
		return MessageListPage{}, true, selErr
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}

	var ring []MessageRecord
	if offset == 0 && limit > 0 {
		ring = make([]MessageRecord, limit)
	}
	var (
		rootRec      MessageRecord
		hasRoot      bool
		nonRootTotal int
		idBuf        []byte
	)
	for _, id := range chunk {
		if !chunkSet[id] {
			continue
		}
		idBuf = append(idBuf[:0], id...)
		rec, matched, rErr := readAndMatch(idBuf)
		if rErr != nil {
			return MessageListPage{}, true, rErr
		}
		if !matched {
			continue
		}
		if preserveRootID != "" && strings.ToLower(strings.TrimSpace(rec.ID)) == preserveRootID {
			if hasRoot {
				if len(ring) > 0 {
					ring[nonRootTotal%len(ring)] = rootRec
				}
				nonRootTotal++
			}
			rootRec = rec
			hasRoot = true
		} else {
			if len(ring) > 0 {
				ring[nonRootTotal%len(ring)] = rec
			}
			nonRootTotal++
		}
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	if expectExactTotal && (nonRootTotal != expectedNonRootTotal || hasRoot != expectedHasRoot) {
		return MessageListPage{}, false, nil
	}

	total := nonRootTotal
	if hasRoot {
		total++
	}
	if total == 0 || offset >= total {
		return MessageListPage{Total: total, Offset: offset, Limit: limit}, true, nil
	}
	if offset == 0 {
		if limit <= 0 {
			return MessageListPage{Total: total, Offset: 0, Limit: limit, HasMore: total > 0}, true, nil
		}
		pageCap := min(total, limit)
		page := make([]MessageRecord, 0, pageCap)
		rem := limit
		if hasRoot {
			page = append(page, rootRec)
			rem--
		}
		n := min(nonRootTotal, rem)
		for i := 0; i < n; i++ {
			page = append(page, ring[(nonRootTotal-1-i)%len(ring)])
		}
		if err := ctx.Err(); err != nil {
			return MessageListPage{}, true, err
		}
		return MessageListPage{
			Messages: page,
			Total:    total,
			Offset:   0,
			Limit:    limit,
			HasMore:  len(page) < total,
		}, true, nil
	}

	nonRootOffset := offset
	if hasRoot {
		nonRootOffset = offset - 1
	}
	wantEnd := nonRootTotal - nonRootOffset
	wantStart := max(0, wantEnd-limit)
	page := make([]MessageRecord, 0, wantEnd-wantStart)
	seen := 0
	for _, id := range chunk {
		if !chunkSet[id] {
			continue
		}
		idBuf = append(idBuf[:0], id...)
		rec, matched, rErr := readAndMatch(idBuf)
		if rErr != nil {
			return MessageListPage{}, true, rErr
		}
		if matched && !(hasRoot && rec.ID == rootRec.ID) {
			if seen >= wantStart && seen < wantEnd {
				page = append(page, rec)
			}
			seen++
			if seen >= wantEnd {
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	slices.Reverse(page)
	return MessageListPage{
		Messages: page,
		Total:    total,
		Offset:   offset,
		Limit:    limit,
		HasMore:  offset+len(page) < total,
	}, true, nil
}

func (s *Service) scanCreatedAtPageOnReadView(
	ctx context.Context,
	view *collections.CollectionReadView,
	lower collections.IndexRangeBound,
	upper collections.IndexRangeBound,
	beforeCreatedAt int64,
	beforeID string,
	offset, limit int,
	preserveRootID string,
	allowed *sortedIDSet,
	expectExactTotal bool,
	expectedNonRootTotal int,
	expectedHasRoot bool,
	readAndMatch func([]byte) (MessageRecord, bool, error),
) (MessageListPage, bool, error) {
	if s.testOnCreatedAtRangeScan != nil {
		s.testOnCreatedAtRangeScan()
	}

	var ring []MessageRecord
	if offset == 0 && limit > 0 {
		ring = make([]MessageRecord, limit)
	}

	var (
		rootRec      MessageRecord
		hasRoot      bool
		nonRootTotal int
	)
	if err := visitCreatedAtWindowIDs(ctx, view, lower, upper, beforeCreatedAt, beforeID, func(id []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if allowed != nil && !allowed.contains(id) {
			return true, nil
		}
		rec, ok, rErr := readAndMatch(id)
		if rErr != nil {
			return false, rErr
		}
		if ok {
			if preserveRootID != "" && strings.ToLower(strings.TrimSpace(rec.ID)) == preserveRootID {
				if hasRoot {
					if len(ring) > 0 {
						ring[nonRootTotal%len(ring)] = rootRec
					}
					nonRootTotal++
				}
				rootRec = rec
				hasRoot = true
			} else {
				if len(ring) > 0 {
					ring[nonRootTotal%len(ring)] = rec
				}
				nonRootTotal++
			}
		}
		return true, nil
	}); err != nil {
		if errors.Is(err, collections.ErrIndexNotFound) {
			return MessageListPage{}, false, nil
		}
		return MessageListPage{}, true, err
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	if expectExactTotal && (nonRootTotal != expectedNonRootTotal || hasRoot != expectedHasRoot) {
		return MessageListPage{}, false, nil
	}

	total := nonRootTotal
	if hasRoot {
		total++
	}
	if total == 0 || offset >= total {
		return MessageListPage{Total: total, Offset: offset, Limit: limit}, true, nil
	}
	if offset == 0 {
		if limit <= 0 {
			return MessageListPage{Total: total, Offset: 0, Limit: limit, HasMore: total > 0}, true, nil
		}
		pageCap := min(total, limit)
		page := make([]MessageRecord, 0, pageCap)
		rem := limit
		if hasRoot {
			page = append(page, rootRec)
			rem--
		}
		n := min(nonRootTotal, rem)
		for i := 0; i < n; i++ {
			page = append(page, ring[(nonRootTotal-1-i)%len(ring)])
		}
		if err := ctx.Err(); err != nil {
			return MessageListPage{}, true, err
		}
		return MessageListPage{
			Messages: page,
			Total:    total,
			Offset:   0,
			Limit:    limit,
			HasMore:  len(page) < total,
		}, true, nil
	}
	if s.testAfterCreatedAtCountHook != nil {
		s.testAfterCreatedAtCountHook()
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}

	nonRootOffset := offset
	if hasRoot {
		nonRootOffset = offset - 1
	}
	wantEnd := nonRootTotal - nonRootOffset
	wantStart := max(0, wantEnd-limit)
	page := make([]MessageRecord, 0, wantEnd-wantStart)
	seen := 0
	if s.testOnCreatedAtRangeScan != nil {
		s.testOnCreatedAtRangeScan()
	}
	if err := visitCreatedAtWindowIDs(ctx, view, lower, upper, beforeCreatedAt, beforeID, func(id []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if allowed != nil && !allowed.contains(id) {
			return true, nil
		}
		rec, ok, rErr := readAndMatch(id)
		if rErr != nil {
			return false, rErr
		}
		if ok && !(hasRoot && rec.ID == rootRec.ID) {
			if seen >= wantStart && seen < wantEnd {
				page = append(page, rec)
			}
			seen++
			if seen >= wantEnd {
				return false, nil
			}
		}
		return true, nil
	}); err != nil {
		return MessageListPage{}, true, err
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, true, err
	}
	slices.Reverse(page)
	return MessageListPage{
		Messages: page,
		Total:    total,
		Offset:   offset,
		Limit:    limit,
		HasMore:  offset+len(page) < total,
	}, true, nil
}

// ListMessages returns recent messages across all agents for dashboard / owner inspection.
// Individual unreadable records are skipped best-effort so callers retain readable matches.
func (s *Service) ListMessages(ctx context.Context, opts MessageListOptions) []MessageRecord {
	page, _ := s.listMessagesPageWithOptions(ctx, opts, false, false, false, false)
	return page.Messages
}

// isStoreWideErr reports whether an error reflects cancellation or a closed/unavailable
// store (rather than an isolated per-record read error).
func isStoreWideErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, treedb.ErrClosed) ||
		errors.Is(err, os.ErrClosed)
}

// ListMessagesFeed serves dashboard feed refreshes that do not require an exact total:
//   - Unfiltered and repository-scoped first-page reads walk disjoint backward recency
//     windows stopping at Limit+1 matches to compute HasMore without decoding the entire
//     archive.
//   - Individual unreadable/corrupt records (including isolated document read errors)
//     are skipped best-effort so one bad row cannot take down the feed, while store-wide
//     failures (closed DB, index scan errors) and context cancellation still propagate.
func (s *Service) ListMessagesFeed(ctx context.Context, opts MessageListOptions) (MessageListPage, error) {
	return s.listMessagesPageWithOptions(ctx, opts, false, true, false, true)
}

// ListMessagesPage returns a paginated slice of messages across all agents for
// dashboard / owner inspection, ordered newest-first (CreatedAt DESC, ID DESC).
// When PreserveRoot is true with a non-empty ThreadID, any matching root message
// (ID == ThreadID) is promoted to index 0 before pagination so page 0 retains
// the root without dropping or duplicating messages across subsequent pages.
// Context cancellation, storage read, template materialization, and document
// decode errors are propagated strictly.
func (s *Service) ListMessagesPage(ctx context.Context, opts MessageListOptions) (MessageListPage, error) {
	return s.listMessagesPageWithOptions(ctx, opts, true, true, true, false)
}

// ListMessagesPageBestEffort returns an exact-total paginated slice while
// skipping individual unreadable/corrupt records (including isolated document
// read errors) so legacy callers omitting include_total preserve backward-compatible
// resilience alongside totals. Store-wide failures and context cancellation still
// propagate as errors.
func (s *Service) ListMessagesPageBestEffort(ctx context.Context, opts MessageListOptions) (MessageListPage, error) {
	return s.listMessagesPageWithOptions(ctx, opts, false, true, true, false)
}

func (s *Service) listMessagesPage(ctx context.Context, opts MessageListOptions, strictErrors bool) (MessageListPage, error) {
	return s.listMessagesPageWithOptions(ctx, opts, strictErrors, strictErrors, true, false)
}

func (s *Service) listMessagesPageWithOptions(ctx context.Context, opts MessageListOptions, strictRecordDecode, strictStoreErr, needTotal, checkHasMore bool) (MessageListPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, err
	}
	if s == nil {
		return MessageListPage{}, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}
	agentLower := strings.ToLower(strings.TrimSpace(opts.AgentID))
	senderLower := strings.ToLower(strings.TrimSpace(opts.Sender))
	participantLower := strings.ToLower(strings.TrimSpace(opts.Participant))
	if opts.RepoEmptyOnly && strings.TrimSpace(opts.Repo) != "" {
		return MessageListPage{Offset: offset, Limit: limit}, nil
	}
	repoKeys := s.repoMatchKeys(opts.Repo)
	taskLower := strings.ToLower(strings.TrimSpace(opts.TaskRef))
	threadLower := strings.ToLower(strings.TrimSpace(opts.ThreadID))
	prioLower := strings.ToLower(strings.TrimSpace(opts.Priority))
	queryLower := strings.ToLower(strings.TrimSpace(opts.Query))

	s.mu.RLock()
	if s.closed || s.msgCol == nil {
		s.mu.RUnlock()
		return MessageListPage{}, nil
	}
	if err := ctx.Err(); err != nil {
		s.mu.RUnlock()
		return MessageListPage{}, err
	}
	nowUnix := s.now().Unix()

	beforeID := strings.TrimSpace(opts.BeforeID)
	excludeRootID := ""
	preserveRootID := ""
	if threadLower != "" {
		if opts.ExcludeRoot || (opts.PreserveRoot && opts.BeforeCreatedAt > 0 && beforeID != "") {
			excludeRootID = threadLower
		} else if opts.PreserveRoot {
			preserveRootID = threadLower
		}
	}
	matches := func(rec MessageRecord) bool {
		if opts.ExcludeSessionPinned && strings.TrimSpace(rec.ToSessionID) != "" {
			return false
		}
		if excludeRootID != "" && strings.ToLower(strings.TrimSpace(rec.ID)) == excludeRootID {
			return false
		}
		if !opts.IncludeExpired && rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			return false
		}
		if opts.SinceUnix > 0 && rec.CreatedAt < opts.SinceUnix {
			return false
		}
		if opts.BeforeCreatedAt > 0 {
			if rec.CreatedAt > opts.BeforeCreatedAt {
				return false
			}
			if rec.CreatedAt == opts.BeforeCreatedAt && (beforeID == "" || rec.ID >= beforeID) {
				return false
			}
		}
		if agentLower != "" &&
			strings.ToLower(strings.TrimSpace(rec.FromAgentID)) != agentLower &&
			strings.ToLower(strings.TrimSpace(rec.ToAgentID)) != agentLower &&
			!rec.Broadcast && strings.TrimSpace(rec.ToAgentID) != "*" {
			return false
		}
		if senderLower != "" && strings.ToLower(strings.TrimSpace(rec.FromAgentID)) != senderLower {
			return false
		}
		if participantLower != "" &&
			strings.ToLower(strings.TrimSpace(rec.FromAgentID)) != participantLower &&
			strings.ToLower(strings.TrimSpace(rec.ToAgentID)) != participantLower {
			return false
		}
		if opts.BroadcastOnly && !rec.Broadcast && strings.TrimSpace(rec.ToAgentID) != "*" {
			return false
		}
		if opts.RepoEmptyOnly && strings.TrimSpace(rec.Repo) != "" {
			return false
		}
		if len(repoKeys) > 0 && !s.repoMatchesKeys(rec.Repo, repoKeys) {
			return false
		}
		if taskLower != "" && strings.ToLower(rec.TaskRef) != taskLower {
			return false
		}
		if threadLower != "" {
			recThread := strings.ToLower(strings.TrimSpace(rec.ThreadID))
			if recThread == "" {
				recThread = strings.ToLower(strings.TrimSpace(rec.ID))
			}
			if recThread != threadLower {
				return false
			}
		}
		if prioLower != "" && strings.ToLower(rec.Priority) != prioLower {
			return false
		}
		if queryLower != "" && !messageMatchesQuery(rec, queryLower) {
			return false
		}
		return true
	}

	// Build candidate secondary-index selectors in selectivity order (most selective first).
	// Read-only opens skip startup backfill and cannot verify whether legacy documents
	// already carry normalized fields (repo_lower, from_lower, to_lower, thread_lower,
	// repo_empty), so only trust normalized secondary indexes on writable stores.
	var selectors []messageIndexSelector
	canUseNormalized := !s.readOnly
	canUseRepoEmptyIdx := !s.readOnly &&
		canUseNormalized &&
		collectionHasIndex(s.msgCol, "repo_empty") &&
		!s.recipientIDKeysBackfillIncomplete.Load()
	if canUseNormalized {
		if threadLower != "" && collectionHasIndex(s.msgCol, "thread_lower") {
			var seedIDs [][]byte
			if excludeRootID == "" {
				seedIDs = [][]byte{[]byte(threadLower)}
				if raw := strings.TrimSpace(opts.ThreadID); raw != "" && raw != threadLower {
					seedIDs = append(seedIDs, []byte(raw))
				}
			}
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"thread_lower"},
				seedIDs: seedIDs,
				lookups: []messageIndexLookup{{index: "thread_lower", value: threadLower}},
			})
		}
		if senderLower != "" && collectionHasIndex(s.msgCol, "from_lower") {
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"from_lower"},
				lookups: []messageIndexLookup{{index: "from_lower", value: senderLower}},
			})
		}
		if participantLower != "" && collectionHasIndex(s.msgCol, "from_lower") && collectionHasIndex(s.msgCol, "to_lower") {
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"from_lower", "to_lower"},
				lookups: []messageIndexLookup{
					{index: "from_lower", value: participantLower},
					{index: "to_lower", value: participantLower},
				},
			})
		}
		if len(repoKeys) > 0 && collectionHasIndex(s.msgCol, "repo_lower") {
			lookups := make([]messageIndexLookup, 0, len(repoKeys))
			for _, k := range repoKeys {
				lookups = append(lookups, messageIndexLookup{index: "repo_lower", value: k})
			}
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"repo_lower"},
				lookups: lookups,
			})
		}
		if opts.RepoEmptyOnly && canUseRepoEmptyIdx {
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"repo_empty"},
				lookups: []messageIndexLookup{{index: "repo_empty", value: true}},
			})
		}
		if prioLower != "" && collectionHasIndex(s.msgCol, "priority") {
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"priority"},
				lookups: []messageIndexLookup{{index: "priority", value: prioLower}},
			})
		}
		if opts.BroadcastOnly && collectionHasIndex(s.msgCol, "broadcast") && collectionHasIndex(s.msgCol, "to_lower") {
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"broadcast", "to_lower"},
				lookups: []messageIndexLookup{
					{index: "broadcast", value: true},
					{index: "to_lower", value: "*"},
				},
			})
		}
		if agentLower != "" && collectionHasIndex(s.msgCol, "to_lower") && collectionHasIndex(s.msgCol, "from_lower") && collectionHasIndex(s.msgCol, "broadcast") {
			selectors = append(selectors, messageIndexSelector{
				indexes: []string{"to_lower", "from_lower", "broadcast"},
				lookups: []messageIndexLookup{
					{index: "to_lower", value: agentLower},
					{index: "from_lower", value: agentLower},
					{index: "broadcast", value: true},
					{index: "to_lower", value: "*"},
				},
			})
		}
	}

	hasCreatedAtIdx := collectionHasIndex(s.msgCol, "created_at")
	if len(selectors) > 0 || hasCreatedAtIdx {
		// Bound created_at strictly by explicit SinceUnix (never now-MaxMessageTTLSec),
		// because non-expiring messages (ExpiresAt <= 0) created more than MaxMessageTTLSec
		// ago remain unexpired under the matches(rec) predicate and full-scan parity.
		lower := collections.IndexRangeBound{Unbounded: true}
		if opts.SinceUnix > 0 {
			lower = collections.IndexRangeBound{Value: opts.SinceUnix, Inclusive: true}
		}
		upper := collections.IndexRangeBound{Unbounded: true}
		if opts.BeforeCreatedAt > 0 {
			upper = collections.IndexRangeBound{Value: opts.BeforeCreatedAt, Inclusive: beforeID != ""}
		}
		if createdAtBoundsEmpty(lower, upper) {
			s.mu.RUnlock()
			return MessageListPage{Offset: offset, Limit: limit}, nil
		}
		page, usedIdx, handled, err := s.queryMessagesPageOnReadViewLocked(
			ctx, selectors, hasCreatedAtIdx, lower, upper, opts.BeforeCreatedAt, beforeID, nowUnix, offset, limit, preserveRootID, excludeRootID, strictStoreErr, strictRecordDecode, needTotal, checkHasMore, matches,
		)
		if handled {
			if len(usedIdx) > 0 {
				s.stats.recordIndexed(ColAgentMessages, usedIdx...)
			}
			if err == nil {
				s.mu.RUnlock()
				return page, nil
			}
			if strictStoreErr || strictRecordDecode || ctx.Err() != nil || errors.Is(err, ErrDeepOffsetBudgetExceeded) {
				s.mu.RUnlock()
				return MessageListPage{}, err
			}
		}
	}

	var out []MessageRecord
	s.stats.recordFullScan()
	onMatErr := func(id []byte, mErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strictRecordDecode {
			return fmt.Errorf("coord: materialize message %q: %w", string(id), mErr)
		}
		return nil
	}
	_, scanErr := s.scanMessageDocsLocked(ctx, 0, onMatErr, func(id, doc []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rec MessageRecord
		if dErr := DecodeMessageRecord(doc, &rec); dErr != nil {
			if strictRecordDecode {
				return fmt.Errorf("coord: decode message %q: %w", string(id), dErr)
			}
			return nil
		}
		if matches(rec) {
			out = append(out, rec)
		}
		return nil
	})
	s.mu.RUnlock()
	if scanErr != nil && (strictStoreErr || strictRecordDecode || ctx.Err() != nil) {
		return MessageListPage{}, scanErr
	}
	return paginateMatchedMessages(ctx, out, offset, limit, preserveRootID)
}

func sortMessagesNewestFirst(msgs []MessageRecord) {
	sort.Slice(msgs, func(i, j int) bool { return messageIsNewer(msgs[i], msgs[j]) })
}

const (
	defaultThreadDiscoverMaxScanRows = 10000
	defaultThreadDiscoverMaxRepos    = 64
)

var errStopThreadDiscover = errors.New("coord: stop thread repo discovery")

// DiscoverThreadMessages performs a bounded single-pass, single-snapshot read
// for an unscoped thread_id, returning the newest limit messages (optionally
// preserving the thread root) alongside one representative message per distinct
// raw repository observed across the thread and an explicit completeness flag.
// Store, index, and context errors propagate strictly; corrupt single-record
// payloads are skipped and mark RepoDiscoveryComplete=false (fail-closed so
// callers never auto-lock on incomplete discovery).
func (s *Service) DiscoverThreadMessages(ctx context.Context, opts MessageListOptions) (MessageListPage, error) {
	if s == nil {
		return MessageListPage{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MessageListPage{}, err
	}
	threadRaw := strings.TrimSpace(opts.ThreadID)
	threadLower := strings.ToLower(threadRaw)
	if threadLower == "" {
		return MessageListPage{}, fmt.Errorf("%w: thread_id is required", ErrInvalidThreadDiscovery)
	}
	if opts.Offset != 0 || opts.BeforeCreatedAt > 0 || strings.TrimSpace(opts.BeforeID) != "" || opts.ExcludeRoot {
		return MessageListPage{}, fmt.Errorf("%w: offset, exclude_root, and keyset cursor params cannot be combined with discovery", ErrInvalidThreadDiscovery)
	}
	if strings.TrimSpace(opts.Repo) != "" || opts.RepoEmptyOnly {
		return MessageListPage{}, fmt.Errorf("%w: repo and no_repo cannot be combined with discovery", ErrInvalidThreadDiscovery)
	}
	if strings.TrimSpace(opts.AgentID) != "" ||
		strings.TrimSpace(opts.Sender) != "" ||
		strings.TrimSpace(opts.Participant) != "" ||
		opts.BroadcastOnly ||
		strings.TrimSpace(opts.TaskRef) != "" ||
		strings.TrimSpace(opts.Priority) != "" ||
		strings.TrimSpace(opts.Query) != "" {
		return MessageListPage{}, fmt.Errorf("%w: message filters (agent_id, sender, participant, broadcast, task_ref, priority, q) are not supported with discover_repos=true", ErrInvalidThreadDiscovery)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	preserveRootID := ""
	if opts.PreserveRoot {
		preserveRootID = threadLower
	}

	s.mu.RLock()
	if s.closed || s.msgCol == nil {
		s.mu.RUnlock()
		done := true
		return MessageListPage{
			Messages:              []MessageRecord{},
			Limit:                 limit,
			RepoSamples:           []MessageRecord{},
			RepoDiscoveryComplete: &done,
		}, nil
	}
	if err := ctx.Err(); err != nil {
		s.mu.RUnlock()
		return MessageListPage{}, err
	}
	nowUnix := s.now().Unix()
	maxScanRows := defaultThreadDiscoverMaxScanRows
	if s.testDiscoverMaxScanRows > 0 {
		maxScanRows = s.testDiscoverMaxScanRows
	}
	maxRepos := defaultThreadDiscoverMaxRepos
	if s.testDiscoverMaxRepos > 0 {
		maxRepos = s.testDiscoverMaxRepos
	}

	matches := func(rec MessageRecord) bool {
		if opts.ExcludeSessionPinned && strings.TrimSpace(rec.ToSessionID) != "" {
			return false
		}
		if !opts.IncludeExpired && rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
			return false
		}
		if opts.SinceUnix > 0 && rec.CreatedAt < opts.SinceUnix {
			return false
		}
		recThread := strings.ToLower(strings.TrimSpace(rec.ThreadID))
		if recThread == "" {
			recThread = strings.ToLower(strings.TrimSpace(rec.ID))
		}
		return recThread == threadLower
	}

	var (
		top          messageMinHeap
		rootRec      MessageRecord
		hasRoot      bool
		matchedCount int
		complete     = true
		repoSamples  = make(map[string]MessageRecord)
	)
	recordMatch := func(rec MessageRecord) {
		matchedCount++
		rawRk := strings.ToLower(strings.TrimSpace(rec.Repo))
		if prev, exists := repoSamples[rawRk]; exists {
			if messageIsNewer(rec, prev) {
				repoSamples[rawRk] = rec
			}
		} else if len(repoSamples) < maxRepos {
			repoSamples[rawRk] = rec
		} else {
			complete = false
		}
		if preserveRootID != "" && strings.ToLower(strings.TrimSpace(rec.ID)) == preserveRootID {
			rootRec = rec
			hasRoot = true
			return
		}
		if len(top) < limit {
			heap.Push(&top, rec)
		} else if len(top) > 0 && messageIsNewer(rec, top[0]) {
			top[0] = rec
			heap.Fix(&top, 0)
		}
	}

	usedIndexed := false
	// Only trust thread_lower as authoritative for complete discovery when the store
	// is writable AND startup normalized-field backfill completed without skipping
	// unreadable legacy rows.
	if !s.readOnly && !s.recipientIDKeysBackfillIncomplete.Load() && collectionHasIndex(s.msgCol, "thread_lower") {
		view, vErr := s.msgCol.OpenCollectionReadViewContext(ctx)
		if vErr != nil {
			s.mu.RUnlock()
			return MessageListPage{}, vErr
		}
		var mat *collections.StoredDocumentJSONMaterializer
		if doccodec.IsTemplateV1(s.msgCol) {
			var mErr error
			mat, mErr = s.msgCol.NewStoredDocumentJSONMaterializer()
			if mErr != nil {
				_ = view.Close()
				s.mu.RUnlock()
				return MessageListPage{}, mErr
			}
		}
		seedIDs := [][]byte{[]byte(threadLower)}
		if threadRaw != threadLower {
			seedIDs = append(seedIDs, []byte(threadRaw))
		}
		selectors := []messageIndexSelector{{
			indexes: []string{"thread_lower"},
			seedIDs: seedIDs,
			lookups: []messageIndexLookup{{index: "thread_lower", value: threadLower}},
		}}
		var (
			rawBuf  []byte
			jsonBuf []byte
			scanned int
		)
		usedIdx, handled, iErr := streamIntersectedSelectorsOnReadView(
			ctx, view, selectors, s.testOnIndexPostingVisit, s.testPostingCursorErr,
			func(id string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if scanned >= maxScanRows {
					complete = false
					return errStopThreadDiscover
				}
				scanned++
				var (
					raw    []byte
					format collections.DocumentFormat
					found  bool
					gErr   error
				)
				idBytes := []byte(id)
				if s.testReadMessageErr != nil {
					gErr = s.testReadMessageErr(idBytes)
				}
				if gErr == nil {
					raw, format, found, gErr = view.GetIntoWithFormat(idBytes, rawBuf[:0])
					if raw != nil {
						rawBuf = raw
					}
				}
				if gErr != nil {
					return gErr
				}
				if !found || len(raw) == 0 {
					return nil
				}
				jsonDoc := raw
				if format == collections.DocumentFormatTemplateV1 {
					if mat == nil {
						complete = false
						return nil
					}
					inRaw := raw
					if s.testCorruptTemplatePayload != nil && s.testCorruptTemplatePayload(idBytes) {
						inRaw = []byte("TD1D\xff\xff\xff\xff")
					}
					out, mErr := mat.MaterializeJSONInto(jsonBuf[:0], inRaw)
					if mErr != nil || len(out) == 0 {
						complete = false
						return nil
					}
					jsonBuf = out
					jsonDoc = out
				}
				var rec MessageRecord
				if dErr := DecodeMessageRecord(jsonDoc, &rec); dErr != nil {
					complete = false
					return nil
				}
				if !matches(rec) {
					return nil
				}
				recordMatch(rec)
				return nil
			},
		)
		if mat != nil {
			_ = mat.Close()
		}
		_ = view.Close()
		if errors.Is(iErr, errStopThreadDiscover) {
			iErr = nil
		}
		if handled {
			if len(usedIdx) > 0 {
				s.stats.recordIndexed(ColAgentMessages, usedIdx...)
			}
			if iErr != nil {
				s.mu.RUnlock()
				return MessageListPage{}, iErr
			}
			usedIndexed = true
		} else if iErr != nil && !isIndexMissingErr(iErr) {
			s.mu.RUnlock()
			return MessageListPage{}, iErr
		}
	}

	if !usedIndexed {
		s.stats.recordFullScan()
		onMatErr := func(_ []byte, _ error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			complete = false
			return nil
		}
		// Enforce maxScanRows BEFORE materializing/decoding/filtering raw rows so an
		// absent or rare thread on a read-only/unindexed store cannot scan unboundedly.
		truncated, scanErr := s.scanMessageDocsLocked(ctx, maxScanRows, onMatErr, func(_ []byte, doc []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rec MessageRecord
			if dErr := DecodeMessageRecord(doc, &rec); dErr != nil {
				complete = false
				return nil
			}
			if !matches(rec) {
				return nil
			}
			recordMatch(rec)
			return nil
		})
		if truncated {
			complete = false
		}
		if scanErr != nil {
			s.mu.RUnlock()
			return MessageListPage{}, scanErr
		}
	}
	s.mu.RUnlock()

	msgs := make([]MessageRecord, len(top))
	copy(msgs, top)
	sortMessagesNewestFirst(msgs)
	if hasRoot {
		if len(msgs) >= limit {
			msgs = append(msgs[:limit-1], rootRec)
		} else {
			msgs = append(msgs, rootRec)
		}
		sortMessagesNewestFirst(msgs)
	}
	samples := make([]MessageRecord, 0, len(repoSamples))
	for _, rec := range repoSamples {
		samples = append(samples, rec)
	}
	sortMessagesNewestFirst(samples)

	completeVal := complete
	total := 0
	if complete {
		total = matchedCount
	}
	return MessageListPage{
		Messages:              msgs,
		Total:                 total,
		Offset:                0,
		Limit:                 limit,
		HasMore:               !complete || matchedCount > len(msgs),
		RepoSamples:           samples,
		RepoDiscoveryComplete: &completeVal,
	}, nil
}

// AckMessages marks messages as acknowledged/read by in.AgentID (and its canonical session if bound).
func (s *Service) AckMessages(_ context.Context, in AckInput) (AckResult, error) {
	defer s.beginMutation()()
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
		canonSessionLower, aliasLowers := s.resolveSessionIdentityLocked(agentID, in.SessionID)
		explicitReqSess := ""
		if isCanonicalSessionID(in.SessionID) {
			explicitReqSess = strings.ToLower(strings.TrimSpace(in.SessionID))
		}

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
			if strings.TrimSpace(rec.ToSessionID) != "" && !messageMatchesSessionRequest(rec, explicitReqSess, canonSessionLower, aliasLowers) {
				res.Missing = append(res.Missing, id)
				continue
			}
			recChanged := false
			if canonSessionLower != "" {
				if rec.AckBySession == nil {
					rec.AckBySession = make(map[string]int64, 1)
				}
				if _, already := rec.AckBySession[canonSessionLower]; !already {
					rec.AckBySession[canonSessionLower] = nowUnix
					recChanged = true
				}
			} else {
				if rec.AckBy == nil {
					rec.AckBy = make(map[string]int64, 1)
				}
				if _, already := rec.AckBy[agentLower]; !already {
					rec.AckBy[agentLower] = nowUnix
					recChanged = true
				}
			}
			if recChanged {
				rec.AckCount = countIdentityMarkers(rec.AckBy, rec.AckBySession)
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
			s.clearPendingLiveDeliveredIdentityLocked(id, canonSessionLower, agentLower)
			res.Acked = append(res.Acked, id)
		}
		if len(s.pendingLiveDelivered) > 0 {
			s.prunePendingLiveDeliveredLocked(nowUnix)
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

func leaseOwnedByIdentity(rec LeaseRecord, agentID, rawSessionID, callerSess string) bool {
	holderSessTrim := strings.TrimSpace(rec.HolderSessionID)
	holderCanon := ""
	if isCanonicalSessionID(holderSessTrim) {
		holderCanon = strings.ToLower(holderSessTrim)
	}
	if strings.EqualFold(rec.HolderAgentID, agentID) {
		// Exact holder agent matches unless the caller explicitly presented a
		// different canonical session than the lease's recorded canonical
		// HolderSessionID. Auto-generated non-canonical transport IDs (e.g.
		// "mcp_*") when session_id is omitted must not lock out the holder.
		if holderCanon != "" {
			rawTrim := strings.TrimSpace(rawSessionID)
			if rawTrim != "" && !strings.HasPrefix(strings.ToLower(rawTrim), "mcp_") && !strings.EqualFold(rawTrim, holderCanon) {
				return false
			}
		}
		return true
	}
	// Cross-alias ownership requires a canonical HolderSessionID on the lease
	// matching the caller's resolved canonical session. Sessionless or
	// non-canonical leases only match their exact HolderAgentID.
	return holderCanon != "" && callerSess != "" && callerSess == holderCanon
}

func (s *Service) isLeaseHolderLocked(rec LeaseRecord, agentID, sessionID string) bool {
	callerSess, _ := s.resolveSessionIdentityLocked(agentID, sessionID)
	return leaseOwnedByIdentity(rec, agentID, sessionID, callerSess)
}

func (s *Service) findPathConflictsLocked(excludeKey, repo, agentID, sessionID string, ownedPaths []string, now time.Time) []LeaseRecord {
	repoKeys := s.repoMatchKeys(repo)
	if len(ownedPaths) == 0 || len(repoKeys) == 0 {
		return nil
	}
	canonSessionLower, _ := s.resolveSessionIdentityLocked(agentID, sessionID)
	var conflicts []LeaseRecord

	// Use normalized TreeDB repo_lower (canonical + aliases union) ∩ state="active"
	// indexes for exact, case-insensitive, alias-aware conflict detection.
	var candidates []LeaseRecord
	canUseNormalized := !s.readOnly || collectionHasIndex(s.leaseCol, "repo_lower")
	if canUseNormalized {
		repoIDs, err1 := findByRepoLowerKeys(s.leaseCol, repoKeys)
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
		if !s.repoMatchesKeys(other.Repo, repoKeys) {
			continue
		}
		if leaseOwnedByIdentity(other, agentID, sessionID, canonSessionLower) {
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
	defer s.beginMutation()()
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
	repo := trimRunes(s.canonicalizeRepo(in.Repo), 160)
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
			sameCanonSession := !sameAgent && s.isLeaseHolderLocked(existing, agentID, in.SessionID)
			if (sameAgent && sameSession) || sameCanonSession {
				effRepo := trimRunes(s.canonicalizeRepo(existing.Repo), 160)
				if effRepo == "" {
					effRepo = repo
				}
				effSess := trimRunes(in.SessionID, 120)
				if effSess == "" {
					effSess = existing.HolderSessionID
				}
				nextPaths := existing.OwnedPaths
				if len(ownedPaths) > 0 {
					nextPaths = ownedPaths
				}
				if conflicts := s.findPathConflictsLocked(key, effRepo, agentID, effSess, nextPaths, now); len(conflicts) > 0 {
					res = LeaseResult{
						OK:                false,
						Acquired:          false,
						Conflict:          "OVERLAPPING_PATH_LEASE",
						ConflictingLeases: conflicts,
						Guidance: fmt.Sprintf(
							"Requested owned_paths overlap with %d active lease(s) in %s. Message the holder(s) or choose disjoint paths before renewing.",
							len(conflicts), effRepo,
						),
						UnreadMessages: s.countUnreadForCallerSessionLocked(agentID, effSess, in.SessionID, nowUnix),
					}
					return
				}
				existing.LastHeartbeatAt = nowUnix
				existing.LastHeartbeatISO = now.Format(time.RFC3339)
				existing.TTLSec = ttl
				existing.ExpiresAt = nowUnix + ttl
				existing.ExpiresAtISO = now.Add(time.Duration(ttl) * time.Second).Format(time.RFC3339)
				existing.HeartbeatCount++
				existing.ExpiryNotifiedAt = 0
				if effRepo != "" {
					existing.Repo = effRepo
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
					UnreadMessages: s.countUnreadForCallerSessionLocked(agentID, effSess, in.SessionID, nowUnix),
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
				UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
			}
			return
		}

		// 2. Check overlapping active path leases in the same repo.
		if conflicts := s.findPathConflictsLocked(key, repo, agentID, in.SessionID, ownedPaths, now); len(conflicts) > 0 {
			res = LeaseResult{
				OK:                false,
				Acquired:          false,
				Conflict:          "OVERLAPPING_PATH_LEASE",
				ConflictingLeases: conflicts,
				Guidance: fmt.Sprintf(
					"Requested owned_paths overlap with %d active lease(s) in %s. Message the holder(s) or choose disjoint paths before writing.",
					len(conflicts), repo,
				),
				UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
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
				FromAgentID:   agentID,
				FromSessionID: in.SessionID,
				ToAgentID:     prevHolder,
				Subject:       fmt.Sprintf("Stale lease taken over: %s", resource),
				Body:          fmt.Sprintf("Your lease (%s) on %s expired without heartbeat and was acquired by %s (new fence_token=%d).", existing.LeaseID, resource, agentID, nextFence),
				Repo:          repo,
				TaskRef:       taskRef,
				Priority:      "high",
			})
		}
		hydrated := hydrateLease(rec, now)
		res = LeaseResult{
			OK:             true,
			Acquired:       true,
			TookOverStale:  tookOverStale,
			PreviousHolder: prevHolder,
			Lease:          &hydrated,
			UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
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
// Accepts resource or lease_id (or both).
func (s *Service) HeartbeatLease(_ context.Context, in HeartbeatLeaseInput) (LeaseResult, error) {
	defer s.beginMutation()()
	if s == nil {
		return LeaseResult{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return LeaseResult{}, errors.New("coord: store is read-only")
	}
	resource := trimRunes(in.Resource, 200)
	leaseID := strings.TrimSpace(in.LeaseID)
	agentID := trimRunes(in.AgentID, 120)
	if resource == "" && leaseID == "" {
		return LeaseResult{}, errors.New("resource or lease_id is required")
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

		var (
			key string
			rec LeaseRecord
		)
		if resource != "" {
			key = normalizeResourceKey(resource)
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
			if dErr := DecodeLeaseRecord(raw, &rec); dErr != nil {
				err = dErr
				return
			}
		} else {
			resolvedKey, resolvedRec, found, fErr := s.findLeaseByIDLocked(leaseID)
			if fErr != nil {
				err = fErr
				return
			}
			if !found {
				res = LeaseResult{
					OK:       false,
					Conflict: "LEASE_NOT_FOUND",
					Guidance: fmt.Sprintf("No lease exists with lease_id %q. Call agent_lease(action=\"acquire\") first.", leaseID),
				}
				return
			}
			key = resolvedKey
			rec = resolvedRec
		}
		rec = hydrateLease(rec, now)

		if rec.State == "released" || rec.State == "overridden" {
			res = LeaseResult{
				OK:             false,
				Conflict:       "LEASE_" + strings.ToUpper(rec.State),
				CurrentHolder:  &rec,
				Guidance:       fmt.Sprintf("Lease on %q is %s; stop writing or re-acquire before proceeding.", rec.Resource, rec.State),
				UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
			}
			return
		}
		if leaseID != "" && rec.LeaseID != leaseID {
			res = LeaseResult{
				OK:             false,
				Conflict:       "LEASE_SUPERSEDED",
				CurrentHolder:  &rec,
				Guidance:       fmt.Sprintf("Your lease on %q was superseded by %s (lease_id=%s, fence_token=%d). Stop writing and check agent_message(action=\"inbox\").", rec.Resource, rec.HolderAgentID, rec.LeaseID, rec.FenceToken),
				UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
			}
			return
		}
		if !s.isLeaseHolderLocked(rec, agentID, in.SessionID) {
			conflictCode := "NOT_LEASE_HOLDER"
			guidance := fmt.Sprintf("Lease on %q is held by %s (lease_id=%s); cannot heartbeat another agent's lease.", rec.Resource, rec.HolderAgentID, rec.LeaseID)
			for _, ev := range rec.OverrideHistory {
				if strings.EqualFold(ev.PreviousHolder, agentID) {
					conflictCode = "LEASE_SUPERSEDED"
					guidance = fmt.Sprintf("Your lease on %q was superseded by %s (lease_id=%s, fence_token=%d). Stop writing and check agent_message(action=\"inbox\").", rec.Resource, rec.HolderAgentID, rec.LeaseID, rec.FenceToken)
					break
				}
			}
			res = LeaseResult{
				OK:             false,
				Conflict:       conflictCode,
				CurrentHolder:  &rec,
				Guidance:       guidance,
				UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
			}
			return
		}

		effRepo := trimRunes(s.canonicalizeRepo(rec.Repo), 160)
		if effRepo != "" {
			rec.Repo = effRepo
		}
		effSess := trimRunes(in.SessionID, 120)
		if effSess == "" {
			effSess = rec.HolderSessionID
		}
		nextPaths := rec.OwnedPaths
		if len(ownedPaths) > 0 {
			nextPaths = ownedPaths
		}
		if conflicts := s.findPathConflictsLocked(key, rec.Repo, agentID, effSess, nextPaths, now); len(conflicts) > 0 {
			res = LeaseResult{
				OK:                false,
				Renewed:           false,
				Conflict:          "OVERLAPPING_PATH_LEASE",
				ConflictingLeases: conflicts,
				Guidance: fmt.Sprintf(
					"Requested owned_paths overlap with %d active lease(s) in %s. Message the holder(s) or choose disjoint paths before renewing.",
					len(conflicts), rec.Repo,
				),
				UnreadMessages: s.countUnreadForCallerSessionLocked(agentID, effSess, in.SessionID, nowUnix),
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
		rec.ExpiryNotifiedAt = 0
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
			UnreadMessages: s.countUnreadForCallerSessionLocked(agentID, effSess, in.SessionID, nowUnix),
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

// ReleaseLease cleanly releases a lease held by in.AgentID (or its canonical session).
// Accepts resource or lease_id (or both).
func (s *Service) ReleaseLease(_ context.Context, in ReleaseLeaseInput) (LeaseResult, error) {
	defer s.beginMutation()()
	if s == nil {
		return LeaseResult{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return LeaseResult{}, errors.New("coord: store is read-only")
	}
	resource := trimRunes(in.Resource, 200)
	leaseID := strings.TrimSpace(in.LeaseID)
	agentID := trimRunes(in.AgentID, 120)
	if resource == "" && leaseID == "" {
		return LeaseResult{}, errors.New("resource or lease_id is required")
	}
	if agentID == "" {
		return LeaseResult{}, errors.New("agent_id is required")
	}
	reason := trimRunes(in.Reason, 300)
	headSHA := trimRunes(in.HeadSHA, 64)
	if err := memory.ScanSecrets(reason, headSHA); err != nil {
		return LeaseResult{}, err
	}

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

		var (
			key string
			rec LeaseRecord
		)
		if resource != "" {
			key = normalizeResourceKey(resource)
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
			if dErr := DecodeLeaseRecord(raw, &rec); dErr != nil {
				err = dErr
				return
			}
		} else {
			resolvedKey, resolvedRec, found, fErr := s.findLeaseByIDLocked(leaseID)
			if fErr != nil {
				err = fErr
				return
			}
			if !found {
				res = LeaseResult{
					OK:       false,
					Conflict: "LEASE_NOT_FOUND",
				}
				return
			}
			key = resolvedKey
			rec = resolvedRec
		}
		rec = hydrateLease(rec, now)
		if rec.State == "released" && (leaseID == "" || rec.LeaseID == leaseID) {
			res = LeaseResult{OK: true, Released: true, Lease: &rec}
			return
		}
		if !s.isLeaseHolderLocked(rec, agentID, in.SessionID) || (leaseID != "" && rec.LeaseID != leaseID) {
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
			UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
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
	defer s.beginMutation()()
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
	if in.ExpectedLeaseID != nil && strings.TrimSpace(*in.ExpectedLeaseID) == "" {
		return LeaseResult{}, errors.New("expected_lease_id must not be empty (leave it out to override any lease)")
	}
	if in.ExpectedFenceToken != nil && *in.ExpectedFenceToken <= 0 {
		return LeaseResult{}, errors.New("expected_fence_token must be positive (leave it out to override any lease)")
	}
	summary := trimRunes(in.Summary, 400)
	repo := trimRunes(s.canonicalizeRepo(in.Repo), 160)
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

		if in.leaseChanged(existing, hasExisting) {
			res = LeaseResult{Conflict: "LEASE_CHANGED"}
			switch {
			case !hasExisting:
				res.Guidance = fmt.Sprintf("Nothing was changed: there is no lease on %q any more.", resource)
			case existing.State != "active" && existing.State != "stale":
				res.CurrentHolder = &existing
				res.Guidance = fmt.Sprintf("Nothing was changed: the lease on %q has already ended (%s).", existing.Resource, existing.State)
			default:
				res.CurrentHolder = &existing
				res.Guidance = fmt.Sprintf("Nothing was changed: %q has another lease by now (held by %s, lease_id=%s, fence_token=%d).",
					existing.Resource, existing.HolderAgentID, existing.LeaseID, existing.FenceToken)
			}
			return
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
				repo = trimRunes(s.canonicalizeRepo(existing.Repo), 160)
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
			} else if repo != "" {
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
				FromAgentID:   agentID,
				FromSessionID: in.SessionID,
				ToAgentID:     prevHolder,
				Subject:       fmt.Sprintf("Lease overridden: %s", resource),
				Body:          fmt.Sprintf("Your lease (%s) on %s was %s by %s (new fence_token=%d). Reason: %s", prevLeaseID, resource, actionDesc, agentID, nextFence, reason),
				Repo:          repo,
				TaskRef:       taskRef,
				Priority:      "urgent",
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
			UnreadMessages: s.countUnreadForSessionLocked(agentID, in.SessionID, nowUnix),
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
	if s == nil {
		return nil, nil
	}
	key := normalizeResourceKey(resource)
	if key == "" {
		return nil, errors.New("resource is required")
	}
	s.mu.RLock()
	if s.closed || s.leaseCol == nil {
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
	if hydrated.State == "pruned" {
		return nil, nil
	}
	return &hydrated, nil
}

// InspectLeaseByID returns the current hydrated lease record matching leaseID
// via TreeDB's agent_leases.lease_id secondary index, or nil if none.
func (s *Service) InspectLeaseByID(_ context.Context, leaseID string) (*LeaseRecord, error) {
	if s == nil {
		return nil, nil
	}
	lid := strings.TrimSpace(leaseID)
	if lid == "" {
		return nil, errors.New("lease_id is required")
	}
	s.mu.RLock()
	if s.closed || s.leaseCol == nil {
		s.mu.RUnlock()
		return nil, nil
	}
	_, rec, found, err := s.findLeaseByIDLocked(lid)
	now := s.now()
	s.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	hydrated := hydrateLease(rec, now)
	if hydrated.State == "pruned" {
		return nil, nil
	}
	return &hydrated, nil
}

// ListLeases returns leases matching f, with live active/stale state hydrated against now.
func (s *Service) ListLeases(ctx context.Context, f LeaseFilter) []LeaseRecord {
	leases, _ := s.ListLeasesWithStaleCount(ctx, f)
	return leases
}

// ListLeasesWithStaleCount returns leases matching f along with the total count
// of matching stale leases computed BEFORE f.ExcludeStale filtering and BEFORE
// f.Limit truncation.
func (s *Service) ListLeasesWithStaleCount(_ context.Context, f LeaseFilter) ([]LeaseRecord, int) {
	if s == nil {
		return nil, 0
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	repoKeys := s.repoMatchKeys(f.Repo)
	agentLower := strings.ToLower(strings.TrimSpace(f.AgentID))
	statusLower := strings.ToLower(strings.TrimSpace(f.Status))
	queryLower := strings.ToLower(strings.TrimSpace(f.Query))
	if statusLower == "" {
		statusLower = "open"
	}

	s.mu.RLock()
	if s.closed || s.leaseCol == nil {
		s.mu.RUnlock()
		return nil, 0
	}
	now := s.now()

	var idSets [][][]byte
	var usedIdx []string
	canUseNormalized := !s.readOnly || (collectionHasIndex(s.leaseCol, "repo_lower") && collectionHasIndex(s.leaseCol, "holder_lower"))
	if canUseNormalized {
		if len(repoKeys) > 0 {
			if ids, err := findByRepoLowerKeys(s.leaseCol, repoKeys); err == nil {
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
	staleCount := 0
	for _, rec := range candidates {
		rec = hydrateLease(rec, now)
		if rec.State == "pruned" && statusLower != "pruned" {
			continue
		}
		if len(repoKeys) > 0 && !s.repoMatchesKeys(rec.Repo, repoKeys) {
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
		if rec.State == "stale" {
			staleCount++
			if f.ExcludeStale && statusLower == "open" {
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
	return out, staleCount
}

// RecordTurn persists a standalone activity turn (used when ControlStore is not present).
func (s *Service) RecordTurn(_ context.Context, in TurnInput) (TurnRecord, error) {
	defer s.beginMutation()()
	if s == nil {
		return TurnRecord{}, errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return TurnRecord{}, errors.New("coord: store is read-only")
	}
	agentID := trimRunes(in.AgentID, 120)
	sessionID := trimRunes(in.SessionID, 120)
	lane := trimRunes(in.Lane, 180)
	currentWork := trimRunes(in.CurrentWork, 300)
	workSummary := trimRunes(in.WorkSummary, 600)
	nextSteps := capStringSlice(in.NextSteps, 12, 240)
	summary := trimRunes(in.Summary, 600)
	if summary == "" {
		summary = synthesizeCoordTurnSummary(lane, currentWork, workSummary, nextSteps)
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
			Repo:         trimRunes(s.canonicalizeRepo(in.Repo), 160),
			TaskRef:      trimRunes(in.TaskRef, 160),
			Branch:       trimRunes(in.Branch, 160),
			HeadSHA:      trimRunes(in.HeadSHA, 64),
			Status:       status,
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
		populateTurnLowerFields(&rec)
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
	return rec, nil
}

func synthesizeCoordTurnSummary(lane, currentWork, workSummary string, nextSteps []string) string {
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

// ListTurnsAndSessions returns recent turns and per-session summaries from coord_turns.
func (s *Service) ListTurnsAndSessions(repo, agentID, status string, sinceMinutes, limit int) ([]SessionSummary, []TurnRecord) {
	if s == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	repoKeys := s.repoMatchKeys(repo)
	agentLower := strings.ToLower(strings.TrimSpace(agentID))
	statusLower := strings.ToLower(strings.TrimSpace(status))

	s.mu.RLock()
	if s.closed || s.turnCol == nil {
		s.mu.RUnlock()
		return nil, nil
	}
	var cutoff int64
	if sinceMinutes > 0 {
		cutoff = s.now().Add(-time.Duration(sinceMinutes) * time.Minute).Unix()
	}

	var candidates []TurnRecord
	var idSets [][][]byte
	var usedIdx []string
	if len(repoKeys) > 0 && (!s.readOnly || collectionHasIndex(s.turnCol, "repo_lower")) {
		if ids, err := findByRepoLowerKeys(s.turnCol, repoKeys); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "repo_lower")
		}
	}
	if cutoff > 0 && (!s.readOnly || collectionHasIndex(s.turnCol, "created_at")) {
		if ids, _, err := s.turnCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: cutoff, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			idSets = append(idSets, ids)
			usedIdx = append(usedIdx, "created_at")
		}
	}
	if len(idSets) > 0 {
		s.stats.recordIndexed(ColCoordTurns, usedIdx...)
		candidates = s.loadTurnsByIDsLocked(intersectIDSets(idSets))
	} else {
		s.stats.recordFullScan()
		_ = forEachDoc(s.turnCol, func(_, doc []byte) error {
			var rec TurnRecord
			if DecodeTurnRecord(doc, &rec) == nil {
				candidates = append(candidates, rec)
			}
			return nil
		})
	}
	s.mu.RUnlock()

	var turns []TurnRecord
	sessMap := make(map[string]*SessionSummary)
	for _, rec := range candidates {
		if cutoff > 0 && rec.CreatedAt < cutoff {
			continue
		}
		if len(repoKeys) > 0 && !s.repoMatchesKeys(rec.Repo, repoKeys) {
			continue
		}
		if agentLower != "" && strings.ToLower(rec.AgentID) != agentLower {
			continue
		}
		if statusLower != "" && strings.ToLower(rec.Status) != statusLower {
			continue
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
			ss.Repo = s.canonicalizeRepo(rec.Repo)
			ss.Branch = rec.Branch
			ss.TaskRef = rec.TaskRef
			ss.Status = rec.Status
			ss.Summary = rec.Summary
			ss.NextAction = rec.NextAction
			ss.FilesTouched = rec.FilesTouched
		}
	}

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
