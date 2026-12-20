package coord

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

const (
	DefaultPRGatePollInterval    = 30 * time.Second
	DefaultPRGateTTLSec          = 24 * 3600 // 24 hours
	MinPRGateTTLSec              = 60        // 1 minute
	MaxPRGateTTLSec              = 7 * 24 * 3600
	DefaultPRGateChunkSize       = 30
	DefaultPRGateGraphQLEndpoint = "https://api.github.com/graphql"

	prGateSenderAgentID      = "treedb-pr-gate"
	maxPRGateWatches         = 256
	maxPRGateSubsPerWatch    = 64
	maxPRGateRespBytes       = 8 * 1024 * 1024
	maxPRGateThreadPages     = 10
	maxPRGatePendingNotifies = 512
	maxPRGateNotifyAttempts  = 10
	maxPRGateErrorBytes      = 512

	minPRGateBackoff         = 30 * time.Second
	defaultPRGateBackoff     = 60 * time.Second
	prGateTokenRetryGap      = 60 * time.Second
	prGateTokenLookupTimeout = 10 * time.Second
	codexMarkerCacheTTL      = 2 * time.Minute
)

var errPRGateRespTooLarge = errors.New("pr_gate: github graphql response exceeded size limit")
var errPRGateUnauthorized = errors.New("pr_gate: github graphql unauthorized")
var errPRGateDroppedStale = errors.New("pr_gate: dropped stale notification")

var (
	prGateIdentRE       = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	prGateHexSHARE      = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	prGateReviewStateRE = regexp.MustCompile(`(?s)<!--\s*codex-review-state:v1\s+(.*?)\s*-->`)
)

// GitHubQuotaObserver is satisfied by *autoreview.GitHubQuotaGovernor so the
// PR-gate poller shares the daemon's process-wide adaptive rate-limit governor
// without coupling internal/coord to internal/autoreview.
type GitHubQuotaObserver interface {
	Observe(status int, hdr http.Header, errMsg string)
	BackoffUntil() (time.Time, bool)
	AllowBackgroundPoll() (bool, string)
	EffectivePollInterval(base time.Duration) time.Duration
}

// PRGateConfig configures a PRGateWatcher.
type PRGateConfig struct {
	Endpoint string
	Token    string
	// TokenFn optionally supplies a dynamic token (e.g. GitHub App installation
	// token). When set, resolveToken calls TokenFn directly and returns its error
	// with NO fallback to GITHUB_TOKEN, GH_TOKEN, or gh auth token.
	TokenFn       func(context.Context) (string, error)
	HTTPClient    *http.Client
	Interval      time.Duration
	ChunkSize     int
	DefaultTTLSec int64
	QuotaObserver GitHubQuotaObserver
	// CoordProvider optionally resolves the current active *coord.Service on
	// every notification delivery so store swaps / WAL recovery never leave the
	// watcher pinned to a closed Service.
	CoordProvider func() (*Service, error)
	Logf          func(format string, args ...any)
	NowFn         func() time.Time
}

// PRGateState is the normalized PR-gate snapshot cached and pushed on transitions.
type PRGateState struct {
	Repo                        string   `json:"repo"`
	PR                          int      `json:"pr"`
	State                       string   `json:"state"` // OPEN | MERGED | CLOSED
	HeadSHA                     string   `json:"head_sha,omitempty"`
	Mergeable                   string   `json:"mergeable,omitempty"`
	MergeStateStatus            string   `json:"merge_state_status,omitempty"`
	RollupState                 string   `json:"rollup_state,omitempty"`
	PendingChecks               []string `json:"pending_checks,omitempty"`
	FailedChecks                []string `json:"failed_checks,omitempty"`
	ChecksIncomplete            bool     `json:"checks_incomplete,omitempty"`
	UnresolvedThreads           int      `json:"unresolved_threads"`
	UnresolvedThreadsIncomplete bool     `json:"unresolved_threads_incomplete,omitempty"`
	CodexReviewState            string   `json:"codex_review_state,omitempty"` // none | running | clean | findings | failed | cumulative_resolved
	CodexReviewHeadSHA          string   `json:"codex_review_head_sha,omitempty"`
	CodexReviewStateIncomplete  bool     `json:"codex_review_state_incomplete,omitempty"`
	URL                         string   `json:"url,omitempty"`
	UpdatedAt                   string   `json:"updated_at,omitempty"`
	PolledAt                    string   `json:"polled_at,omitempty"`
	PolledAtUnix                int64    `json:"polled_at_unix,omitempty"`
}

// PRGateSubscriber represents one (agent_id, session_id) watch subscription.
type PRGateSubscriber struct {
	AgentID      string `json:"agent_id"`
	SessionID    string `json:"session_id,omitempty"`
	CreatedAt    int64  `json:"created_at"`
	ExpiresAt    int64  `json:"expires_at"`
	ExpiresAtISO string `json:"expires_at_iso"`
}

// PRGateWatchRecord is the public snapshot of a watched (repo, pr) entry.
type PRGateWatchRecord struct {
	Key             string             `json:"key"`
	Repo            string             `json:"repo"`
	PR              int                `json:"pr"`
	Subscribers     []PRGateSubscriber `json:"subscribers"`
	SubscriberCount int                `json:"subscriber_count"`
	HasState        bool               `json:"has_state"`
	LastState       *PRGateState       `json:"last_state,omitempty"`
	LastError       string             `json:"last_error,omitempty"`
	CreatedAt       int64              `json:"created_at"`
	UpdatedAt       int64              `json:"updated_at"`
	ExpiresAt       int64              `json:"expires_at"`
	ExpiresAtISO    string             `json:"expires_at_iso"`
}

// PRGateWatchInput registers or renews a subscriber watch on (repo, pr).
type PRGateWatchInput struct {
	Repo      string `json:"repo"`
	PR        int    `json:"pr"`
	AgentID   string `json:"agent_id"`
	SessionID string `json:"session_id,omitempty"`
	TTLSec    int64  `json:"ttl_sec,omitempty"`
}

// PRGateWatchResult is returned by PRGateWatcher.Watch.
type PRGateWatchResult struct {
	Watch         PRGateWatchRecord `json:"watch"`
	Created       bool              `json:"created"`
	WatchAfterID  string            `json:"watch_after_id,omitempty"`
	PollerRunning bool              `json:"poller_running"`
}

// PRGateUnwatchInput removes a subscriber from (repo, pr). If SessionID is empty,
// all subscriptions for AgentID on that PR are removed.
type PRGateUnwatchInput struct {
	Repo        string `json:"repo"`
	PR          int    `json:"pr"`
	AgentID     string `json:"agent_id"`
	SessionID   string `json:"session_id,omitempty"`
	AllSessions bool   `json:"all_sessions,omitempty"`
}

// PRGateUnwatchResult is returned by PRGateWatcher.Unwatch.
type PRGateUnwatchResult struct {
	Removed      bool   `json:"removed"`
	WatchExpired bool   `json:"watch_expired"`
	Key          string `json:"key"`
	Remaining    int    `json:"remaining_subscribers"`
}

// PRGateStatusResult is returned by Status and List.
type PRGateStatusResult struct {
	Watch            *PRGateWatchRecord  `json:"watch,omitempty"`
	Watches          []PRGateWatchRecord `json:"watches,omitempty"`
	Count            int                 `json:"count"`
	BackoffUntil     string              `json:"backoff_until,omitempty"`
	ThrottleState    string              `json:"throttle_state"` // normal | rate_limited | reserve_paused
	GraphQLLimit     int                 `json:"graphql_limit,omitempty"`
	GraphQLRemaining int                 `json:"graphql_remaining,omitempty"`
	GraphQLResetAt   string              `json:"graphql_reset_at,omitempty"`
	PollCount        int64               `json:"poll_count"`
	RateLimitHits    int64               `json:"rate_limit_hits"`
	LastPollAt       string              `json:"last_poll_at,omitempty"`
	LastError        string              `json:"last_error,omitempty"`
	PollerRunning    bool                `json:"poller_running"`
}

// PRGateRateLimitError is returned when GitHub responds with 429, rate-limit 403,
// or GraphQL RATE_LIMITED errors.
type PRGateRateLimitError struct {
	Status  int
	ResetAt time.Time
	Message string
}

func (e *PRGateRateLimitError) Error() string {
	if e == nil {
		return ""
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = "rate limit exceeded"
	}
	if !e.ResetAt.IsZero() {
		return fmt.Sprintf("pr_gate: github rate limit (HTTP %d, backoff until %s): %s", e.Status, e.ResetAt.UTC().Format(time.RFC3339), msg)
	}
	return fmt.Sprintf("pr_gate: github rate limit (HTTP %d): %s", e.Status, msg)
}

type prGateSubscriberKey struct {
	agentLower   string
	sessionLower string
}

type prGateCodexMarkerMeta struct {
	updatedAt string
	id        string
}

type prGateCommentsCache struct {
	valid           bool
	checkedAt       time.Time
	headSHA         string
	prUpdatedAt     string
	totalCount      int
	fingerprint     string
	codexState      string
	codexHeadSHA    string
	codexMarkerMeta prGateCodexMarkerMeta
	codexIncomplete bool
}

type prGateWatchEntry struct {
	key                    string
	repo                   string
	owner                  string
	name                   string
	pr                     int
	subscribers            map[prGateSubscriberKey]PRGateSubscriber
	subGens                map[prGateSubscriberKey]uint64
	sessionEpochs          map[string]uint64
	hasState               bool
	initialPollAttempted   bool
	lastAppliedPollGen     uint64
	terminalNotified       bool
	lastState              PRGateState
	pendingChecks          map[string]string
	failedChecks           map[string]string
	evictedPending         map[string]string
	evictedFailed          map[string]string
	evictedPendingOverflow bool
	evictedFailedOverflow  bool
	codexMarkerMeta        prGateCodexMarkerMeta
	commentsCache          prGateCommentsCache
	lastError              string
	createdAt              int64
	updatedAt              int64
	expiresAt              int64
}

type prGateDeliveryKey struct {
	watchKey     string
	agentLower   string
	sessionLower string
}

type prGatePendingKey struct {
	watchKey     string
	agentLower   string
	sessionLower string
	terminal     bool
}

type prGatePendingItem struct {
	key              string
	repo             string
	pr               int
	reasons          []string
	reasonsKey       string
	state            PRGateState
	stateSeq         uint64
	subGen           uint64
	sessionEpoch     uint64
	sub              PRGateSubscriber
	terminal         bool
	attempts         int
	expiresAt        int64
	msgID            string
	inserted         bool
	published        bool
	markersPersisted bool
	flushed          bool
	pendingVerify    bool
	migratedFromSwap bool
	pendingMarkerRec *MessageRecord
	deliveredSvc     *Service
}

type prGateTarget struct {
	key           string
	repo          string
	owner         string
	name          string
	pr            int
	entry         *prGateWatchEntry
	commentsCache prGateCommentsCache
}

// PRGateWatcher coalesces watches for multiple (repo, pr) pairs across agents
// into a single batched GitHub GraphQL query per poll interval and pushes
// normalized state transitions via coord agent_message.
type PRGateWatcher struct {
	svc *Service

	mu                       sync.Mutex
	cfg                      PRGateConfig
	watches                  map[string]*prGateWatchEntry
	pendingByKey             map[prGatePendingKey]prGatePendingItem
	pendingMarkerRepairs     map[string]prGatePendingItem
	pendingFlushRepairByKey  map[prGatePendingKey]string
	pendingFlushServices     map[*Service]struct{}
	inFlightRetryCount       int
	nextPendingPruneLen      int
	deliveredSeq             map[prGateDeliveryKey]uint64
	publishedSeq             map[prGateDeliveryKey]uint64
	latestSubGen             map[prGateDeliveryKey]uint64
	latestSessionEpoch       map[prGateDeliveryKey]uint64
	nextSubGenPruneLen       int
	nextSessionEpochPruneLen int
	inFlightTerminalRefs     map[prGateDeliveryKey]int
	stateSeq                 uint64
	nextPollReqGen           uint64
	subGen                   uint64
	sessEpoch                uint64
	sendNotifyFn             func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error
	tokenLookupFn            func() string
	tokenLookupActive        bool
	tokenLookupDone          chan struct{}
	tokenResolved            bool
	tokenIsAuto              bool
	tokenRetryAt             time.Time
	cachedToken              string
	backoffUntil             time.Time
	graphqlObserved          bool
	graphqlLimit             int
	graphqlRemaining         int
	graphqlResetAt           time.Time
	pollCount                int64
	rateLimitHits            int64
	nextPollKey              string
	lastPollAt               time.Time
	lastError                string
	pollerRunning            bool
	wakeCh                   chan struct{}
}

// NewPRGateWatcher constructs a PRGateWatcher bound to svc.
func NewPRGateWatcher(svc *Service, cfg PRGateConfig) *PRGateWatcher {
	w := &PRGateWatcher{
		svc:     svc,
		watches: make(map[string]*prGateWatchEntry),
		wakeCh:  make(chan struct{}, 1),
	}
	w.Configure(cfg)
	return w
}

// Configure updates unset or provided configuration fields on w.
func (w *PRGateWatcher) Configure(cfg PRGateConfig) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if strings.TrimSpace(cfg.Endpoint) != "" {
		w.cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	}
	if w.cfg.Endpoint == "" {
		w.cfg.Endpoint = DefaultPRGateGraphQLEndpoint
	}
	if strings.TrimSpace(cfg.Token) != "" {
		w.cfg.Token = strings.TrimSpace(cfg.Token)
		w.cachedToken = w.cfg.Token
		w.tokenResolved = true
	}
	if cfg.HTTPClient != nil {
		w.cfg.HTTPClient = cfg.HTTPClient
	}
	if w.cfg.HTTPClient == nil {
		w.cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Interval > 0 {
		w.cfg.Interval = cfg.Interval
	}
	if w.cfg.Interval <= 0 {
		w.cfg.Interval = DefaultPRGatePollInterval
	}
	if cfg.ChunkSize > 0 {
		w.cfg.ChunkSize = cfg.ChunkSize
	}
	if w.cfg.ChunkSize <= 0 {
		w.cfg.ChunkSize = DefaultPRGateChunkSize
	}
	if cfg.DefaultTTLSec > 0 {
		w.cfg.DefaultTTLSec = cfg.DefaultTTLSec
	}
	if w.cfg.DefaultTTLSec <= 0 {
		w.cfg.DefaultTTLSec = DefaultPRGateTTLSec
	}
	if cfg.TokenFn != nil {
		w.cfg.TokenFn = cfg.TokenFn
		w.cachedToken = ""
		w.tokenResolved = false
		w.tokenIsAuto = false
		w.tokenRetryAt = time.Time{}
	}
	if cfg.QuotaObserver != nil {
		w.cfg.QuotaObserver = cfg.QuotaObserver
	}
	if cfg.CoordProvider != nil {
		w.cfg.CoordProvider = cfg.CoordProvider
	}
	if cfg.Logf != nil {
		w.cfg.Logf = cfg.Logf
	}
	if cfg.NowFn != nil {
		w.cfg.NowFn = cfg.NowFn
	}
}

func (w *PRGateWatcher) activeService() (*Service, error) {
	w.mu.Lock()
	provider := w.cfg.CoordProvider
	svc := w.svc
	w.mu.Unlock()
	if provider != nil {
		return provider()
	}
	return svc, nil
}

func (w *PRGateWatcher) nowLocked() time.Time {
	if w.cfg.NowFn != nil {
		return w.cfg.NowFn().UTC()
	}
	return time.Now().UTC()
}

func (w *PRGateWatcher) resolveToken(ctx context.Context) string {
	tok, _ := w.resolveTokenWithErr(ctx)
	return tok
}

func (w *PRGateWatcher) resolveTokenWithErr(ctx context.Context) (string, error) {
	w.mu.Lock()
	tokFn := w.cfg.TokenFn
	w.mu.Unlock()
	if tokFn != nil {
		tok, err := tokFn(ctx)
		if err != nil {
			return "", err
		}
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return "", errors.New("github token provider returned empty token")
		}
		return tok, nil
	}
	for {
		w.mu.Lock()
		if w.tokenResolved && w.cachedToken != "" {
			tok := w.cachedToken
			w.mu.Unlock()
			return tok, nil
		}
		now := w.nowLocked()
		if !w.tokenRetryAt.IsZero() && now.Before(w.tokenRetryAt) {
			w.mu.Unlock()
			return "", nil
		}
		if tok := strings.TrimSpace(w.cfg.Token); tok != "" {
			w.cachedToken = tok
			w.tokenResolved = true
			w.tokenIsAuto = false
			w.tokenRetryAt = time.Time{}
			w.mu.Unlock()
			return tok, nil
		}
		if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
			w.cachedToken = tok
			w.tokenResolved = true
			w.tokenIsAuto = false
			w.tokenRetryAt = time.Time{}
			w.mu.Unlock()
			return tok, nil
		}
		if tok := strings.TrimSpace(os.Getenv("GH_TOKEN")); tok != "" {
			w.cachedToken = tok
			w.tokenResolved = true
			w.tokenIsAuto = false
			w.tokenRetryAt = time.Time{}
			w.mu.Unlock()
			return tok, nil
		}
		if w.tokenLookupActive {
			done := w.tokenLookupDone
			w.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		done := make(chan struct{})
		w.tokenLookupActive = true
		w.tokenLookupDone = done
		lookupFn := w.tokenLookupFn
		w.mu.Unlock()

		var tok string
		if lookupFn != nil {
			tok = strings.TrimSpace(lookupFn())
		} else {
			lctx, cancel := context.WithTimeout(ctx, prGateTokenLookupTimeout)
			out, err := exec.CommandContext(lctx, "gh", "auth", "token").Output()
			cancel()
			if err == nil {
				tok = strings.TrimSpace(string(out))
			}
		}

		w.mu.Lock()
		w.tokenLookupActive = false
		w.tokenLookupDone = nil
		if tok != "" {
			w.cachedToken = tok
			w.tokenResolved = true
			w.tokenIsAuto = true
			w.tokenRetryAt = time.Time{}
		} else {
			// Do not permanently cache an empty token; retry after cooldown.
			w.tokenIsAuto = false
			w.tokenRetryAt = w.nowLocked().Add(prGateTokenRetryGap)
		}
		close(done)
		w.mu.Unlock()
		return tok, nil
	}
}

func (w *PRGateWatcher) invalidateAutoToken(failedToken string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.tokenIsAuto {
		return
	}
	if failedToken != "" && w.cachedToken != failedToken {
		return
	}
	w.cachedToken = ""
	w.tokenResolved = false
	w.tokenIsAuto = false
	w.tokenRetryAt = w.nowLocked().Add(prGateTokenRetryGap)
}

func parsePRGateRepo(repo string) (canonical, owner, name string, err error) {
	trimmed := strings.TrimSpace(repo)
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", "", "", fmt.Errorf("invalid repo %q (want owner/name)", repo)
	}
	owner = strings.TrimSpace(parts[0])
	name = strings.TrimSpace(parts[1])
	if !prGateIdentRE.MatchString(owner) || !prGateIdentRE.MatchString(name) {
		return "", "", "", fmt.Errorf("invalid repo %q (owner/name must match [A-Za-z0-9._-]+)", repo)
	}
	return owner + "/" + name, owner, name, nil
}

func prGateKey(owner, name string, pr int) string {
	return strings.ToLower(owner) + "/" + strings.ToLower(name) + "#" + strconv.Itoa(pr)
}

func clampPRGateTTL(sec, defaultSec int64) int64 {
	if sec <= 0 {
		sec = defaultSec
	}
	if sec <= 0 {
		sec = DefaultPRGateTTLSec
	}
	if sec < MinPRGateTTLSec {
		return MinPRGateTTLSec
	}
	if sec > MaxPRGateTTLSec {
		return MaxPRGateTTLSec
	}
	return sec
}

func (w *PRGateWatcher) pruneExpiredLocked(nowUnix int64) {
	for key, entry := range w.watches {
		for sk, sub := range entry.subscribers {
			if sub.ExpiresAt <= nowUnix {
				delete(entry.subscribers, sk)
				delete(entry.subGens, sk)
			}
		}
		if len(entry.subscribers) == 0 || entry.expiresAt <= nowUnix {
			delete(w.watches, key)
			continue
		}
		if len(entry.sessionEpochs) > 0 {
			activeSess := make(map[string]struct{}, len(entry.subscribers))
			for sk := range entry.subscribers {
				if sk.sessionLower != "" {
					activeSess[sk.sessionLower] = struct{}{}
				}
			}
			for sess := range entry.sessionEpochs {
				if _, ok := activeSess[sess]; !ok {
					delete(entry.sessionEpochs, sess)
				}
			}
		}
		var maxExp int64
		for _, sub := range entry.subscribers {
			if sub.ExpiresAt > maxExp {
				maxExp = sub.ExpiresAt
			}
		}
		entry.expiresAt = maxExp
	}
}

func snapshotWatchEntry(entry *prGateWatchEntry) PRGateWatchRecord {
	subs := make([]PRGateSubscriber, 0, len(entry.subscribers))
	for _, sub := range entry.subscribers {
		subs = append(subs, sub)
	}
	sort.Slice(subs, func(i, j int) bool {
		if strings.ToLower(subs[i].AgentID) != strings.ToLower(subs[j].AgentID) {
			return strings.ToLower(subs[i].AgentID) < strings.ToLower(subs[j].AgentID)
		}
		return strings.ToLower(subs[i].SessionID) < strings.ToLower(subs[j].SessionID)
	})
	rec := PRGateWatchRecord{
		Key:             entry.key,
		Repo:            entry.repo,
		PR:              entry.pr,
		Subscribers:     subs,
		SubscriberCount: len(subs),
		HasState:        entry.hasState,
		LastError:       entry.lastError,
		CreatedAt:       entry.createdAt,
		UpdatedAt:       entry.updatedAt,
		ExpiresAt:       entry.expiresAt,
		ExpiresAtISO:    time.Unix(entry.expiresAt, 0).UTC().Format(time.RFC3339),
	}
	if entry.hasState {
		cp := entry.lastState
		if len(cp.PendingChecks) > 0 {
			cp.PendingChecks = append([]string(nil), cp.PendingChecks...)
		}
		if len(cp.FailedChecks) > 0 {
			cp.FailedChecks = append([]string(nil), cp.FailedChecks...)
		}
		rec.LastState = &cp
	}
	return rec
}

// Watch registers (or renews) a PR-gate subscription deduped by (repo, pr)
// upstream and by (agent_id, session_id) for fan-out notifications.
func (w *PRGateWatcher) Watch(_ context.Context, in PRGateWatchInput) (PRGateWatchResult, error) {
	if w == nil {
		return PRGateWatchResult{}, errors.New("pr_gate watcher not initialized")
	}
	repo, owner, name, err := parsePRGateRepo(in.Repo)
	if err != nil {
		return PRGateWatchResult{}, err
	}
	if in.PR <= 0 || in.PR > math.MaxInt32 {
		return PRGateWatchResult{}, fmt.Errorf("invalid pr %d (must be in 1..%d)", in.PR, math.MaxInt32)
	}
	agentID := trimRunes(in.AgentID, 120)
	if agentID == "" {
		return PRGateWatchResult{}, errors.New("agent_id is required")
	}
	if isBroadcastTarget(agentID) {
		return PRGateWatchResult{}, fmt.Errorf("agent_id %q cannot be a broadcast target", agentID)
	}
	sessionID := strings.TrimSpace(in.SessionID)
	if n := utf8.RuneCountInString(sessionID); n > 120 {
		return PRGateWatchResult{}, fmt.Errorf("session_id exceeds maximum length of 120 characters (got %d)", n)
	}
	if sessionID != "" && !isCanonicalSessionID(sessionID) {
		return PRGateWatchResult{}, fmt.Errorf("session_id %q must be a canonical session ID (>= 8 chars, non-placeholder)", sessionID)
	}
	key := prGateKey(owner, name, in.PR)
	sk := prGateSubscriberKey{
		agentLower:   strings.ToLower(agentID),
		sessionLower: strings.ToLower(sessionID),
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.nowLocked()
	nowUnix := now.Unix()
	w.pruneExpiredLocked(nowUnix)

	ttl := clampPRGateTTL(in.TTLSec, w.cfg.DefaultTTLSec)
	exp := nowUnix + ttl

	entry, exists := w.watches[key]
	created := false
	if !exists {
		if len(w.watches) >= maxPRGateWatches {
			return PRGateWatchResult{}, fmt.Errorf("pr_gate watch limit reached (%d)", maxPRGateWatches)
		}
		if err := w.enforceRetryAdmissionLocked(nowUnix); err != nil {
			return PRGateWatchResult{}, err
		}
		entry = &prGateWatchEntry{
			key:           key,
			repo:          repo,
			owner:         owner,
			name:          name,
			pr:            in.PR,
			subscribers:   make(map[prGateSubscriberKey]PRGateSubscriber),
			subGens:       make(map[prGateSubscriberKey]uint64),
			sessionEpochs: make(map[string]uint64),
			createdAt:     nowUnix,
			updatedAt:     nowUnix,
			expiresAt:     exp,
		}
		w.watches[key] = entry
		created = true
	}
	_, subExists := entry.subscribers[sk]
	if !subExists {
		if len(entry.subscribers) >= maxPRGateSubsPerWatch {
			return PRGateWatchResult{}, fmt.Errorf("pr_gate subscriber limit reached for %s (%d)", key, maxPRGateSubsPerWatch)
		}
		if err := w.enforceRetryAdmissionLocked(nowUnix); err != nil {
			return PRGateWatchResult{}, err
		}
	}
	if entry.subGens == nil {
		entry.subGens = make(map[prGateSubscriberKey]uint64)
	}
	if entry.sessionEpochs == nil {
		entry.sessionEpochs = make(map[string]uint64)
	}
	if sk.sessionLower != "" {
		hasActiveSess := false
		for osk, osub := range entry.subscribers {
			if osk.sessionLower == sk.sessionLower && osub.ExpiresAt > nowUnix {
				hasActiveSess = true
				break
			}
		}
		if !hasActiveSess {
			w.sessEpoch++
			entry.sessionEpochs[sk.sessionLower] = w.sessEpoch
			if w.latestSessionEpoch == nil {
				w.latestSessionEpoch = make(map[prGateDeliveryKey]uint64)
			}
			dk := prGateDeliveryKey{
				watchKey:     key,
				agentLower:   "",
				sessionLower: sk.sessionLower,
			}
			w.latestSessionEpoch[dk] = w.sessEpoch
			w.pruneDeliveryGenMapLocked(w.latestSessionEpoch, true)
		}
	} else if !subExists {
		w.subGen++
		entry.subGens[sk] = w.subGen
		if w.latestSubGen == nil {
			w.latestSubGen = make(map[prGateDeliveryKey]uint64)
		}
		dk := prGateDeliveryKey{
			watchKey:     key,
			agentLower:   sk.agentLower,
			sessionLower: "",
		}
		w.latestSubGen[dk] = w.subGen
		w.pruneDeliveryGenMapLocked(w.latestSubGen, false)
	}
	entry.subscribers[sk] = PRGateSubscriber{
		AgentID:      agentID,
		SessionID:    sessionID,
		CreatedAt:    nowUnix,
		ExpiresAt:    exp,
		ExpiresAtISO: time.Unix(exp, 0).UTC().Format(time.RFC3339),
	}
	var maxExp int64
	for _, sub := range entry.subscribers {
		if sub.ExpiresAt > maxExp {
			maxExp = sub.ExpiresAt
		}
	}
	entry.expiresAt = maxExp
	// Synchronize expiration on any queued nonterminal retry for this subscription
	// unconditionally so renewing with a longer OR shorter TTL updates it.
	if len(w.pendingByKey) > 0 && (subExists || sk.sessionLower != "") {
		pk := prGatePendingKey{
			watchKey:     key,
			agentLower:   pendingRecipientAgentLower(sk.agentLower, sk.sessionLower),
			sessionLower: sk.sessionLower,
			terminal:     false,
		}
		if item, ok := w.pendingByKey[pk]; ok {
			if sk.sessionLower != "" {
				if item.sessionEpoch == 0 || item.sessionEpoch == entry.sessionEpochs[sk.sessionLower] {
					var maxSubExp int64
					for osk, osub := range entry.subscribers {
						if osk.sessionLower == sk.sessionLower && osub.ExpiresAt > maxSubExp {
							maxSubExp = osub.ExpiresAt
						}
					}
					item.expiresAt = maxSubExp
					w.pendingByKey[pk] = item
				}
			} else if item.subGen == 0 || item.subGen == entry.subGens[sk] {
				item.expiresAt = exp
				w.pendingByKey[pk] = item
			}
		}
	}
	// Drop any stale queued terminal retry for this exact subscriber so a
	// failed CLOSED delivery from an earlier watch cannot fire after rewatch.
	if len(w.pendingByKey) > 0 {
		delete(w.pendingByKey, prGatePendingKey{
			watchKey:     key,
			agentLower:   pendingRecipientAgentLower(sk.agentLower, sk.sessionLower),
			sessionLower: sk.sessionLower,
			terminal:     true,
		})
	}
	entry.updatedAt = nowUnix
	if created && !entry.hasState && w.canPollLocked(now) {
		w.wakePollerLocked()
	}

	return PRGateWatchResult{
		Watch:         snapshotWatchEntry(entry),
		Created:       created,
		WatchAfterID:  MessageCursorAt(now),
		PollerRunning: w.pollerRunning,
	}, nil
}

// Unwatch removes a subscriber from (repo, pr). If SessionID is empty, all
// subscriptions for AgentID on that PR are removed.
func (w *PRGateWatcher) Unwatch(_ context.Context, in PRGateUnwatchInput) (PRGateUnwatchResult, error) {
	if w == nil {
		return PRGateUnwatchResult{}, errors.New("pr_gate watcher not initialized")
	}
	_, owner, name, err := parsePRGateRepo(in.Repo)
	if err != nil {
		return PRGateUnwatchResult{}, err
	}
	if in.PR <= 0 {
		return PRGateUnwatchResult{}, fmt.Errorf("invalid pr %d (must be > 0)", in.PR)
	}
	agentID := trimRunes(in.AgentID, 120)
	if agentID == "" {
		return PRGateUnwatchResult{}, errors.New("agent_id is required")
	}
	agentLower := strings.ToLower(agentID)
	rawSession := strings.TrimSpace(in.SessionID)
	if n := utf8.RuneCountInString(rawSession); n > 120 {
		return PRGateUnwatchResult{}, fmt.Errorf("session_id exceeds maximum length of 120 characters (got %d)", n)
	}
	sessionLower := strings.ToLower(rawSession)
	key := prGateKey(owner, name, in.PR)

	w.mu.Lock()
	defer w.mu.Unlock()
	w.pruneExpiredLocked(w.nowLocked().Unix())

	entry, ok := w.watches[key]
	if !ok {
		return PRGateUnwatchResult{Key: key, Removed: false, WatchExpired: true, Remaining: 0}, nil
	}
	removed := false
	if in.AllSessions {
		for sk := range entry.subscribers {
			if sk.agentLower == agentLower {
				delete(entry.subscribers, sk)
				delete(entry.subGens, sk)
				removed = true
			}
		}
	} else {
		sk := prGateSubscriberKey{agentLower: agentLower, sessionLower: sessionLower}
		if _, exists := entry.subscribers[sk]; exists {
			delete(entry.subscribers, sk)
			delete(entry.subGens, sk)
			removed = true
		}
	}
	// Cancel queued nonterminal pending notifications for the removed subscription(s)
	// while retaining terminal MERGED/CLOSED retry deliveries (and keeping shared
	// canonical-session notifications alive if another alias still subscribes).
	if len(w.pendingByKey) > 0 {
		if in.AllSessions {
			for pk, item := range w.pendingByKey {
				if pk.terminal || pk.watchKey != key {
					continue
				}
				if pk.sessionLower == "" {
					if pk.agentLower == agentLower {
						delete(w.pendingByKey, pk)
					}
					continue
				}
				if !strings.EqualFold(item.sub.AgentID, agentLower) {
					continue
				}
				stillWatched := false
				for sk := range entry.subscribers {
					if sk.sessionLower == pk.sessionLower {
						stillWatched = true
						break
					}
				}
				if !stillWatched {
					delete(w.pendingByKey, pk)
				}
			}
		} else {
			stillWatched := false
			if sessionLower != "" {
				for sk := range entry.subscribers {
					if sk.sessionLower == sessionLower {
						stillWatched = true
						break
					}
				}
			}
			if !stillWatched {
				delete(w.pendingByKey, prGatePendingKey{
					watchKey:     key,
					agentLower:   pendingRecipientAgentLower(agentLower, sessionLower),
					sessionLower: sessionLower,
					terminal:     false,
				})
			}
		}
	}
	expired := false
	if len(entry.subscribers) == 0 {
		delete(w.watches, key)
		expired = true
	}
	return PRGateUnwatchResult{
		Removed:      removed,
		WatchExpired: expired,
		Key:          key,
		Remaining:    len(entry.subscribers),
	}, nil
}

func (w *PRGateWatcher) fillTelemetryLocked(res *PRGateStatusResult, now time.Time) {
	res.PollCount = w.pollCount
	res.RateLimitHits = w.rateLimitHits
	res.LastError = w.lastError
	res.PollerRunning = w.pollerRunning
	if !w.lastPollAt.IsZero() {
		res.LastPollAt = w.lastPollAt.UTC().Format(time.RFC3339)
	}
	if w.graphqlObserved {
		res.GraphQLLimit = w.graphqlLimit
		res.GraphQLRemaining = w.graphqlRemaining
		if !w.graphqlResetAt.IsZero() {
			res.GraphQLResetAt = w.graphqlResetAt.UTC().Format(time.RFC3339)
		}
	}
	res.ThrottleState = "normal"
	if !w.backoffUntil.IsZero() && now.Before(w.backoffUntil) {
		res.ThrottleState = "rate_limited"
		res.BackoffUntil = w.backoffUntil.UTC().Format(time.RFC3339)
	}
	if w.cfg.QuotaObserver != nil {
		if until, limited := w.cfg.QuotaObserver.BackoffUntil(); limited {
			if res.ThrottleState != "rate_limited" || until.After(w.backoffUntil) {
				res.ThrottleState = "rate_limited"
				res.BackoffUntil = until.UTC().Format(time.RFC3339)
			}
		} else if res.ThrottleState == "normal" {
			if allowed, reason := w.cfg.QuotaObserver.AllowBackgroundPoll(); !allowed {
				if strings.Contains(reason, "reserve") {
					res.ThrottleState = "reserve_paused"
				} else {
					res.ThrottleState = "rate_limited"
				}
			}
		}
	}
}

// Status returns the cached normalized state for one (repo, pr) or all watched PRs
// without making any GitHub network request.
func (w *PRGateWatcher) Status(repo string, pr int) (PRGateStatusResult, error) {
	if w == nil {
		return PRGateStatusResult{ThrottleState: "normal"}, nil
	}
	var filterKey string
	if strings.TrimSpace(repo) != "" || pr > 0 {
		if strings.TrimSpace(repo) == "" || pr <= 0 {
			return PRGateStatusResult{}, errors.New("both repo and pr are required when filtering status")
		}
		_, owner, name, err := parsePRGateRepo(repo)
		if err != nil {
			return PRGateStatusResult{}, err
		}
		filterKey = prGateKey(owner, name, pr)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.nowLocked()
	w.pruneExpiredLocked(now.Unix())

	res := PRGateStatusResult{}
	w.fillTelemetryLocked(&res, now)
	if filterKey != "" {
		if entry, ok := w.watches[filterKey]; ok {
			snap := snapshotWatchEntry(entry)
			res.Watch = &snap
			res.Count = 1
		}
		return res, nil
	}
	watches := make([]PRGateWatchRecord, 0, len(w.watches))
	for _, entry := range w.watches {
		watches = append(watches, snapshotWatchEntry(entry))
	}
	sort.Slice(watches, func(i, j int) bool { return watches[i].Key < watches[j].Key })
	res.Watches = watches
	res.Count = len(watches)
	return res, nil
}

// List returns active watches, optionally filtered by agent_id.
func (w *PRGateWatcher) List(agentID string) PRGateStatusResult {
	if w == nil {
		return PRGateStatusResult{ThrottleState: "normal"}
	}
	filterAgent := strings.ToLower(strings.TrimSpace(agentID))

	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.nowLocked()
	w.pruneExpiredLocked(now.Unix())

	watches := make([]PRGateWatchRecord, 0, len(w.watches))
	for _, entry := range w.watches {
		if filterAgent != "" {
			matched := false
			for sk := range entry.subscribers {
				if sk.agentLower == filterAgent {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		watches = append(watches, snapshotWatchEntry(entry))
	}
	sort.Slice(watches, func(i, j int) bool { return watches[i].Key < watches[j].Key })
	res := PRGateStatusResult{Watches: watches, Count: len(watches)}
	w.fillTelemetryLocked(&res, now)
	return res
}

func (w *PRGateWatcher) wakePollerLocked() {
	if w.wakeCh == nil {
		w.wakeCh = make(chan struct{}, 1)
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *PRGateWatcher) hasUnbaselinedWatchLocked(nowUnix int64) bool {
	for _, entry := range w.watches {
		if !entry.hasState && !entry.initialPollAttempted && entry.expiresAt > nowUnix {
			return true
		}
	}
	return false
}

// Start runs the coalesced background GraphQL poller until ctx is cancelled.
// It returns a wait function that blocks until the poller goroutine exits.
func (w *PRGateWatcher) Start(ctx context.Context) func() {
	if w == nil {
		return func() {}
	}
	w.mu.Lock()
	if w.pollerRunning {
		w.mu.Unlock()
		return func() {}
	}
	if w.wakeCh == nil {
		w.wakeCh = make(chan struct{}, 1)
	}
	wakeCh := w.wakeCh
	w.pollerRunning = true
	baseInterval := w.cfg.Interval
	if baseInterval <= 0 {
		baseInterval = DefaultPRGatePollInterval
	}
	gov := w.cfg.QuotaObserver
	logf := w.cfg.Logf
	w.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			w.mu.Lock()
			w.pollerRunning = false
			w.mu.Unlock()
		}()
		effectiveInterval := func() time.Duration {
			if gov != nil {
				return gov.EffectivePollInterval(baseInterval)
			}
			return baseInterval
		}
		nextPoll := time.Now().Add(effectiveInterval())
		for {
			waitDur := time.Until(nextPoll)
			if waitDur < 0 {
				waitDur = 0
			}
			timer := time.NewTimer(waitDur)
			woke := false
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-wakeCh:
				timer.Stop()
				woke = true
			}
			if ctx.Err() != nil {
				return
			}
			if woke {
				w.mu.Lock()
				shouldPoll := w.hasUnbaselinedWatchLocked(w.nowLocked().Unix())
				w.mu.Unlock()
				if shouldPoll {
					if err := w.pollOnce(ctx, true); err != nil && logf != nil && ctx.Err() == nil {
						logf("[pr-gate] poll warning: %v", err)
					}
				}
				continue
			}
			if err := w.pollOnce(ctx, false); err != nil && logf != nil && ctx.Err() == nil {
				logf("[pr-gate] poll warning: %v", err)
			}
			nextPoll = time.Now().Add(effectiveInterval())
		}
	}()
	return wg.Wait
}

func (w *PRGateWatcher) logf(format string, args ...any) {
	w.mu.Lock()
	fn := w.cfg.Logf
	w.mu.Unlock()
	if fn != nil {
		fn(format, args...)
	}
}

func (w *PRGateWatcher) canPollLocked(now time.Time) bool {
	if !w.backoffUntil.IsZero() && now.Before(w.backoffUntil) {
		return false
	}
	if w.graphqlObserved && w.graphqlRemaining == 0 && !w.graphqlResetAt.IsZero() && now.Before(w.graphqlResetAt) {
		return false
	}
	if w.cfg.QuotaObserver != nil {
		if _, limited := w.cfg.QuotaObserver.BackoffUntil(); limited {
			return false
		}
		if allowed, _ := w.cfg.QuotaObserver.AllowBackgroundPoll(); !allowed {
			return false
		}
	}
	return true
}

func (w *PRGateWatcher) applyGraphQLRateLimitLocked(now time.Time, rl prGateRateLimitInfo) {
	if !rl.observed {
		return
	}
	w.graphqlObserved = true
	w.graphqlLimit = rl.limit
	w.graphqlRemaining = rl.remaining
	w.graphqlResetAt = rl.resetAt
	if rl.remaining == 0 && !rl.resetAt.IsZero() && now.Before(rl.resetAt) {
		until := clampPRGateBackoff(now, rl.resetAt.Add(2*time.Second))
		if until.After(w.backoffUntil) {
			w.backoffUntil = until
		}
	}
}

func (w *PRGateWatcher) canContinuePagination(rl prGateRateLimitInfo) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.nowLocked()
	w.applyGraphQLRateLimitLocked(now, rl)
	return w.canPollLocked(now)
}

func isMarkerRepairItem(item prGatePendingItem) bool {
	return item.inserted && item.published && (!item.markersPersisted || !item.flushed || item.pendingVerify) && item.msgID != ""
}

func isFlushOnlyRepairItem(item prGatePendingItem) bool {
	return item.inserted && item.published && item.markersPersisted && !item.flushed && !item.pendingVerify && item.pendingMarkerRec == nil && item.msgID != ""
}

func (w *PRGateWatcher) shouldDropNonterminalBeforeSend(item *prGatePendingItem) bool {
	if item.terminal || isMarkerRepairItem(*item) {
		return false
	}
	w.mu.Lock()
	curNow := w.nowLocked().Unix()
	w.syncPendingExpiryLocked(item)
	expired := item.expiresAt <= curNow
	w.mu.Unlock()
	return expired
}

func (w *PRGateWatcher) deliverImmediate(ctx context.Context, items []prGatePendingItem) {
	if len(items) == 0 {
		return
	}
	w.mu.Lock()
	sendFn := w.sendNotifyFn
	nowUnix := w.nowLocked().Unix()
	w.mu.Unlock()
	w.deliverNotificationBatch(ctx, items, sendFn, nowUnix, true, false)
}

func (w *PRGateWatcher) enforceRetryAdmissionLocked(nowUnix int64) error {
	if len(w.pendingByKey)+len(w.pendingMarkerRepairs)+w.inFlightRetryCount < maxPRGatePendingNotifies {
		return nil
	}
	for k, p := range w.pendingByKey {
		if p.expiresAt <= nowUnix || p.attempts >= maxPRGateNotifyAttempts {
			delete(w.pendingByKey, k)
		}
	}
	for k, p := range w.pendingMarkerRepairs {
		msgExpired := p.pendingMarkerRec != nil && p.pendingMarkerRec.ExpiresAt > 0 && nowUnix > p.pendingMarkerRec.ExpiresAt
		if p.attempts >= maxPRGateNotifyAttempts || msgExpired {
			w.deletePendingMarkerRepairLocked(k)
		}
	}
	if len(w.pendingByKey)+len(w.pendingMarkerRepairs)+w.inFlightRetryCount >= maxPRGatePendingNotifies {
		return fmt.Errorf("pr_gate pending notification retry limit reached (%d); retry after coordination store recovers", maxPRGatePendingNotifies)
	}
	return nil
}

func (w *PRGateWatcher) deliverNotificationBatch(
	ctx context.Context,
	items []prGatePendingItem,
	sendFn func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error,
	nowUnix int64,
	checkTerminalExpiry bool,
	isRetry bool,
) bool {
	if len(items) == 0 {
		return false
	}
	var terminalRefKeys []prGateDeliveryKey
	for i := range items {
		if items[i].terminal {
			terminalRefKeys = append(terminalRefKeys, w.deliveryKey(items[i]))
		}
	}
	if len(terminalRefKeys) > 0 {
		w.mu.Lock()
		if w.inFlightTerminalRefs == nil {
			w.inFlightTerminalRefs = make(map[prGateDeliveryKey]int, len(terminalRefKeys))
		}
		for _, k := range terminalRefKeys {
			w.inFlightTerminalRefs[k]++
		}
		w.mu.Unlock()
		defer func() {
			w.mu.Lock()
			for _, k := range terminalRefKeys {
				if n := w.inFlightTerminalRefs[k] - 1; n <= 0 {
					delete(w.inFlightTerminalRefs, k)
				} else {
					w.inFlightTerminalRefs[k] = n
				}
			}
			if len(w.inFlightTerminalRefs) == 0 {
				w.inFlightTerminalRefs = nil
			}
			w.mu.Unlock()
		}()
	}
	type pendingFlushItem struct {
		item prGatePendingItem
	}
	var flushOrder []*Service
	flushGroups := make(map[*Service][]*pendingFlushItem)
	var failed []prGatePendingItem
	var delivered []prGatePendingItem
	hadFailure := false

	for i := range items {
		item := items[i]
		if checkTerminalExpiry && item.terminal && !isMarkerRepairItem(item) && item.expiresAt <= nowUnix {
			continue
		}
		if w.shouldDropNonterminalBeforeSend(&item) {
			continue
		}
		if w.isSupersededItem(item) {
			continue
		}
		svc, err := w.deliverNotificationItemEx(ctx, sendFn, &item, true)
		if err != nil {
			if errors.Is(err, errPRGateDroppedStale) {
				continue
			}
			hadFailure = true
			item.attempts++
			if item.attempts < maxPRGateNotifyAttempts {
				failed = append(failed, item)
			} else if isMarkerRepairItem(item) && item.deliveredSvc != nil {
				item.deliveredSvc.prunePendingLiveDelivered()
			}
			w.logf("[pr-gate] notify %s (session=%s) attempt %d failed: %v", item.sub.AgentID, item.sub.SessionID, item.attempts, err)
			continue
		}
		if sendFn != nil || svc == nil {
			delivered = append(delivered, item)
			continue
		}
		if _, exists := flushGroups[svc]; !exists {
			flushOrder = append(flushOrder, svc)
		}
		flushGroups[svc] = append(flushGroups[svc], &pendingFlushItem{item: item})
	}

	for _, svc := range flushOrder {
		group := flushGroups[svc]
		flushErr := svc.flushUnlocked()
		if flushErr != nil {
			hadFailure = true
			for _, g := range group {
				g.item.attempts++
				if g.item.attempts < maxPRGateNotifyAttempts {
					failed = append(failed, g.item)
				}
				w.logf("[pr-gate] flush %s (session=%s) attempt %d failed: %v", g.item.sub.AgentID, g.item.sub.SessionID, g.item.attempts, flushErr)
			}
			continue
		}
		curSvc, curErr := w.activeService()
		swappedOrClosed := svc.isClosed() || (curErr == nil && curSvc != svc)
		for _, g := range group {
			if swappedOrClosed {
				hadFailure = true
				g.item.inserted = false
				g.item.published = false
				g.item.markersPersisted = false
				g.item.flushed = false
				g.item.pendingVerify = false
				g.item.migratedFromSwap = true
				g.item.deliveredSvc = nil
				g.item.attempts++
				if g.item.attempts < maxPRGateNotifyAttempts {
					failed = append(failed, g.item)
				}
				w.logf("[pr-gate] coord service closed or replaced during flush for %s (session=%s) attempt %d", g.item.sub.AgentID, g.item.sub.SessionID, g.item.attempts)
				continue
			}
			if curErr != nil {
				// Transient provider error after insert/publish/markers/flush all
				// succeeded on svc; keep pendingVerify set so enqueueRetryItemLocked
				// retains this item in pendingMarkerRepairs even when deliveredSeq
				// already equals stateSeq from an earlier repair attempt.
				hadFailure = true
				g.item.flushed = true
				g.item.pendingVerify = true
				g.item.attempts++
				if g.item.attempts < maxPRGateNotifyAttempts {
					failed = append(failed, g.item)
				}
				w.logf("[pr-gate] verify active coord service after flush for %s (session=%s) attempt %d failed: %v", g.item.sub.AgentID, g.item.sub.SessionID, g.item.attempts, curErr)
				continue
			}
			g.item.flushed = true
			g.item.pendingVerify = false
			if g.item.msgID != "" && g.item.pendingMarkerRec != nil {
				svc.mu.Lock()
				svc.clearPendingLiveDeliveredMarkersLocked(g.item.msgID, *g.item.pendingMarkerRec)
				svc.mu.Unlock()
				g.item.pendingMarkerRec = nil
			}
			delivered = append(delivered, g.item)
		}
	}

	if len(delivered) > 0 || len(failed) > 0 || isRetry {
		w.mu.Lock()
		for _, item := range delivered {
			w.markDeliveredLocked(item)
		}
		for _, item := range failed {
			w.enqueueRetryItemLocked(item)
		}
		if isRetry {
			w.inFlightRetryCount -= len(items)
			if w.inFlightRetryCount < 0 {
				w.inFlightRetryCount = 0
			}
		}
		w.mu.Unlock()
	}
	return hadFailure
}

func pendingRecipientAgentLower(agentLower, sessionLower string) string {
	if sessionLower != "" {
		return ""
	}
	return agentLower
}

func (w *PRGateWatcher) deliveryKey(item prGatePendingItem) prGateDeliveryKey {
	sessLow := strings.ToLower(item.sub.SessionID)
	return prGateDeliveryKey{
		watchKey:     item.key,
		agentLower:   pendingRecipientAgentLower(strings.ToLower(item.sub.AgentID), sessLow),
		sessionLower: sessLow,
	}
}

func (w *PRGateWatcher) isActiveNonterminalSubLocked(item prGatePendingItem) bool {
	entry, ok := w.watches[item.key]
	sessLow := strings.ToLower(item.sub.SessionID)
	sk := prGateSubscriberKey{
		agentLower:   strings.ToLower(item.sub.AgentID),
		sessionLower: sessLow,
	}
	if sessLow != "" {
		// Canonical-session subscriptions are tracked strictly by sessionEpoch
		// (incremented only on 0->1 active subscribers) so sibling aliases
		// joining, renewing, or leaving never supersede the session's items.
		if item.terminal {
			if latestEpoch, exists := w.latestSessionEpoch[w.deliveryKey(item)]; exists && latestEpoch > item.sessionEpoch {
				return false
			}
			if ok && entry.sessionEpochs[sessLow] > item.sessionEpoch {
				return false
			}
			return true
		}
		if !ok {
			return false
		}
		if item.sessionEpoch > 0 && entry.sessionEpochs[sessLow] != item.sessionEpoch {
			return false
		}
		for osk := range entry.subscribers {
			if osk.sessionLower == sessLow {
				return true
			}
		}
		return false
	}
	// Sessionless subscriptions are tracked strictly by per-alias subGen.
	if item.terminal {
		if latestGen, exists := w.latestSubGen[w.deliveryKey(item)]; exists && latestGen > item.subGen {
			return false
		}
		if !ok {
			return true
		}
		if curGen, exists := entry.subGens[sk]; exists && curGen > item.subGen {
			return false
		}
		return true
	}
	if !ok {
		return false
	}
	if curGen, exists := entry.subGens[sk]; exists {
		return item.subGen == 0 || curGen == item.subGen
	}
	return false
}

func (w *PRGateWatcher) pruneDeliveryGenMapLocked(m map[prGateDeliveryKey]uint64, isSession bool) {
	limit := maxPRGateWatches * maxPRGateSubsPerWatch
	var nextThreshold *int
	if isSession {
		nextThreshold = &w.nextSessionEpochPruneLen
	} else {
		nextThreshold = &w.nextSubGenPruneLen
	}
	threshold := limit
	if *nextThreshold > threshold {
		threshold = *nextThreshold
	}
	if len(m) <= threshold {
		return
	}
	refs := make(map[prGateDeliveryKey]struct{}, len(w.inFlightTerminalRefs)+len(w.pendingByKey)+len(w.pendingMarkerRepairs))
	for k, n := range w.inFlightTerminalRefs {
		if n > 0 {
			refs[k] = struct{}{}
		}
	}
	for _, item := range w.pendingByKey {
		if item.terminal {
			refs[w.deliveryKey(item)] = struct{}{}
		}
	}
	for _, item := range w.pendingMarkerRepairs {
		if item.terminal {
			refs[w.deliveryKey(item)] = struct{}{}
		}
	}
	target := limit / 2
	for k := range m {
		if len(m) <= target {
			break
		}
		if _, ref := refs[k]; ref {
			continue
		}
		if entry, ok := w.watches[k.watchKey]; ok {
			if isSession {
				if _, exists := entry.sessionEpochs[k.sessionLower]; exists {
					continue
				}
			} else {
				sk := prGateSubscriberKey{agentLower: k.agentLower, sessionLower: ""}
				if _, exists := entry.subGens[sk]; exists {
					continue
				}
			}
		}
		delete(m, k)
	}
	if len(m) <= limit {
		*nextThreshold = limit
	} else {
		step := len(m) / 8
		if step < 128 {
			step = 128
		}
		*nextThreshold = len(m) + step
	}
}

func (w *PRGateWatcher) isSupersededItem(item prGatePendingItem) bool {
	if isMarkerRepairItem(item) {
		// Post-publication marker/flush repairs belong to a specific msgID and
		// must finish even if a newer notification already advanced deliveredSeq.
		return false
	}
	return w.isSupersededItemWithMode(item, item.migratedFromSwap)
}

func (w *PRGateWatcher) isSupersededItemWithMode(item prGatePendingItem, strictlyNewer bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.isActiveNonterminalSubLocked(item) {
		return true
	}
	if item.stateSeq == 0 {
		return false
	}
	dk := w.deliveryKey(item)
	delivered := w.deliveredSeq[dk]
	if pub := w.publishedSeq[dk]; pub > delivered {
		delivered = pub
	}
	if strictlyNewer {
		return delivered > item.stateSeq
	}
	return delivered >= item.stateSeq
}

func (w *PRGateWatcher) markPublishedLocked(item prGatePendingItem) {
	if item.stateSeq == 0 {
		return
	}
	if w.publishedSeq == nil {
		w.publishedSeq = make(map[prGateDeliveryKey]uint64)
	}
	dk := w.deliveryKey(item)
	if item.stateSeq > w.publishedSeq[dk] {
		w.publishedSeq[dk] = item.stateSeq
	}
	if len(w.publishedSeq) > maxPRGateWatches*maxPRGateSubsPerWatch {
		for k := range w.publishedSeq {
			delete(w.publishedSeq, k)
			if len(w.publishedSeq) <= maxPRGateWatches*maxPRGateSubsPerWatch/2 {
				break
			}
		}
	}
}

func (w *PRGateWatcher) markDeliveredLocked(item prGatePendingItem) {
	if item.stateSeq == 0 {
		return
	}
	if w.deliveredSeq == nil {
		w.deliveredSeq = make(map[prGateDeliveryKey]uint64)
	}
	dk := w.deliveryKey(item)
	if item.stateSeq > w.deliveredSeq[dk] {
		w.deliveredSeq[dk] = item.stateSeq
	}
	for _, term := range []bool{false, true} {
		pk := prGatePendingKey{
			watchKey:     dk.watchKey,
			agentLower:   dk.agentLower,
			sessionLower: dk.sessionLower,
			terminal:     term,
		}
		if existing, ok := w.pendingByKey[pk]; ok && existing.stateSeq > 0 && existing.stateSeq <= item.stateSeq {
			delete(w.pendingByKey, pk)
		}
	}
	if len(w.deliveredSeq) > maxPRGateWatches*maxPRGateSubsPerWatch {
		for k := range w.deliveredSeq {
			delete(w.deliveredSeq, k)
			if len(w.deliveredSeq) <= maxPRGateWatches*maxPRGateSubsPerWatch/2 {
				break
			}
		}
	}
}

func (w *PRGateWatcher) pendingKey(item prGatePendingItem) prGatePendingKey {
	sessLow := strings.ToLower(item.sub.SessionID)
	return prGatePendingKey{
		watchKey:     item.key,
		agentLower:   pendingRecipientAgentLower(strings.ToLower(item.sub.AgentID), sessLow),
		sessionLower: sessLow,
		terminal:     item.terminal,
	}
}

func (w *PRGateWatcher) syncPendingExpiryLocked(item *prGatePendingItem) {
	if item.terminal {
		return
	}
	entry, ok := w.watches[item.key]
	if !ok {
		return
	}
	sessLow := strings.ToLower(item.sub.SessionID)
	if sessLow != "" {
		if item.sessionEpoch == 0 || entry.sessionEpochs[sessLow] == item.sessionEpoch {
			var maxSubExp int64
			found := false
			for osk, osub := range entry.subscribers {
				if osk.sessionLower == sessLow {
					found = true
					if osub.ExpiresAt > maxSubExp {
						maxSubExp = osub.ExpiresAt
					}
				}
			}
			if found {
				item.expiresAt = maxSubExp
			}
		}
		return
	}
	sk := prGateSubscriberKey{
		agentLower:   strings.ToLower(item.sub.AgentID),
		sessionLower: "",
	}
	if sub, subOK := entry.subscribers[sk]; subOK && (item.subGen == 0 || entry.subGens[sk] == item.subGen) {
		item.expiresAt = sub.ExpiresAt
	}
}

func (w *PRGateWatcher) enqueueRetryItemLocked(item prGatePendingItem) {
	if isMarkerRepairItem(item) {
		// Live publication already succeeded: advance deliveredSeq and drop any
		// older unpublished retries. Coalesce pure flush-only obligations to a
		// single entry per Service and strictly cap retained flush-only items
		// (used only for swap/post-repair verification) so persistent flush
		// outages cannot grow pendingMarkerRepairs unboundedly or starve
		// terminal retries.
		w.markDeliveredLocked(item)
		if isFlushOnlyRepairItem(item) {
			if item.deliveredSvc != nil {
				if w.pendingFlushServices == nil {
					w.pendingFlushServices = make(map[*Service]struct{})
				}
				w.pendingFlushServices[item.deliveredSvc] = struct{}{}
			}
			if item.attempts >= maxPRGateNotifyAttempts {
				return
			}
			// Coalesce nonterminal flush-only repairs in O(1) by delivery key
			// via pendingFlushRepairByKey so repeated transitions for the same
			// subscription never duplicate, retaining every distinct
			// subscription's latest unflushed item (bounded by
			// enforceRetryAdmissionLocked on new watch admission) so a store
			// replacement recovers all of them. Active-service flushes stay
			// coalesced to 1 attempt per Service via pendingFlushServices.
			if !item.terminal {
				pk := w.pendingKey(item)
				if oldID, exists := w.pendingFlushRepairByKey[pk]; exists {
					if old, ok := w.pendingMarkerRepairs[oldID]; ok && isFlushOnlyRepairItem(old) && !old.terminal {
						if item.stateSeq < old.stateSeq {
							return
						}
						if oldID != item.msgID {
							w.deletePendingMarkerRepairLocked(oldID)
						}
					} else {
						delete(w.pendingFlushRepairByKey, pk)
					}
				}
			}
		}
		if item.attempts >= maxPRGateNotifyAttempts {
			return
		}
		if w.pendingMarkerRepairs == nil {
			w.pendingMarkerRepairs = make(map[string]prGatePendingItem)
		}
		w.deletePendingMarkerRepairLocked(item.msgID)
		w.pendingMarkerRepairs[item.msgID] = item
		if isFlushOnlyRepairItem(item) && !item.terminal {
			if w.pendingFlushRepairByKey == nil {
				w.pendingFlushRepairByKey = make(map[prGatePendingKey]string)
			}
			w.pendingFlushRepairByKey[w.pendingKey(item)] = item.msgID
		}
		return
	}
	if !w.isActiveNonterminalSubLocked(item) {
		return
	}
	if item.stateSeq > 0 {
		delivered := w.deliveredSeq[w.deliveryKey(item)]
		if (item.migratedFromSwap && delivered > item.stateSeq) || (!item.migratedFromSwap && delivered >= item.stateSeq) {
			return
		}
	}
	// Reconcile expiresAt against the currently active matching subscription so
	// a Watch renewal landing while delivery is in flight is preserved.
	w.syncPendingExpiryLocked(&item)
	nowUnix := w.nowLocked().Unix()
	if item.expiresAt <= nowUnix || item.attempts >= maxPRGateNotifyAttempts {
		return
	}
	if w.pendingByKey == nil {
		w.pendingByKey = make(map[prGatePendingKey]prGatePendingItem)
	}
	pk := w.pendingKey(item)
	if !item.terminal {
		termKey := pk
		termKey.terminal = true
		if term, ok := w.pendingByKey[termKey]; ok && term.stateSeq > item.stateSeq && item.stateSeq > 0 {
			return
		}
	}
	if existing, ok := w.pendingByKey[pk]; ok {
		if existing.stateSeq == item.stateSeq && item.stateSeq > 0 {
			return
		}
		if item.stateSeq > existing.stateSeq {
			w.pendingByKey[pk] = item
			return
		}
		if item.stateSeq < existing.stateSeq {
			return
		}
		if existing.state.HeadSHA == item.state.HeadSHA && existing.reasonsKey == item.reasonsKey {
			return
		}
	}
	// Periodically sweep only expired/exhausted entries in O(N) without
	// quadratically rebuilding slices or silently dropping unexpired obligations.
	pruneAt := w.nextPendingPruneLen
	if pruneAt < maxPRGatePendingNotifies {
		pruneAt = maxPRGatePendingNotifies
	}
	if len(w.pendingByKey) >= pruneAt {
		for k, p := range w.pendingByKey {
			if p.expiresAt <= nowUnix || p.attempts >= maxPRGateNotifyAttempts {
				delete(w.pendingByKey, k)
			}
		}
		next := len(w.pendingByKey) * 2
		if next < maxPRGatePendingNotifies {
			next = maxPRGatePendingNotifies
		}
		w.nextPendingPruneLen = next
	}
	w.pendingByKey[pk] = item
}

func (w *PRGateWatcher) makePendingItems(now time.Time, entry *prGateWatchEntry, reasons []string, st PRGateState, subs []PRGateSubscriber, terminal bool) []prGatePendingItem {
	nowUTC := now.UTC()
	nowUnix := nowUTC.Unix()
	w.stateSeq++
	seq := w.stateSeq
	reasonsKey := strings.Join(reasons, "|")
	out := make([]prGatePendingItem, 0, len(subs))
	maxExpBySess := make(map[string]int64, len(subs))
	for _, sub := range subs {
		sessLow := strings.ToLower(strings.TrimSpace(sub.SessionID))
		if sessLow != "" && sub.ExpiresAt > maxExpBySess[sessLow] {
			maxExpBySess[sessLow] = sub.ExpiresAt
		}
	}
	seenSess := make(map[string]struct{}, len(subs))
	for _, sub := range subs {
		sessLow := strings.ToLower(strings.TrimSpace(sub.SessionID))
		if sessLow != "" {
			if _, dup := seenSess[sessLow]; dup {
				continue
			}
			seenSess[sessLow] = struct{}{}
		}
		sk := prGateSubscriberKey{
			agentLower:   strings.ToLower(sub.AgentID),
			sessionLower: sessLow,
		}
		var itemGen uint64
		var itemEpoch uint64
		if sessLow != "" {
			itemEpoch = entry.sessionEpochs[sessLow]
		} else {
			itemGen = entry.subGens[sk]
		}
		exp := sub.ExpiresAt
		if sessLow != "" && maxExpBySess[sessLow] > exp {
			exp = maxExpBySess[sessLow]
		}
		if terminal && exp < nowUnix+DefaultPRGateTTLSec {
			exp = nowUnix + DefaultPRGateTTLSec
		}
		out = append(out, prGatePendingItem{
			key:          entry.key,
			repo:         entry.repo,
			pr:           entry.pr,
			reasons:      append([]string(nil), reasons...),
			reasonsKey:   reasonsKey,
			state:        st,
			stateSeq:     seq,
			subGen:       itemGen,
			sessionEpoch: itemEpoch,
			sub:          sub,
			terminal:     terminal,
			expiresAt:    exp,
		})
	}
	return out
}

func (w *PRGateWatcher) deletePendingMarkerRepairLocked(msgID string) {
	if len(w.pendingMarkerRepairs) == 0 {
		return
	}
	if p, ok := w.pendingMarkerRepairs[msgID]; ok {
		if isFlushOnlyRepairItem(p) && !p.terminal {
			pk := w.pendingKey(p)
			if curID, exists := w.pendingFlushRepairByKey[pk]; exists && curID == msgID {
				delete(w.pendingFlushRepairByKey, pk)
			}
		}
		delete(w.pendingMarkerRepairs, msgID)
	}
}

func (w *PRGateWatcher) flushPendingNotifications(ctx context.Context) {
	// Attempt any coalesced flush-only obligations once per Service before
	// draining bounded retry chunks so persistent flush failures never queue
	// or retry one item per message ID.
	w.mu.Lock()
	var flushSvcs []*Service
	if len(w.pendingFlushServices) > 0 {
		flushSvcs = make([]*Service, 0, len(w.pendingFlushServices))
		for svc := range w.pendingFlushServices {
			flushSvcs = append(flushSvcs, svc)
		}
		w.pendingFlushServices = nil
	}
	w.mu.Unlock()
	var failedFlushSvcs map[*Service]struct{}
	if len(flushSvcs) > 0 {
		var stillFailing []*Service
		for _, svc := range flushSvcs {
			if svc == nil || svc.isClosed() {
				continue
			}
			if fErr := svc.flushUnlocked(); fErr != nil {
				curSvc, curErr := w.activeService()
				if curErr == nil && curSvc == svc && !svc.isClosed() {
					stillFailing = append(stillFailing, svc)
					if failedFlushSvcs == nil {
						failedFlushSvcs = make(map[*Service]struct{})
					}
					failedFlushSvcs[svc] = struct{}{}
				}
			}
		}
		if len(stillFailing) > 0 {
			openFailing := make([]*Service, 0, len(stillFailing))
			for _, svc := range stillFailing {
				if !svc.isClosed() {
					openFailing = append(openFailing, svc)
				}
			}
			if len(openFailing) > 0 {
				w.mu.Lock()
				if w.pendingFlushServices == nil {
					w.pendingFlushServices = make(map[*Service]struct{}, len(openFailing))
				}
				for _, svc := range openFailing {
					w.pendingFlushServices[svc] = struct{}{}
				}
				w.mu.Unlock()
			}
		}
	}

	var activeRepairIDs map[string]struct{}
	for {
		w.mu.Lock()
		for id := range w.pendingMarkerRepairs {
			if activeRepairIDs == nil {
				activeRepairIDs = make(map[string]struct{}, len(w.pendingMarkerRepairs))
			}
			activeRepairIDs[id] = struct{}{}
		}
		if len(w.pendingByKey) == 0 && len(w.pendingMarkerRepairs) == 0 {
			w.mu.Unlock()
			break
		}
		nowUnix := w.nowLocked().Unix()
		capBatch := len(w.pendingByKey) + len(w.pendingMarkerRepairs)
		if capBatch > maxPRGatePendingNotifies {
			capBatch = maxPRGatePendingNotifies
		}
		batch := make([]prGatePendingItem, 0, capBatch)
		// Drain in bounded chunks prioritizing post-publication marker repairs,
		// then terminal notifications, then non-terminal notifications.
		// Skip flush-only items whose Service just failed its coalesced flush so
		// they never waste per-item retries or starve terminal notifications.
		skippedFlushOnly := false
		for id, item := range w.pendingMarkerRepairs {
			if isFlushOnlyRepairItem(item) {
				if _, skip := failedFlushSvcs[item.deliveredSvc]; skip {
					skippedFlushOnly = true
					continue
				}
			}
			w.deletePendingMarkerRepairLocked(id)
			if item.attempts < maxPRGateNotifyAttempts {
				batch = append(batch, item)
				if len(batch) >= maxPRGatePendingNotifies {
					break
				}
			}
		}
		if len(batch) < maxPRGatePendingNotifies {
			for k, item := range w.pendingByKey {
				if !item.terminal {
					continue
				}
				delete(w.pendingByKey, k)
				if item.expiresAt <= nowUnix || item.attempts >= maxPRGateNotifyAttempts {
					continue
				}
				delivered := w.deliveredSeq[w.deliveryKey(item)]
				superseded := item.stateSeq > 0 && ((item.migratedFromSwap && delivered > item.stateSeq) || (!item.migratedFromSwap && delivered >= item.stateSeq))
				if !superseded {
					batch = append(batch, item)
					if len(batch) >= maxPRGatePendingNotifies {
						break
					}
				}
			}
		}
		if len(batch) < maxPRGatePendingNotifies {
			for k, item := range w.pendingByKey {
				delete(w.pendingByKey, k)
				if item.expiresAt <= nowUnix || item.attempts >= maxPRGateNotifyAttempts {
					continue
				}
				w.syncPendingExpiryLocked(&item)
				if item.expiresAt > nowUnix {
					delivered := w.deliveredSeq[w.deliveryKey(item)]
					superseded := item.stateSeq > 0 && ((item.migratedFromSwap && delivered > item.stateSeq) || (!item.migratedFromSwap && delivered >= item.stateSeq))
					if !superseded {
						batch = append(batch, item)
						if len(batch) >= maxPRGatePendingNotifies {
							break
						}
					}
				}
			}
		}
		if len(w.pendingByKey) == 0 && len(w.pendingMarkerRepairs) == 0 {
			w.pruneExpiredLocked(nowUnix)
			w.pendingByKey = nil
			w.pendingMarkerRepairs = nil
			w.pendingFlushRepairByKey = nil
			w.nextPendingPruneLen = maxPRGatePendingNotifies
		}
		if len(batch) == 0 {
			w.mu.Unlock()
			if skippedFlushOnly {
				break
			}
			continue
		}
		w.inFlightRetryCount += len(batch)
		sendFn := w.sendNotifyFn
		w.mu.Unlock()
		hadFailure := w.deliverNotificationBatch(ctx, batch, sendFn, nowUnix, false, true)
		if hadFailure || ctx.Err() != nil {
			break
		}
	}
	if svc, err := w.activeService(); err == nil && svc != nil {
		// Retry only orphaned/exhausted pendingLiveDelivered entries that are not
		// actively tracked in w.pendingMarkerRepairs.
		w.mu.Lock()
		for id := range w.pendingMarkerRepairs {
			if activeRepairIDs == nil {
				activeRepairIDs = make(map[string]struct{})
			}
			activeRepairIDs[id] = struct{}{}
		}
		w.mu.Unlock()
		svc.retryPendingLiveDelivered(maxPendingLiveDeliveredRetryBatch, activeRepairIDs)
	}
}

// PollOnce executes one coalesced GraphQL poll cycle across all currently
// watched (repo, pr) pairs, chunked only when len(watches) > ChunkSize.
// It NEVER falls back to REST endpoints.
func (w *PRGateWatcher) PollOnce(ctx context.Context) error {
	return w.pollOnce(ctx, false)
}

func (w *PRGateWatcher) pollOnce(ctx context.Context, unbaselinedOnly bool) error {
	if w == nil {
		return nil
	}
	if !unbaselinedOnly {
		// Retry any previously failed local notification deliveries even if GitHub
		// polling is currently backed off or no watches remain.
		w.flushPendingNotifications(ctx)
	}

	w.mu.Lock()
	now := w.nowLocked()
	w.pruneExpiredLocked(now.Unix())
	if len(w.watches) == 0 {
		w.mu.Unlock()
		return nil
	}
	if !w.canPollLocked(now) {
		w.mu.Unlock()
		return nil
	}
	endpoint := w.cfg.Endpoint
	client := w.cfg.HTTPClient
	chunkSize := w.cfg.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultPRGateChunkSize
	}
	gov := w.cfg.QuotaObserver
	nextPollKey := ""
	if !unbaselinedOnly {
		nextPollKey = w.nextPollKey
	}
	targets := make([]prGateTarget, 0, len(w.watches))
	for _, entry := range w.watches {
		if unbaselinedOnly && (entry.hasState || entry.initialPollAttempted) {
			continue
		}
		targets = append(targets, prGateTarget{
			key:           entry.key,
			repo:          entry.repo,
			owner:         entry.owner,
			name:          entry.name,
			pr:            entry.pr,
			entry:         entry,
			commentsCache: entry.commentsCache,
		})
	}
	if len(targets) == 0 {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	token, tokErr := w.resolveTokenWithErr(ctx)
	if tokErr != nil {
		errMsg := fmt.Sprintf("pr_gate: github token provider error: %v", tokErr)
		w.mu.Lock()
		w.lastError = errMsg
		w.mu.Unlock()
		return errors.New(errMsg)
	}
	if token == "" && strings.EqualFold(strings.TrimSpace(endpoint), DefaultPRGateGraphQLEndpoint) {
		w.mu.Lock()
		w.lastError = "github token unavailable (set GITHUB_TOKEN, GH_TOKEN, or login with gh)"
		w.mu.Unlock()
		return errors.New("pr_gate: github token unavailable")
	}

	sort.Slice(targets, func(i, j int) bool { return targets[i].key < targets[j].key })
	if nextPollKey != "" && len(targets) > 1 {
		rot := 0
		for i, t := range targets {
			if t.key >= nextPollKey {
				rot = i
				break
			}
		}
		if rot > 0 {
			targets = append(targets[rot:], targets[:rot]...)
		}
	}

	var firstErr error
	polledAny := false
	hadPartialErr := false
	stoppedEarly := false
	resumeKey := ""

	for start := 0; start < len(targets); start += chunkSize {
		if start > 0 {
			w.mu.Lock()
			canContinue := w.canPollLocked(w.nowLocked())
			w.mu.Unlock()
			if !canContinue {
				stoppedEarly = true
				resumeKey = targets[start].key
				break
			}
		}
		end := start + chunkSize
		if end > len(targets) {
			end = len(targets)
		}
		chunk := targets[start:end]
		targetByKey := make(map[string]*prGateWatchEntry, len(chunk))
		w.mu.Lock()
		w.nextPollReqGen++
		reqGen := w.nextPollReqGen
		for _, t := range chunk {
			targetByKey[t.key] = t.entry
			if entry, ok := w.watches[t.key]; ok && entry == t.entry {
				entry.initialPollAttempted = true
			}
		}
		w.mu.Unlock()
		batchRes, queryErr := w.executeChunkWithSplit(ctx, endpoint, client, token, gov, chunk)
		if queryErr != nil {
			hadPartialErr = true
			if firstErr == nil {
				firstErr = queryErr
			}
			errMsg := truncatePRGateError(queryErr.Error())
			w.mu.Lock()
			now = w.nowLocked()
			w.applyGraphQLRateLimitLocked(now, batchRes.rl)
			stopAfterErr := !w.canPollLocked(now)
			w.lastError = errMsg
			for _, t := range chunk {
				if entry, ok := w.watches[t.key]; ok && entry == t.entry && reqGen >= entry.lastAppliedPollGen {
					entry.lastError = errMsg
				}
			}
			w.mu.Unlock()
			var rlErr *PRGateRateLimitError
			if errors.As(queryErr, &rlErr) || errors.Is(queryErr, errPRGateUnauthorized) || stopAfterErr {
				if polledAny && len(chunk) > 0 {
					stoppedEarly = true
					resumeKey = chunk[0].key
				} else if end < len(targets) {
					stoppedEarly = true
					resumeKey = targets[end].key
				}
				break
			}
			continue
		}
		polledAny = true

		var chunkDeliveries []prGatePendingItem
		stopAfterChunk := false
		w.mu.Lock()
		now = w.nowLocked()
		w.pollCount++
		w.applyGraphQLRateLimitLocked(now, batchRes.rl)
		if batchRes.firstSkippedKey != "" {
			stoppedEarly = true
			resumeKey = batchRes.firstSkippedKey
			// If quota ran out before making progress past the very first target
			// in this cycle (e.g. ChunkSize=1 and PR 0 needed pagination), advance
			// to the next watch key so subsequent watches are not starved.
			if start == 0 && len(targets) > 1 && resumeKey == targets[0].key {
				resumeKey = targets[1].key
			}
			stopAfterChunk = true
		}
		if batchRes.unauthorized {
			stoppedEarly = true
			if resumeKey == "" {
				if end < len(targets) {
					resumeKey = targets[end].key
				} else if len(chunk) > 0 {
					resumeKey = chunk[0].key
				}
			}
			stopAfterChunk = true
		}
		if len(batchRes.failedTargets) > 0 || batchRes.globalErr != "" {
			hadPartialErr = true
			for key, msg := range batchRes.failedTargets {
				if entry, ok := w.watches[key]; ok && entry == targetByKey[key] && reqGen >= entry.lastAppliedPollGen {
					entry.lastError = truncatePRGateError(msg)
				}
			}
			if batchRes.globalErr != "" {
				w.lastError = truncatePRGateError(batchRes.globalErr)
			} else {
				keys := make([]string, 0, len(batchRes.failedTargets))
				for k := range batchRes.failedTargets {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				w.lastError = truncatePRGateError(fmt.Sprintf("partial graphql error on %s: %s", keys[0], batchRes.failedTargets[keys[0]]))
			}
			if firstErr == nil {
				firstErr = errors.New(w.lastError)
			}
		} else if !hadPartialErr {
			w.lastPollAt = now
			w.lastError = ""
		}

		for _, st := range batchRes.states {
			key := strings.ToLower(st.Repo) + "#" + strconv.Itoa(st.PR)
			entry, ok := w.watches[key]
			// Ignore results for watches that were unwatched and recreated while
			// the GraphQL request was in flight, or stale responses older than
			// a newer poll cycle already applied to this watch.
			if !ok || entry != targetByKey[key] || reqGen <= entry.lastAppliedPollGen {
				continue
			}
			// Preserve any valid comment pagination cache even if an unrelated
			// sub-field failed and we return early below.
			if cc, ok := batchRes.commentsCaches[key]; ok && cc.valid {
				entry.commentsCache = cc
			}
			terminal := st.State == "MERGED" || st.State == "CLOSED"
			nextPending := batchRes.pendingChecks[key]
			nextFailed := batchRes.failedChecks[key]
			_, targetFailed := batchRes.failedTargets[key]
			if targetFailed {
				if !entry.hasState && !terminal {
					if st.UnresolvedThreadsIncomplete || st.ChecksIncomplete || st.CodexReviewStateIncomplete {
						st.PolledAt = now.Format(time.RFC3339)
						st.PolledAtUnix = now.Unix()
						st.Repo = entry.repo
						entry.lastState = st
						entry.pendingChecks = nextPending
						entry.failedChecks = nextFailed
						if st.CodexReviewHeadSHA != "" {
							entry.codexMarkerMeta = batchRes.codexMarkers[key]
						}
						entry.hasState = true
						entry.lastAppliedPollGen = reqGen
						entry.updatedAt = now.Unix()
					}
					continue
				}
				if !terminal && st.State == "" {
					continue
				}
			}
			// Preserve prior valid sub-field values whenever a sub-field is
			// incomplete (from either a GraphQL error or page-cap truncation).
			// For checks/rollup, only carry over cached values from the same head SHA.
			var nextEvictedPending map[string]string
			var nextEvictedFailed map[string]string
			nextEvictedPendingOverflow := false
			nextEvictedFailedOverflow := false
			sameHead := entry.hasState && entry.lastState.HeadSHA != "" && entry.lastState.HeadSHA == st.HeadSHA
			if entry.hasState {
				if st.UnresolvedThreadsIncomplete && entry.lastState.UnresolvedThreads > st.UnresolvedThreads {
					st.UnresolvedThreads = entry.lastState.UnresolvedThreads
				}
				if st.ChecksIncomplete && sameHead {
					obs := batchRes.observedChecks[key]
					nextFailed, nextEvictedFailed, nextEvictedFailedOverflow = mergeChecksByIDExcludingWithEvicted(entry.failedChecks, nextFailed, obs, entry.evictedFailed, entry.evictedFailedOverflow)
					nextPending, nextEvictedPending, nextEvictedPendingOverflow = mergeChecksByIDExcludingWithEvicted(entry.pendingChecks, nextPending, obs, entry.evictedPending, entry.evictedPendingOverflow)
					st.FailedChecks = sortedMapValues(nextFailed)
					st.PendingChecks = sortedMapValues(nextPending)
					if (st.RollupState == "" || st.RollupState == "NONE") &&
						entry.lastState.RollupState != "" && entry.lastState.RollupState != "NONE" {
						st.RollupState = entry.lastState.RollupState
					}
				}
			}
			// Do not falsely revert a known current-head Codex state to "none" or
			// to an older marker when backward comment pagination is incomplete.
			newCodexMeta := batchRes.codexMarkers[key]
			if st.CodexReviewStateIncomplete && entry.hasState &&
				entry.lastState.HeadSHA == st.HeadSHA &&
				entry.lastState.CodexReviewState != "" &&
				entry.lastState.CodexReviewState != "none" {
				prevMeta := entry.codexMarkerMeta
				keepPrev := st.CodexReviewHeadSHA == ""
				if !keepPrev && prevMeta.updatedAt != "" {
					switch {
					case newCodexMeta.updatedAt == "" || newCodexMeta.updatedAt < prevMeta.updatedAt:
						keepPrev = true
					case newCodexMeta.updatedAt == prevMeta.updatedAt && newCodexMeta.id != prevMeta.id:
						// Opaque GraphQL node IDs do not imply recency; on equal
						// timestamps conservatively prefer the more severe state
						// and otherwise retain prev.
						if codexReviewStateSeverity(st.CodexReviewState) <= codexReviewStateSeverity(entry.lastState.CodexReviewState) {
							keepPrev = true
						}
					}
				}
				if keepPrev {
					st.CodexReviewState = entry.lastState.CodexReviewState
					st.CodexReviewHeadSHA = entry.lastState.CodexReviewHeadSHA
					newCodexMeta = prevMeta
				}
			}
			st.PolledAt = now.Format(time.RFC3339)
			st.PolledAtUnix = now.Unix()
			st.Repo = entry.repo
			if !targetFailed {
				entry.lastError = ""
			}
			var reasons []string
			if entry.hasState {
				incompleteSameHead := st.ChecksIncomplete && sameHead
				hadEvictedFailedSameHead := sameHead && (len(entry.evictedFailed) > 0 || entry.evictedFailedOverflow)
				hadEvictedPendingSameHead := sameHead && (len(entry.evictedPending) > 0 || entry.evictedPendingOverflow)
				obs := batchRes.observedChecks[key]
				reasons = diffPRGateStates(entry.lastState, st)
				if incompleteSameHead || hadEvictedFailedSameHead || hadEvictedPendingSameHead {
					filtered := reasons[:0]
					for _, r := range reasons {
						if incompleteSameHead && (strings.HasPrefix(r, "failed_check_removed:") || strings.HasPrefix(r, "pending_check_removed:")) {
							continue
						}
						if hadEvictedFailedSameHead && strings.HasPrefix(r, "failed_check_added:") {
							continue
						}
						if hadEvictedPendingSameHead && strings.HasPrefix(r, "pending_check_added:") {
							continue
						}
						filtered = append(filtered, r)
					}
					reasons = filtered
				}
				var evF, evP map[string]string
				suppressFailAdd := false
				suppressPendAdd := false
				if sameHead {
					evF = entry.evictedFailed
					evP = entry.evictedPending
					suppressFailAdd = entry.evictedFailedOverflow
					suppressPendAdd = entry.evictedPendingOverflow
				}
				reasons = mergeUniqueReasons(reasons, diffCheckMapsByIDWithEvicted(entry.failedChecks, evF, nextFailed, "failed_check_added:", "failed_check_removed:", incompleteSameHead, suppressFailAdd, obs))
				if suppressFailAdd {
					for id := range nextFailed {
						if id == "" {
							continue
						}
						if _, inPrev := entry.failedChecks[id]; inPrev {
							continue
						}
						if _, inEv := entry.evictedFailed[id]; inEv {
							continue
						}
						reasons = mergeUniqueReasons(reasons, []string{"failed_check_overflow_changed"})
						break
					}
				}
				reasons = mergeUniqueReasons(reasons, diffCheckMapsByIDWithEvicted(entry.pendingChecks, evP, nextPending, "pending_check_added:", "pending_check_removed:", incompleteSameHead, suppressPendAdd, obs))
				if suppressPendAdd {
					for id := range nextPending {
						if id == "" {
							continue
						}
						if _, inPrev := entry.pendingChecks[id]; inPrev {
							continue
						}
						if _, inEv := entry.evictedPending[id]; inEv {
							continue
						}
						reasons = mergeUniqueReasons(reasons, []string{"pending_check_overflow_changed"})
						break
					}
				}
			} else if terminal {
				reasons = []string{"state_changed:" + st.State}
			}
			if targetFailed && !terminal {
				hasSubstantive := false
				for _, r := range reasons {
					if strings.HasPrefix(r, "state_changed:") ||
						strings.HasPrefix(r, "head_sha_changed") ||
						strings.HasPrefix(r, "rollup_changed:") ||
						strings.HasPrefix(r, "failed_check_") ||
						strings.HasPrefix(r, "pending_check_") ||
						strings.HasPrefix(r, "codex_review_state_changed:") ||
						strings.HasPrefix(r, "merge_state_changed:") ||
						r == "checks_incomplete_changed:false" ||
						r == "unresolved_threads_incomplete_changed:false" ||
						r == "codex_review_state_incomplete_changed:false" {
						hasSubstantive = true
						break
					}
					if strings.HasPrefix(r, "unresolved_threads_changed:") &&
						(entry.lastState.UnresolvedThreads != st.UnresolvedThreads ||
							(entry.lastState.UnresolvedThreadsIncomplete && !st.UnresolvedThreadsIncomplete)) {
						hasSubstantive = true
						break
					}
				}
				if !hasSubstantive {
					entry.lastState = st
					entry.pendingChecks = nextPending
					entry.failedChecks = nextFailed
					entry.evictedPending = nextEvictedPending
					entry.evictedFailed = nextEvictedFailed
					entry.evictedPendingOverflow = nextEvictedPendingOverflow
					entry.evictedFailedOverflow = nextEvictedFailedOverflow
					if st.CodexReviewHeadSHA != "" {
						entry.codexMarkerMeta = newCodexMeta
					}
					entry.lastAppliedPollGen = reqGen
					entry.updatedAt = now.Unix()
					continue
				}
			}
			if terminal && !entry.terminalNotified {
				want := "state_changed:" + st.State
				hasReason := false
				for _, r := range reasons {
					if r == want {
						hasReason = true
						break
					}
				}
				if !hasReason {
					reasons = append([]string{want}, reasons...)
				}
				entry.terminalNotified = true
			}
			entry.lastState = st
			entry.pendingChecks = nextPending
			entry.failedChecks = nextFailed
			entry.evictedPending = nextEvictedPending
			entry.evictedFailed = nextEvictedFailed
			entry.evictedPendingOverflow = nextEvictedPendingOverflow
			entry.evictedFailedOverflow = nextEvictedFailedOverflow
			if st.CodexReviewHeadSHA != "" {
				entry.codexMarkerMeta = newCodexMeta
			} else {
				entry.codexMarkerMeta = prGateCodexMarkerMeta{}
			}
			entry.hasState = true
			entry.lastAppliedPollGen = reqGen
			entry.updatedAt = now.Unix()
			if len(reasons) > 0 {
				subs := make([]PRGateSubscriber, 0, len(entry.subscribers))
				for _, sub := range entry.subscribers {
					if sub.ExpiresAt > now.Unix() {
						subs = append(subs, sub)
					}
				}
				sort.Slice(subs, func(i, j int) bool {
					if strings.ToLower(subs[i].AgentID) != strings.ToLower(subs[j].AgentID) {
						return strings.ToLower(subs[i].AgentID) < strings.ToLower(subs[j].AgentID)
					}
					return strings.ToLower(subs[i].SessionID) < strings.ToLower(subs[j].SessionID)
				})
				if len(subs) > 0 {
					chunkDeliveries = append(chunkDeliveries, w.makePendingItems(now, entry, reasons, st, subs, terminal)...)
				}
			}
			if terminal {
				delete(w.watches, key)
			}
		}
		w.mu.Unlock()

		// Deliver this chunk's notifications immediately outside w.mu so large
		// batches (>512 notifications) never evict undelivered items before their
		// first attempt; only failed deliveries enter the bounded retry queue.
		w.deliverImmediate(ctx, chunkDeliveries)
		if stopAfterChunk {
			break
		}
	}

	w.mu.Lock()
	if !unbaselinedOnly {
		if stoppedEarly {
			w.nextPollKey = resumeKey
		} else {
			w.nextPollKey = ""
		}
	}
	if !polledAny && firstErr != nil {
		w.lastError = truncatePRGateError(firstErr.Error())
	}
	w.mu.Unlock()

	return firstErr
}

type prGateRateLimitInfo struct {
	observed  bool
	limit     int
	remaining int
	resetAt   time.Time
}

type prGateAliasMap struct {
	repoAlias string
	prAlias   string
	target    prGateTarget
}

func buildPRGateBatchQuery(targets []prGateTarget) (string, []prGateAliasMap) {
	type repoGroup struct {
		alias   string
		owner   string
		name    string
		targets []prGateTarget
	}
	groups := make([]*repoGroup, 0)
	groupByKey := make(map[string]*repoGroup)
	for _, t := range targets {
		rk := strings.ToLower(t.owner) + "/" + strings.ToLower(t.name)
		g, ok := groupByKey[rk]
		if !ok {
			g = &repoGroup{
				alias: fmt.Sprintf("r%d", len(groups)),
				owner: t.owner,
				name:  t.name,
			}
			groupByKey[rk] = g
			groups = append(groups, g)
		}
		g.targets = append(g.targets, t)
	}

	var b strings.Builder
	b.WriteString("query {\n")
	b.WriteString("  rateLimit { limit remaining resetAt }\n")
	aliasByKey := make(map[string]prGateAliasMap, len(targets))
	for _, g := range groups {
		fmt.Fprintf(&b, "  %s: repository(owner: %q, name: %q) {\n", g.alias, g.owner, g.name)
		for idx, t := range g.targets {
			pa := fmt.Sprintf("p%d", idx)
			fmt.Fprintf(&b, "    %s: pullRequest(number: %d) {\n", pa, t.pr)
			b.WriteString("      number state url headRefOid mergeable mergeStateStatus updatedAt\n")
			b.WriteString("      commits(last: 1) { nodes { commit { oid statusCheckRollup { state contexts(first: 100) { pageInfo { hasNextPage endCursor } nodes { __typename ... on CheckRun { id name status conclusion } ... on StatusContext { id context state } } } } } } }\n")
			b.WriteString("      reviewThreads(first: 100) { totalCount pageInfo { hasNextPage endCursor } nodes { isResolved isOutdated } }\n")
			b.WriteString("      comments(last: 30) { totalCount pageInfo { hasPreviousPage startCursor } nodes { id author { login } body createdAt updatedAt } }\n")
			b.WriteString("    }\n")
			aliasByKey[t.key] = prGateAliasMap{
				repoAlias: g.alias,
				prAlias:   pa,
				target:    t,
			}
		}
		b.WriteString("  }\n")
	}
	b.WriteString("}\n")
	aliases := make([]prGateAliasMap, 0, len(targets))
	for _, t := range targets {
		aliases = append(aliases, aliasByKey[t.key])
	}
	return b.String(), aliases
}

// clampPRGateBackoff enforces a minimum backoff floor while honoring explicit
// server Retry-After and GraphQL/REST resetAt deadlines (including standard
// 60-minute GitHub rate-limit windows) without truncating them to 15 minutes.
func clampPRGateBackoff(now, candidate time.Time) time.Time {
	if candidate.Before(now.Add(minPRGateBackoff)) {
		return now.Add(minPRGateBackoff)
	}
	return candidate
}

func parsePRGateBackoffUntil(now time.Time, hdr http.Header) time.Time {
	if hdr != nil {
		if ra := strings.TrimSpace(hdr.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				return clampPRGateBackoff(now, now.Add(time.Duration(secs)*time.Second))
			}
			if t, err := http.ParseTime(ra); err == nil && t.After(now) {
				return clampPRGateBackoff(now, t)
			}
		}
		if rs := strings.TrimSpace(hdr.Get("X-RateLimit-Reset")); rs != "" {
			if epoch, err := strconv.ParseInt(rs, 10, 64); err == nil && epoch > 0 {
				return clampPRGateBackoff(now, time.Unix(epoch, 0).Add(2*time.Second))
			}
		}
	}
	return now.Add(defaultPRGateBackoff)
}

func isPRGateRateLimitResponse(status int, hdr http.Header, body string) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	if hdr != nil {
		if strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")) == "0" {
			return true
		}
		if strings.TrimSpace(hdr.Get("Retry-After")) != "" {
			return true
		}
	}
	low := strings.ToLower(body)
	return strings.Contains(low, "rate limit") || strings.Contains(low, "secondary rate") || strings.Contains(low, "abuse detection")
}

func cloneBackoffHeaders(hdr http.Header, secondary bool) http.Header {
	if hdr == nil {
		return nil
	}
	out := make(http.Header)
	if v := strings.TrimSpace(hdr.Get("Retry-After")); v != "" {
		out.Set("Retry-After", v)
	}
	// On a confirmed secondary/abuse rate limit, always strip
	// X-RateLimit-Reset and X-RateLimit-Remaining (even when remaining is 0 and
	// Retry-After is absent) so a GraphQL primary reset deadline never leaks into
	// shared REST backoff via GitHubQuotaGovernor.Observe. GraphQL primary reset
	// stays local via applyGraphQLRateLimitLocked.
	if !secondary {
		if v := strings.TrimSpace(hdr.Get("X-RateLimit-Reset")); v != "" {
			out.Set("X-RateLimit-Reset", v)
		}
		if v := strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")); v != "" {
			out.Set("X-RateLimit-Remaining", v)
		}
	}
	// Intentionally omit X-RateLimit-Limit and X-RateLimit-Resource so a GraphQL
	// rate-limit backoff does not overwrite REST core bucket numbers or get
	// misclassified into the REST search bucket in autoreview.GitHubQuotaGovernor.
	return out
}

func isSecondaryPRGateRateLimit(status int, hdr http.Header, msg string) bool {
	if hdr != nil && strings.TrimSpace(hdr.Get("Retry-After")) != "" {
		return true
	}
	low := strings.ToLower(msg)
	if strings.Contains(low, "secondary rate") || strings.Contains(low, "abuse detection") {
		return true
	}
	// Primary GraphQL quota exhaustion (X-RateLimit-Remaining: 0 without
	// Retry-After or secondary/abuse message) stays local to PRGateWatcher so
	// unrelated REST operations with healthy core quota are not blocked.
	if hdr != nil && strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")) == "0" {
		return false
	}
	if status == http.StatusTooManyRequests {
		return true
	}
	return status == http.StatusForbidden && strings.Contains(low, "rate limit")
}

func (w *PRGateWatcher) recordRateLimit(status int, hdr http.Header, msg string, gov GitHubQuotaObserver) *PRGateRateLimitError {
	return w.recordRateLimitWithClass(status, hdr, msg, isSecondaryPRGateRateLimit(status, hdr, msg), gov)
}

func (w *PRGateWatcher) recordRateLimitWithClass(status int, hdr http.Header, msg string, secondary bool, gov GitHubQuotaObserver) *PRGateRateLimitError {
	effHdr := hdr
	if secondary {
		effHdr = cloneBackoffHeaders(hdr, true)
	}
	w.mu.Lock()
	now := w.nowLocked()
	until := parsePRGateBackoffUntil(now, effHdr)
	if until.After(w.backoffUntil) {
		w.backoffUntil = until
	}
	w.rateLimitHits++
	w.lastError = fmt.Sprintf("rate limited (HTTP %d) until %s", status, until.UTC().Format(time.RFC3339))
	w.mu.Unlock()
	if gov != nil && secondary {
		// Always normalize confirmed secondary/abuse GraphQL rate limits to 429
		// when observing so GitHubQuotaGovernor triggers shared backoff (even for
		// HTTP 403 "abuse detection" responses without Retry-After/remaining=0)
		// without touching REST core/search quota buckets.
		gov.Observe(http.StatusTooManyRequests, effHdr, msg)
	}
	return &PRGateRateLimitError{
		Status:  status,
		ResetAt: until,
		Message: msg,
	}
}

type prGateGraphQLError struct {
	message string
	errType string
	path    []string
}

type prGateBatchResult struct {
	states          []PRGateState
	rl              prGateRateLimitInfo
	failedTargets   map[string]string
	commentsCaches  map[string]prGateCommentsCache
	codexMarkers    map[string]prGateCodexMarkerMeta
	pendingChecks   map[string]map[string]string
	failedChecks    map[string]map[string]string
	observedChecks  map[string]map[string]struct{}
	firstSkippedKey string
	unauthorized    bool
	globalErr       string
}

func parsePRGateGraphQLErrors(val []byte) []prGateGraphQLError {
	var scratch []byte
	var out []prGateGraphQLError
	_ = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
		if edt != jsonparser.Object {
			return nil
		}
		var gErr prGateGraphQLError
		_ = jsoncodec.DecodeObject(elem, func(ek, ev []byte, evt jsonparser.ValueType) error {
			switch string(ek) {
			case "message":
				gErr.message, _ = jsoncodec.String(ev, evt, &scratch)
			case "type":
				gErr.errType, _ = jsoncodec.String(ev, evt, &scratch)
			case "path":
				if evt == jsonparser.Array {
					_ = jsoncodec.DecodeArray(ev, func(pv []byte, pdt jsonparser.ValueType) error {
						if pdt == jsonparser.String {
							if s, err := jsoncodec.String(pv, pdt, &scratch); err == nil {
								gErr.path = append(gErr.path, s)
							}
						}
						return nil
					})
				}
			}
			return nil
		})
		if gErr.message != "" || gErr.errType != "" {
			out = append(out, gErr)
		}
		return nil
	})
	return out
}

func readPRGateResponseBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(body)) > limit {
		return body[:limit], errPRGateRespTooLarge
	}
	if err != nil {
		return body, err
	}
	return body, nil
}

func parsePRGateRateLimitHeaders(hdr http.Header) prGateRateLimitInfo {
	var rl prGateRateLimitInfo
	if hdr == nil {
		return rl
	}
	if l, err := strconv.Atoi(strings.TrimSpace(hdr.Get("X-RateLimit-Limit"))); err == nil && l > 0 {
		rl.limit = l
	}
	if rem, err := strconv.Atoi(strings.TrimSpace(hdr.Get("X-RateLimit-Remaining"))); err == nil && rem >= 0 {
		rl.remaining = rem
		rl.observed = true
	}
	if rs := strings.TrimSpace(hdr.Get("X-RateLimit-Reset")); rs != "" {
		if epoch, err := strconv.ParseInt(rs, 10, 64); err == nil && epoch > 0 {
			rl.resetAt = time.Unix(epoch, 0).UTC()
		}
	}
	return rl
}

func recordMissingChildTargets(chunk []prGateTarget, child prGateBatchResult, childErr error, dst map[string]string) {
	if childErr == nil {
		return
	}
	succeeded := make(map[string]struct{}, len(child.states))
	for _, st := range child.states {
		k := strings.ToLower(st.Repo) + "#" + strconv.Itoa(st.PR)
		if _, failed := child.failedTargets[k]; !failed {
			succeeded[k] = struct{}{}
		}
	}
	msg := childErr.Error()
	for _, t := range chunk {
		if _, ok := succeeded[t.key]; ok {
			continue
		}
		if _, exists := dst[t.key]; !exists {
			dst[t.key] = msg
		}
	}
}

func (w *PRGateWatcher) executeChunkWithSplit(
	ctx context.Context,
	endpoint string,
	client *http.Client,
	token string,
	gov GitHubQuotaObserver,
	chunk []prGateTarget,
) (prGateBatchResult, error) {
	res, err := w.executeBatchQuery(ctx, endpoint, client, token, gov, chunk)
	if !errors.Is(err, errPRGateRespTooLarge) || len(chunk) <= 1 {
		return res, err
	}
	if !w.canContinuePagination(res.rl) {
		if res.failedTargets == nil {
			res.failedTargets = make(map[string]string, len(chunk))
		}
		for _, t := range chunk {
			res.failedTargets[t.key] = "split chunk skipped: graphql quota exhausted or backoff active"
		}
		res.firstSkippedKey = chunk[0].key
		return res, nil
	}
	mid := len(chunk) / 2
	left, leftErr := w.executeChunkWithSplit(ctx, endpoint, client, token, gov, chunk[:mid])
	if errors.Is(leftErr, errPRGateUnauthorized) || left.unauthorized {
		left.unauthorized = true
		if len(left.states) > 0 {
			if left.failedTargets == nil {
				left.failedTargets = make(map[string]string, len(chunk))
			}
			for _, t := range chunk[mid:] {
				if _, exists := left.failedTargets[t.key]; !exists {
					left.failedTargets[t.key] = "split chunk skipped: github graphql unauthorized"
				}
			}
			if left.globalErr == "" && leftErr != nil {
				left.globalErr = leftErr.Error()
			}
			return left, nil
		}
		return left, leftErr
	}
	if !w.canContinuePagination(left.rl) {
		if left.failedTargets == nil {
			left.failedTargets = make(map[string]string, len(chunk))
		}
		recordMissingChildTargets(chunk[:mid], left, leftErr, left.failedTargets)
		for _, t := range chunk[mid:] {
			if _, exists := left.failedTargets[t.key]; !exists {
				left.failedTargets[t.key] = "split chunk skipped: graphql quota exhausted or backoff active"
			}
		}
		if left.firstSkippedKey == "" {
			left.firstSkippedKey = chunk[mid].key
		}
		return left, nil
	}
	right, rightErr := w.executeChunkWithSplit(ctx, endpoint, client, token, gov, chunk[mid:])
	merged := prGateBatchResult{
		states:          append(left.states, right.states...),
		rl:              left.rl,
		failedTargets:   make(map[string]string, len(left.failedTargets)+len(right.failedTargets)+len(chunk)),
		commentsCaches:  make(map[string]prGateCommentsCache, len(left.commentsCaches)+len(right.commentsCaches)),
		codexMarkers:    make(map[string]prGateCodexMarkerMeta, len(left.codexMarkers)+len(right.codexMarkers)),
		pendingChecks:   make(map[string]map[string]string, len(left.pendingChecks)+len(right.pendingChecks)),
		failedChecks:    make(map[string]map[string]string, len(left.failedChecks)+len(right.failedChecks)),
		observedChecks:  make(map[string]map[string]struct{}, len(left.observedChecks)+len(right.observedChecks)),
		firstSkippedKey: left.firstSkippedKey,
		unauthorized:    left.unauthorized || right.unauthorized || errors.Is(leftErr, errPRGateUnauthorized) || errors.Is(rightErr, errPRGateUnauthorized),
		globalErr:       left.globalErr,
	}
	for k, v := range left.pendingChecks {
		merged.pendingChecks[k] = v
	}
	for k, v := range right.pendingChecks {
		merged.pendingChecks[k] = v
	}
	for k, v := range left.failedChecks {
		merged.failedChecks[k] = v
	}
	for k, v := range right.failedChecks {
		merged.failedChecks[k] = v
	}
	for k, v := range left.observedChecks {
		merged.observedChecks[k] = v
	}
	for k, v := range right.observedChecks {
		merged.observedChecks[k] = v
	}
	for k, v := range left.codexMarkers {
		merged.codexMarkers[k] = v
	}
	for k, v := range right.codexMarkers {
		merged.codexMarkers[k] = v
	}
	if merged.firstSkippedKey == "" {
		merged.firstSkippedKey = right.firstSkippedKey
	}
	for k, v := range left.commentsCaches {
		merged.commentsCaches[k] = v
	}
	for k, v := range right.commentsCaches {
		merged.commentsCaches[k] = v
	}
	if right.rl.observed {
		merged.rl = right.rl
	}
	for k, v := range left.failedTargets {
		merged.failedTargets[k] = v
	}
	for k, v := range right.failedTargets {
		merged.failedTargets[k] = v
	}
	recordMissingChildTargets(chunk[:mid], left, leftErr, merged.failedTargets)
	recordMissingChildTargets(chunk[mid:], right, rightErr, merged.failedTargets)
	var rlErr *PRGateRateLimitError
	if merged.firstSkippedKey == "" && errors.As(rightErr, &rlErr) {
		merged.firstSkippedKey = chunk[mid].key
	}
	if merged.globalErr == "" {
		merged.globalErr = right.globalErr
	}
	if leftErr != nil && len(merged.states) == 0 && len(merged.failedTargets) == 0 {
		return merged, leftErr
	}
	if rightErr != nil && len(merged.states) == 0 && len(merged.failedTargets) == 0 {
		return merged, rightErr
	}
	if errors.Is(rightErr, errPRGateUnauthorized) && merged.globalErr == "" {
		merged.globalErr = rightErr.Error()
	}
	return merged, nil
}

func prGateHTTPClient(base *http.Client, token string) *http.Client {
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	if strings.TrimSpace(token) == "" {
		return base
	}
	cloned := *base
	prev := cloned.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.Header.Get("Authorization") != "" {
			if err := validatePRGateEndpointAuth(req.URL.String(), token); err != nil {
				req.Header.Del("Authorization")
				return err
			}
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &cloned
}

func validatePRGateEndpointAuth(endpoint, token string) error {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return fmt.Errorf("invalid PR gate endpoint %q: %w", endpoint, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		return nil
	}
	if scheme == "http" {
		host := strings.TrimSpace(u.Hostname())
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("refusing to send bearer token over non-HTTPS endpoint %q", endpoint)
}

func (w *PRGateWatcher) executeBatchQuery(
	ctx context.Context,
	endpoint string,
	client *http.Client,
	token string,
	gov GitHubQuotaObserver,
	chunk []prGateTarget,
) (prGateBatchResult, error) {
	query, aliases := buildPRGateBatchQuery(chunk)
	payload, err := jsoncodec.Marshal(struct {
		Query string `json:"query"`
	}{Query: query})
	if err != nil {
		return prGateBatchResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return prGateBatchResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" {
		if err := validatePRGateEndpointAuth(endpoint, token); err != nil {
			return prGateBatchResult{}, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := prGateHTTPClient(client, token).Do(req)
	if err != nil {
		return prGateBatchResult{}, err
	}
	rl := parsePRGateRateLimitHeaders(resp.Header)
	body, readErr := readPRGateResponseBody(resp.Body, maxPRGateRespBytes)
	_ = resp.Body.Close()
	bodyStr := strings.TrimSpace(string(body))
	if resp.StatusCode == http.StatusUnauthorized {
		w.invalidateAutoToken(token)
		if bodyStr != "" {
			return prGateBatchResult{rl: rl}, fmt.Errorf("%w: HTTP 401: %s", errPRGateUnauthorized, truncatePRGateError(bodyStr))
		}
		if readErr != nil {
			return prGateBatchResult{rl: rl}, fmt.Errorf("%w: HTTP 401: %v", errPRGateUnauthorized, readErr)
		}
		return prGateBatchResult{rl: rl}, fmt.Errorf("%w: HTTP 401", errPRGateUnauthorized)
	}
	if readErr != nil {
		if isPRGateRateLimitResponse(resp.StatusCode, resp.Header, bodyStr) {
			secondary := isSecondaryPRGateRateLimit(resp.StatusCode, resp.Header, bodyStr)
			msg := readErr.Error()
			if bodyStr != "" && !errors.Is(readErr, errPRGateRespTooLarge) {
				msg = truncatePRGateError(bodyStr)
			} else if secondary {
				msg = "secondary rate limit: " + readErr.Error()
			}
			return prGateBatchResult{rl: rl}, w.recordRateLimitWithClass(resp.StatusCode, resp.Header, msg, secondary, gov)
		}
		return prGateBatchResult{rl: rl}, readErr
	}
	if isPRGateRateLimitResponse(resp.StatusCode, resp.Header, bodyStr) {
		secondary := isSecondaryPRGateRateLimit(resp.StatusCode, resp.Header, bodyStr)
		return prGateBatchResult{rl: rl}, w.recordRateLimitWithClass(resp.StatusCode, resp.Header, truncatePRGateError(bodyStr), secondary, gov)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return prGateBatchResult{rl: rl}, fmt.Errorf("pr_gate: github graphql HTTP %d: %s", resp.StatusCode, truncatePRGateError(bodyStr))
	}

	var dataRaw []byte
	var gqlErrors []prGateGraphQLError
	if err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "data":
			if dt == jsonparser.Object {
				dataRaw = jsoncodec.RawValue(val, dt)
			}
		case "errors":
			if dt == jsonparser.Array {
				gqlErrors = parsePRGateGraphQLErrors(val)
			}
		}
		return nil
	}); err != nil {
		return prGateBatchResult{rl: rl}, fmt.Errorf("pr_gate: decode graphql envelope: %w", err)
	}

	res := prGateBatchResult{
		rl:             rl,
		failedTargets:  make(map[string]string),
		commentsCaches: make(map[string]prGateCommentsCache),
		codexMarkers:   make(map[string]prGateCodexMarkerMeta),
		pendingChecks:  make(map[string]map[string]string),
		failedChecks:   make(map[string]map[string]string),
		observedChecks: make(map[string]map[string]struct{}),
	}
	if len(dataRaw) > 0 {
		if bodyRL := parsePRGateRateLimitFromData(dataRaw); bodyRL.observed {
			res.rl = bodyRL
		}
	}
	const (
		prGateFieldThreads uint8 = 1 << iota
		prGateFieldChecks
		prGateFieldComments
		prGateFieldAll = prGateFieldThreads | prGateFieldChecks | prGateFieldComments
	)
	failedFields := make(map[string]uint8)
	for _, ge := range gqlErrors {
		low := strings.ToLower(ge.message)
		if strings.EqualFold(ge.errType, "RATE_LIMITED") || strings.Contains(low, "rate limit") || strings.Contains(low, "secondary rate") {
			hdr := headersWithRateLimit(resp.Header, res.rl)
			return res, w.recordRateLimit(resp.StatusCode, hdr, ge.message, gov)
		}
		if len(ge.path) >= 2 {
			ra, pa := ge.path[0], ge.path[1]
			fieldMask := prGateFieldAll
			if len(ge.path) >= 3 {
				switch ge.path[2] {
				case "reviewThreads":
					fieldMask = prGateFieldThreads
				case "comments":
					fieldMask = prGateFieldComments
				case "commits", "statusCheckRollup":
					fieldMask = prGateFieldChecks
				}
			}
			for _, a := range aliases {
				if a.repoAlias == ra && a.prAlias == pa {
					res.failedTargets[a.target.key] = ge.message
					failedFields[a.target.key] |= fieldMask
				}
			}
		} else if len(ge.path) == 1 {
			ra := ge.path[0]
			matched := false
			for _, a := range aliases {
				if a.repoAlias == ra {
					res.failedTargets[a.target.key] = ge.message
					failedFields[a.target.key] |= prGateFieldAll
					matched = true
				}
			}
			if !matched && res.globalErr == "" {
				res.globalErr = ge.message
			}
		} else if res.globalErr == "" {
			res.globalErr = ge.message
		}
	}

	if len(dataRaw) == 0 {
		if res.globalErr != "" {
			return res, fmt.Errorf("pr_gate: github graphql error: %s", res.globalErr)
		}
		if len(gqlErrors) > 0 {
			return res, fmt.Errorf("pr_gate: github graphql error: %s", gqlErrors[0].message)
		}
		return res, errors.New("pr_gate: github graphql response missing data object")
	}

	states, bodyRL, pages := parsePRGateBatchData(dataRaw, aliases)
	if bodyRL.observed {
		res.rl = bodyRL
	}
	seenKeys := make(map[string]struct{}, len(states))
	// Initialize incompleteness flags up front from each connection's pageInfo so
	// an earlier pagination failure never leaves later truncated connections looking complete.
	for i := range states {
		p := pages[i]
		seenKeys[p.target.key] = struct{}{}
		if len(p.pendingSet) > 0 {
			res.pendingChecks[p.target.key] = p.pendingSet
		}
		if len(p.failedSet) > 0 {
			res.failedChecks[p.target.key] = p.failedSet
		}
		if len(p.observedSet) > 0 {
			res.observedChecks[p.target.key] = p.observedSet
		}
		if states[i].CodexReviewHeadSHA != "" {
			res.codexMarkers[p.target.key] = p.codexMarkerMeta
		}
		if mask := failedFields[p.target.key]; mask != 0 {
			if mask&prGateFieldThreads != 0 {
				states[i].UnresolvedThreadsIncomplete = true
			}
			if mask&prGateFieldChecks != 0 {
				states[i].ChecksIncomplete = true
			}
			if mask&prGateFieldComments != 0 {
				states[i].CodexReviewStateIncomplete = true
			}
		}
		if p.commitOIDMismatch {
			states[i].ChecksIncomplete = true
			res.failedTargets[p.target.key] = "commit oid mismatch against headRefOid on initial page"
		}
		if p.threadsHasNext {
			states[i].UnresolvedThreadsIncomplete = true
			if p.threadsCursor == "" {
				res.failedTargets[p.target.key] = "reviewThreads: missing pagination cursor"
			}
		}
		if p.checksHasNext {
			states[i].ChecksIncomplete = true
			if p.checksCursor == "" {
				res.failedTargets[p.target.key] = "checkContexts: missing pagination cursor"
			}
		}
		if p.commentsHasPrev {
			states[i].CodexReviewStateIncomplete = true
			if p.commentsCursor == "" {
				res.failedTargets[p.target.key] = "comments: missing pagination cursor"
			}
		}
	}
	for i := range states {
		p := pages[i]
		mask := failedFields[p.target.key]
		if p.threadsHasNext && p.threadsCursor != "" && mask&prGateFieldThreads == 0 {
			if !w.canContinuePagination(res.rl) {
				states[i].UnresolvedThreadsIncomplete = true
				res.failedTargets[p.target.key] = "pagination stopped: graphql quota exhausted or backoff active"
				if res.firstSkippedKey == "" {
					res.firstSkippedKey = p.target.key
				}
			} else {
				extra, pageRL, incomplete, pageErr := w.fetchRemainingReviewThreads(ctx, endpoint, client, token, gov, p.target, p.threadsCursor)
				if pageRL.observed {
					res.rl = pageRL
				}
				states[i].UnresolvedThreads += extra
				if pageErr != nil {
					states[i].UnresolvedThreadsIncomplete = true
					res.failedTargets[p.target.key] = pageErr.Error()
					if errors.Is(pageErr, errPRGateUnauthorized) {
						res.unauthorized = true
						res.globalErr = pageErr.Error()
						break
					}
				} else {
					states[i].UnresolvedThreadsIncomplete = incomplete
				}
			}
		}
		if p.checksHasNext && p.checksCursor != "" && mask&prGateFieldChecks == 0 && !p.commitOIDMismatch {
			if !w.canContinuePagination(res.rl) {
				states[i].ChecksIncomplete = true
				res.failedTargets[p.target.key] = "pagination stopped: graphql quota exhausted or backoff active"
				if res.firstSkippedKey == "" {
					res.firstSkippedKey = p.target.key
				}
			} else {
				pageRL, incomplete, pageErr := w.fetchRemainingCheckContexts(ctx, endpoint, client, token, gov, p.target, states[i].HeadSHA, p.checksCursor, p.pendingSet, p.failedSet, p.observedSet)
				if pageRL.observed {
					res.rl = pageRL
				}
				if len(p.pendingSet) > 0 {
					res.pendingChecks[p.target.key] = p.pendingSet
				}
				if len(p.failedSet) > 0 {
					res.failedChecks[p.target.key] = p.failedSet
				}
				if len(p.observedSet) > 0 {
					res.observedChecks[p.target.key] = p.observedSet
				}
				states[i].PendingChecks = sortedMapValues(p.pendingSet)
				states[i].FailedChecks = sortedMapValues(p.failedSet)
				if pageErr != nil {
					states[i].ChecksIncomplete = true
					res.failedTargets[p.target.key] = pageErr.Error()
					if errors.Is(pageErr, errPRGateUnauthorized) {
						res.unauthorized = true
						res.globalErr = pageErr.Error()
						break
					}
				} else {
					states[i].ChecksIncomplete = p.checksHasUnknown || incomplete
				}
			}
		}
		if p.commentsHasPrev && p.commentsCursor != "" && mask&prGateFieldComments == 0 {
			cache := p.target.commentsCache
			w.mu.Lock()
			cacheNow := w.nowLocked()
			w.mu.Unlock()
			cacheFresh := !cache.checkedAt.IsZero() && cacheNow.Sub(cache.checkedAt) < codexMarkerCacheTTL
			if cache.valid &&
				cacheFresh &&
				p.commentsHasTotal &&
				cache.totalCount == p.commentsTotal &&
				cache.headSHA == states[i].HeadSHA &&
				cache.prUpdatedAt == states[i].UpdatedAt &&
				cache.fingerprint == p.commentsFP {
				if cache.codexHeadSHA != "" {
					states[i].CodexReviewState = cache.codexState
					states[i].CodexReviewHeadSHA = cache.codexHeadSHA
					res.codexMarkers[p.target.key] = cache.codexMarkerMeta
				}
				states[i].CodexReviewStateIncomplete = cache.codexIncomplete
				res.commentsCaches[p.target.key] = cache
			} else if !w.canContinuePagination(res.rl) {
				states[i].CodexReviewStateIncomplete = true
				res.failedTargets[p.target.key] = "pagination stopped: graphql quota exhausted or backoff active"
				if res.firstSkippedKey == "" {
					res.firstSkippedKey = p.target.key
				}
			} else {
				cState, cHead, cMeta, pageRL, incomplete, pageErr := w.fetchEarlierCodexReviewComment(
					ctx, endpoint, client, token, gov, p.target, states[i].HeadSHA, p.commentsCursor, p.comments,
				)
				if pageRL.observed {
					res.rl = pageRL
				}
				if cHead != "" {
					states[i].CodexReviewState = cState
					states[i].CodexReviewHeadSHA = cHead
					res.codexMarkers[p.target.key] = cMeta
				}
				if pageErr != nil {
					states[i].CodexReviewStateIncomplete = true
					res.failedTargets[p.target.key] = pageErr.Error()
					if errors.Is(pageErr, errPRGateUnauthorized) {
						res.unauthorized = true
						res.globalErr = pageErr.Error()
						break
					}
				} else {
					states[i].CodexReviewStateIncomplete = incomplete
					if p.commentsHasTotal {
						res.commentsCaches[p.target.key] = prGateCommentsCache{
							valid:           true,
							checkedAt:       cacheNow,
							headSHA:         states[i].HeadSHA,
							prUpdatedAt:     states[i].UpdatedAt,
							totalCount:      p.commentsTotal,
							fingerprint:     p.commentsFP,
							codexState:      states[i].CodexReviewState,
							codexHeadSHA:    states[i].CodexReviewHeadSHA,
							codexMarkerMeta: res.codexMarkers[p.target.key],
							codexIncomplete: incomplete,
						}
					}
				}
			}
		} else if p.commentsHasTotal && !states[i].CodexReviewStateIncomplete {
			w.mu.Lock()
			cacheNow := w.nowLocked()
			w.mu.Unlock()
			res.commentsCaches[p.target.key] = prGateCommentsCache{
				valid:           true,
				checkedAt:       cacheNow,
				headSHA:         states[i].HeadSHA,
				prUpdatedAt:     states[i].UpdatedAt,
				totalCount:      p.commentsTotal,
				fingerprint:     p.commentsFP,
				codexState:      states[i].CodexReviewState,
				codexHeadSHA:    states[i].CodexReviewHeadSHA,
				codexMarkerMeta: res.codexMarkers[p.target.key],
				codexIncomplete: false,
			}
		}
	}
	for _, a := range aliases {
		if _, seen := seenKeys[a.target.key]; !seen {
			if _, already := res.failedTargets[a.target.key]; !already {
				res.failedTargets[a.target.key] = "missing repository or pullRequest in GraphQL response"
			}
		}
	}
	res.states = states
	return res, nil
}

type prGateNodePageState struct {
	target            prGateTarget
	threadsHasNext    bool
	threadsCursor     string
	checksHasNext     bool
	checksCursor      string
	checksHasUnknown  bool
	commitOIDMismatch bool
	commentsHasPrev   bool
	commentsCursor    string
	commentsHasTotal  bool
	commentsTotal     int
	commentsFP        string
	comments          []prGateComment
	codexMarkerMeta   prGateCodexMarkerMeta
	pendingSet        map[string]string
	failedSet         map[string]string
	observedSet       map[string]struct{}
}

func prGateCheckIdentity(typ, nodeID, checkName string) string {
	// GitHub assigns a new node ID when a commit status is updated for the same
	// context name; key StatusContext by its namespaced context name so updates
	// replace prior failures/pendings even during incomplete pagination.
	if typ == "StatusContext" {
		return "StatusContext:" + checkName
	}
	if id := strings.TrimSpace(nodeID); id != "" {
		return id
	}
	return "CheckRun:" + checkName
}

const (
	maxPRGateRetainedChecks = 256
	maxPRGateEvictedChecks  = 1024
)

func mergeChecksByIDExcluding(prev, cur map[string]string, observed map[string]struct{}) map[string]string {
	out, _, _ := mergeChecksByIDExcludingWithEvicted(prev, cur, observed, nil, false)
	return out
}

func mergeChecksByIDExcludingWithEvicted(prev, cur map[string]string, observed map[string]struct{}, prevEvicted map[string]string, prevOverflow bool) (map[string]string, map[string]string, bool) {
	if len(prev) == 0 && len(cur) == 0 && len(prevEvicted) == 0 && !prevOverflow {
		return nil, nil, false
	}
	out := make(map[string]string, len(cur)+min(len(prev), maxPRGateRetainedChecks))
	// Always keep all freshly decoded checks from the current poll first.
	for id, name := range cur {
		if id != "" && name != "" {
			out[id] = name
		}
	}
	var carryIDs []string
	for id, name := range prev {
		if id == "" || name == "" {
			continue
		}
		if _, seen := observed[id]; seen {
			continue
		}
		if _, exists := out[id]; exists {
			continue
		}
		carryIDs = append(carryIDs, id)
	}
	sort.Strings(carryIDs)
	budget := maxPRGateRetainedChecks - len(out)
	if budget < 0 {
		budget = 0
	}
	keepCount := len(carryIDs)
	if keepCount > budget {
		keepCount = budget
	}
	for _, id := range carryIDs[:keepCount] {
		out[id] = prev[id]
	}
	var evicted map[string]string
	overflow := prevOverflow
	addEvicted := func(id, name string) {
		if id == "" || name == "" {
			return
		}
		if _, seen := observed[id]; seen {
			return
		}
		if _, exists := out[id]; exists {
			return
		}
		if evicted == nil {
			evicted = make(map[string]string)
		}
		if _, already := evicted[id]; already {
			return
		}
		if len(evicted) >= maxPRGateEvictedChecks {
			overflow = true
			return
		}
		evicted[id] = name
	}
	for _, id := range carryIDs[keepCount:] {
		addEvicted(id, prev[id])
	}
	if len(prevEvicted) > 0 {
		evIDs := make([]string, 0, len(prevEvicted))
		for id := range prevEvicted {
			evIDs = append(evIDs, id)
		}
		sort.Strings(evIDs)
		for _, id := range evIDs {
			addEvicted(id, prevEvicted[id])
		}
	}
	if len(out) == 0 {
		out = nil
	}
	return out, evicted, overflow
}

func sortedMapValues(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(m))
	for _, v := range m {
		if v != "" {
			seen[v] = struct{}{}
		}
	}
	return sortedSetKeys(seen)
}

func sortedSetKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (w *PRGateWatcher) postPRGateGraphQLPage(
	ctx context.Context,
	endpoint string,
	client *http.Client,
	token string,
	gov GitHubQuotaObserver,
	query string,
	cursor string,
	label string,
) ([]byte, prGateRateLimitInfo, error) {
	payload, err := jsoncodec.Marshal(struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}{
		Query:     query,
		Variables: map[string]string{"cursor": cursor},
	})
	if err != nil {
		return nil, prGateRateLimitInfo{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, prGateRateLimitInfo{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	if token != "" {
		if err := validatePRGateEndpointAuth(endpoint, token); err != nil {
			return nil, prGateRateLimitInfo{}, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := prGateHTTPClient(client, token).Do(req)
	if err != nil {
		return nil, prGateRateLimitInfo{}, err
	}
	rl := parsePRGateRateLimitHeaders(resp.Header)
	body, readErr := readPRGateResponseBody(resp.Body, maxPRGateRespBytes)
	_ = resp.Body.Close()
	bodyStr := strings.TrimSpace(string(body))
	if resp.StatusCode == http.StatusUnauthorized {
		w.invalidateAutoToken(token)
		if bodyStr != "" {
			return nil, rl, fmt.Errorf("%w: HTTP 401: %s", errPRGateUnauthorized, truncatePRGateError(bodyStr))
		}
		if readErr != nil {
			return nil, rl, fmt.Errorf("%w: HTTP 401: %v", errPRGateUnauthorized, readErr)
		}
		return nil, rl, fmt.Errorf("%w: HTTP 401", errPRGateUnauthorized)
	}
	if readErr != nil {
		if isPRGateRateLimitResponse(resp.StatusCode, resp.Header, bodyStr) {
			secondary := isSecondaryPRGateRateLimit(resp.StatusCode, resp.Header, bodyStr)
			msg := readErr.Error()
			if bodyStr != "" && !errors.Is(readErr, errPRGateRespTooLarge) {
				msg = truncatePRGateError(bodyStr)
			} else if secondary {
				msg = "secondary rate limit: " + readErr.Error()
			}
			return nil, rl, w.recordRateLimitWithClass(resp.StatusCode, resp.Header, msg, secondary, gov)
		}
		return nil, rl, readErr
	}
	if isPRGateRateLimitResponse(resp.StatusCode, resp.Header, bodyStr) {
		secondary := isSecondaryPRGateRateLimit(resp.StatusCode, resp.Header, bodyStr)
		return nil, rl, w.recordRateLimitWithClass(resp.StatusCode, resp.Header, truncatePRGateError(bodyStr), secondary, gov)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, rl, fmt.Errorf("pr_gate: %s page HTTP %d: %s", label, resp.StatusCode, truncatePRGateError(bodyStr))
	}
	var dataRaw []byte
	var gqlErrors []prGateGraphQLError
	if err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "data":
			if dt == jsonparser.Object {
				dataRaw = jsoncodec.RawValue(val, dt)
			}
		case "errors":
			if dt == jsonparser.Array {
				gqlErrors = parsePRGateGraphQLErrors(val)
			}
		}
		return nil
	}); err != nil {
		return nil, rl, fmt.Errorf("pr_gate: decode %s page: %w", label, err)
	}
	if pageRL := parsePRGateRateLimitFromData(dataRaw); pageRL.observed {
		rl = pageRL
	}
	for _, ge := range gqlErrors {
		low := strings.ToLower(ge.message)
		if strings.EqualFold(ge.errType, "RATE_LIMITED") || strings.Contains(low, "rate limit") || strings.Contains(low, "secondary rate") {
			hdr := headersWithRateLimit(resp.Header, rl)
			return nil, rl, w.recordRateLimit(resp.StatusCode, hdr, ge.message, gov)
		}
	}
	if len(gqlErrors) > 0 {
		return nil, rl, fmt.Errorf("pr_gate: %s page error: %s", label, gqlErrors[0].message)
	}
	if len(dataRaw) == 0 {
		return nil, rl, fmt.Errorf("pr_gate: %s page missing data object", label)
	}
	return dataRaw, rl, nil
}

func headersWithRateLimit(hdr http.Header, rl prGateRateLimitInfo) http.Header {
	needReset := !rl.resetAt.IsZero() && (hdr == nil || (strings.TrimSpace(hdr.Get("Retry-After")) == "" && strings.TrimSpace(hdr.Get("X-RateLimit-Reset")) == ""))
	needRem := rl.observed && (hdr == nil || strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")) == "")
	if !needReset && !needRem {
		return hdr
	}
	cloned := make(http.Header, len(hdr)+2)
	for k, v := range hdr {
		cp := make([]string, len(v))
		copy(cp, v)
		cloned[k] = cp
	}
	if needReset {
		cloned.Set("X-RateLimit-Reset", strconv.FormatInt(rl.resetAt.Unix(), 10))
	}
	if needRem {
		cloned.Set("X-RateLimit-Remaining", strconv.Itoa(rl.remaining))
	}
	return cloned
}

func parsePRGateRateLimitFromData(dataRaw []byte) prGateRateLimitInfo {
	var rl prGateRateLimitInfo
	if len(dataRaw) == 0 {
		return rl
	}
	_ = jsoncodec.DecodeObject(dataRaw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "rateLimit" && dt == jsonparser.Object {
			_ = jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				switch string(rk) {
				case "limit":
					if n, err := jsoncodec.Int(rv, rdt); err == nil {
						rl.limit = n
					}
				case "remaining":
					if n, err := jsoncodec.Int(rv, rdt); err == nil {
						rl.remaining = n
						rl.observed = true
					}
				case "resetAt":
					if t, err := jsoncodec.DecodeTime(rv, rdt); err == nil {
						rl.resetAt = t.UTC()
					}
				}
				return nil
			})
		}
		return nil
	})
	return rl
}

func (w *PRGateWatcher) fetchRemainingReviewThreads(
	ctx context.Context,
	endpoint string,
	client *http.Client,
	token string,
	gov GitHubQuotaObserver,
	target prGateTarget,
	startCursor string,
) (int, prGateRateLimitInfo, bool, error) {
	extra := 0
	cursor := startCursor
	seenCursors := make(map[string]struct{})
	var rl prGateRateLimitInfo
	query := fmt.Sprintf(
		"query($cursor: String!) { rateLimit { limit remaining resetAt } repository(owner: %q, name: %q) { pullRequest(number: %d) { reviewThreads(first: 100, after: $cursor) { pageInfo { hasNextPage endCursor } nodes { isResolved } } } } }",
		target.owner, target.name, target.pr,
	)

	for page := 1; page < maxPRGateThreadPages; page++ {
		if cursor == "" {
			return extra, rl, true, errors.New("pr_gate: reviewThreads pagination encountered empty cursor")
		}
		if _, dup := seenCursors[cursor]; dup {
			return extra, rl, true, errors.New("pr_gate: reviewThreads pagination encountered repeated cursor")
		}
		seenCursors[cursor] = struct{}{}
		if page > 1 && !w.canContinuePagination(rl) {
			return extra, rl, true, errors.New("pr_gate: reviewThreads pagination stopped due to quota exhaustion or backoff")
		}
		dataRaw, pageRL, err := w.postPRGateGraphQLPage(ctx, endpoint, client, token, gov, query, cursor, "reviewThreads")
		if pageRL.observed {
			rl = pageRL
		}
		if err != nil {
			return extra, rl, true, err
		}
		decodedConn := false
		var pageUnresolved int
		var hasNext bool
		var nextCursor string
		_ = jsoncodec.DecodeObject(dataRaw, func(key, val []byte, dt jsonparser.ValueType) error {
			if string(key) != "repository" || dt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				if string(rk) != "pullRequest" || rdt != jsonparser.Object {
					return nil
				}
				_ = jsoncodec.DecodeObject(rv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
					if string(pk) == "reviewThreads" && pdt == jsonparser.Object {
						pageUnresolved, hasNext, nextCursor = parsePRGateUnresolvedThreads(pv)
						decodedConn = true
					}
					return nil
				})
				return nil
			})
			return nil
		})
		if !decodedConn {
			return extra, rl, true, errors.New("pr_gate: reviewThreads page missing reviewThreads connection")
		}
		extra += pageUnresolved
		if !hasNext {
			return extra, rl, false, nil
		}
		if nextCursor == "" {
			return extra, rl, true, errors.New("pr_gate: reviewThreads pagination returned hasNextPage with empty cursor")
		}
		if _, dup := seenCursors[nextCursor]; dup {
			return extra, rl, true, errors.New("pr_gate: reviewThreads pagination returned repeated cursor")
		}
		cursor = nextCursor
	}
	return extra, rl, true, nil
}

func (w *PRGateWatcher) fetchRemainingCheckContexts(
	ctx context.Context,
	endpoint string,
	client *http.Client,
	token string,
	gov GitHubQuotaObserver,
	target prGateTarget,
	expectedHeadSHA string,
	startCursor string,
	pendingSet map[string]string,
	failedSet map[string]string,
	observedSet map[string]struct{},
) (prGateRateLimitInfo, bool, error) {
	cursor := startCursor
	var rl prGateRateLimitInfo
	var scratch []byte
	query := fmt.Sprintf(
		"query($cursor: String!) { rateLimit { limit remaining resetAt } repository(owner: %q, name: %q) { pullRequest(number: %d) { commits(last: 1) { nodes { commit { oid statusCheckRollup { contexts(first: 100, after: $cursor) { pageInfo { hasNextPage endCursor } nodes { __typename ... on CheckRun { id name status conclusion } ... on StatusContext { id context state } } } } } } } } } }",
		target.owner, target.name, target.pr,
	)

	seenCursors := make(map[string]struct{})
	hasUnknown := false
	for page := 1; page < maxPRGateThreadPages; page++ {
		if cursor == "" {
			return rl, true, errors.New("pr_gate: checkContexts pagination encountered empty cursor")
		}
		if _, dup := seenCursors[cursor]; dup {
			return rl, true, errors.New("pr_gate: checkContexts pagination encountered repeated cursor")
		}
		seenCursors[cursor] = struct{}{}
		if page > 1 && !w.canContinuePagination(rl) {
			return rl, true, errors.New("pr_gate: checkContexts pagination stopped due to quota exhaustion or backoff")
		}
		dataRaw, pageRL, err := w.postPRGateGraphQLPage(ctx, endpoint, client, token, gov, query, cursor, "checkContexts")
		if pageRL.observed {
			rl = pageRL
		}
		if err != nil {
			return rl, true, err
		}
		decodedConn := false
		var pageOID string
		var hasNext bool
		var nextCursor string
		var pageHasUnknown bool
		pagePending := make(map[string]string)
		pageFailed := make(map[string]string)
		pageObserved := make(map[string]struct{})
		_ = jsoncodec.DecodeObject(dataRaw, func(key, val []byte, dt jsonparser.ValueType) error {
			if string(key) != "repository" || dt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				if string(rk) != "pullRequest" || rdt != jsonparser.Object {
					return nil
				}
				_ = jsoncodec.DecodeObject(rv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
					if string(pk) != "commits" || pdt != jsonparser.Object {
						return nil
					}
					_ = jsoncodec.DecodeObject(pv, func(ck, cv []byte, cdt jsonparser.ValueType) error {
						if string(ck) != "nodes" || cdt != jsonparser.Array {
							return nil
						}
						_ = jsoncodec.DecodeArray(cv, func(node []byte, ndt jsonparser.ValueType) error {
							if ndt != jsonparser.Object {
								return nil
							}
							_ = jsoncodec.DecodeObject(node, func(nk, nv []byte, nvdt jsonparser.ValueType) error {
								if string(nk) != "commit" || nvdt != jsonparser.Object {
									return nil
								}
								_ = jsoncodec.DecodeObject(nv, func(mk, mv []byte, mvdt jsonparser.ValueType) error {
									switch string(mk) {
									case "oid":
										if s, err := jsoncodec.String(mv, mvdt, &scratch); err == nil {
											pageOID = strings.ToLower(strings.TrimSpace(s))
										}
									case "statusCheckRollup":
										if mvdt != jsonparser.Object {
											return nil
										}
										_ = jsoncodec.DecodeObject(mv, func(sk, sv []byte, svdt jsonparser.ValueType) error {
											if string(sk) == "contexts" && svdt == jsonparser.Object {
												hasNext, nextCursor, pageHasUnknown = parsePRGateCheckContextsConn(sv, pagePending, pageFailed, pageObserved)
												decodedConn = true
											}
											return nil
										})
									}
									return nil
								})
								return nil
							})
							return nil
						})
						return nil
					})
					return nil
				})
				return nil
			})
			return nil
		})
		if !decodedConn {
			return rl, true, errors.New("pr_gate: checkContexts page missing statusCheckRollup.contexts connection")
		}
		if expectedHeadSHA != "" && pageOID != "" && !strings.EqualFold(pageOID, expectedHeadSHA) {
			return rl, true, fmt.Errorf("pr_gate: checkContexts head changed during pagination (%s -> %s)", expectedHeadSHA, pageOID)
		}
		for k := range pageObserved {
			delete(pendingSet, k)
			delete(failedSet, k)
			observedSet[k] = struct{}{}
		}
		for k, v := range pagePending {
			pendingSet[k] = v
		}
		for k, v := range pageFailed {
			failedSet[k] = v
		}
		if pageHasUnknown {
			hasUnknown = true
		}
		if !hasNext {
			return rl, hasUnknown, nil
		}
		if nextCursor == "" {
			return rl, true, errors.New("pr_gate: checkContexts pagination returned hasNextPage with empty cursor")
		}
		if _, dup := seenCursors[nextCursor]; dup {
			return rl, true, errors.New("pr_gate: checkContexts pagination returned repeated cursor")
		}
		cursor = nextCursor
	}
	return rl, true, nil
}

func (w *PRGateWatcher) fetchEarlierCodexReviewComment(
	ctx context.Context,
	endpoint string,
	client *http.Client,
	token string,
	gov GitHubQuotaObserver,
	target prGateTarget,
	headSHA string,
	startCursor string,
	initialComments []prGateComment,
) (string, string, prGateCodexMarkerMeta, prGateRateLimitInfo, bool, error) {
	allComments := make([]prGateComment, 0, len(initialComments))
	// Give page 0 comments higher tie-break order than older pages walked backward.
	baseOrder := maxPRGateThreadPages * 100
	for _, c := range initialComments {
		c.order += baseOrder
		allComments = append(allComments, c)
	}
	cursor := startCursor
	var rl prGateRateLimitInfo
	query := fmt.Sprintf(
		"query($cursor: String!) { rateLimit { limit remaining resetAt } repository(owner: %q, name: %q) { pullRequest(number: %d) { comments(last: 30, before: $cursor) { pageInfo { hasPreviousPage startCursor } nodes { id author { login } body createdAt updatedAt } } } } }",
		target.owner, target.name, target.pr,
	)

	seenCursors := make(map[string]struct{})
	for page := 1; page < maxPRGateThreadPages; page++ {
		if cursor == "" {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, true, errors.New("pr_gate: comments pagination encountered empty cursor")
		}
		if _, dup := seenCursors[cursor]; dup {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, true, errors.New("pr_gate: comments pagination encountered repeated cursor")
		}
		seenCursors[cursor] = struct{}{}
		if page > 1 && !w.canContinuePagination(rl) {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, true, errors.New("pr_gate: comments pagination stopped due to quota exhaustion or backoff")
		}
		dataRaw, pageRL, err := w.postPRGateGraphQLPage(ctx, endpoint, client, token, gov, query, cursor, "comments")
		if pageRL.observed {
			rl = pageRL
		}
		if err != nil {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, true, err
		}
		decodedConn := false
		var pageComments []prGateComment
		var hasPrev bool
		var prevCursor string
		_ = jsoncodec.DecodeObject(dataRaw, func(key, val []byte, dt jsonparser.ValueType) error {
			if string(key) != "repository" || dt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				if string(rk) != "pullRequest" || rdt != jsonparser.Object {
					return nil
				}
				_ = jsoncodec.DecodeObject(rv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
					if string(pk) == "comments" && pdt == jsonparser.Object {
						pageComments, hasPrev, prevCursor = parsePRGateComments(pv)
						decodedConn = true
					}
					return nil
				})
				return nil
			})
			return nil
		})
		if !decodedConn {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, true, errors.New("pr_gate: comments page missing comments connection")
		}
		pageBase := (maxPRGateThreadPages - page) * 100
		for _, c := range pageComments {
			c.order += pageBase
			allComments = append(allComments, c)
		}
		if !hasPrev {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, false, nil
		}
		if prevCursor == "" {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, true, errors.New("pr_gate: comments pagination returned hasPreviousPage with empty cursor")
		}
		if _, dup := seenCursors[prevCursor]; dup {
			bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
			return bestState, bestHead, bestMeta, rl, true, errors.New("pr_gate: comments pagination returned repeated cursor")
		}
		cursor = prevCursor
	}
	bestState, bestHead, bestMeta := parseCodexReviewStateFromCommentsMeta(allComments, headSHA)
	return bestState, bestHead, bestMeta, rl, true, nil
}

func parsePRGateBatchData(data []byte, aliases []prGateAliasMap) ([]PRGateState, prGateRateLimitInfo, []prGateNodePageState) {
	var rl prGateRateLimitInfo
	repoObjects := make(map[string][]byte)
	var scratch []byte

	_ = jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		k := string(key)
		if k == "rateLimit" && dt == jsonparser.Object {
			_ = jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				switch string(rk) {
				case "limit":
					if n, err := jsoncodec.Int(rv, rdt); err == nil {
						rl.limit = n
					}
				case "remaining":
					if n, err := jsoncodec.Int(rv, rdt); err == nil {
						rl.remaining = n
						rl.observed = true
					}
				case "resetAt":
					if t, err := jsoncodec.DecodeTime(rv, rdt); err == nil {
						rl.resetAt = t.UTC()
					}
				}
				return nil
			})
			return nil
		}
		if dt == jsonparser.Object {
			repoObjects[k] = val
		}
		return nil
	})
	_ = scratch

	// Decode each repository object once into prAlias -> raw JSON so parsing N
	// PRs in the same repo is O(N) instead of O(N^2), while preserving the
	// caller's rotated aliases order.
	prObjects := make(map[string]map[string][]byte, len(repoObjects))
	for ra, repoVal := range repoObjects {
		prs := make(map[string][]byte)
		_ = jsoncodec.DecodeObject(repoVal, func(key, val []byte, dt jsonparser.ValueType) error {
			if dt == jsonparser.Object {
				prs[string(key)] = val
			}
			return nil
		})
		prObjects[ra] = prs
	}

	out := make([]PRGateState, 0, len(aliases))
	pages := make([]prGateNodePageState, 0, len(aliases))
	for _, a := range aliases {
		prVal := prObjects[a.repoAlias][a.prAlias]
		if len(prVal) == 0 {
			continue
		}
		st, p := parsePRGateNode(a.target, prVal)
		out = append(out, st)
		pages = append(pages, p)
	}
	return out, rl, pages
}

type prGateComment struct {
	id        string
	author    string
	body      string
	createdAt string
	updatedAt string
	order     int
}

func parsePRGateNode(target prGateTarget, prVal []byte) (PRGateState, prGateNodePageState) {
	st := PRGateState{
		Repo:             target.repo,
		PR:               target.pr,
		CodexReviewState: "none",
	}
	var scratch []byte
	var comments []prGateComment
	var commitsVal []byte
	pages := prGateNodePageState{
		target:      target,
		pendingSet:  make(map[string]string),
		failedSet:   make(map[string]string),
		observedSet: make(map[string]struct{}),
	}

	_ = jsoncodec.DecodeObject(prVal, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "state":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.State = strings.ToUpper(strings.TrimSpace(s))
			}
		case "url":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.URL = strings.TrimSpace(s)
			}
		case "headRefOid":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.HeadSHA = strings.ToLower(strings.TrimSpace(s))
			}
		case "mergeable":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.Mergeable = strings.ToUpper(strings.TrimSpace(s))
			}
		case "mergeStateStatus":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.MergeStateStatus = strings.ToUpper(strings.TrimSpace(s))
			}
		case "updatedAt":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.UpdatedAt = strings.TrimSpace(s)
			}
		case "commits":
			if dt == jsonparser.Object {
				commitsVal = jsoncodec.RawValue(val, dt)
			}
		case "reviewThreads":
			if dt == jsonparser.Object {
				st.UnresolvedThreads, pages.threadsHasNext, pages.threadsCursor = parsePRGateUnresolvedThreads(val)
			}
		case "comments":
			if dt == jsonparser.Object {
				comments, pages.commentsHasPrev, pages.commentsCursor, pages.commentsHasTotal, pages.commentsTotal = parsePRGateCommentsWithTotal(val)
				pages.comments = comments
				if pages.commentsHasTotal {
					pages.commentsFP = prGateCommentsFingerprint(pages.commentsCursor, comments)
				}
			}
		}
		return nil
	})

	// Decode commits AFTER headRefOid regardless of JSON key ordering so commit.oid
	// is always compared against headRefOid.
	if len(commitsVal) > 0 {
		pages.checksHasNext, pages.checksCursor, pages.commitOIDMismatch, pages.checksHasUnknown = parsePRGateCommits(commitsVal, &st, pages.pendingSet, pages.failedSet, pages.observedSet)
	}

	st.PendingChecks = sortedMapValues(pages.pendingSet)
	st.FailedChecks = sortedMapValues(pages.failedSet)
	if st.RollupState == "" {
		st.RollupState = "NONE"
	}

	codexState, codexHead, codexMeta := parseCodexReviewStateFromCommentsMeta(comments, st.HeadSHA)
	st.CodexReviewState = codexState
	st.CodexReviewHeadSHA = codexHead
	pages.codexMarkerMeta = codexMeta
	return st, pages
}

func parsePRGateCommits(commitsVal []byte, st *PRGateState, pendingSet, failedSet map[string]string, observedSet map[string]struct{}) (bool, string, bool, bool) {
	var scratch []byte
	hasNext := false
	endCursor := ""
	oidMismatch := false
	hasUnknown := false
	_ = jsoncodec.DecodeObject(commitsVal, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "nodes" || dt != jsonparser.Array {
			return nil
		}
		_ = jsoncodec.DecodeArray(val, func(node []byte, ndt jsonparser.ValueType) error {
			if ndt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(node, func(nk, nv []byte, nvdt jsonparser.ValueType) error {
				if string(nk) != "commit" || nvdt != jsonparser.Object {
					return nil
				}
				var commitOID string
				var rollupVal []byte
				_ = jsoncodec.DecodeObject(nv, func(ck, cv []byte, cvdt jsonparser.ValueType) error {
					switch string(ck) {
					case "oid":
						if s, err := jsoncodec.String(cv, cvdt, &scratch); err == nil {
							commitOID = strings.ToLower(strings.TrimSpace(s))
						}
					case "statusCheckRollup":
						if cvdt == jsonparser.Object {
							rollupVal = cv
						}
					}
					return nil
				})
				if st.HeadSHA == "" && commitOID != "" {
					st.HeadSHA = commitOID
				}
				if st.HeadSHA != "" && commitOID != "" && !strings.EqualFold(st.HeadSHA, commitOID) {
					// Initial-page commit oid disagrees with headRefOid; discard
					// the mismatched rollup instead of attributing checks to the wrong commit.
					st.ChecksIncomplete = true
					oidMismatch = true
					hasNext = false
					endCursor = ""
					return nil
				}
				if len(rollupVal) > 0 {
					var rollupUnknown bool
					hasNext, endCursor, rollupUnknown = parsePRGateRollup(rollupVal, st, pendingSet, failedSet, observedSet)
					if rollupUnknown {
						hasUnknown = true
					}
				}
				return nil
			})
			return nil
		})
		return nil
	})
	return hasNext, endCursor, oidMismatch, hasUnknown
}

func parsePRGateRollup(rollupVal []byte, st *PRGateState, pendingSet, failedSet map[string]string, observedSet map[string]struct{}) (bool, string, bool) {
	var scratch []byte
	hasNext := false
	endCursor := ""
	hasUnknown := false
	_ = jsoncodec.DecodeObject(rollupVal, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "state":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.RollupState = strings.ToUpper(strings.TrimSpace(s))
			}
		case "contexts":
			if dt == jsonparser.Object {
				hasNext, endCursor, hasUnknown = parsePRGateCheckContextsConn(val, pendingSet, failedSet, observedSet)
				if hasUnknown {
					st.ChecksIncomplete = true
				}
			}
		}
		return nil
	})
	return hasNext, endCursor, hasUnknown
}

func codexReviewStateSeverity(state string) int {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "findings", "changes_requested":
		return 5
	case "failed":
		return 4
	case "running":
		return 3
	case "cumulative_resolved":
		return 2
	case "clean":
		return 1
	default:
		return 0
	}
}

func parsePRGateCheckContextsConn(val []byte, pendingSet, failedSet map[string]string, observedSet map[string]struct{}) (bool, string, bool) {
	var scratch []byte
	hasNext := false
	endCursor := ""
	hasUnknown := false
	_ = jsoncodec.DecodeObject(val, func(ck, cv []byte, cvdt jsonparser.ValueType) error {
		switch string(ck) {
		case "pageInfo":
			if cvdt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(cv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
				switch string(pk) {
				case "hasNextPage":
					if b, err := jsoncodec.Bool(pv, pdt); err == nil {
						hasNext = b
					}
				case "endCursor":
					if s, err := jsoncodec.String(pv, pdt, &scratch); err == nil {
						endCursor = strings.TrimSpace(s)
					}
				}
				return nil
			})
		case "nodes":
			if cvdt != jsonparser.Array {
				return nil
			}
			_ = jsoncodec.DecodeArray(cv, func(node []byte, ndt jsonparser.ValueType) error {
				if ndt != jsonparser.Object {
					return nil
				}
				var typ, nodeID, name, ctxName, status, conclusion, state string
				_ = jsoncodec.DecodeObject(node, func(fk, fv []byte, fdt jsonparser.ValueType) error {
					switch string(fk) {
					case "__typename":
						typ, _ = jsoncodec.String(fv, fdt, &scratch)
					case "id":
						nodeID, _ = jsoncodec.String(fv, fdt, &scratch)
					case "name":
						name, _ = jsoncodec.String(fv, fdt, &scratch)
					case "context":
						ctxName, _ = jsoncodec.String(fv, fdt, &scratch)
					case "status":
						status, _ = jsoncodec.String(fv, fdt, &scratch)
					case "conclusion":
						conclusion, _ = jsoncodec.String(fv, fdt, &scratch)
					case "state":
						state, _ = jsoncodec.String(fv, fdt, &scratch)
					}
					return nil
				})
				switch typ {
				case "StatusContext":
					checkName := strings.TrimSpace(ctxName)
					if checkName == "" {
						return nil
					}
					checkID := prGateCheckIdentity(typ, nodeID, checkName)
					switch strings.ToUpper(strings.TrimSpace(state)) {
					case "PENDING", "EXPECTED":
						if observedSet != nil {
							observedSet[checkID] = struct{}{}
						}
						pendingSet[checkID] = checkName
					case "FAILURE", "ERROR":
						if observedSet != nil {
							observedSet[checkID] = struct{}{}
						}
						failedSet[checkID] = checkName
					case "SUCCESS":
						if observedSet != nil {
							observedSet[checkID] = struct{}{}
						}
					default:
						hasUnknown = true
					}
				default: // CheckRun
					checkName := strings.TrimSpace(name)
					if checkName == "" {
						return nil
					}
					checkID := prGateCheckIdentity(typ, nodeID, checkName)
					stUpper := strings.ToUpper(strings.TrimSpace(status))
					cUpper := strings.ToUpper(strings.TrimSpace(conclusion))
					if stUpper != "" && stUpper != "COMPLETED" {
						if observedSet != nil {
							observedSet[checkID] = struct{}{}
						}
						pendingSet[checkID] = checkName
						return nil
					}
					switch cUpper {
					case "FAILURE", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE", "ERROR":
						if observedSet != nil {
							observedSet[checkID] = struct{}{}
						}
						failedSet[checkID] = checkName
					case "SUCCESS", "NEUTRAL", "SKIPPED", "STALE":
						if observedSet != nil {
							observedSet[checkID] = struct{}{}
						}
					default:
						hasUnknown = true
					}
				}
				return nil
			})
		}
		return nil
	})
	return hasNext, endCursor, hasUnknown
}

func parsePRGateUnresolvedThreads(val []byte) (int, bool, string) {
	unresolved := 0
	hasNextPage := false
	endCursor := ""
	var scratch []byte
	_ = jsoncodec.DecodeObject(val, func(key, v []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "pageInfo":
			if dt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(v, func(pk, pv []byte, pdt jsonparser.ValueType) error {
				switch string(pk) {
				case "hasNextPage":
					if b, err := jsoncodec.Bool(pv, pdt); err == nil {
						hasNextPage = b
					}
				case "endCursor":
					if s, err := jsoncodec.String(pv, pdt, &scratch); err == nil {
						endCursor = strings.TrimSpace(s)
					}
				}
				return nil
			})
		case "nodes":
			if dt != jsonparser.Array {
				return nil
			}
			_ = jsoncodec.DecodeArray(v, func(node []byte, ndt jsonparser.ValueType) error {
				if ndt != jsonparser.Object {
					return nil
				}
				isResolved := false
				_ = jsoncodec.DecodeObject(node, func(fk, fv []byte, fdt jsonparser.ValueType) error {
					if string(fk) == "isResolved" {
						if b, err := jsoncodec.Bool(fv, fdt); err == nil {
							isResolved = b
						}
					}
					return nil
				})
				if !isResolved {
					unresolved++
				}
				return nil
			})
		}
		return nil
	})
	return unresolved, hasNextPage, endCursor
}

func prGateCommentsFingerprint(startCursor string, comments []prGateComment) string {
	h := sha256.New()
	writeField := func(s string) {
		_, _ = h.Write([]byte(strconv.Itoa(len(s))))
		_, _ = h.Write([]byte(":"))
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte(";"))
	}
	writeField(startCursor)
	for _, c := range comments {
		writeField(c.id)
		writeField(c.author)
		writeField(c.createdAt)
		writeField(c.updatedAt)
		writeField(c.body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func parsePRGateComments(val []byte) ([]prGateComment, bool, string) {
	out, hasPrev, startCursor, _, _ := parsePRGateCommentsWithTotal(val)
	return out, hasPrev, startCursor
}

func parsePRGateCommentsWithTotal(val []byte) ([]prGateComment, bool, string, bool, int) {
	var scratch []byte
	var out []prGateComment
	hasPrev := false
	startCursor := ""
	hasTotal := false
	totalCount := 0
	idx := 0
	_ = jsoncodec.DecodeObject(val, func(key, v []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "totalCount":
			if n, err := jsoncodec.Int(v, dt); err == nil && n >= 0 {
				hasTotal = true
				totalCount = n
			}
		case "pageInfo":
			if dt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(v, func(pk, pv []byte, pdt jsonparser.ValueType) error {
				switch string(pk) {
				case "hasPreviousPage":
					if b, err := jsoncodec.Bool(pv, pdt); err == nil {
						hasPrev = b
					}
				case "startCursor":
					if s, err := jsoncodec.String(pv, pdt, &scratch); err == nil {
						startCursor = strings.TrimSpace(s)
					}
				}
				return nil
			})
		case "nodes":
			if dt != jsonparser.Array {
				return nil
			}
			_ = jsoncodec.DecodeArray(v, func(node []byte, ndt jsonparser.ValueType) error {
				if ndt != jsonparser.Object {
					return nil
				}
				var c prGateComment
				c.order = idx
				idx++
				_ = jsoncodec.DecodeObject(node, func(fk, fv []byte, fdt jsonparser.ValueType) error {
					switch string(fk) {
					case "id":
						c.id, _ = jsoncodec.String(fv, fdt, &scratch)
					case "author":
						if fdt == jsonparser.Object {
							_ = jsoncodec.DecodeObject(fv, func(ak, av []byte, adt jsonparser.ValueType) error {
								if string(ak) == "login" {
									c.author, _ = jsoncodec.String(av, adt, &scratch)
								}
								return nil
							})
						}
					case "body":
						c.body, _ = jsoncodec.String(fv, fdt, &scratch)
					case "createdAt":
						c.createdAt, _ = jsoncodec.String(fv, fdt, &scratch)
					case "updatedAt":
						c.updatedAt, _ = jsoncodec.String(fv, fdt, &scratch)
					}
					return nil
				})
				out = append(out, c)
				return nil
			})
		}
		return nil
	})
	return out, hasPrev, startCursor, hasTotal, totalCount
}

func isCodexReviewAuthor(login string) bool {
	norm := strings.ToLower(strings.TrimSpace(login))
	norm = strings.TrimSuffix(norm, "[bot]")
	return norm == "chatgpt-codex-connector" || norm == "codex"
}

func parseStructuredCodexReviewState(body string) (commitSHA, state string, ok bool) {
	matches := prGateReviewStateRE.FindAllStringSubmatch(body, -1)
	if len(matches) != 1 {
		return "", "", false
	}
	payload := []byte(strings.TrimSpace(matches[0][1]))
	if len(payload) == 0 || payload[0] != '{' {
		return "", "", false
	}
	var codeRaw []byte
	if err := jsoncodec.DecodeObjectStrict(payload, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "code_review" && dt == jsonparser.Object {
			codeRaw = jsoncodec.RawValue(val, dt)
		}
		return nil
	}); err != nil || len(codeRaw) == 0 {
		return "", "", false
	}

	var status string
	var hasAny, hasUnresolved *bool
	var scratch []byte
	valid := true
	if err := jsoncodec.DecodeObjectStrict(codeRaw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "commit_sha":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				commitSHA = strings.ToLower(strings.TrimSpace(s))
			} else {
				valid = false
			}
		case "status":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				status = strings.ToLower(strings.TrimSpace(s))
			} else {
				valid = false
			}
		case "has_any_findings":
			if dt == jsonparser.Boolean {
				b, err := jsoncodec.Bool(val, dt)
				if err != nil {
					valid = false
					return nil
				}
				hasAny = &b
			} else if dt != jsonparser.Null {
				valid = false
			}
		case "has_unresolved_findings":
			if dt == jsonparser.Boolean {
				b, err := jsoncodec.Bool(val, dt)
				if err != nil {
					valid = false
					return nil
				}
				hasUnresolved = &b
			} else if dt != jsonparser.Null {
				valid = false
			}
		}
		return nil
	}); err != nil {
		return "", "", false
	}
	if !valid || !prGateHexSHARE.MatchString(commitSHA) {
		return "", "", false
	}
	if hasUnresolved != nil && *hasUnresolved && (hasAny == nil || !*hasAny) {
		return "", "", false
	}
	switch status {
	case "running":
		return commitSHA, "running", true
	case "failed":
		return commitSHA, "failed", true
	case "completed":
		if hasAny == nil || hasUnresolved == nil {
			return "", "", false
		}
		if *hasUnresolved {
			return commitSHA, "findings", true
		}
		if *hasAny {
			return commitSHA, "cumulative_resolved", true
		}
		return commitSHA, "clean", true
	default:
		return "", "", false
	}
}

func parseCodexReviewStateFromComments(comments []prGateComment, headSHA string) (state, reviewHead string) {
	st, hd, _ := parseCodexReviewStateFromCommentsMeta(comments, headSHA)
	return st, hd
}

func parseCodexReviewStateFromCommentsMeta(comments []prGateComment, headSHA string) (state, reviewHead string, meta prGateCodexMarkerMeta) {
	wantHead := strings.ToLower(strings.TrimSpace(headSHA))
	bestState := "none"
	bestHead := ""
	bestTS := ""
	bestID := ""
	bestOrder := -1
	for _, c := range comments {
		if !strings.Contains(c.body, "codex-review-state:v1") {
			continue
		}
		if !isCodexReviewAuthor(c.author) {
			continue
		}
		sha, st, ok := parseStructuredCodexReviewState(c.body)
		if !ok {
			continue
		}
		if wantHead != "" && sha != wantHead {
			continue
		}
		ts := strings.TrimSpace(c.updatedAt)
		if ts == "" {
			ts = strings.TrimSpace(c.createdAt)
		}
		if bestOrder < 0 || ts > bestTS || (ts == bestTS && (c.order > bestOrder || (c.order == bestOrder && c.id > bestID))) {
			bestState = st
			bestHead = sha
			bestTS = ts
			bestID = c.id
			bestOrder = c.order
		}
	}
	return bestState, bestHead, prGateCodexMarkerMeta{updatedAt: bestTS, id: bestID}
}

func truncatePRGateError(msg string) string {
	s := strings.Join(strings.Fields(msg), " ")
	if len(s) <= maxPRGateErrorBytes {
		return s
	}
	const suffix = "...(truncated)"
	cut := maxPRGateErrorBytes - len(suffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

func prGateThreadID(repo string, prNumber int) string {
	repoLow := strings.ToLower(strings.TrimSpace(repo))
	full := fmt.Sprintf("pr-gate:%s#%d", repoLow, prNumber)
	if utf8.RuneCountInString(full) <= 120 {
		return full
	}
	sum := sha256.Sum256([]byte(repoLow))
	suffix := fmt.Sprintf("-%s#%d", hex.EncodeToString(sum[:])[:12], prNumber)
	const prefix = "pr-gate:"
	maxRepoRunes := 120 - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(suffix)
	if maxRepoRunes < 0 {
		maxRepoRunes = 0
	}
	shortRepo := repoLow
	if utf8.RuneCountInString(shortRepo) > maxRepoRunes {
		shortRepo = trimRunes(shortRepo, maxRepoRunes)
	}
	return prefix + shortRepo + suffix
}

func diffCheckMapsByID(prev, next map[string]string, addedPrefix, removedPrefix string, obsOnly bool, observed map[string]struct{}) []string {
	return diffCheckMapsByIDWithEvicted(prev, nil, next, addedPrefix, removedPrefix, obsOnly, false, observed)
}

func diffCheckMapsByIDWithEvicted(prev, evicted, next map[string]string, addedPrefix, removedPrefix string, obsOnly, suppressAdded bool, observed map[string]struct{}) []string {
	var reasons []string
	var added, removed []string
	if !suppressAdded {
		for id, name := range next {
			if id == "" || name == "" {
				continue
			}
			if _, ok := prev[id]; ok {
				continue
			}
			if _, wasEvicted := evicted[id]; wasEvicted {
				continue
			}
			added = append(added, name)
		}
	}
	for id, name := range prev {
		if id == "" || name == "" {
			continue
		}
		if _, ok := next[id]; !ok {
			if obsOnly {
				if _, seen := observed[id]; !seen {
					continue
				}
			}
			removed = append(removed, name)
		}
	}
	for id, name := range evicted {
		if id == "" || name == "" {
			continue
		}
		if _, inPrev := prev[id]; inPrev {
			continue
		}
		if _, ok := next[id]; !ok {
			if obsOnly {
				if _, seen := observed[id]; !seen {
					continue
				}
			}
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	if len(added) > 0 {
		reasons = append(reasons, addedPrefix+added[0])
	}
	if len(removed) > 0 {
		reasons = append(reasons, removedPrefix+removed[0])
	}
	return reasons
}

func mergeUniqueReasons(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(base))
	for _, r := range base {
		seen[r] = struct{}{}
	}
	for _, r := range extra {
		if _, ok := seen[r]; !ok {
			seen[r] = struct{}{}
			base = append(base, r)
		}
	}
	return base
}

func firstCheckSetDiff(prev, next []string, addedPrefix, removedPrefix string) []string {
	if len(prev) == 0 && len(next) == 0 {
		return nil
	}
	prevSet := make(map[string]struct{}, len(prev))
	for _, s := range prev {
		prevSet[s] = struct{}{}
	}
	nextSet := make(map[string]struct{}, len(next))
	for _, s := range next {
		nextSet[s] = struct{}{}
	}
	var out []string
	for _, s := range next {
		if _, ok := prevSet[s]; !ok {
			out = append(out, addedPrefix+s)
			break
		}
	}
	for _, s := range prev {
		if _, ok := nextSet[s]; !ok {
			out = append(out, removedPrefix+s)
			break
		}
	}
	return out
}

func diffPRGateStates(prev, next PRGateState) []string {
	var reasons []string
	if prev.State != next.State {
		reasons = append(reasons, "state_changed:"+next.State)
	}
	if prev.HeadSHA != next.HeadSHA {
		reasons = append(reasons, "head_sha_changed")
	}
	if prev.RollupState != next.RollupState {
		reasons = append(reasons, "rollup_changed:"+next.RollupState)
	}
	reasons = append(reasons, firstCheckSetDiff(prev.FailedChecks, next.FailedChecks, "failed_check_added:", "failed_check_removed:")...)
	reasons = append(reasons, firstCheckSetDiff(prev.PendingChecks, next.PendingChecks, "pending_check_added:", "pending_check_removed:")...)
	if prev.ChecksIncomplete != next.ChecksIncomplete {
		reasons = append(reasons, fmt.Sprintf("checks_incomplete_changed:%v", next.ChecksIncomplete))
	}
	if prev.UnresolvedThreads != next.UnresolvedThreads || prev.UnresolvedThreadsIncomplete != next.UnresolvedThreadsIncomplete {
		reasons = append(reasons, fmt.Sprintf("unresolved_threads_changed:%d->%d", prev.UnresolvedThreads, next.UnresolvedThreads))
	}
	if prev.CodexReviewState != next.CodexReviewState || prev.CodexReviewHeadSHA != next.CodexReviewHeadSHA {
		reasons = append(reasons, "codex_review_state_changed:"+next.CodexReviewState)
	}
	if prev.CodexReviewStateIncomplete != next.CodexReviewStateIncomplete {
		reasons = append(reasons, fmt.Sprintf("codex_review_state_incomplete_changed:%v", next.CodexReviewStateIncomplete))
	}
	if prev.Mergeable != next.Mergeable || prev.MergeStateStatus != next.MergeStateStatus {
		reasons = append(reasons, "merge_state_changed:"+next.MergeStateStatus)
	}
	return reasons
}

func (w *PRGateWatcher) deliverNotificationItem(
	ctx context.Context,
	sendFn func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error,
	item *prGatePendingItem,
) error {
	_, err := w.deliverNotificationItemEx(ctx, sendFn, item, false)
	return err
}

func (w *PRGateWatcher) deliverNotificationItemEx(
	ctx context.Context,
	sendFn func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error,
	item *prGatePendingItem,
	deferFlush bool,
) (*Service, error) {
	prio := "normal"
	if item.terminal || item.state.RollupState == "FAILURE" || item.state.RollupState == "ERROR" {
		prio = "high"
	} else {
		for _, r := range item.reasons {
			if strings.HasPrefix(r, "failed_check_added:") || strings.HasPrefix(r, "state_changed:") {
				prio = "high"
				break
			}
		}
	}
	taskRef := fmt.Sprintf("pr:%s#%d", item.repo, item.pr)
	threadID := prGateThreadID(item.repo, item.pr)
	subject := fmt.Sprintf("pr_gate_update: %s#%d (%s)", item.repo, item.pr, strings.Join(item.reasons, ", "))
	type prGateNotifyPayload struct {
		Event                string      `json:"event"`
		Repo                 string      `json:"repo"`
		PR                   int         `json:"pr"`
		AgentID              string      `json:"agent_id"`
		SessionID            string      `json:"session_id,omitempty"`
		Reasons              []string    `json:"reasons"`
		ReasonsOmitted       int         `json:"reasons_omitted,omitempty"`
		Expired              bool        `json:"watch_expired,omitempty"`
		PendingChecksOmitted int         `json:"pending_checks_omitted,omitempty"`
		FailedChecksOmitted  int         `json:"failed_checks_omitted,omitempty"`
		State                PRGateState `json:"state"`
	}
	stCopy := item.state
	if len(stCopy.PendingChecks) > 0 {
		stCopy.PendingChecks = append([]string(nil), stCopy.PendingChecks...)
	}
	if len(stCopy.FailedChecks) > 0 {
		stCopy.FailedChecks = append([]string(nil), stCopy.FailedChecks...)
	}
	var reasonsCopy []string
	if len(item.reasons) > 0 {
		reasonsCopy = append([]string(nil), item.reasons...)
	}
	payload := prGateNotifyPayload{
		Event:     "pr_gate_update",
		Repo:      item.repo,
		PR:        item.pr,
		AgentID:   item.sub.AgentID,
		SessionID: item.sub.SessionID,
		Reasons:   reasonsCopy,
		Expired:   item.terminal,
		State:     stCopy,
	}
	const maxNotifyBodyRunes = 16000
	const maxReasonRunes = 200
	raw, err := jsoncodec.Marshal(payload)
	if err != nil {
		return nil, err
	}
	for utf8.RuneCount(raw) > maxNotifyBodyRunes && (len(payload.State.FailedChecks) > 0 || len(payload.State.PendingChecks) > 0) {
		if len(payload.State.PendingChecks) >= len(payload.State.FailedChecks) && len(payload.State.PendingChecks) > 0 {
			drop := len(payload.State.PendingChecks) / 2
			if drop < 1 {
				drop = 1
			}
			keep := len(payload.State.PendingChecks) - drop
			payload.State.PendingChecks = payload.State.PendingChecks[:keep]
			payload.PendingChecksOmitted += drop
		} else if len(payload.State.FailedChecks) > 0 {
			drop := len(payload.State.FailedChecks) / 2
			if drop < 1 {
				drop = 1
			}
			keep := len(payload.State.FailedChecks) - drop
			payload.State.FailedChecks = payload.State.FailedChecks[:keep]
			payload.FailedChecksOmitted += drop
		}
		raw, err = jsoncodec.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	if utf8.RuneCount(raw) > maxNotifyBodyRunes && len(payload.Reasons) > 0 {
		trimmedAny := false
		for i, r := range payload.Reasons {
			if utf8.RuneCountInString(r) > maxReasonRunes {
				payload.Reasons[i] = trimRunes(r, maxReasonRunes)
				trimmedAny = true
			}
		}
		if trimmedAny {
			raw, err = jsoncodec.Marshal(payload)
			if err != nil {
				return nil, err
			}
		}
	}
	keptReasons := payload.Reasons
	for utf8.RuneCount(raw) > maxNotifyBodyRunes && len(keptReasons) > 0 {
		drop := len(keptReasons) / 2
		if drop < 1 {
			drop = 1
		}
		keep := len(keptReasons) - drop
		keptReasons = keptReasons[:keep]
		payload.ReasonsOmitted += drop
		summary := fmt.Sprintf("+%d more reasons", payload.ReasonsOmitted)
		if len(keptReasons) > 0 {
			payload.Reasons = append(append([]string(nil), keptReasons...), summary)
		} else {
			payload.Reasons = []string{summary}
		}
		raw, err = jsoncodec.Marshal(payload)
		if err != nil {
			return nil, err
		}
	}
	if sendFn != nil {
		return nil, sendFn(ctx, item.sub, item.repo, taskRef, threadID, prio, subject, string(raw))
	}
	svc, err := w.activeService()
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, errors.New("coord service unavailable")
	}
	if item.deliveredSvc != nil && item.deliveredSvc != svc {
		// If this retry carries unpersisted live-delivery markers for a specific
		// msgID, check whether that record already exists on svc (same-DB
		// replacement) and repair its markers BEFORE applying supersession rules
		// to new inserts or publications.
		if item.msgID != "" && item.pendingMarkerRec != nil {
			exists, repairErr := svc.repairExistingPRGateMarkers(item.msgID, *item.pendingMarkerRec)
			if repairErr != nil {
				if exists {
					item.inserted = true
					item.published = true
					item.markersPersisted = false
					item.deliveredSvc = svc
					item.migratedFromSwap = false
				}
				return svc, repairErr
			}
			if exists {
				item.inserted = true
				item.published = true
				item.markersPersisted = true
				item.pendingMarkerRec = nil
				item.deliveredSvc = svc
				item.migratedFromSwap = false
				if !deferFlush {
					if fErr := svc.flushUnlocked(); fErr != nil {
						return svc, fErr
					}
					item.flushed = true
				}
				return svc, nil
			}
		}
		// Active coord.Service changed (e.g. SwapStore / WAL recovery) after a
		// previous attempt inserted/published on a different store; reset
		// per-service flags while retaining item.msgID and item.pendingMarkerRec
		// so if svc is backed by the same persisted database,
		// sendPRGateMessageIdempotent finds the existing record, merges any
		// unpersisted live-delivery markers, and avoids inserting or publishing
		// a duplicate.
		item.inserted = false
		item.published = false
		item.markersPersisted = false
		item.flushed = false
		item.pendingVerify = false
		item.migratedFromSwap = true
		item.deliveredSvc = nil
	}
	// Revalidate expiry and subscription generation after activeService() may
	// have blocked, before committing a new delivery (or republishing after a
	// service swap). Repairs continuing on the original store stay exempt.
	var stillEligible func() bool
	if !isMarkerRepairItem(*item) {
		stillEligible = func() bool {
			return w.isDeliveryItemEligible(item)
		}
		if !stillEligible() {
			return nil, errPRGateDroppedStale
		}
	}
	onInserted := func() {
		if item.stateSeq == 0 {
			return
		}
		w.mu.Lock()
		w.markPublishedLocked(*item)
		w.mu.Unlock()
	}
	var nowOverride time.Time
	w.mu.Lock()
	if w.cfg.NowFn != nil {
		nowOverride = w.nowLocked()
	}
	w.mu.Unlock()
	sendErr := svc.sendPRGateMessageIdempotentChecked(ctx, item.sub.AgentID, item.sub.SessionID, item.repo, taskRef, threadID, prio, subject, string(raw), &item.msgID, nowOverride, &item.inserted, &item.published, &item.markersPersisted, &item.pendingMarkerRec, deferFlush, stillEligible, onInserted)
	if item.inserted || item.published {
		item.deliveredSvc = svc
		item.migratedFromSwap = false
	}
	if sendErr == nil && !deferFlush {
		item.flushed = true
		curSvc, curErr := w.activeService()
		if svc.isClosed() || (curErr == nil && curSvc != svc) {
			item.inserted = false
			item.published = false
			item.markersPersisted = false
			item.flushed = false
			item.migratedFromSwap = true
			item.deliveredSvc = nil
			if curErr != nil {
				return nil, fmt.Errorf("pr_gate: coord service closed or replaced during flush: %w", curErr)
			}
			return nil, errors.New("pr_gate: coord service closed or replaced during flush")
		}
		if curErr != nil {
			// Transient provider error after insert/publish/markers/flush all
			// succeeded on svc; preserve deliveredSvc/msgID/flags so retry does
			// not duplicate the message on svc while still detecting a real swap.
			return nil, fmt.Errorf("pr_gate: verify active coord service after flush: %w", curErr)
		}
	}
	return svc, sendErr
}

func (s *Service) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	return closed
}

func (s *Service) sendPRGateMessage(
	ctx context.Context,
	toAgentID string,
	toSessionID string,
	repo string,
	taskRef string,
	threadID string,
	priority string,
	subject string,
	body string,
) error {
	var msgID string
	var inserted, published, markersPersisted bool
	var pendingMarkerRec *MessageRecord
	return s.sendPRGateMessageIdempotent(ctx, toAgentID, toSessionID, repo, taskRef, threadID, priority, subject, body, &msgID, time.Time{}, &inserted, &published, &markersPersisted, &pendingMarkerRec, false)
}

func (s *Service) recordPendingLiveDeliveredLocked(rec MessageRecord) {
	if rec.ID == "" || (len(rec.DeliveredBy) == 0 && len(rec.DeliveredBySession) == 0) {
		return
	}
	s.prunePendingLiveDeliveredLocked(s.now().Unix())
	if s.pendingLiveDelivered == nil {
		s.pendingLiveDelivered = make(map[string]liveDeliveryMarker)
	}
	entry := s.pendingLiveDelivered[rec.ID]
	if rec.ExpiresAt > entry.expiresAt {
		entry.expiresAt = rec.ExpiresAt
	}
	if len(rec.DeliveredBy) > 0 {
		if entry.byAgent == nil {
			entry.byAgent = make(map[string]int64, len(rec.DeliveredBy))
		}
		for k, ts := range rec.DeliveredBy {
			if _, exists := entry.byAgent[k]; !exists {
				s.pendingLiveDeliveredRecipients++
			}
			entry.byAgent[k] = ts
		}
	}
	if len(rec.DeliveredBySession) > 0 {
		if entry.bySession == nil {
			entry.bySession = make(map[string]int64, len(rec.DeliveredBySession))
		}
		for k, ts := range rec.DeliveredBySession {
			if _, exists := entry.bySession[k]; !exists {
				s.pendingLiveDeliveredRecipients++
			}
			entry.bySession[k] = ts
		}
	}
	s.pendingLiveDelivered[rec.ID] = entry
}

const maxPendingLiveDeliveredRetryBatch = 64

func (s *Service) retryPendingLiveDelivered(limit int, skipIDs map[string]struct{}) {
	if s == nil || s.readOnly || limit <= 0 {
		return
	}
	s.mu.RLock()
	if s.closed || len(s.pendingLiveDelivered) == 0 {
		s.mu.RUnlock()
		return
	}
	nowUnix := s.now().Unix()
	capN := limit
	if len(s.pendingLiveDelivered) < capN {
		capN = len(s.pendingLiveDelivered)
	}
	candidates := make([]MessageRecord, 0, capN)
	for id, entry := range s.pendingLiveDelivered {
		if _, skip := skipIDs[id]; skip {
			continue
		}
		if entry.expiresAt > 0 && nowUnix > entry.expiresAt {
			continue
		}
		rec := MessageRecord{
			ID:        id,
			ExpiresAt: entry.expiresAt,
		}
		if len(entry.byAgent) > 0 {
			rec.DeliveredBy = make(map[string]int64, len(entry.byAgent))
			for k, ts := range entry.byAgent {
				rec.DeliveredBy[k] = ts
			}
		}
		if len(entry.bySession) > 0 {
			rec.DeliveredBySession = make(map[string]int64, len(entry.bySession))
			for k, ts := range entry.bySession {
				rec.DeliveredBySession[k] = ts
			}
		}
		candidates = append(candidates, rec)
		if len(candidates) >= limit {
			break
		}
	}
	s.mu.RUnlock()
	if len(candidates) == 0 {
		s.prunePendingLiveDelivered()
		return
	}
	var repaired []MessageRecord
	for _, rec := range candidates {
		exists, err := s.repairExistingPRGateMarkersWithClear(rec.ID, rec, false)
		if err != nil {
			// Stop immediately while the coordination store is still failing.
			break
		}
		if !exists {
			s.mu.Lock()
			s.clearPendingLiveDeliveredLocked(rec.ID)
			s.mu.Unlock()
			continue
		}
		repaired = append(repaired, rec)
	}
	if len(repaired) > 0 {
		if fErr := s.flushUnlocked(); fErr != nil {
			return
		}
		s.mu.Lock()
		for _, rec := range repaired {
			s.clearPendingLiveDeliveredMarkersLocked(rec.ID, rec)
		}
		s.mu.Unlock()
	}
}

func (s *Service) prunePendingLiveDelivered() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.closed && len(s.pendingLiveDelivered) > 0 {
		s.prunePendingLiveDeliveredLocked(s.now().Unix())
	}
	s.mu.Unlock()
}

func (s *Service) pendingLiveDeliveryCapacityFullLocked(extra int) bool {
	return len(s.pendingLiveDelivered)+s.activeSSEClaims+extra >= maxPendingLiveDelivered ||
		s.pendingLiveDeliveredRecipients+s.activeSSEClaims+extra >= maxPendingLiveDelivered
}

func (s *Service) prunePendingLiveDeliveredLocked(nowUnix int64) {
	if len(s.pendingLiveDelivered) == 0 {
		return
	}
	for id, entry := range s.pendingLiveDelivered {
		if entry.expiresAt > 0 && nowUnix > entry.expiresAt {
			s.pendingLiveDeliveredRecipients -= len(entry.byAgent) + len(entry.bySession)
			delete(s.pendingLiveDelivered, id)
		}
	}
	if s.pendingLiveDeliveredRecipients < 0 {
		s.pendingLiveDeliveredRecipients = 0
	}
	if len(s.pendingLiveDelivered) == 0 {
		s.pendingLiveDelivered = nil
		s.pendingLiveDeliveredRecipients = 0
	}
}

func (s *Service) clearPendingLiveDeliveredLocked(msgID string) {
	if len(s.pendingLiveDelivered) == 0 {
		return
	}
	if entry, ok := s.pendingLiveDelivered[msgID]; ok {
		s.pendingLiveDeliveredRecipients -= len(entry.byAgent) + len(entry.bySession)
		if s.pendingLiveDeliveredRecipients < 0 {
			s.pendingLiveDeliveredRecipients = 0
		}
		delete(s.pendingLiveDelivered, msgID)
	}
	if len(s.pendingLiveDelivered) == 0 {
		s.pendingLiveDelivered = nil
		s.pendingLiveDeliveredRecipients = 0
	}
}

func (s *Service) clearPendingLiveDeliveredMarkersLocked(msgID string, cleared MessageRecord) {
	if len(s.pendingLiveDelivered) == 0 || msgID == "" {
		return
	}
	entry, ok := s.pendingLiveDelivered[msgID]
	if !ok {
		return
	}
	for k, ts := range cleared.DeliveredBy {
		if entryTs, exists := entry.byAgent[k]; exists && entryTs <= ts {
			delete(entry.byAgent, k)
			s.pendingLiveDeliveredRecipients--
		}
	}
	for k, ts := range cleared.DeliveredBySession {
		if entryTs, exists := entry.bySession[k]; exists && entryTs <= ts {
			delete(entry.bySession, k)
			s.pendingLiveDeliveredRecipients--
		}
	}
	if s.pendingLiveDeliveredRecipients < 0 {
		s.pendingLiveDeliveredRecipients = 0
	}
	if len(entry.byAgent) == 0 && len(entry.bySession) == 0 {
		delete(s.pendingLiveDelivered, msgID)
		if len(s.pendingLiveDelivered) == 0 {
			s.pendingLiveDelivered = nil
			s.pendingLiveDeliveredRecipients = 0
		}
		return
	}
	s.pendingLiveDelivered[msgID] = entry
}

func (s *Service) clearPendingLiveDeliveredIdentityLocked(msgID, canonSessionLower, agentLower string) {
	if len(s.pendingLiveDelivered) == 0 {
		return
	}
	entry, ok := s.pendingLiveDelivered[msgID]
	if !ok {
		return
	}
	if canonSessionLower != "" {
		if _, exists := entry.bySession[canonSessionLower]; exists {
			delete(entry.bySession, canonSessionLower)
			s.pendingLiveDeliveredRecipients--
		}
	} else if agentLower != "" {
		if _, exists := entry.byAgent[agentLower]; exists {
			delete(entry.byAgent, agentLower)
			s.pendingLiveDeliveredRecipients--
		}
	}
	if s.pendingLiveDeliveredRecipients < 0 {
		s.pendingLiveDeliveredRecipients = 0
	}
	if len(entry.byAgent) == 0 && len(entry.bySession) == 0 {
		s.clearPendingLiveDeliveredLocked(msgID)
		return
	}
	s.pendingLiveDelivered[msgID] = entry
}

func (s *Service) isPendingLiveDeliveredLocked(msgID, canonSessionLower string, aliasLowers map[string]struct{}, nowUnix int64) bool {
	if len(s.pendingLiveDelivered) == 0 {
		return false
	}
	entry, ok := s.pendingLiveDelivered[msgID]
	if !ok {
		return false
	}
	if entry.expiresAt > 0 && nowUnix > entry.expiresAt {
		return false
	}
	if canonSessionLower != "" {
		if _, found := entry.bySession[canonSessionLower]; found {
			return true
		}
	}
	for low := range aliasLowers {
		if _, found := entry.byAgent[low]; found {
			return true
		}
	}
	return false
}

func (s *Service) repairExistingPRGateMarkers(msgID string, markers MessageRecord) (bool, error) {
	return s.repairExistingPRGateMarkersWithClear(msgID, markers, true)
}

func (s *Service) repairExistingPRGateMarkersWithClear(msgID string, markers MessageRecord, clearOnWrite bool) (bool, error) {
	if s == nil || msgID == "" {
		return false, nil
	}
	if s.readOnly {
		return false, errors.New("coord: store is read-only")
	}
	defer s.beginMutation()()
	exists := false
	var err error
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed || s.msgCol == nil {
			err = errors.New("coord: service closed")
			return
		}
		raw, gErr := doccodec.GetJSON(s.msgCol, []byte(msgID))
		if gErr != nil {
			err = fmt.Errorf("coord: check existing pr_gate message %q: %w", msgID, gErr)
			return
		}
		if len(raw) == 0 {
			return
		}
		exists = true
		if pErr := s.persistPRGateLiveMarkersLocked(markers); pErr != nil {
			s.recordPendingLiveDeliveredLocked(markers)
			err = pErr
			return
		}
		if clearOnWrite {
			s.clearPendingLiveDeliveredMarkersLocked(msgID, markers)
		}
	}()
	return exists, err
}

func (s *Service) persistPRGateLiveMarkersLocked(markers MessageRecord) error {
	target := markers
	// Reload the current record under the write lock and merge only live-delivery
	// markers so concurrent AckBy/AckBySession/AckCount updates are never clobbered.
	raw, gErr := doccodec.GetJSON(s.msgCol, []byte(markers.ID))
	if gErr != nil {
		return fmt.Errorf("coord: read pr_gate message %q for marker merge: %w", markers.ID, gErr)
	}
	if len(raw) > 0 {
		var current MessageRecord
		if dErr := DecodeMessageRecord(raw, &current); dErr != nil {
			return fmt.Errorf("coord: decode pr_gate message %q for marker merge: %w", markers.ID, dErr)
		}
		if len(markers.PushedLiveTo) > 0 {
			seen := make(map[string]struct{}, len(current.PushedLiveTo)+len(markers.PushedLiveTo))
			for _, v := range current.PushedLiveTo {
				seen[strings.ToLower(v)] = struct{}{}
			}
			for _, v := range markers.PushedLiveTo {
				if _, ok := seen[strings.ToLower(v)]; !ok {
					seen[strings.ToLower(v)] = struct{}{}
					current.PushedLiveTo = append(current.PushedLiveTo, v)
				}
			}
			current.PushedLiveCount = len(current.PushedLiveTo)
		}
		if markers.DeliveryMode != "" {
			current.DeliveryMode = markers.DeliveryMode
		}
		if len(markers.DeliveredBy) > 0 {
			if current.DeliveredBy == nil {
				current.DeliveredBy = make(map[string]int64, len(markers.DeliveredBy))
			}
			for k, ts := range markers.DeliveredBy {
				if _, exists := current.DeliveredBy[k]; !exists {
					current.DeliveredBy[k] = ts
				}
			}
		}
		if len(markers.DeliveredBySession) > 0 {
			if current.DeliveredBySession == nil {
				current.DeliveredBySession = make(map[string]int64, len(markers.DeliveredBySession))
			}
			for k, ts := range markers.DeliveredBySession {
				if _, exists := current.DeliveredBySession[k]; !exists {
					current.DeliveredBySession[k] = ts
				}
			}
		}
		current.DeliveredCount = countIdentityMarkers(current.DeliveredBy, current.DeliveredBySession)
		target = current
	}
	updated, uErr := jsoncodec.Marshal(target)
	if uErr != nil {
		return fmt.Errorf("coord: marshal pr_gate live markers: %w", uErr)
	}
	if s.prGatePutMarkerFn != nil {
		if pErr := s.prGatePutMarkerFn([]byte(target.ID), updated); pErr != nil {
			return fmt.Errorf("coord: persist pr_gate live markers: %w", pErr)
		}
		return nil
	}
	if pErr := s.putDoc(s.msgCol, []byte(target.ID), updated); pErr != nil {
		return fmt.Errorf("coord: persist pr_gate live markers: %w", pErr)
	}
	return nil
}

func (w *PRGateWatcher) isDeliveryItemEligible(item *prGatePendingItem) bool {
	if isMarkerRepairItem(*item) {
		return true
	}
	if w.shouldDropNonterminalBeforeSend(item) || w.isSupersededItem(*item) {
		return false
	}
	if item.terminal && item.expiresAt > 0 {
		w.mu.Lock()
		expired := item.expiresAt <= w.nowLocked().Unix()
		w.mu.Unlock()
		if expired {
			return false
		}
	}
	return true
}

func (s *Service) sendPRGateMessageIdempotent(
	ctx context.Context,
	toAgentID string,
	toSessionID string,
	repo string,
	taskRef string,
	threadID string,
	priority string,
	subject string,
	body string,
	msgID *string,
	nowOverride time.Time,
	inserted *bool,
	published *bool,
	markersPersisted *bool,
	pendingMarkerRec **MessageRecord,
	deferFlush bool,
) error {
	return s.sendPRGateMessageIdempotentChecked(
		ctx, toAgentID, toSessionID, repo, taskRef, threadID, priority, subject, body,
		msgID, nowOverride, inserted, published, markersPersisted, pendingMarkerRec, deferFlush, nil, nil,
	)
}

func (s *Service) sendPRGateMessageIdempotentChecked(
	_ context.Context,
	toAgentID string,
	toSessionID string,
	repo string,
	taskRef string,
	threadID string,
	priority string,
	subject string,
	body string,
	msgID *string,
	nowOverride time.Time,
	inserted *bool,
	published *bool,
	markersPersisted *bool,
	pendingMarkerRec **MessageRecord,
	deferFlush bool,
	stillEligible func() bool,
	onInserted func(),
) error {
	defer s.beginMutation()()
	if s == nil {
		return errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return errors.New("coord: store is read-only")
	}
	if inserted != nil && published != nil && *inserted && *published {
		if markersPersisted != nil && !*markersPersisted && pendingMarkerRec != nil && *pendingMarkerRec != nil {
			var markerErr error
			func() {
				unlock := s.lockWrite()
				defer unlock()
				if s.closed {
					markerErr = errors.New("coord: service closed")
					return
				}
				if pErr := s.persistPRGateLiveMarkersLocked(**pendingMarkerRec); pErr != nil {
					s.recordPendingLiveDeliveredLocked(**pendingMarkerRec)
					markerErr = pErr
					return
				}
				s.recordPendingLiveDeliveredLocked(**pendingMarkerRec)
				*markersPersisted = true
			}()
			if markerErr != nil {
				return markerErr
			}
		}
		if deferFlush {
			return nil
		}
		// Retry only the durable flush after insert, live publish, and marker
		// persistence have already succeeded.
		if fErr := s.flushUnlocked(); fErr != nil {
			return fErr
		}
		if pendingMarkerRec != nil && *pendingMarkerRec != nil {
			rec := **pendingMarkerRec
			s.mu.Lock()
			s.clearPendingLiveDeliveredMarkersLocked(rec.ID, rec)
			s.mu.Unlock()
			*pendingMarkerRec = nil
		}
		return nil
	}
	to := trimRunes(toAgentID, 120)
	if to == "" {
		return errors.New("to_agent_id is required")
	}
	subj := trimRunes(subject, 200)
	const maxMessageBodyRunes = 16000
	origBodyRunes := utf8.RuneCountInString(strings.TrimSpace(body))
	trimmedBody := trimRunes(body, maxMessageBodyRunes)
	bodyTruncated := origBodyRunes > maxMessageBodyRunes
	if err := memory.ScanSecrets(subj, trimmedBody, taskRef, threadID); err != nil {
		return err
	}

	var err error
	var flushedMarkerRec *MessageRecord
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		idNow := now
		if !nowOverride.IsZero() {
			idNow = nowOverride
		}
		ttl := clampMessageTTL(0)
		exp := now.Add(time.Duration(ttl) * time.Second)
		id := ""
		hadExplicitID := false
		if msgID != nil {
			id = strings.TrimSpace(*msgID)
			hadExplicitID = id != ""
		}
		if id == "" {
			id = newID("msg", idNow)
		}
		if hadExplicitID && (inserted == nil || !*inserted) {
			existing, gErr := doccodec.GetJSON(s.msgCol, []byte(id))
			if gErr != nil {
				err = fmt.Errorf("coord: check existing pr_gate message %q: %w", id, gErr)
				return
			}
			if len(existing) > 0 {
				// Message was already persisted under the same ID on the underlying
				// database before a Service replacement; merge any pending live
				// delivery markers carried across the swap before declaring complete,
				// and avoid duplicate insert or live push.
				if pendingMarkerRec != nil && *pendingMarkerRec != nil {
					if pErr := s.persistPRGateLiveMarkersLocked(**pendingMarkerRec); pErr != nil {
						s.recordPendingLiveDeliveredLocked(**pendingMarkerRec)
						if inserted != nil {
							*inserted = true
						}
						if published != nil {
							*published = true
						}
						if markersPersisted != nil {
							*markersPersisted = false
						}
						if msgID != nil {
							*msgID = id
						}
						err = pErr
						return
					}
					s.recordPendingLiveDeliveredLocked(**pendingMarkerRec)
					recCopy := **pendingMarkerRec
					flushedMarkerRec = &recCopy
				}
				if inserted != nil {
					*inserted = true
				}
				if published != nil {
					*published = true
				}
				if markersPersisted != nil {
					*markersPersisted = true
				}
				if msgID != nil {
					*msgID = id
				}
				if onInserted != nil {
					onInserted()
				}
				return
			}
			// Replacement database does not contain the old record: allocate a
			// fresh cursor-visible ID for the genuinely new insert so consumers
			// with an advanced AfterID on the replacement store still receive it.
			id = newID("msg", idNow)
		}
		if stillEligible != nil && !stillEligible() {
			err = errPRGateDroppedStale
			return
		}
		s.prunePendingLiveDeliveredLocked(now.Unix())
		if s.pendingLiveDeliveryCapacityFullLocked(0) {
			err = fmt.Errorf("coord: pending live-delivery marker cache full (%d); deferring new pr_gate publication", maxPendingLiveDelivered)
			return
		}
		rec := MessageRecord{
			ID:          id,
			FromAgentID: prGateSenderAgentID,
			ToAgentID:   to,
			ToSessionID: trimRunes(toSessionID, 120),
			Subject:     subj,
			Body:        trimmedBody,
			Truncated:   bodyTruncated,
			OriginalRunes: func() int {
				if bodyTruncated {
					return origBodyRunes
				}
				return 0
			}(),
			Repo:         trimRunes(s.canonicalizeRepo(repo), 160),
			TaskRef:      trimRunes(taskRef, 160),
			ThreadID:     trimRunes(threadID, 120),
			Priority:     normalizePriority(priority),
			CreatedAt:    now.Unix(),
			CreatedAtISO: now.Format(time.RFC3339),
			ExpiresAt:    exp.Unix(),
			ExpiresAtISO: exp.Format(time.RFC3339),
			DeliveryMode: "queued",
		}
		populateMessageLowerFields(&rec)

		if inserted == nil || !*inserted {
			raw, mErr := jsoncodec.Marshal(rec)
			if mErr != nil {
				err = mErr
				return
			}
			if _, iErr := s.insertDoc(s.msgCol, []byte(rec.ID), raw); iErr != nil {
				err = fmt.Errorf("coord: insert pr_gate message: %w", iErr)
				return
			}
			s.msgCount.Add(1)
			if inserted != nil {
				*inserted = true
			}
			if msgID != nil {
				*msgID = rec.ID
			}
			if onInserted != nil {
				onInserted()
			}
		}
		if published == nil || !*published {
			if s.broker != nil {
				targetSessLow := ""
				if isCanonicalSessionID(toSessionID) {
					targetSessLow = strings.ToLower(strings.TrimSpace(toSessionID))
				} else {
					targetSessLow, _ = s.resolveSessionIdentityLocked(to, "")
				}
				// Pass nil targetAliases when an explicit canonical session is given so
				// live push targets that exact (agent_id, session_id) without spilling
				// to sibling sessions sharing the same agent_id.
				var targetAliases map[string]struct{}
				if !isCanonicalSessionID(toSessionID) {
					_, targetAliases = s.resolveSessionIdentityLocked(to, "")
				}
				if accepted, acceptedSessionless, acceptedSessions := s.broker.PublishWithIdentity(rec, "", nil, targetSessLow, targetAliases); len(accepted) > 0 {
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
					if s.presence != nil {
						s.presence.msgSeq.Add(1)
					}
					if published != nil {
						*published = true
					}
					if pendingMarkerRec != nil {
						recCopy := rec
						*pendingMarkerRec = &recCopy
					}
					if pErr := s.persistPRGateLiveMarkersLocked(rec); pErr != nil {
						s.recordPendingLiveDeliveredLocked(rec)
						err = pErr
						return
					}
					s.recordPendingLiveDeliveredLocked(rec)
					recCopy := rec
					flushedMarkerRec = &recCopy
					if markersPersisted != nil {
						*markersPersisted = true
					}
					return
				}
			}
			if s.presence != nil {
				s.presence.msgSeq.Add(1)
			}
			if published != nil {
				*published = true
			}
			if pendingMarkerRec != nil {
				*pendingMarkerRec = nil
			}
			if markersPersisted != nil {
				*markersPersisted = true
			}
		}
	}()
	if err != nil {
		return err
	}
	if deferFlush {
		return nil
	}
	if fErr := s.flushUnlocked(); fErr != nil {
		return fErr
	}
	if flushedMarkerRec == nil && pendingMarkerRec != nil && *pendingMarkerRec != nil {
		recCopy := **pendingMarkerRec
		flushedMarkerRec = &recCopy
	}
	if flushedMarkerRec != nil {
		s.mu.Lock()
		s.clearPendingLiveDeliveredMarkersLocked(flushedMarkerRec.ID, *flushedMarkerRec)
		s.mu.Unlock()
		if pendingMarkerRec != nil {
			*pendingMarkerRec = nil
		}
	}
	return nil
}
