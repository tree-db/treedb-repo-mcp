package coord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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

	prGateSenderAgentID   = "treedb-pr-gate"
	maxPRGateWatches      = 256
	maxPRGateSubsPerWatch = 64
	maxPRGateRespBytes    = 8 * 1024 * 1024
	maxPRGateThreadPages  = 10

	minPRGateBackoff     = 30 * time.Second
	maxPRGateBackoff     = 15 * time.Minute
	defaultPRGateBackoff = 60 * time.Second
)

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
	Endpoint      string
	Token         string
	HTTPClient    *http.Client
	Interval      time.Duration
	ChunkSize     int
	DefaultTTLSec int64
	QuotaObserver GitHubQuotaObserver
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
	UnresolvedThreads           int      `json:"unresolved_threads"`
	UnresolvedThreadsIncomplete bool     `json:"unresolved_threads_incomplete,omitempty"`
	CodexReviewState            string   `json:"codex_review_state,omitempty"` // none | running | clean | findings | failed | cumulative_resolved
	CodexReviewHeadSHA          string   `json:"codex_review_head_sha,omitempty"`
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
	Repo      string `json:"repo"`
	PR        int    `json:"pr"`
	AgentID   string `json:"agent_id"`
	SessionID string `json:"session_id,omitempty"`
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

type prGateWatchEntry struct {
	key         string
	repo        string
	owner       string
	name        string
	pr          int
	subscribers map[prGateSubscriberKey]PRGateSubscriber
	hasState    bool
	lastState   PRGateState
	createdAt   int64
	updatedAt   int64
	expiresAt   int64
}

type prGatePendingNotify struct {
	repo        string
	pr          int
	reasons     []string
	state       PRGateState
	subscribers []PRGateSubscriber
	terminal    bool
}

type prGateTarget struct {
	key   string
	repo  string
	owner string
	name  string
	pr    int
}

// PRGateWatcher coalesces watches for multiple (repo, pr) pairs across agents
// into a single batched GitHub GraphQL query per poll interval and pushes
// normalized state transitions via coord agent_message.
type PRGateWatcher struct {
	svc *Service

	mu               sync.Mutex
	cfg              PRGateConfig
	watches          map[string]*prGateWatchEntry
	tokenResolved    bool
	cachedToken      string
	backoffUntil     time.Time
	graphqlObserved  bool
	graphqlLimit     int
	graphqlRemaining int
	graphqlResetAt   time.Time
	pollCount        int64
	rateLimitHits    int64
	lastPollAt       time.Time
	lastError        string
	pollerRunning    bool
}

// NewPRGateWatcher constructs a PRGateWatcher bound to svc.
func NewPRGateWatcher(svc *Service, cfg PRGateConfig) *PRGateWatcher {
	w := &PRGateWatcher{
		svc:     svc,
		watches: make(map[string]*prGateWatchEntry),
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
	if cfg.QuotaObserver != nil {
		w.cfg.QuotaObserver = cfg.QuotaObserver
	}
	if cfg.Logf != nil {
		w.cfg.Logf = cfg.Logf
	}
	if cfg.NowFn != nil {
		w.cfg.NowFn = cfg.NowFn
	}
}

func (w *PRGateWatcher) nowLocked() time.Time {
	if w.cfg.NowFn != nil {
		return w.cfg.NowFn().UTC()
	}
	return time.Now().UTC()
}

func (w *PRGateWatcher) resolveTokenLocked() string {
	if w.tokenResolved {
		return w.cachedToken
	}
	if tok := strings.TrimSpace(w.cfg.Token); tok != "" {
		w.cachedToken = tok
		w.tokenResolved = true
		return tok
	}
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		w.cachedToken = tok
		w.tokenResolved = true
		return tok
	}
	if tok := strings.TrimSpace(os.Getenv("GH_TOKEN")); tok != "" {
		w.cachedToken = tok
		w.tokenResolved = true
		return tok
	}
	w.tokenResolved = true
	if out, err := exec.Command("gh", "auth", "token").Output(); err == nil {
		w.cachedToken = strings.TrimSpace(string(out))
	}
	return w.cachedToken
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
			}
		}
		if len(entry.subscribers) == 0 || entry.expiresAt <= nowUnix {
			delete(w.watches, key)
			continue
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
	if in.PR <= 0 {
		return PRGateWatchResult{}, fmt.Errorf("invalid pr %d (must be > 0)", in.PR)
	}
	agentID := trimRunes(in.AgentID, 120)
	if agentID == "" {
		return PRGateWatchResult{}, errors.New("agent_id is required")
	}
	sessionID := trimRunes(in.SessionID, 120)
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
		entry = &prGateWatchEntry{
			key:         key,
			repo:        repo,
			owner:       owner,
			name:        name,
			pr:          in.PR,
			subscribers: make(map[prGateSubscriberKey]PRGateSubscriber),
			createdAt:   nowUnix,
			updatedAt:   nowUnix,
			expiresAt:   exp,
		}
		w.watches[key] = entry
		created = true
	}
	if _, subExists := entry.subscribers[sk]; !subExists && len(entry.subscribers) >= maxPRGateSubsPerWatch {
		return PRGateWatchResult{}, fmt.Errorf("pr_gate subscriber limit reached for %s (%d)", key, maxPRGateSubsPerWatch)
	}
	entry.subscribers[sk] = PRGateSubscriber{
		AgentID:      agentID,
		SessionID:    sessionID,
		CreatedAt:    nowUnix,
		ExpiresAt:    exp,
		ExpiresAtISO: time.Unix(exp, 0).UTC().Format(time.RFC3339),
	}
	if exp > entry.expiresAt {
		entry.expiresAt = exp
	}
	entry.updatedAt = nowUnix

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
	sessionLower := strings.ToLower(trimRunes(in.SessionID, 120))
	key := prGateKey(owner, name, in.PR)

	w.mu.Lock()
	defer w.mu.Unlock()
	w.pruneExpiredLocked(w.nowLocked().Unix())

	entry, ok := w.watches[key]
	if !ok {
		return PRGateUnwatchResult{Key: key, Removed: false, WatchExpired: true, Remaining: 0}, nil
	}
	removed := false
	if sessionLower == "" {
		for sk := range entry.subscribers {
			if sk.agentLower == agentLower {
				delete(entry.subscribers, sk)
				removed = true
			}
		}
	} else {
		sk := prGateSubscriberKey{agentLower: agentLower, sessionLower: sessionLower}
		if _, exists := entry.subscribers[sk]; exists {
			delete(entry.subscribers, sk)
			removed = true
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
		for {
			waitDur := baseInterval
			if gov != nil {
				waitDur = gov.EffectivePollInterval(baseInterval)
			}
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if err := w.PollOnce(ctx); err != nil && logf != nil && ctx.Err() == nil {
				logf("[pr-gate] poll warning: %v", err)
			}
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

// PollOnce executes one coalesced GraphQL poll cycle across all currently
// watched (repo, pr) pairs, chunked only when len(watches) > ChunkSize.
// It NEVER falls back to REST endpoints.
func (w *PRGateWatcher) PollOnce(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	now := w.nowLocked()
	w.pruneExpiredLocked(now.Unix())
	if len(w.watches) == 0 {
		w.mu.Unlock()
		return nil
	}
	if !w.backoffUntil.IsZero() && now.Before(w.backoffUntil) {
		w.mu.Unlock()
		return nil
	}
	if w.cfg.QuotaObserver != nil {
		if _, limited := w.cfg.QuotaObserver.BackoffUntil(); limited {
			w.mu.Unlock()
			return nil
		}
		if allowed, _ := w.cfg.QuotaObserver.AllowBackgroundPoll(); !allowed {
			w.mu.Unlock()
			return nil
		}
	}
	endpoint := w.cfg.Endpoint
	client := w.cfg.HTTPClient
	chunkSize := w.cfg.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultPRGateChunkSize
	}
	gov := w.cfg.QuotaObserver
	token := w.resolveTokenLocked()
	targets := make([]prGateTarget, 0, len(w.watches))
	for _, entry := range w.watches {
		targets = append(targets, prGateTarget{
			key:   entry.key,
			repo:  entry.repo,
			owner: entry.owner,
			name:  entry.name,
			pr:    entry.pr,
		})
	}
	w.mu.Unlock()

	if token == "" && strings.EqualFold(strings.TrimSpace(endpoint), DefaultPRGateGraphQLEndpoint) {
		w.mu.Lock()
		w.lastError = "github token unavailable (set GITHUB_TOKEN, GH_TOKEN, or login with gh)"
		w.mu.Unlock()
		return errors.New("pr_gate: github token unavailable")
	}

	sort.Slice(targets, func(i, j int) bool { return targets[i].key < targets[j].key })

	var notifications []prGatePendingNotify
	var firstErr error
	polledAny := false

	for start := 0; start < len(targets); start += chunkSize {
		end := start + chunkSize
		if end > len(targets) {
			end = len(targets)
		}
		chunk := targets[start:end]
		states, rl, queryErr := w.executeBatchQuery(ctx, endpoint, client, token, gov, chunk)
		if queryErr != nil {
			if firstErr == nil {
				firstErr = queryErr
			}
			var rlErr *PRGateRateLimitError
			if errors.As(queryErr, &rlErr) {
				break
			}
			continue
		}
		polledAny = true

		w.mu.Lock()
		now = w.nowLocked()
		w.pollCount++
		w.lastPollAt = now
		w.lastError = ""
		if rl.observed {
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
		for _, st := range states {
			st.PolledAt = now.Format(time.RFC3339)
			st.PolledAtUnix = now.Unix()
			key := strings.ToLower(st.Repo) + "#" + strconv.Itoa(st.PR)
			entry, ok := w.watches[key]
			if !ok {
				continue
			}
			st.Repo = entry.repo
			terminal := st.State == "MERGED" || st.State == "CLOSED"
			var reasons []string
			if entry.hasState {
				reasons = diffPRGateStates(entry.lastState, st)
			} else if terminal {
				reasons = []string{"state_changed:" + st.State}
			}
			entry.lastState = st
			entry.hasState = true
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
					notifications = append(notifications, prGatePendingNotify{
						repo:        entry.repo,
						pr:          entry.pr,
						reasons:     reasons,
						state:       st,
						subscribers: subs,
						terminal:    terminal,
					})
				}
			}
			if terminal {
				delete(w.watches, key)
			}
		}
		w.mu.Unlock()
	}

	if !polledAny && firstErr != nil {
		w.mu.Lock()
		w.lastError = firstErr.Error()
		w.mu.Unlock()
	}

	for _, n := range notifications {
		w.emitNotifications(ctx, n)
	}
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
	aliases := make([]prGateAliasMap, 0, len(targets))
	for _, g := range groups {
		fmt.Fprintf(&b, "  %s: repository(owner: %q, name: %q) {\n", g.alias, g.owner, g.name)
		for idx, t := range g.targets {
			pa := fmt.Sprintf("p%d", idx)
			fmt.Fprintf(&b, "    %s: pullRequest(number: %d) {\n", pa, t.pr)
			b.WriteString("      number state url headRefOid mergeable mergeStateStatus updatedAt\n")
			b.WriteString("      commits(last: 1) { nodes { commit { oid statusCheckRollup { state contexts(first: 100) { nodes { __typename ... on CheckRun { name status conclusion } ... on StatusContext { context state } } } } } } }\n")
			b.WriteString("      reviewThreads(first: 100) { totalCount pageInfo { hasNextPage endCursor } nodes { isResolved isOutdated } }\n")
			b.WriteString("      comments(last: 30) { nodes { author { login } body createdAt updatedAt } }\n")
			b.WriteString("    }\n")
			aliases = append(aliases, prGateAliasMap{
				repoAlias: g.alias,
				prAlias:   pa,
				target:    t,
			})
		}
		b.WriteString("  }\n")
	}
	b.WriteString("}\n")
	return b.String(), aliases
}

func clampPRGateBackoff(now, candidate time.Time) time.Time {
	if candidate.Before(now.Add(minPRGateBackoff)) {
		return now.Add(minPRGateBackoff)
	}
	if candidate.After(now.Add(maxPRGateBackoff)) {
		return now.Add(maxPRGateBackoff)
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

func cloneBackoffHeaders(hdr http.Header) http.Header {
	if hdr == nil {
		return nil
	}
	out := make(http.Header)
	for _, k := range []string{"Retry-After", "X-RateLimit-Reset", "X-RateLimit-Remaining"} {
		if v := strings.TrimSpace(hdr.Get(k)); v != "" {
			out.Set(k, v)
		}
	}
	// Intentionally omit X-RateLimit-Limit and X-RateLimit-Resource so a GraphQL
	// rate-limit backoff does not overwrite REST core bucket numbers or get
	// misclassified into the REST search bucket in autoreview.GitHubQuotaGovernor.
	return out
}

func (w *PRGateWatcher) recordRateLimit(status int, hdr http.Header, msg string, gov GitHubQuotaObserver) *PRGateRateLimitError {
	w.mu.Lock()
	now := w.nowLocked()
	until := parsePRGateBackoffUntil(now, hdr)
	if until.After(w.backoffUntil) {
		w.backoffUntil = until
	}
	w.rateLimitHits++
	w.lastError = fmt.Sprintf("rate limited (HTTP %d) until %s", status, until.UTC().Format(time.RFC3339))
	w.mu.Unlock()
	if gov != nil {
		gov.Observe(status, cloneBackoffHeaders(hdr), msg)
	}
	return &PRGateRateLimitError{
		Status:  status,
		ResetAt: until,
		Message: msg,
	}
}

func (w *PRGateWatcher) executeBatchQuery(
	ctx context.Context,
	endpoint string,
	client *http.Client,
	token string,
	gov GitHubQuotaObserver,
	chunk []prGateTarget,
) ([]PRGateState, prGateRateLimitInfo, error) {
	query, aliases := buildPRGateBatchQuery(chunk)
	payload, err := jsoncodec.Marshal(struct {
		Query string `json:"query"`
	}{Query: query})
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
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, prGateRateLimitInfo{}, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPRGateRespBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, prGateRateLimitInfo{}, readErr
	}

	var rl prGateRateLimitInfo
	if l, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("X-RateLimit-Limit"))); err == nil && l > 0 {
		rl.limit = l
	}
	if rem, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining"))); err == nil && rem >= 0 {
		rl.remaining = rem
		rl.observed = true
	}
	if rs := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); rs != "" {
		if epoch, err := strconv.ParseInt(rs, 10, 64); err == nil && epoch > 0 {
			rl.resetAt = time.Unix(epoch, 0).UTC()
		}
	}

	bodyStr := strings.TrimSpace(string(body))
	if isPRGateRateLimitResponse(resp.StatusCode, resp.Header, bodyStr) {
		return nil, rl, w.recordRateLimit(resp.StatusCode, resp.Header, bodyStr, gov)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, rl, fmt.Errorf("pr_gate: github graphql HTTP %d: %s", resp.StatusCode, bodyStr)
	}

	var dataRaw []byte
	var errMsg string
	var errType string
	var scratch []byte
	if err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "data":
			if dt == jsonparser.Object {
				dataRaw = jsoncodec.RawValue(val, dt)
			}
		case "errors":
			if dt == jsonparser.Array {
				_ = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object || errMsg != "" {
						return nil
					}
					_ = jsoncodec.DecodeObject(elem, func(ek, ev []byte, evt jsonparser.ValueType) error {
						switch string(ek) {
						case "message":
							errMsg, _ = jsoncodec.String(ev, evt, &scratch)
						case "type":
							errType, _ = jsoncodec.String(ev, evt, &scratch)
						}
						return nil
					})
					return nil
				})
			}
		}
		return nil
	}); err != nil {
		return nil, rl, fmt.Errorf("pr_gate: decode graphql envelope: %w", err)
	}

	if errMsg != "" {
		low := strings.ToLower(errMsg)
		if strings.EqualFold(errType, "RATE_LIMITED") || strings.Contains(low, "rate limit") || strings.Contains(low, "secondary rate") {
			return nil, rl, w.recordRateLimit(resp.StatusCode, resp.Header, errMsg, gov)
		}
		if len(dataRaw) == 0 {
			return nil, rl, fmt.Errorf("pr_gate: github graphql error: %s", errMsg)
		}
	}
	if len(dataRaw) == 0 {
		return nil, rl, errors.New("pr_gate: github graphql response missing data object")
	}

	states, bodyRL, threadPages := parsePRGateBatchData(dataRaw, aliases)
	if bodyRL.observed {
		rl = bodyRL
	}
	for i := range states {
		tp := threadPages[i]
		if !tp.hasNextPage || tp.endCursor == "" {
			continue
		}
		extra, pageRL, incomplete, pageErr := w.fetchRemainingReviewThreads(ctx, endpoint, client, token, gov, tp.target, tp.endCursor)
		if pageRL.observed {
			rl = pageRL
		}
		if pageErr != nil {
			var rlErr *PRGateRateLimitError
			if errors.As(pageErr, &rlErr) {
				return nil, rl, pageErr
			}
			states[i].UnresolvedThreadsIncomplete = true
			continue
		}
		states[i].UnresolvedThreads += extra
		states[i].UnresolvedThreadsIncomplete = incomplete
	}
	return states, rl, nil
}

type prGateThreadPageState struct {
	target      prGateTarget
	hasNextPage bool
	endCursor   string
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
	var rl prGateRateLimitInfo
	query := fmt.Sprintf(
		"query($cursor: String!) { rateLimit { limit remaining resetAt } repository(owner: %q, name: %q) { pullRequest(number: %d) { reviewThreads(first: 100, after: $cursor) { pageInfo { hasNextPage endCursor } nodes { isResolved } } } } }",
		target.owner, target.name, target.pr,
	)

	for page := 1; page < maxPRGateThreadPages; page++ {
		payload, err := jsoncodec.Marshal(struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}{
			Query:     query,
			Variables: map[string]string{"cursor": cursor},
		})
		if err != nil {
			return extra, rl, true, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return extra, rl, true, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "treedb-repo-mcp")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return extra, rl, true, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPRGateRespBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			return extra, rl, true, readErr
		}
		bodyStr := strings.TrimSpace(string(body))
		if isPRGateRateLimitResponse(resp.StatusCode, resp.Header, bodyStr) {
			return extra, rl, true, w.recordRateLimit(resp.StatusCode, resp.Header, bodyStr, gov)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return extra, rl, true, fmt.Errorf("pr_gate: reviewThreads page HTTP %d: %s", resp.StatusCode, bodyStr)
		}
		var dataRaw []byte
		var errMsg, errType string
		var scratch []byte
		if err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
			switch string(key) {
			case "data":
				if dt == jsonparser.Object {
					dataRaw = jsoncodec.RawValue(val, dt)
				}
			case "errors":
				if dt == jsonparser.Array {
					_ = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
						if edt != jsonparser.Object || errMsg != "" {
							return nil
						}
						_ = jsoncodec.DecodeObject(elem, func(ek, ev []byte, evt jsonparser.ValueType) error {
							switch string(ek) {
							case "message":
								errMsg, _ = jsoncodec.String(ev, evt, &scratch)
							case "type":
								errType, _ = jsoncodec.String(ev, evt, &scratch)
							}
							return nil
						})
						return nil
					})
				}
			}
			return nil
		}); err != nil {
			return extra, rl, true, fmt.Errorf("pr_gate: decode reviewThreads page: %w", err)
		}
		if errMsg != "" {
			low := strings.ToLower(errMsg)
			if strings.EqualFold(errType, "RATE_LIMITED") || strings.Contains(low, "rate limit") || strings.Contains(low, "secondary rate") {
				return extra, rl, true, w.recordRateLimit(resp.StatusCode, resp.Header, errMsg, gov)
			}
			if len(dataRaw) == 0 {
				return extra, rl, true, fmt.Errorf("pr_gate: reviewThreads page error: %s", errMsg)
			}
		}
		var pageUnresolved int
		var hasNext bool
		var nextCursor string
		_ = jsoncodec.DecodeObject(dataRaw, func(key, val []byte, dt jsonparser.ValueType) error {
			switch string(key) {
			case "rateLimit":
				if dt == jsonparser.Object {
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
			case "repository":
				if dt == jsonparser.Object {
					_ = jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
						if string(rk) != "pullRequest" || rdt != jsonparser.Object {
							return nil
						}
						_ = jsoncodec.DecodeObject(rv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
							if string(pk) == "reviewThreads" && pdt == jsonparser.Object {
								pageUnresolved, hasNext, nextCursor = parsePRGateUnresolvedThreads(pv)
							}
							return nil
						})
						return nil
					})
				}
			}
			return nil
		})
		extra += pageUnresolved
		if !hasNext || nextCursor == "" {
			return extra, rl, false, nil
		}
		cursor = nextCursor
	}
	return extra, rl, true, nil
}

func parsePRGateBatchData(data []byte, aliases []prGateAliasMap) ([]PRGateState, prGateRateLimitInfo, []prGateThreadPageState) {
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

	out := make([]PRGateState, 0, len(aliases))
	threadPages := make([]prGateThreadPageState, 0, len(aliases))
	for _, a := range aliases {
		repoVal, ok := repoObjects[a.repoAlias]
		if !ok {
			continue
		}
		var prVal []byte
		_ = jsoncodec.DecodeObject(repoVal, func(key, val []byte, dt jsonparser.ValueType) error {
			if string(key) == a.prAlias && dt == jsonparser.Object {
				prVal = val
			}
			return nil
		})
		if len(prVal) == 0 {
			continue
		}
		st, hasNext, endCursor := parsePRGateNode(a.target.repo, a.target.pr, prVal)
		out = append(out, st)
		threadPages = append(threadPages, prGateThreadPageState{
			target:      a.target,
			hasNextPage: hasNext,
			endCursor:   endCursor,
		})
	}
	return out, rl, threadPages
}

type prGateComment struct {
	author    string
	body      string
	createdAt string
	updatedAt string
	order     int
}

func parsePRGateNode(repo string, pr int, prVal []byte) (PRGateState, bool, string) {
	st := PRGateState{
		Repo:             repo,
		PR:               pr,
		CodexReviewState: "none",
	}
	var scratch []byte
	var comments []prGateComment
	var hasNextThreads bool
	var endThreadCursor string
	pendingSet := make(map[string]struct{})
	failedSet := make(map[string]struct{})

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
				parsePRGateCommits(val, &st, pendingSet, failedSet)
			}
		case "reviewThreads":
			if dt == jsonparser.Object {
				st.UnresolvedThreads, hasNextThreads, endThreadCursor = parsePRGateUnresolvedThreads(val)
			}
		case "comments":
			if dt == jsonparser.Object {
				comments = parsePRGateComments(val)
			}
		}
		return nil
	})

	if len(pendingSet) > 0 {
		st.PendingChecks = make([]string, 0, len(pendingSet))
		for k := range pendingSet {
			st.PendingChecks = append(st.PendingChecks, k)
		}
		sort.Strings(st.PendingChecks)
	}
	if len(failedSet) > 0 {
		st.FailedChecks = make([]string, 0, len(failedSet))
		for k := range failedSet {
			st.FailedChecks = append(st.FailedChecks, k)
		}
		sort.Strings(st.FailedChecks)
	}
	if st.RollupState == "" {
		st.RollupState = "NONE"
	}

	codexState, codexHead := parseCodexReviewStateFromComments(comments, st.HeadSHA)
	st.CodexReviewState = codexState
	st.CodexReviewHeadSHA = codexHead
	return st, hasNextThreads, endThreadCursor
}

func parsePRGateCommits(commitsVal []byte, st *PRGateState, pendingSet, failedSet map[string]struct{}) {
	var scratch []byte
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
				_ = jsoncodec.DecodeObject(nv, func(ck, cv []byte, cvdt jsonparser.ValueType) error {
					switch string(ck) {
					case "oid":
						if st.HeadSHA == "" {
							if s, err := jsoncodec.String(cv, cvdt, &scratch); err == nil {
								st.HeadSHA = strings.ToLower(strings.TrimSpace(s))
							}
						}
					case "statusCheckRollup":
						if cvdt == jsonparser.Object {
							parsePRGateRollup(cv, st, pendingSet, failedSet)
						}
					}
					return nil
				})
				return nil
			})
			return nil
		})
		return nil
	})
}

func parsePRGateRollup(rollupVal []byte, st *PRGateState, pendingSet, failedSet map[string]struct{}) {
	var scratch []byte
	_ = jsoncodec.DecodeObject(rollupVal, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "state":
			if s, err := jsoncodec.String(val, dt, &scratch); err == nil {
				st.RollupState = strings.ToUpper(strings.TrimSpace(s))
			}
		case "contexts":
			if dt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(val, func(ck, cv []byte, cvdt jsonparser.ValueType) error {
				if string(ck) != "nodes" || cvdt != jsonparser.Array {
					return nil
				}
				_ = jsoncodec.DecodeArray(cv, func(node []byte, ndt jsonparser.ValueType) error {
					if ndt != jsonparser.Object {
						return nil
					}
					var typ, name, ctxName, status, conclusion, state string
					_ = jsoncodec.DecodeObject(node, func(fk, fv []byte, fdt jsonparser.ValueType) error {
						switch string(fk) {
						case "__typename":
							typ, _ = jsoncodec.String(fv, fdt, &scratch)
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
						switch strings.ToUpper(strings.TrimSpace(state)) {
						case "PENDING", "EXPECTED":
							pendingSet[checkName] = struct{}{}
						case "FAILURE", "ERROR":
							failedSet[checkName] = struct{}{}
						}
					default: // CheckRun
						checkName := strings.TrimSpace(name)
						if checkName == "" {
							return nil
						}
						stUpper := strings.ToUpper(strings.TrimSpace(status))
						cUpper := strings.ToUpper(strings.TrimSpace(conclusion))
						if stUpper != "" && stUpper != "COMPLETED" {
							pendingSet[checkName] = struct{}{}
							return nil
						}
						switch cUpper {
						case "FAILURE", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE", "ERROR":
							failedSet[checkName] = struct{}{}
						}
					}
					return nil
				})
				return nil
			})
		}
		return nil
	})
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

func parsePRGateComments(val []byte) []prGateComment {
	var scratch []byte
	var out []prGateComment
	idx := 0
	_ = jsoncodec.DecodeObject(val, func(key, v []byte, dt jsonparser.ValueType) error {
		if string(key) != "nodes" || dt != jsonparser.Array {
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
		return nil
	})
	return out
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
	if err := jsoncodec.DecodeObject(payload, func(key, val []byte, dt jsonparser.ValueType) error {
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
	_ = jsoncodec.DecodeObject(codeRaw, func(key, val []byte, dt jsonparser.ValueType) error {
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
	})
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
	wantHead := strings.ToLower(strings.TrimSpace(headSHA))
	bestState := "none"
	bestHead := ""
	bestTS := ""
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
		if bestOrder < 0 || ts > bestTS || (ts == bestTS && c.order > bestOrder) {
			bestState = st
			bestHead = sha
			bestTS = ts
			bestOrder = c.order
		}
	}
	return bestState, bestHead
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
	if len(next.FailedChecks) > 0 {
		prevFailed := make(map[string]struct{}, len(prev.FailedChecks))
		for _, f := range prev.FailedChecks {
			prevFailed[f] = struct{}{}
		}
		for _, f := range next.FailedChecks {
			if _, ok := prevFailed[f]; !ok {
				reasons = append(reasons, "failed_check_added:"+f)
				break
			}
		}
	}
	if prev.UnresolvedThreads != next.UnresolvedThreads || prev.UnresolvedThreadsIncomplete != next.UnresolvedThreadsIncomplete {
		reasons = append(reasons, fmt.Sprintf("unresolved_threads_changed:%d->%d", prev.UnresolvedThreads, next.UnresolvedThreads))
	}
	if prev.CodexReviewState != next.CodexReviewState || prev.CodexReviewHeadSHA != next.CodexReviewHeadSHA {
		reasons = append(reasons, "codex_review_state_changed:"+next.CodexReviewState)
	}
	if prev.Mergeable != next.Mergeable || prev.MergeStateStatus != next.MergeStateStatus {
		reasons = append(reasons, "merge_state_changed:"+next.MergeStateStatus)
	}
	return reasons
}

func (w *PRGateWatcher) emitNotifications(ctx context.Context, n prGatePendingNotify) {
	if w.svc == nil || len(n.subscribers) == 0 {
		return
	}
	prio := "normal"
	if n.terminal || n.state.RollupState == "FAILURE" || n.state.RollupState == "ERROR" {
		prio = "high"
	} else {
		for _, r := range n.reasons {
			if strings.HasPrefix(r, "failed_check_added:") || strings.HasPrefix(r, "state_changed:") {
				prio = "high"
				break
			}
		}
	}
	taskRef := fmt.Sprintf("pr:%s#%d", n.repo, n.pr)
	threadID := fmt.Sprintf("pr-gate:%s#%d", strings.ToLower(n.repo), n.pr)
	subject := fmt.Sprintf("pr_gate_update: %s#%d (%s)", n.repo, n.pr, strings.Join(n.reasons, ", "))

	for _, sub := range n.subscribers {
		payload := struct {
			Event     string      `json:"event"`
			Repo      string      `json:"repo"`
			PR        int         `json:"pr"`
			AgentID   string      `json:"agent_id"`
			SessionID string      `json:"session_id,omitempty"`
			Reasons   []string    `json:"reasons"`
			Expired   bool        `json:"watch_expired,omitempty"`
			State     PRGateState `json:"state"`
		}{
			Event:     "pr_gate_update",
			Repo:      n.repo,
			PR:        n.pr,
			AgentID:   sub.AgentID,
			SessionID: sub.SessionID,
			Reasons:   n.reasons,
			Expired:   n.terminal,
			State:     n.state,
		}
		raw, err := jsoncodec.Marshal(payload)
		if err != nil {
			continue
		}
		if err := w.svc.sendPRGateMessage(ctx, sub.AgentID, sub.SessionID, n.repo, taskRef, threadID, prio, subject, string(raw)); err != nil {
			w.logf("[pr-gate] notify %s (session=%s) failed: %v", sub.AgentID, sub.SessionID, err)
		}
	}
}

func (s *Service) sendPRGateMessage(
	_ context.Context,
	toAgentID string,
	toSessionID string,
	repo string,
	taskRef string,
	threadID string,
	priority string,
	subject string,
	body string,
) error {
	defer s.beginMutation()()
	if s == nil {
		return errors.New("coord: service not initialized")
	}
	if s.readOnly {
		return errors.New("coord: store is read-only")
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
	func() {
		unlock := s.lockWrite()
		defer unlock()
		if s.closed {
			err = errors.New("coord: service closed")
			return
		}
		now := s.now()
		ttl := clampMessageTTL(0)
		exp := now.Add(time.Duration(ttl) * time.Second)
		rec := MessageRecord{
			ID:          newID("msg", now),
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
				if updated, uErr := jsoncodec.Marshal(rec); uErr == nil {
					_ = s.putDoc(s.msgCol, []byte(rec.ID), updated)
				}
			}
		}
		if s.presence != nil {
			s.presence.msgSeq.Add(1)
		}
	}()
	if err != nil {
		return err
	}
	return s.flushUnlocked()
}
