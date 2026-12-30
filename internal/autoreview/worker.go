package autoreview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/githubauth"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// RepoDirResolver resolves a canonical "owner/repo" slug to its local git mirror/repo path.
type RepoDirResolver = func(ctx context.Context, repo string) (string, error)

// PRCandidate describes one GitHub pull request head commit queued for automated review.
type PRCandidate struct {
	Repo                  string
	PRNumber              int
	BaseSHA               string
	BaseRef               string
	HeadSHA               string
	PRTitle               string
	PRBody                string
	PRAuthor              string
	PRURL                 string
	IsDraft               bool
	IsBot                 bool
	CreatedAt             time.Time
	UpdatedAt             time.Time
	Mode                  string // optional override ("dry_run", "shadow", "comment"); defaults to Config.EffectiveMode()
	Force                 bool
	ForceRetryFailed      bool       // manually re-claim terminal StatusFailed (including stale-reclaimed) or StatusSkipped records via TryClaim
	preClaimRetries       int        // bounded in-memory counter for unclaimed preflight retries
	metadataFailureStreak int        // consecutive transient GitHub metadata refresh failures (independent of review retry budget)
	fromPersistedQueue    bool       // true only when hydrated from durable auto_review_queue (PRBody omitted)
	waitedWhilePaused     bool       // true when candidate waited while operator queue was paused
	waitedOnQuota         bool       // true when candidate waited through a provider quota cooldown
	fromRetryTimer        bool       // true when resubmitted by an in-process retry timer
	persistedRetrySeq     uint64     // durable QueueItem.EnqueueSeq fence for persisted retry timers/refill
	storedRetryMode       string     // persisted ReviewRecord.Mode for restrictive armed-retry display
	retryMeta             queuedMeta // preserved priority/pin/seq metadata for armed persisted retries
}

// ManagerConfig configures an auto-review Manager.
type ManagerConfig struct {
	Store                  *Store
	Config                 config.AutoReviewConfig
	MCPBaseURL             string
	GitHubToken            string
	GitHubTokenResolver    func() string
	GitHubTokenProvider    func(context.Context) (string, error)
	GitHubTokenInvalidator func(rejectedToken string)
	TrustedAuthorsProvider func(context.Context) ([]string, error)
	GitHubAPIBase          string
	GitHubHTTPClient       *http.Client
	TrustedAuthors         []string
	SkillPrompt            string
	RepoDirResolver        RepoDirResolver
	IsManagedMirror        func(repo, repoDir string) bool
	StaticAnalyzers        *AnalyzerRegistry
	Runner                 Runner
	GuardMemoryWriter      GuardMemoryWriter // retained for caller compatibility; unused after Pass 3 removal
	InvariantMatcher       InvariantMatcher
	TraceStore             *traces.TraceStore
	Poster                 Poster
	QuotaGovernor          *GitHubQuotaGovernor
	RemediationDispatcher  RemediationDispatcher
	RemediationRecipient   string
	QueueSize              int
	QuotaCooldown          time.Duration
	NowFn                  func() time.Time
	Logf                   func(string, ...any)
}

// DefaultProviderQuotaCooldown is the default manager-wide pause window when an
// LLM runner hits provider-wide usage/quota exhaustion.
const DefaultProviderQuotaCooldown = 15 * time.Minute

// ErrProviderQuotaPaused indicates auto-review execution is temporarily paused
// by the manager-wide provider quota circuit breaker.
var ErrProviderQuotaPaused = errors.New("autoreview: paused by provider quota circuit breaker")

// ErrQueueItemRunning indicates a queue control operation targeted a review
// that is already actively running on a worker.
var ErrQueueItemRunning = errors.New("autoreview: review is already running")

// DraftPausedRetryError marks a previously retryable failed review that was
// paused (RetryAfter=0) because the PR converted back to draft. It remains
// eligible to resume once a non-draft poll or ready_for_review event arrives.
const DraftPausedRetryError = "draft PR skipped (paused until ready)"

// ClosedPausedRetryError marks a previously retryable failed review that was
// paused (RetryAfter=0) because the PR closed. It remains eligible to resume
// once the PR is reopened and non-draft.
const ClosedPausedRetryError = "closed PR skipped (paused until reopened)"

// SupersededPausedRetryError marks a failed review record whose retry was
// paused (RetryAfter=0) because the PR head moved to a different commit SHA.
// It remains eligible to resume if the PR is force-pushed back to this head.
const SupersededPausedRetryError = "PR head superseded"

// CredentialBlockedPausedRetryError marks a queued or retried review parked
// because GitHub credentials were rejected or lacked repository/PR access.
// Retry budget is preserved and the queue row is retained so restarting with
// replacement credentials or triggering a manual force retry can resume it.
const CredentialBlockedPausedRetryError = "paused retry: GitHub credentials rejected or lack PR access"

// IsCredentialBlockedFailedRecord reports whether rec is parked due to rejected
// or insufficient GitHub credentials (eligible to resume on restart with updated
// credentials or via explicit operator force retry, while skipped by routine polls).
func IsCredentialBlockedFailedRecord(rec ReviewRecord) bool {
	return rec.Status == StatusFailed &&
		!rec.StaleReclaimed &&
		rec.RetryAfter == 0 &&
		rec.RetryCount <= maxInfraRetries &&
		strings.HasPrefix(rec.Error, CredentialBlockedPausedRetryError)
}

// OperatorCanceledError marks a queued review explicitly canceled by an
// operator via CancelQueued so polls and webhooks do not re-enqueue the same head.
const OperatorCanceledError = "canceled by operator"

// IsDraftPausedFailedRecord reports whether rec is a failed record paused
// solely because its PR became a draft while awaiting retry.
func IsDraftPausedFailedRecord(rec ReviewRecord) bool {
	return rec.Status == StatusFailed &&
		!rec.StaleReclaimed &&
		rec.RetryAfter == 0 &&
		rec.RetryCount <= maxInfraRetries &&
		rec.Error == DraftPausedRetryError
}

// IsReopenablePausedFailedRecord reports whether rec is a failed record paused
// because its PR became draft, closed, or superseded by another head and is
// eligible to resume once open, non-draft, and matching the live head.
func IsReopenablePausedFailedRecord(rec ReviewRecord) bool {
	return rec.Status == StatusFailed &&
		!rec.StaleReclaimed &&
		rec.RetryAfter == 0 &&
		rec.RetryCount <= maxInfraRetries &&
		(rec.Error == DraftPausedRetryError ||
			rec.Error == ClosedPausedRetryError ||
			rec.Error == SupersededPausedRetryError)
}

// ErrQueueFull indicates a queue priority change cannot cross into a
// destination priority bucket that is already at capacity.
var ErrQueueFull = errors.New("autoreview: destination priority queue is full")

var errStaleQueueOwner = errors.New("autoreview: stale queue enqueue sequence")

// ManagerStatusSnapshot reports live provider quota circuit-breaker status and
// priority-queue telemetry for operator dashboards and /api/auto-reviews responses.
type ManagerStatusSnapshot struct {
	QuotaPaused        bool   `json:"quota_paused"`
	QuotaCooldownUntil string `json:"quota_cooldown_until"`
	LastQuotaError     string `json:"last_quota_error,omitempty"`
	Paused             bool   `json:"paused"`
	QueuedHigh         int    `json:"queued_high"`
	QueuedNormal       int    `json:"queued_normal"`
	QueuedLow          int    `json:"queued_low"`
	QueuedPinned       int    `json:"queued_pinned"`
	DeferredCount      int    `json:"deferred_count"`
	ParkedCount        int    `json:"parked_count,omitempty"`
	IndeterminateCount int    `json:"indeterminate_count,omitempty"`
	RunningLow         int    `json:"running_low"`
	QueueCap           int    `json:"queue_cap"`
	LowPendingCap      int    `json:"low_pending_cap"`
	LowMaxConcurrency  int    `json:"low_max_concurrency"`
}

// RunningEntrySnapshot describes one review currently executing on a worker.
type RunningEntrySnapshot struct {
	ID                string         `json:"id"`
	Repo              string         `json:"repo"`
	PRNumber          int            `json:"pr_number"`
	HeadSHA           string         `json:"head_sha"`
	PRTitle           string         `json:"pr_title,omitempty"`
	PRURL             string         `json:"pr_url,omitempty"`
	Mode              string         `json:"mode,omitempty"`
	Priority          ReviewPriority `json:"priority"`
	PinnedTop         bool           `json:"pinned_top,omitempty"`
	RunnerModel       string         `json:"runner_model,omitempty"`
	StartedAt         int64          `json:"started_at"`
	ElapsedMs         int64          `json:"elapsed_ms"`
	SyncIndeterminate bool           `json:"sync_indeterminate,omitempty"`
}

// QueueEntrySnapshot describes one queued or retry-deferred auto-review item.
type QueueEntrySnapshot struct {
	ID                string         `json:"id"`
	Repo              string         `json:"repo"`
	PRNumber          int            `json:"pr_number"`
	HeadSHA           string         `json:"head_sha"`
	PRTitle           string         `json:"pr_title,omitempty"`
	PRAuthor          string         `json:"pr_author,omitempty"`
	PRURL             string         `json:"pr_url,omitempty"`
	Position          int            `json:"position"`
	WaitMs            int64          `json:"wait_ms"`
	EtaMs             int64          `json:"eta_ms"`
	WaitReason        string         `json:"wait_reason"`
	Source            string         `json:"source,omitempty"`
	Priority          ReviewPriority `json:"priority"`
	PriorityOverride  bool           `json:"priority_override,omitempty"`
	PinnedTop         bool           `json:"pinned_top,omitempty"`
	PinSeq            uint64         `json:"pin_seq,omitempty"`
	EnqueueSeq        uint64         `json:"enqueue_seq"`
	Mode              string         `json:"mode,omitempty"`
	Force             bool           `json:"force,omitempty"`
	ForceRetry        bool           `json:"force_retry,omitempty"`
	DeferredUntil     int64          `json:"deferred_until,omitempty"`
	EnqueuedAt        int64          `json:"enqueued_at"`
	SyncIndeterminate bool           `json:"sync_indeterminate,omitempty"`
}

// QueueCountsSnapshot summarizes live queue and retry-backoff depths.
type QueueCountsSnapshot struct {
	QueuedTotal          int  `json:"queued_total"`
	QueuedPinned         int  `json:"queued_pinned"`
	QueuedHigh           int  `json:"queued_high"`
	QueuedNormal         int  `json:"queued_normal"`
	QueuedLow            int  `json:"queued_low"`
	DeferredCount        int  `json:"deferred_count"`
	DeferredOmittedCount int  `json:"deferred_omitted_count,omitempty"`
	DeferredTruncated    bool `json:"deferred_truncated,omitempty"`
	ParkedCount          int  `json:"parked_count,omitempty"`
	IndeterminateCount   int  `json:"indeterminate_count,omitempty"`
}

// QueueSnapshotResult reports the full live auto-review queue state for
// operator dashboards and control endpoints.
type QueueSnapshotResult struct {
	Paused                 bool                   `json:"paused"`
	PauseSyncIndeterminate bool                   `json:"pause_sync_indeterminate,omitempty"`
	QuotaPaused            bool                   `json:"quota_paused"`
	QuotaCooldownUntil     string                 `json:"quota_cooldown_until"`
	LastQuotaError         string                 `json:"last_quota_error,omitempty"`
	MaxConcurrency         int                    `json:"max_concurrency"`
	LowMaxConcurrency      int                    `json:"low_max_concurrency"`
	QueueCap               int                    `json:"queue_cap"`
	LowPendingCap          int                    `json:"low_pending_cap"`
	RunningCount           int                    `json:"running_count"`
	RunningLow             int                    `json:"running_low"`
	WaitP50Ms              int64                  `json:"wait_p50_ms"`
	WaitP95Ms              int64                  `json:"wait_p95_ms"`
	WaitSampleCount        int                    `json:"wait_sample_count"`
	Running                []RunningEntrySnapshot `json:"running"`
	Queued                 []QueueEntrySnapshot   `json:"queued"`
	Parked                 []QueueEntrySnapshot   `json:"parked,omitempty"`
	Indeterminate          []QueueEntrySnapshot   `json:"indeterminate,omitempty"`
	Counts                 QueueCountsSnapshot    `json:"counts"`
}

type queuedMeta struct {
	priority         ReviewPriority
	priorityOverride bool
	pinnedTop        bool
	pinSeq           uint64
	enqueueSeq       uint64
	source           string
	enqueuedAt       int64
	enqueuedAtMs     int64
}

type queuedCandidate struct {
	cand             PRCandidate
	recID            string
	seq              uint64
	priority         ReviewPriority
	priorityOverride bool
	pinnedTop        bool
	pinSeq           uint64
	source           string
	enqueuedAt       int64
	enqueuedAtMs     int64
}

type runningEntry struct {
	id          string
	repo        string
	prNumber    int
	headSHA     string
	prTitle     string
	prURL       string
	mode        string
	priority    ReviewPriority
	pinnedTop   bool
	runnerModel string
	startedAt   time.Time
	permit      *inFlightWorkerPermit
}

type pendingReleaseEntry struct {
	record    ReviewRecord
	restore   *ReviewRecord
	flushOnly bool
}

type retryTimerEntry struct {
	seq            uint64
	fireAt         time.Time
	allowUnclaimed bool
	timer          *time.Timer
	cand           PRCandidate
	enqueuedAt     int64
	enqueuedAtMs   int64
}

type inFlightRetryEntry struct {
	seq            uint64
	fireAt         time.Time
	allowUnclaimed bool
	cand           PRCandidate
	enqueuedAt     int64
	enqueuedAtMs   int64
}

const (
	maxOverflowFailedSnapshotEntries = 256
)

type parkedCredMeta struct {
	repo             string
	priority         ReviewPriority
	priorityOverride bool
}

type orphanedDeferralEntry struct {
	cand          PRCandidate
	fireAt        time.Time
	enqueueSeq    uint64
	preClaimRetry bool
}

type inFlightWorkerPermit struct {
	cand                PRCandidate
	recID               string
	effMode             string
	priority            ReviewPriority
	meta                queuedMeta
	enqueueSeq          uint64
	isProbe             bool
	epoch               uint64
	enteredRunner       bool
	quotaAborting       bool
	hasFallbackResubmit bool
	fallbackCand        PRCandidate
	fallbackEffMode     string
}

type workerPermit struct {
	cand         PRCandidate
	recID        string
	effMode      string
	priority     ReviewPriority
	meta         queuedMeta
	countedAsLow bool
	isProbe      bool
	epoch        uint64
	inFlight     *inFlightWorkerPermit
}

type workerRunContext struct {
	fromWorker         bool
	deleteQueueOnClaim bool
	queueEnqueueSeq    uint64
	isProbe            bool
	probeEpoch         uint64
	inFlight           *inFlightWorkerPermit
}

type recordLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Manager orchestrates bounded concurrent PR auto-review workers backed by Store,
// safe PR-ref fetching, sandboxed CLI MCP execution, and GitHub posting.
type Manager struct {
	store                           *Store
	cfg                             config.AutoReviewConfig
	mcpBaseURL                      string
	skillPrompt                     string
	repoDirResolver                 RepoDirResolver
	isManagedMirror                 func(repo, repoDir string) bool
	staticAnalyzers                 *AnalyzerRegistry
	runner                          Runner
	ownsDefaultRunner               bool
	invariantMatcher                InvariantMatcher
	traceStore                      *traces.TraceStore
	poster                          Poster
	githubToken                     string
	githubTokenResolver             func() string
	githubTokenProvider             func(context.Context) (string, error)
	githubTokenInvalidator          func(rejectedToken string)
	githubAPIBase                   string
	githubHTTPClient                *http.Client
	quotaGovernor                   *GitHubQuotaGovernor
	remediationDispatcher           RemediationDispatcher
	remediationRecipient            string
	logf                            func(string, ...any)
	maxConcurrency                  int
	timeout                         time.Duration
	nowFn                           atomic.Pointer[func() time.Time]
	quotaCooldown                   time.Duration
	retryBackoffFn                  func(attempt int, err error) time.Duration // optional override for tests
	retryQueueFullWait              time.Duration                              // optional override for tests
	retryRefillRetryDelay           time.Duration                              // optional override for tests
	maxRetryTimers                  int                                        // optional override for tests
	retryRefillAfterScheduleHook    func(unscheduled int)                      // optional interleaving hook for tests
	retryTimerBeforeFireHook        func(recID string)                         // optional interleaving hook for tests
	retryTimerAfterPopHook          func(recID string)                         // optional interleaving hook for tests after removing retryTimers entry
	retryTimerAfterTerminalReadHook func(recID string)                         // optional interleaving hook for tests after reading terminal ReviewRecord
	onSubmitHook                    func(recID string)                         // optional submission observer hook for tests
	retryListFailedFn               func(ListFilter) ([]ReviewRecord, error)   // optional store scan hook for tests

	queueCap int
	stopCh   chan struct{}

	// queueOpMu serializes durable queue mutations (Start hydration, TrySubmitWithSource,
	// MoveToTop, SetQueuePriority, CancelQueued, SetQueuePaused, and worker post-pop delete).
	// Lock hierarchy: queueOpMu -> mu. NEVER hold mu across m.store calls.
	queueOpMu sync.Mutex

	mu                        sync.Mutex
	started                   bool
	closed                    bool
	queuePaused               bool
	hydrationFailed           bool
	workerCtx                 context.Context
	cancel                    context.CancelFunc
	stopRetryWatch            func() bool
	pendingPinned             []queuedCandidate
	pendingHigh               []queuedCandidate
	pendingNormal             []queuedCandidate
	pendingLow                []queuedCandidate
	enqueueSeq                uint64
	pinSeq                    uint64
	lowInFlight               int
	lowMaxConcurrency         int
	inQueued                  map[string]string
	inQueuedForce             map[string]bool
	mutatingQueueIDs          map[string]struct{}
	inFlightRetries           map[string]int
	inFlightRetryCallbacks    map[string]int
	inFlightRetryCands        map[string]inFlightRetryEntry
	inFlightPermits           map[string][]*inFlightWorkerPermit
	postingRuns               map[string]int
	runningEntries            map[*inFlightWorkerPermit]*runningEntry
	waitSamples               [64]int64
	waitSamplePos             int
	waitSampleCount           int
	pendingReleases           map[string]pendingReleaseEntry
	retryScheduleCalls        uint64
	retryTimerSeq             uint64
	retryTimers               map[string]*retryTimerEntry
	canceledRetrySeq          map[string]uint64
	orphanedDeferrals         map[string]orphanedDeferralEntry
	retryOverflowPending      bool
	retryOverflowGen          uint64
	retryRefilling            bool
	retryRefillRequested      bool
	retryRefillTimerSeq       uint64
	retryRefillTimer          *time.Timer
	retryRefillFireAt         time.Time
	retryRefillFailures       int
	quotaTripped              bool
	quotaCooldownUntil        time.Time
	quotaProbeInFlight        bool
	quotaEpoch                uint64
	lastQuotaError            string
	quotaTimerSeq             uint64
	quotaTimer                *time.Timer
	quotaNotifyCh             chan struct{}
	quotaDeferred             []PRCandidate
	quotaDeferredModes        map[string]string
	quotaDeferredMeta         map[string]queuedMeta
	indeterminateQueueIDs     map[string]struct{}
	indeterminateTierReserves map[string]ReviewPriority
	parkedCredQueueIDs        map[string]parkedCredMeta
	pauseSyncIndeterminate    bool
	rejectedStaticToken       string
	wg                        sync.WaitGroup

	// claimPostMu / recordLocks serialize per-record Store.TryClaim against
	// VerifyActiveClaim + Poster.PostReview + final Store.MarkResult so a
	// superseded zombie worker never calls PostReview or clobbers a newer claim.
	recordLocksMu sync.Mutex
	recordLocks   map[string]*recordLockEntry
}

// NewManager validates cfg and constructs a ready-to-start Manager.
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.Store == nil {
		return nil, errors.New("autoreview: store is required")
	}
	if err := cfg.Config.Validate(); err != nil {
		return nil, fmt.Errorf("autoreview: invalid config: %w", err)
	}
	if cfg.RepoDirResolver == nil {
		return nil, errors.New("autoreview: RepoDirResolver is required")
	}
	timeout, err := cfg.Config.EffectiveTimeout()
	if err != nil {
		return nil, fmt.Errorf("autoreview: %w", err)
	}
	saTimeout, err := cfg.Config.EffectiveStaticAnalysisTimeout()
	if err != nil {
		return nil, fmt.Errorf("autoreview: %w", err)
	}
	staticAnalyzers := cfg.StaticAnalyzers
	if staticAnalyzers == nil && cfg.Config.StaticAnalysisEnabled {
		reg := NewAnalyzerRegistry()
		if rErr := reg.Register(&GoStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default go static analyzer: %w", rErr)
		}
		if rErr := reg.Register(&PythonStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default python static analyzer: %w", rErr)
		}
		if rErr := reg.Register(&TSStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default ts/js static analyzer: %w", rErr)
		}
		if rErr := reg.Register(&JavaStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default java static analyzer: %w", rErr)
		}
		if rErr := reg.Register(&KotlinStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default kotlin static analyzer: %w", rErr)
		}
		if rErr := reg.Register(&SwiftStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default swift static analyzer: %w", rErr)
		}
		if rErr := reg.Register(&RubyStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default ruby static analyzer: %w", rErr)
		}
		if rErr := reg.Register(&ScalaStaticAnalyzer{
			Timeout: saTimeout,
			Logf:    cfg.Logf,
		}); rErr != nil {
			return nil, fmt.Errorf("autoreview: register default scala static analyzer: %w", rErr)
		}
		// When static_analysis_sandbox = "bwrap" is explicitly configured, also
		// register the sandboxed Rust, C/C++, C#, and PHP analyzers wrapped in
		// Linux bubblewrap (--unshare-net --unshare-pid --ro-bind worktree).
		if strings.EqualFold(strings.TrimSpace(cfg.Config.StaticAnalysisSandbox), "bwrap") {
			sb := StaticSandboxConfig{Mode: "bwrap"}
			if rErr := reg.Register(&RustStaticAnalyzer{
				Timeout: saTimeout,
				Sandbox: sb,
				Logf:    cfg.Logf,
			}); rErr != nil {
				return nil, fmt.Errorf("autoreview: register sandboxed rust static analyzer: %w", rErr)
			}
			if rErr := reg.Register(&CCppStaticAnalyzer{
				Timeout: saTimeout,
				Sandbox: sb,
				Logf:    cfg.Logf,
			}); rErr != nil {
				return nil, fmt.Errorf("autoreview: register sandboxed c/cpp static analyzer: %w", rErr)
			}
			if rErr := reg.Register(&CSharpStaticAnalyzer{
				Timeout:      saTimeout,
				AllowRestore: true, // offline --locked-mode restore inside --unshare-net bwrap sandbox
				Sandbox:      sb,
				Logf:         cfg.Logf,
			}); rErr != nil {
				return nil, fmt.Errorf("autoreview: register sandboxed csharp static analyzer: %w", rErr)
			}
			if rErr := reg.Register(&PHPStaticAnalyzer{
				Timeout: saTimeout,
				Sandbox: sb,
				Logf:    cfg.Logf,
			}); rErr != nil {
				return nil, fmt.Errorf("autoreview: register sandboxed php static analyzer: %w", rErr)
			}
		}
		staticAnalyzers = reg
	}
	maxConc := cfg.Config.EffectiveMaxConcurrency()
	if maxConc <= 0 {
		maxConc = config.DefaultAutoReviewMaxConcurrency
	}
	lowMaxConc := clampLowMaxConcurrency(cfg.Config, maxConc)
	queueSize := cfg.QueueSize
	if queueSize <= 0 {
		queueSize = max(64, maxConc*16)
	}

	apiBase := strings.TrimSpace(cfg.GitHubAPIBase)
	if apiBase == "" {
		apiBase = DefaultGitHubAPIBase
	}

	ownsDefaultRunner := cfg.Runner == nil
	runner := buildConfiguredRunner(
		cfg.Config,
		timeout,
		cfg.SkillPrompt,
		cfg.MCPBaseURL,
		cfg.Runner,
		cfg.TraceStore,
		cfg.Logf,
	)

	poster := cfg.Poster
	if poster == nil {
		poster = &GitHubPoster{
			Token:                  cfg.GitHubToken,
			TokenResolver:          cfg.GitHubTokenResolver,
			TokenProvider:          cfg.GitHubTokenProvider,
			TokenInvalidator:       cfg.GitHubTokenInvalidator,
			TrustedAuthorsProvider: cfg.TrustedAuthorsProvider,
			APIBase:                apiBase,
			HTTPClient:             cfg.GitHubHTTPClient,
			TrustedAuthors:         append([]string(nil), cfg.TrustedAuthors...),
			QuotaGovernor:          cfg.QuotaGovernor,
		}
	}

	mgr := &Manager{
		store:                  cfg.Store,
		cfg:                    cfg.Config,
		mcpBaseURL:             strings.TrimSpace(cfg.MCPBaseURL),
		skillPrompt:            cfg.SkillPrompt,
		repoDirResolver:        cfg.RepoDirResolver,
		isManagedMirror:        cfg.IsManagedMirror,
		staticAnalyzers:        staticAnalyzers,
		runner:                 runner,
		ownsDefaultRunner:      ownsDefaultRunner,
		invariantMatcher:       cfg.InvariantMatcher,
		traceStore:             cfg.TraceStore,
		poster:                 poster,
		githubToken:            strings.TrimSpace(cfg.GitHubToken),
		githubTokenResolver:    cfg.GitHubTokenResolver,
		githubTokenProvider:    cfg.GitHubTokenProvider,
		githubTokenInvalidator: cfg.GitHubTokenInvalidator,
		githubAPIBase:          strings.TrimRight(strings.TrimSpace(cfg.GitHubAPIBase), "/"),
		githubHTTPClient:       cfg.GitHubHTTPClient,
		quotaGovernor:          cfg.QuotaGovernor,
		remediationDispatcher:  cfg.RemediationDispatcher,
		remediationRecipient:   strings.TrimSpace(cfg.RemediationRecipient),
		logf:                   cfg.Logf,
		maxConcurrency:         maxConc,
		timeout:                timeout,
		quotaCooldown:          cfg.QuotaCooldown,
		queueCap:               queueSize,
		lowMaxConcurrency:      lowMaxConc,
		stopCh:                 make(chan struct{}),
		inQueued:               make(map[string]string),
		inQueuedForce:          make(map[string]bool),
		mutatingQueueIDs:       make(map[string]struct{}),
		inFlightRetries:        make(map[string]int),
		inFlightRetryCallbacks: make(map[string]int),
		inFlightPermits:        make(map[string][]*inFlightWorkerPermit),
		runningEntries:         make(map[*inFlightWorkerPermit]*runningEntry),
		pendingReleases:        make(map[string]pendingReleaseEntry),
		retryTimers:            make(map[string]*retryTimerEntry),
		canceledRetrySeq:       make(map[string]uint64),
		orphanedDeferrals:      make(map[string]orphanedDeferralEntry),
		quotaNotifyCh:          make(chan struct{}),
		quotaDeferredModes:     make(map[string]string),
		quotaDeferredMeta:      make(map[string]queuedMeta),
		recordLocks:            make(map[string]*recordLockEntry),
	}
	if cfg.NowFn != nil {
		fn := cfg.NowFn
		mgr.nowFn.Store(&fn)
	}
	return mgr, nil
}

func buildConfiguredRunner(
	arCfg config.AutoReviewConfig,
	timeout time.Duration,
	skillPrompt string,
	mcpBaseURL string,
	supplied Runner,
	traceStore *traces.TraceStore,
	logf func(string, ...any),
) Runner {
	if supplied != nil {
		return supplied
	}
	return &CLIRunner{
		Runner:            arCfg.EffectiveRunner(),
		Bin:               strings.TrimSpace(arCfg.RunnerBin),
		PrefixArgs:        append([]string(nil), arCfg.RunnerPrefixArgs...),
		Provider:          strings.TrimSpace(arCfg.RunnerProvider),
		Model:             strings.TrimSpace(arCfg.RunnerModel),
		Effort:            strings.TrimSpace(arCfg.RunnerEffort),
		Extension:         strings.TrimSpace(arCfg.RunnerExtension),
		MaxFollowupRounds: arCfg.MaxFollowupRounds,
		Args:              append([]string(nil), arCfg.RunnerArgs...),
		MCPBaseURL:        strings.TrimSpace(mcpBaseURL),
		MCPProfile:        arCfg.EffectiveMCPProfile(),
		SkillPrompt:       skillPrompt,
		TraceStore:        traceStore,
		Timeout:           timeout,
		Logf:              logf,
	}
}

func (m *Manager) now() time.Time {
	if m != nil {
		if fnPtr := m.nowFn.Load(); fnPtr != nil && *fnPtr != nil {
			return (*fnPtr)().UTC()
		}
		if m.store != nil {
			return m.store.now()
		}
	}
	return time.Now().UTC()
}

// SetNowFunc overrides the manager clock (intended for deterministic tests)
// and wakes any quota circuit-breaker waiters if the active cooldown has elapsed.
func (m *Manager) SetNowFunc(fn func() time.Time) {
	if m == nil {
		return
	}
	if fn == nil {
		m.nowFn.Store(nil)
	} else {
		f := fn
		m.nowFn.Store(&f)
	}
	m.WakeQuotaWaiters()
}

// SetQuotaCooldown overrides the provider quota circuit-breaker cooldown duration
// (<= 0 restores DefaultProviderQuotaCooldown).
func (m *Manager) SetQuotaCooldown(d time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.quotaCooldown = d
	m.mu.Unlock()
}

// WakeQuotaWaiters wakes any workers waiting on the provider quota circuit breaker
// once the active cooldown window has elapsed.
func (m *Manager) WakeQuotaWaiters() {
	if m == nil {
		return
	}
	m.mu.Lock()
	now := m.now()
	if !m.quotaTripped || (!m.quotaProbeInFlight && !now.Before(m.quotaCooldownUntil)) {
		m.notifyQuotaWaitersLocked()
	}
	m.mu.Unlock()
}

// ResetQuotaCircuitBreaker clears any active provider quota cooldown and resumes
// normal parallel review execution immediately.
func (m *Manager) ResetQuotaCircuitBreaker() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.clearQuotaCircuitBreakerLocked()
	m.mu.Unlock()
}

// UpdateConfig validates and applies updated auto-review settings at runtime.
// If the effective runner, provider, model, binary, or extension configuration
// changed, any active provider quota circuit breaker is cleared immediately so
// queued reviews resume on the new provider/model.
func (m *Manager) UpdateConfig(newCfg config.AutoReviewConfig) error {
	if m == nil {
		return errors.New("autoreview: nil manager")
	}
	if err := newCfg.Validate(); err != nil {
		return fmt.Errorf("autoreview: invalid config: %w", err)
	}
	timeout, err := newCfg.EffectiveTimeout()
	if err != nil {
		return fmt.Errorf("autoreview: %w", err)
	}
	m.mu.Lock()
	modelChanged := providerModelConfigKey(m.cfg) != providerModelConfigKey(newCfg)
	m.cfg = newCfg
	m.timeout = timeout
	m.lowMaxConcurrency = clampLowMaxConcurrency(newCfg, m.maxConcurrency)
	m.rebalancePendingLocked()
	if m.ownsDefaultRunner {
		m.runner = buildConfiguredRunner(
			newCfg,
			timeout,
			m.skillPrompt,
			m.mcpBaseURL,
			nil,
			m.traceStore,
			m.logf,
		)
	}
	if modelChanged {
		m.clearQuotaCircuitBreakerLocked()
	}
	m.notifyQuotaWaitersLocked()
	m.mu.Unlock()
	return nil
}

// StatusSnapshot returns the live provider quota circuit-breaker status and
// priority-queue telemetry for operator dashboards and /api/auto-reviews responses.
func (m *Manager) StatusSnapshot() ManagerStatusSnapshot {
	if m == nil {
		return ManagerStatusSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	counts := m.queueCountsLocked()
	snap := ManagerStatusSnapshot{
		Paused:             m.queuePaused,
		QueuedHigh:         counts.QueuedHigh,
		QueuedNormal:       counts.QueuedNormal,
		QueuedLow:          counts.QueuedLow,
		QueuedPinned:       counts.QueuedPinned,
		DeferredCount:      counts.DeferredCount,
		ParkedCount:        m.parkedUnqueuedCountLocked(""),
		IndeterminateCount: m.indeterminateUnqueuedCountLocked(""),
		RunningLow:         m.lowInFlight,
		QueueCap:           m.queueCap,
		LowPendingCap:      m.queueCap,
		LowMaxConcurrency:  m.lowMaxConcurrency,
	}
	if !m.quotaTripped {
		return snap
	}
	cooling := !m.quotaCooldownUntil.IsZero() && now.Before(m.quotaCooldownUntil)
	if !cooling && !m.quotaProbeInFlight {
		if len(m.quotaDeferred) > 0 || m.pendingLenLocked() > 0 {
			m.notifyQuotaWaitersLocked()
		}
		snap.LastQuotaError = m.lastQuotaError
		return snap
	}
	untilISO := ""
	if !m.quotaCooldownUntil.IsZero() {
		untilISO = m.quotaCooldownUntil.UTC().Format(time.RFC3339)
	}
	snap.QuotaPaused = true
	snap.QuotaCooldownUntil = untilISO
	snap.LastQuotaError = m.lastQuotaError
	return snap
}

func candidateRecordID(cand PRCandidate) string {
	normRepo := NormalizeRepoPattern(cand.Repo)
	if normRepo == "" {
		normRepo = cand.Repo
	}
	return ReviewRecordID(normRepo, cand.PRNumber, cand.HeadSHA)
}

func buildQueueItemFromCandidate(
	cand PRCandidate,
	recID string,
	prio ReviewPriority,
	prioOverride bool,
	pinnedTop bool,
	pinSeq uint64,
	enqueueSeq uint64,
	source string,
	enqueuedAt int64,
	nowUnix int64,
) QueueItem {
	normRepo := NormalizeRepoPattern(cand.Repo)
	if normRepo == "" {
		normRepo = cand.Repo
	}
	var prCreatedAt, prUpdatedAt int64
	if !cand.CreatedAt.IsZero() {
		prCreatedAt = cand.CreatedAt.UTC().Unix()
	}
	if !cand.UpdatedAt.IsZero() {
		prUpdatedAt = cand.UpdatedAt.UTC().Unix()
	}
	return QueueItem{
		ID:                    recID,
		Repo:                  normRepo,
		PRNumber:              cand.PRNumber,
		HeadSHA:               strings.ToLower(strings.TrimSpace(cand.HeadSHA)),
		BaseSHA:               strings.ToLower(strings.TrimSpace(cand.BaseSHA)),
		BaseRef:               strings.TrimSpace(cand.BaseRef),
		PRTitle:               strings.TrimSpace(cand.PRTitle),
		PRAuthor:              strings.TrimSpace(cand.PRAuthor),
		PRURL:                 strings.TrimSpace(cand.PRURL),
		IsDraft:               cand.IsDraft,
		IsBot:                 cand.IsBot,
		PRCreatedAt:           prCreatedAt,
		PRUpdatedAt:           prUpdatedAt,
		Mode:                  strings.ToLower(strings.TrimSpace(cand.Mode)), // ONLY explicit override
		Force:                 cand.Force,
		ForceRetryFailed:      cand.ForceRetryFailed,
		PreClaimRetries:       cand.preClaimRetries,
		MetadataFailureStreak: cand.metadataFailureStreak,
		Priority:              prio,
		PriorityOverride:      prioOverride,
		PinnedTop:             pinnedTop,
		PinSeq:                pinSeq,
		EnqueueSeq:            enqueueSeq,
		Source:                strings.ToLower(strings.TrimSpace(source)),
		EnqueuedAt:            enqueuedAt,
		UpdatedAt:             nowUnix,
	}
}

func (m *Manager) quotaDeferredPriorityLocked(cand PRCandidate, recID string) ReviewPriority {
	if meta, ok := m.quotaDeferredMeta[recID]; ok && meta.priorityOverride && meta.priority != "" {
		return meta.priority
	}
	return m.repoPriorityLocked(cand.Repo)
}

func (m *Manager) queueCountsLocked() QueueCountsSnapshot {
	var c QueueCountsSnapshot
	add := func(prio ReviewPriority, pinned bool) {
		c.QueuedTotal++
		if pinned {
			c.QueuedPinned++
		}
		switch prio {
		case ReviewPriorityHigh:
			c.QueuedHigh++
		case ReviewPriorityLow:
			c.QueuedLow++
		default:
			c.QueuedNormal++
		}
	}
	for i := range m.pendingPinned {
		add(m.pendingPinned[i].priority, true)
	}
	for range m.pendingHigh {
		add(ReviewPriorityHigh, false)
	}
	for range m.pendingNormal {
		add(ReviewPriorityNormal, false)
	}
	for range m.pendingLow {
		add(ReviewPriorityLow, false)
	}
	for i := range m.quotaDeferred {
		recID := candidateRecordID(m.quotaDeferred[i])
		meta := m.quotaDeferredMeta[recID]
		add(m.quotaDeferredPriorityLocked(m.quotaDeferred[i], recID), meta.pinnedTop)
	}
	deferredCount := len(m.retryTimers)
	for id := range m.inFlightRetryCands {
		if _, armed := m.retryTimers[id]; armed {
			continue
		}
		if _, queued := m.inQueued[id]; queued {
			continue
		}
		if _, qDef := m.quotaDeferredModes[id]; qDef {
			continue
		}
		if m.isRunningLocked(id) {
			continue
		}
		deferredCount++
	}
	c.DeferredCount = deferredCount
	return c
}

func clampLowMaxConcurrency(cfg config.AutoReviewConfig, activeWorkers int) int {
	if activeWorkers <= 1 {
		return 1
	}
	if cfg.LowPriorityMaxConcurrency > 0 {
		return min(cfg.LowPriorityMaxConcurrency, activeWorkers)
	}
	return activeWorkers - 1
}

func (m *Manager) repoPriorityLocked(repo string) ReviewPriority {
	return ResolveRepoPriority(repo, m.cfg.HighPriorityRepos, m.cfg.LowPriorityRepos)
}

func (m *Manager) repoPriority(repo string) ReviewPriority {
	if m == nil {
		return ReviewPriorityNormal
	}
	m.mu.Lock()
	prio := m.repoPriorityLocked(repo)
	m.mu.Unlock()
	return prio
}

func (m *Manager) pendingLenLocked() int {
	return len(m.pendingPinned) + len(m.pendingHigh) + len(m.pendingNormal) + len(m.pendingLow)
}

func sortPinnedCandidates(items []queuedCandidate) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].pinSeq != items[j].pinSeq {
			return items[i].pinSeq > items[j].pinSeq
		}
		if items[i].seq != items[j].seq {
			return items[i].seq < items[j].seq
		}
		return items[i].recID < items[j].recID
	})
}

func sortQueuedTierBySeq(items []queuedCandidate) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].seq != items[j].seq {
			return items[i].seq < items[j].seq
		}
		return items[i].recID < items[j].recID
	})
}

func (m *Manager) enqueuePendingLocked(item queuedCandidate, prio ReviewPriority) {
	if prio == "" {
		prio = ReviewPriorityNormal
	}
	item.priority = prio
	if item.pinnedTop {
		m.pendingPinned = append(m.pendingPinned, item)
		sortPinnedCandidates(m.pendingPinned)
		return
	}
	switch prio {
	case ReviewPriorityHigh:
		m.pendingHigh = append(m.pendingHigh, item)
	case ReviewPriorityLow:
		m.pendingLow = append(m.pendingLow, item)
	default:
		m.pendingNormal = append(m.pendingNormal, item)
	}
}

func (m *Manager) rebalancePendingLocked() {
	for i := range m.pendingPinned {
		if !m.pendingPinned[i].priorityOverride {
			m.pendingPinned[i].priority = m.repoPriorityLocked(m.pendingPinned[i].cand.Repo)
		}
	}
	sortPinnedCandidates(m.pendingPinned)

	total := len(m.pendingHigh) + len(m.pendingNormal) + len(m.pendingLow)
	if total == 0 {
		return
	}
	all := make([]queuedCandidate, 0, total)
	all = append(all, m.pendingHigh...)
	all = append(all, m.pendingNormal...)
	all = append(all, m.pendingLow...)
	sortQueuedTierBySeq(all)
	m.pendingHigh = m.pendingHigh[:0]
	m.pendingNormal = m.pendingNormal[:0]
	m.pendingLow = m.pendingLow[:0]
	for _, item := range all {
		prio := item.priority
		if !item.priorityOverride {
			prio = m.repoPriorityLocked(item.cand.Repo)
		}
		m.enqueuePendingLocked(item, prio)
	}
}

func (m *Manager) queuedLowCountLocked() int {
	n := len(m.pendingLow)
	for i := range m.pendingPinned {
		if m.pendingPinned[i].priority == ReviewPriorityLow {
			n++
		}
	}
	for i := range m.quotaDeferred {
		recID := candidateRecordID(m.quotaDeferred[i])
		if m.quotaDeferredPriorityLocked(m.quotaDeferred[i], recID) == ReviewPriorityLow {
			n++
		}
	}
	return n
}

func (m *Manager) queuedNonLowCountLocked() int {
	n := len(m.pendingHigh) + len(m.pendingNormal)
	for i := range m.pendingPinned {
		if m.pendingPinned[i].priority != ReviewPriorityLow {
			n++
		}
	}
	for i := range m.quotaDeferred {
		recID := candidateRecordID(m.quotaDeferred[i])
		if m.quotaDeferredPriorityLocked(m.quotaDeferred[i], recID) != ReviewPriorityLow {
			n++
		}
	}
	return n
}

func waitMsFrom(enqueuedAt, enqueuedAtMs, nowMs int64) int64 {
	enqMs := enqueuedAtMs
	if enqMs <= 0 && enqueuedAt > 0 {
		enqMs = enqueuedAt * 1000
	}
	if enqMs <= 0 {
		return 0
	}
	return max(int64(0), nowMs-enqMs)
}

func (m *Manager) recordWaitSampleLocked(enqueuedAt, enqueuedAtMs int64, now time.Time) {
	if enqueuedAtMs <= 0 && enqueuedAt <= 0 {
		return
	}
	m.waitSamples[m.waitSamplePos] = waitMsFrom(enqueuedAt, enqueuedAtMs, now.UnixMilli())
	m.waitSamplePos = (m.waitSamplePos + 1) % len(m.waitSamples)
	if m.waitSampleCount < len(m.waitSamples) {
		m.waitSampleCount++
	}
}

func (m *Manager) waitPercentilesLocked() (p50, p95 int64, count int) {
	n := min(m.waitSampleCount, len(m.waitSamples))
	if n <= 0 {
		return 0, 0, 0
	}
	samples := make([]int64, n)
	copy(samples, m.waitSamples[:n])
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return samples[(n-1)*50/100], samples[(n-1)*95/100], n
}

func (m *Manager) isRunningLocked(recID string) bool {
	if recID == "" {
		return false
	}
	if len(m.inFlightPermits[recID]) > 0 || m.postingRuns[recID] > 0 {
		return true
	}
	for _, e := range m.runningEntries {
		if e != nil && e.id == recID {
			return true
		}
	}
	return false
}

func recordAppliesRestrictiveMode(rec ReviewRecord, isDraft, forceRetry bool, now time.Time) bool {
	if strings.TrimSpace(rec.Mode) == "" {
		return false
	}
	if IsRetryableFailedRecord(rec, now) {
		return true
	}
	if rec.Status == StatusFailed && !rec.StaleReclaimed && rec.RetryAfter > 0 && rec.RetryCount <= maxInfraRetries {
		return true
	}
	if !isDraft && IsReopenablePausedFailedRecord(rec) {
		return true
	}
	if forceRetry && (rec.Status == StatusFailed || rec.Status == StatusSkipped) {
		return true
	}
	return false
}

func (m *Manager) effectiveDisplayModeLocked(recID string, cand PRCandidate, forceRetry bool, existingRecs map[string]ReviewRecord, now time.Time) string {
	if mode := strings.ToLower(strings.TrimSpace(cand.Mode)); mode != "" {
		return mode
	}
	mode := m.cfg.EffectiveMode()
	if rec, ok := existingRecs[recID]; ok {
		if recordAppliesRestrictiveMode(rec, cand.IsDraft, forceRetry, now) {
			return MoreRestrictiveReviewMode(mode, rec.Mode)
		}
		return mode
	}
	if strings.TrimSpace(cand.storedRetryMode) != "" {
		return MoreRestrictiveReviewMode(mode, cand.storedRetryMode)
	}
	return mode
}

func (m *Manager) loadSnapshotStoreInputs() ([]QueueItem, []ReviewRecord, bool, []QueueItem, []QueueItem, map[string]ReviewRecord) {
	if m == nil || m.store == nil {
		return nil, nil, false, nil, nil, nil
	}
	limit := m.effectiveMaxRetryTimers()
	m.mu.Lock()
	canScan := m.started && !m.closed && (m.retryOverflowPending || len(m.retryTimers) >= limit)
	var indetIDs []string
	if len(m.indeterminateQueueIDs) > 0 {
		indetIDs = make([]string, 0, len(m.indeterminateQueueIDs))
		for id := range m.indeterminateQueueIDs {
			indetIDs = append(indetIDs, id)
		}
	}
	var parkedIDs []string
	if len(m.parkedCredQueueIDs) > 0 {
		parkedIDs = make([]string, 0, len(m.parkedCredQueueIDs))
		for id := range m.parkedCredQueueIDs {
			parkedIDs = append(parkedIDs, id)
		}
	}
	needRecIDs := make(map[string]struct{}, m.pendingLenLocked()+len(m.quotaDeferred)+len(m.retryTimers)+len(m.inFlightRetryCands)+len(m.orphanedDeferrals)+len(indetIDs)+len(parkedIDs))
	addCand := func(recID string, cand PRCandidate) {
		if strings.TrimSpace(cand.Mode) != "" {
			return
		}
		if recID == "" {
			recID = candidateRecordID(cand)
		}
		if recID != "" {
			needRecIDs[recID] = struct{}{}
		}
	}
	for _, tier := range [][]queuedCandidate{m.pendingPinned, m.pendingHigh, m.pendingNormal, m.pendingLow} {
		for _, qc := range tier {
			addCand(qc.recID, qc.cand)
		}
	}
	for _, cand := range m.quotaDeferred {
		addCand("", cand)
	}
	for id, e := range m.retryTimers {
		if e != nil {
			addCand(id, e.cand)
		}
	}
	for id, ir := range m.inFlightRetryCands {
		addCand(id, ir.cand)
	}
	for id, od := range m.orphanedDeferrals {
		addCand(id, od.cand)
	}
	m.mu.Unlock()

	var (
		items         []QueueItem
		failedRecs    []ReviewRecord
		failedScanErr bool
	)
	if canScan {
		if listed, _, err := m.store.ListQueueItemsTolerant(); err == nil {
			items = listed
			for _, item := range items {
				if !item.IsPersistedRetry || item.DeferredUntil <= 0 || (strings.TrimSpace(item.Mode) != "" && !(item.ForceRetryFailed && item.EnqueueSeq > 0)) {
					continue
				}
				normRepo := NormalizeRepoPattern(item.Repo)
				if isMalformedPersistedQueueItem(item) {
					continue
				}
				recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
				if recID != "" {
					needRecIDs[recID] = struct{}{}
				}
			}
		}
		if listedFailed, err := m.listFailedRecordsForRefill(); err == nil {
			failedRecs = listedFailed
		} else if !errors.Is(err, ErrStoreClosed) {
			failedScanErr = true
		}
	}
	var indeterminateItems []QueueItem
	if len(indetIDs) > 0 {
		for _, id := range indetIDs {
			item, ok, gErr := m.store.GetQueueItem(id)
			if gErr != nil || !ok {
				continue
			}
			indeterminateItems = append(indeterminateItems, item)
			if strings.TrimSpace(item.Mode) == "" || (item.ForceRetryFailed && item.EnqueueSeq > 0) {
				normRepo := NormalizeRepoPattern(item.Repo)
				if !isMalformedPersistedQueueItem(item) {
					if recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA); recID != "" {
						needRecIDs[recID] = struct{}{}
					}
				}
			}
		}
	}
	var parkedItems []QueueItem
	if len(parkedIDs) > 0 {
		for _, id := range parkedIDs {
			item, ok, gErr := m.store.GetQueueItem(id)
			if gErr != nil || !ok {
				continue
			}
			parkedItems = append(parkedItems, item)
			if strings.TrimSpace(item.Mode) == "" || (item.ForceRetryFailed && item.EnqueueSeq > 0) {
				normRepo := NormalizeRepoPattern(item.Repo)
				if !isMalformedPersistedQueueItem(item) {
					if recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA); recID != "" {
						needRecIDs[recID] = struct{}{}
					}
				}
			}
		}
	}
	if len(needRecIDs) == 0 {
		return items, failedRecs, failedScanErr, indeterminateItems, parkedItems, nil
	}
	existingRecs := make(map[string]ReviewRecord, len(needRecIDs))
	for recID := range needRecIDs {
		if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok {
			existingRecs[recID] = rec
		}
	}
	return items, failedRecs, failedScanErr, indeterminateItems, parkedItems, existingRecs
}

func (m *Manager) overflowRetryEntriesLocked(now time.Time, persistedQueueItems []QueueItem, failedRecs []ReviewRecord, failedScanErr bool, existingRecs map[string]ReviewRecord) ([]QueueEntrySnapshot, int, bool) {
	if m == nil || m.closed || (len(m.orphanedDeferrals) == 0 && len(persistedQueueItems) == 0 && len(failedRecs) == 0 && !failedScanErr) {
		return nil, 0, false
	}
	seen := make(map[string]struct{}, len(m.runningEntries)+len(m.inFlightPermits)+len(m.inFlightRetries)+len(m.inFlightRetryCands)+len(m.inQueued)+len(m.quotaDeferredModes)+len(m.retryTimers)+len(m.parkedCredQueueIDs)+len(m.indeterminateQueueIDs))
	for _, e := range m.runningEntries {
		if e != nil && e.id != "" {
			seen[e.id] = struct{}{}
		}
	}
	for id, permits := range m.inFlightPermits {
		if len(permits) > 0 {
			seen[id] = struct{}{}
		}
	}
	for id, n := range m.inFlightRetries {
		if n > 0 {
			seen[id] = struct{}{}
		}
	}
	for id := range m.inFlightRetryCands {
		seen[id] = struct{}{}
	}
	for id := range m.inQueued {
		seen[id] = struct{}{}
	}
	for id := range m.quotaDeferredModes {
		seen[id] = struct{}{}
	}
	for id, e := range m.retryTimers {
		if e != nil {
			seen[id] = struct{}{}
		}
	}
	for id := range m.parkedCredQueueIDs {
		seen[id] = struct{}{}
	}
	for id := range m.indeterminateQueueIDs {
		seen[id] = struct{}{}
	}

	nowMs := now.UnixMilli()
	overflow := make([]QueueEntrySnapshot, 0, len(m.orphanedDeferrals)+len(persistedQueueItems)+min(len(failedRecs), maxOverflowFailedSnapshotEntries))
	for id, od := range m.orphanedDeferrals {
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		normRepo := NormalizeRepoPattern(od.cand.Repo)
		if _, sErr := config.ValidateGitHubRepoSlug(normRepo); sErr != nil || od.cand.PRNumber <= 0 || !IsValidCommitSHA(od.cand.HeadSHA) || !isValidOptionalCommitSHA(od.cand.BaseSHA) {
			continue
		}
		if (len(m.cfg.Allowlist) > 0 || len(m.cfg.Denylist) > 0) &&
			!MatchAllowlist(normRepo, m.cfg.Allowlist, m.cfg.Denylist) {
			continue
		}
		if !od.cand.Force && m.cfg.EffectiveSkipBots() && (od.cand.IsBot || strings.HasSuffix(strings.ToLower(strings.TrimSpace(od.cand.PRAuthor)), "[bot]")) {
			continue
		}
		seen[id] = struct{}{}
		deferredUntil := od.fireAt.Unix()
		if od.fireAt.Nanosecond() > 0 {
			deferredUntil++
		}
		prio := m.repoPriorityLocked(normRepo)
		if od.cand.retryMeta.priorityOverride && od.cand.retryMeta.priority != "" {
			prio = od.cand.retryMeta.priority
		}
		overflow = append(overflow, QueueEntrySnapshot{
			ID:               id,
			Repo:             normRepo,
			PRNumber:         od.cand.PRNumber,
			HeadSHA:          strings.ToLower(strings.TrimSpace(od.cand.HeadSHA)),
			PRTitle:          strings.TrimSpace(od.cand.PRTitle),
			PRAuthor:         strings.TrimSpace(od.cand.PRAuthor),
			PRURL:            strings.TrimSpace(od.cand.PRURL),
			EtaMs:            max(int64(0), od.fireAt.Sub(now).Milliseconds()),
			WaitReason:       "retry_timer_capacity",
			Source:           "retry",
			Priority:         prio,
			PriorityOverride: od.cand.retryMeta.priorityOverride,
			PinnedTop:        od.cand.retryMeta.pinnedTop,
			PinSeq:           od.cand.retryMeta.pinSeq,
			EnqueueSeq:       od.enqueueSeq,
			Mode:             m.effectiveDisplayModeLocked(id, od.cand, od.cand.ForceRetryFailed, existingRecs, now),
			Force:            od.cand.Force,
			ForceRetry:       od.cand.ForceRetryFailed,
			DeferredUntil:    deferredUntil,
		})
	}
	for _, item := range persistedQueueItems {
		if !item.IsPersistedRetry || item.DeferredUntil <= 0 {
			continue
		}
		normRepo := NormalizeRepoPattern(item.Repo)
		if isMalformedPersistedQueueItem(item) {
			continue
		}
		if (len(m.cfg.Allowlist) > 0 || len(m.cfg.Denylist) > 0) &&
			!MatchAllowlist(normRepo, m.cfg.Allowlist, m.cfg.Denylist) {
			continue
		}
		if !item.Force && m.cfg.EffectiveSkipBots() && (item.IsBot || strings.HasSuffix(strings.ToLower(strings.TrimSpace(item.PRAuthor)), "[bot]")) {
			continue
		}
		recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
		if _, exists := seen[recID]; exists {
			continue
		}
		seen[recID] = struct{}{}
		prio := m.repoPriorityLocked(normRepo)
		if item.PriorityOverride {
			if normPrio, pErr := normalizeReviewPriority(item.Priority); pErr == nil {
				prio = normPrio
			}
		}
		rec, hasRec := existingRecs[recID]
		effectiveForceRetry := item.ForceRetryFailed && !(item.EnqueueSeq > 0 && hasRec && rec.ConsumedForceEnqueueSeq >= item.EnqueueSeq)
		mode := strings.ToLower(strings.TrimSpace(item.Mode))
		if mode == "" {
			mode = m.cfg.EffectiveMode()
			if hasRec && recordAppliesRestrictiveMode(rec, item.IsDraft, effectiveForceRetry, now) {
				mode = MoreRestrictiveReviewMode(mode, rec.Mode)
			}
		}
		fireAt := time.Unix(item.DeferredUntil, 0).UTC()
		overflow = append(overflow, QueueEntrySnapshot{
			ID:               recID,
			Repo:             normRepo,
			PRNumber:         item.PRNumber,
			HeadSHA:          strings.ToLower(strings.TrimSpace(item.HeadSHA)),
			PRTitle:          strings.TrimSpace(item.PRTitle),
			PRAuthor:         strings.TrimSpace(item.PRAuthor),
			PRURL:            strings.TrimSpace(item.PRURL),
			WaitMs:           waitMsFrom(item.EnqueuedAt, 0, nowMs),
			EtaMs:            max(int64(0), fireAt.Sub(now).Milliseconds()),
			WaitReason:       "retry_timer_capacity",
			Source:           "retry",
			Priority:         prio,
			PriorityOverride: item.PriorityOverride,
			PinnedTop:        item.PinnedTop,
			PinSeq:           item.PinSeq,
			EnqueueSeq:       item.EnqueueSeq,
			Mode:             mode,
			Force:            item.Force,
			ForceRetry:       effectiveForceRetry,
			DeferredUntil:    item.DeferredUntil,
			EnqueuedAt:       item.EnqueuedAt,
		})
	}
	var eligibleFailed []ReviewRecord
	for _, rec := range failedRecs {
		if rec.Status != StatusFailed || rec.StaleReclaimed || rec.RetryAfter <= 0 || rec.RetryCount > maxInfraRetries {
			continue
		}
		normRepo := NormalizeRepoPattern(rec.Repo)
		if strings.TrimSpace(rec.ID) == "" || rec.PRNumber <= 0 || !IsValidCommitSHA(rec.HeadSHA) || !IsValidCommitSHA(rec.BaseSHA) {
			continue
		}
		if _, sErr := config.ValidateGitHubRepoSlug(normRepo); sErr != nil {
			continue
		}
		if (len(m.cfg.Allowlist) > 0 || len(m.cfg.Denylist) > 0) &&
			!MatchAllowlist(normRepo, m.cfg.Allowlist, m.cfg.Denylist) {
			continue
		}
		if m.cfg.EffectiveSkipBots() && strings.HasSuffix(strings.ToLower(strings.TrimSpace(rec.PRAuthor)), "[bot]") {
			continue
		}
		if _, exists := seen[rec.ID]; exists {
			continue
		}
		seen[rec.ID] = struct{}{}
		eligibleFailed = append(eligibleFailed, rec)
	}
	if len(eligibleFailed) > 1 {
		sort.Slice(eligibleFailed, func(i, j int) bool {
			if eligibleFailed[i].RetryAfter != eligibleFailed[j].RetryAfter {
				return eligibleFailed[i].RetryAfter < eligibleFailed[j].RetryAfter
			}
			return eligibleFailed[i].ID < eligibleFailed[j].ID
		})
	}
	omitted := 0
	if len(eligibleFailed) > maxOverflowFailedSnapshotEntries {
		omitted = len(eligibleFailed) - maxOverflowFailedSnapshotEntries
		eligibleFailed = eligibleFailed[:maxOverflowFailedSnapshotEntries]
	}
	for _, rec := range eligibleFailed {
		normRepo := NormalizeRepoPattern(rec.Repo)
		mode := m.cfg.EffectiveMode()
		if strings.TrimSpace(rec.Mode) != "" {
			mode = MoreRestrictiveReviewMode(mode, rec.Mode)
		}
		fireAt := time.Unix(rec.RetryAfter, 0).UTC()
		enqAt := rec.UpdatedAt
		if enqAt <= 0 {
			enqAt = rec.CreatedAt
		}
		overflow = append(overflow, QueueEntrySnapshot{
			ID:            rec.ID,
			Repo:          normRepo,
			PRNumber:      rec.PRNumber,
			HeadSHA:       strings.ToLower(strings.TrimSpace(rec.HeadSHA)),
			PRTitle:       strings.TrimSpace(rec.PRTitle),
			PRAuthor:      strings.TrimSpace(rec.PRAuthor),
			PRURL:         strings.TrimSpace(rec.PRURL),
			WaitMs:        waitMsFrom(enqAt, 0, nowMs),
			EtaMs:         max(int64(0), fireAt.Sub(now).Milliseconds()),
			WaitReason:    "retry_timer_capacity",
			Source:        "retry",
			Priority:      m.repoPriorityLocked(normRepo),
			Mode:          mode,
			DeferredUntil: rec.RetryAfter,
			EnqueuedAt:    enqAt,
		})
	}
	if len(overflow) > 1 {
		sort.Slice(overflow, func(i, j int) bool {
			if overflow[i].DeferredUntil != overflow[j].DeferredUntil {
				return overflow[i].DeferredUntil < overflow[j].DeferredUntil
			}
			if overflow[i].EnqueueSeq != overflow[j].EnqueueSeq {
				return overflow[i].EnqueueSeq < overflow[j].EnqueueSeq
			}
			return overflow[i].ID < overflow[j].ID
		})
	}
	truncated := omitted > 0 || failedScanErr
	return overflow, omitted, truncated
}

func (m *Manager) buildQueueSnapshotLocked(now time.Time, persistedQueueItems []QueueItem, failedRecs []ReviewRecord, failedScanErr bool, indeterminateQueueItems []QueueItem, parkedQueueItems []QueueItem, existingRecs map[string]ReviewRecord) QueueSnapshotResult {
	counts := m.queueCountsLocked()
	p50, p95, sampleCount := m.waitPercentilesLocked()

	quotaCooling := m.quotaTripped && !m.quotaCooldownUntil.IsZero() && now.Before(m.quotaCooldownUntil)
	quotaPaused := m.quotaTripped && (quotaCooling || m.quotaProbeInFlight)
	quotaUntilISO := ""
	if quotaPaused && !m.quotaCooldownUntil.IsZero() {
		quotaUntilISO = m.quotaCooldownUntil.UTC().Format(time.RFC3339)
	} else if m.quotaTripped && !quotaCooling && !m.quotaProbeInFlight && (len(m.quotaDeferred) > 0 || m.pendingLenLocked() > 0) {
		m.notifyQuotaWaitersLocked()
	}

	dedupRunning := make(map[string]*runningEntry, len(m.runningEntries))
	for _, e := range m.runningEntries {
		if e == nil {
			continue
		}
		if cur, ok := dedupRunning[e.id]; !ok || e.startedAt.Before(cur.startedAt) || (e.startedAt.Equal(cur.startedAt) && e.pinnedTop && !cur.pinnedTop) {
			dedupRunning[e.id] = e
		}
	}
	running := make([]RunningEntrySnapshot, 0, len(dedupRunning))
	for _, e := range dedupRunning {
		running = append(running, RunningEntrySnapshot{
			ID: e.id, Repo: e.repo, PRNumber: e.prNumber, HeadSHA: e.headSHA,
			PRTitle: e.prTitle, PRURL: e.prURL, Mode: e.mode,
			Priority: e.priority, PinnedTop: e.pinnedTop, RunnerModel: e.runnerModel,
			StartedAt: e.startedAt.Unix(), ElapsedMs: max(int64(0), now.Sub(e.startedAt).Milliseconds()),
			SyncIndeterminate: m.isIndeterminateQueueIDLocked(e.id),
		})
	}
	sort.Slice(running, func(i, j int) bool {
		if running[i].StartedAt != running[j].StartedAt {
			return running[i].StartedAt < running[j].StartedAt
		}
		return running[i].ID < running[j].ID
	})

	// Collect active items in exact popReadyCandidateLocked dispatch order.
	var pinnedItems, highItems, normalItems, lowItems []queuedCandidate
	pinnedItems = append(pinnedItems, m.pendingPinned...)
	for _, cand := range m.quotaDeferred {
		recID := candidateRecordID(cand)
		meta := m.quotaDeferredMeta[recID]
		prio := m.quotaDeferredPriorityLocked(cand, recID)
		qc := queuedCandidate{
			cand: cand, recID: recID, seq: meta.enqueueSeq,
			priority: prio, priorityOverride: meta.priorityOverride,
			pinnedTop: meta.pinnedTop, pinSeq: meta.pinSeq,
			source: meta.source, enqueuedAt: meta.enqueuedAt, enqueuedAtMs: meta.enqueuedAtMs,
		}
		switch {
		case qc.pinnedTop:
			pinnedItems = append(pinnedItems, qc)
		case prio == ReviewPriorityHigh:
			highItems = append(highItems, qc)
		case prio == ReviewPriorityLow:
			lowItems = append(lowItems, qc)
		default:
			normalItems = append(normalItems, qc)
		}
	}
	sortPinnedCandidates(pinnedItems)
	highItems = append(highItems, m.pendingHigh...)
	normalItems = append(normalItems, m.pendingNormal...)
	lowItems = append(lowItems, m.pendingLow...)

	ordered := make([]queuedCandidate, 0, len(pinnedItems)+len(highItems)+len(normalItems)+len(lowItems))
	ordered = append(ordered, pinnedItems...)
	ordered = append(ordered, highItems...)
	ordered = append(ordered, normalItems...)
	ordered = append(ordered, lowItems...)

	queued := make([]QueueEntrySnapshot, 0, len(ordered)+len(m.retryTimers))
	nowMs := now.UnixMilli()
	maxConc := max(m.maxConcurrency, 1)
	var readyOrdered, blockedOrdered []queuedCandidate
	for _, qc := range ordered {
		recID := qc.recID
		if recID == "" {
			recID = candidateRecordID(qc.cand)
		}
		if m.isDispatchBlockedLocked(recID) {
			blockedOrdered = append(blockedOrdered, qc)
		} else {
			readyOrdered = append(readyOrdered, qc)
		}
	}
	for i, qc := range readyOrdered {
		pos := i + 1
		recID := qc.recID
		if recID == "" {
			recID = candidateRecordID(qc.cand)
		}
		forceRetry := qc.cand.ForceRetryFailed || m.inQueuedForce[recID]
		mode := m.effectiveDisplayModeLocked(recID, qc.cand, forceRetry, existingRecs, now)
		waitReason := "concurrency_full"
		switch {
		case m.queuePaused:
			waitReason = "queue_paused"
		case quotaPaused:
			waitReason = "quota_cooldown"
		case !qc.pinnedTop && qc.priority == ReviewPriorityLow && m.lowInFlight >= m.lowMaxConcurrency:
			waitReason = "low_priority_cap"
		}
		var etaMs int64
		if !m.queuePaused {
			if quotaCooling {
				etaMs += max(int64(0), m.quotaCooldownUntil.Sub(now).Milliseconds())
			}
			if p50 > 0 {
				etaMs += int64((pos-1)/maxConc+1) * p50
			}
		}
		normRepo := NormalizeRepoPattern(qc.cand.Repo)
		if normRepo == "" {
			normRepo = qc.cand.Repo
		}
		queued = append(queued, QueueEntrySnapshot{
			ID: recID, Repo: normRepo, PRNumber: qc.cand.PRNumber,
			HeadSHA: strings.ToLower(strings.TrimSpace(qc.cand.HeadSHA)),
			PRTitle: strings.TrimSpace(qc.cand.PRTitle), PRAuthor: strings.TrimSpace(qc.cand.PRAuthor),
			PRURL: strings.TrimSpace(qc.cand.PRURL), Position: pos,
			WaitMs: waitMsFrom(qc.enqueuedAt, qc.enqueuedAtMs, nowMs), EtaMs: etaMs,
			WaitReason: waitReason, Source: qc.source, Priority: qc.priority,
			PriorityOverride: qc.priorityOverride, PinnedTop: qc.pinnedTop, PinSeq: qc.pinSeq,
			EnqueueSeq: qc.seq, Mode: mode, Force: qc.cand.Force,
			ForceRetry: qc.cand.ForceRetryFailed || m.inQueuedForce[recID], EnqueuedAt: qc.enqueuedAt,
			SyncIndeterminate: m.isIndeterminateQueueIDLocked(recID),
		})
	}
	for _, qc := range blockedOrdered {
		recID := qc.recID
		if recID == "" {
			recID = candidateRecordID(qc.cand)
		}
		forceRetry := qc.cand.ForceRetryFailed || m.inQueuedForce[recID]
		mode := m.effectiveDisplayModeLocked(recID, qc.cand, forceRetry, existingRecs, now)
		waitReason := "queue_mutation_in_progress"
		if len(m.inFlightPermits[recID]) > 0 {
			waitReason = "active_run_in_flight"
		}
		normRepo := NormalizeRepoPattern(qc.cand.Repo)
		if normRepo == "" {
			normRepo = qc.cand.Repo
		}
		queued = append(queued, QueueEntrySnapshot{
			ID: recID, Repo: normRepo, PRNumber: qc.cand.PRNumber,
			HeadSHA: strings.ToLower(strings.TrimSpace(qc.cand.HeadSHA)),
			PRTitle: strings.TrimSpace(qc.cand.PRTitle), PRAuthor: strings.TrimSpace(qc.cand.PRAuthor),
			PRURL: strings.TrimSpace(qc.cand.PRURL), Position: len(queued) + 1,
			WaitMs: waitMsFrom(qc.enqueuedAt, qc.enqueuedAtMs, nowMs), EtaMs: 0,
			WaitReason: waitReason, Source: qc.source, Priority: qc.priority,
			PriorityOverride: qc.priorityOverride, PinnedTop: qc.pinnedTop, PinSeq: qc.pinSeq,
			EnqueueSeq: qc.seq, Mode: mode, Force: qc.cand.Force,
			ForceRetry: qc.cand.ForceRetryFailed || m.inQueuedForce[recID], EnqueuedAt: qc.enqueuedAt,
			SyncIndeterminate: m.isIndeterminateQueueIDLocked(recID),
		})
	}

	if len(m.retryTimers) > 0 || len(m.inFlightRetryCands) > 0 {
		type retrySnap struct {
			id             string
			seq            uint64
			fireAt         time.Time
			allowUnclaimed bool
			cand           PRCandidate
			enqueuedAt     int64
			enqueuedAtMs   int64
		}
		retries := make([]retrySnap, 0, len(m.retryTimers)+len(m.inFlightRetryCands))
		seenRetries := make(map[string]struct{}, len(m.retryTimers)+len(m.inFlightRetryCands))
		for id, e := range m.retryTimers {
			if e != nil {
				seenRetries[id] = struct{}{}
				retries = append(retries, retrySnap{
					id:             id,
					seq:            e.seq,
					fireAt:         e.fireAt,
					allowUnclaimed: e.allowUnclaimed,
					cand:           e.cand,
					enqueuedAt:     e.enqueuedAt,
					enqueuedAtMs:   e.enqueuedAtMs,
				})
			}
		}
		for id, ir := range m.inFlightRetryCands {
			if _, exists := seenRetries[id]; exists {
				continue
			}
			if _, queued := m.inQueued[id]; queued {
				continue
			}
			if _, qDef := m.quotaDeferredModes[id]; qDef {
				continue
			}
			if m.isRunningLocked(id) {
				continue
			}
			seenRetries[id] = struct{}{}
			retries = append(retries, retrySnap{
				id:             id,
				seq:            ir.seq,
				fireAt:         ir.fireAt,
				allowUnclaimed: ir.allowUnclaimed,
				cand:           ir.cand,
				enqueuedAt:     ir.enqueuedAt,
				enqueuedAtMs:   ir.enqueuedAtMs,
			})
		}
		sort.Slice(retries, func(i, j int) bool {
			if !retries[i].fireAt.Equal(retries[j].fireAt) {
				return retries[i].fireAt.Before(retries[j].fireAt)
			}
			if retries[i].seq != retries[j].seq {
				return retries[i].seq < retries[j].seq
			}
			return retries[i].id < retries[j].id
		})
		for _, ri := range retries {
			normRepo := NormalizeRepoPattern(ri.cand.Repo)
			if normRepo == "" {
				normRepo = ri.cand.Repo
			}
			prio := m.repoPriorityLocked(normRepo)
			if ri.cand.retryMeta.priorityOverride && ri.cand.retryMeta.priority != "" {
				prio = ri.cand.retryMeta.priority
			}
			enqSeq := ri.cand.retryMeta.enqueueSeq
			if enqSeq == 0 {
				enqSeq = ri.cand.persistedRetrySeq
			}
			mode := m.effectiveDisplayModeLocked(ri.id, ri.cand, ri.cand.ForceRetryFailed, existingRecs, now)
			deferredUntil := int64(0)
			etaMs := int64(0)
			if !ri.fireAt.IsZero() {
				deferredUntil = ri.fireAt.Unix()
				etaMs = max(int64(0), ri.fireAt.Sub(now).Milliseconds())
			}
			queued = append(queued, QueueEntrySnapshot{
				ID: ri.id, Repo: normRepo, PRNumber: ri.cand.PRNumber,
				HeadSHA: strings.ToLower(strings.TrimSpace(ri.cand.HeadSHA)),
				PRTitle: strings.TrimSpace(ri.cand.PRTitle), PRAuthor: strings.TrimSpace(ri.cand.PRAuthor),
				PRURL: strings.TrimSpace(ri.cand.PRURL), Position: len(queued) + 1,
				WaitMs:            waitMsFrom(ri.enqueuedAt, ri.enqueuedAtMs, nowMs),
				EtaMs:             etaMs,
				WaitReason:        "retry_backoff",
				Source:            "retry",
				Priority:          prio,
				PriorityOverride:  ri.cand.retryMeta.priorityOverride,
				PinnedTop:         ri.cand.retryMeta.pinnedTop,
				PinSeq:            ri.cand.retryMeta.pinSeq,
				EnqueueSeq:        enqSeq,
				Mode:              mode,
				Force:             ri.cand.Force,
				ForceRetry:        ri.cand.ForceRetryFailed,
				DeferredUntil:     deferredUntil,
				EnqueuedAt:        ri.enqueuedAt,
				SyncIndeterminate: m.isIndeterminateQueueIDLocked(ri.id),
			})
		}
	}

	overflow, omittedCount, truncated := m.overflowRetryEntriesLocked(now, persistedQueueItems, failedRecs, failedScanErr, existingRecs)
	if len(overflow) > 0 {
		for i := range overflow {
			overflow[i].Position = len(queued) + 1
			queued = append(queued, overflow[i])
		}
		counts.DeferredCount += len(overflow)
	}
	if omittedCount > 0 {
		counts.DeferredOmittedCount = omittedCount
		counts.DeferredTruncated = true
		counts.DeferredCount += omittedCount
	} else if truncated {
		counts.DeferredTruncated = true
	}

	var indeterminate []QueueEntrySnapshot
	if len(indeterminateQueueItems) > 0 {
		liveSeen := make(map[string]struct{}, len(running)+len(queued)+len(m.inFlightPermits))
		for _, e := range running {
			liveSeen[e.ID] = struct{}{}
		}
		for _, e := range queued {
			liveSeen[e.ID] = struct{}{}
		}
		for id, permits := range m.inFlightPermits {
			if len(permits) > 0 {
				liveSeen[id] = struct{}{}
			}
		}
		indetSeen := make(map[string]struct{}, len(indeterminateQueueItems))
		for _, item := range indeterminateQueueItems {
			normRepo := NormalizeRepoPattern(item.Repo)
			if isMalformedPersistedQueueItem(item) {
				continue
			}
			recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
			if _, exists := liveSeen[recID]; exists {
				continue
			}
			if _, exists := indetSeen[recID]; exists {
				continue
			}
			indetSeen[recID] = struct{}{}
			prio := m.repoPriorityLocked(normRepo)
			if item.PriorityOverride {
				if normPrio, pErr := normalizeReviewPriority(item.Priority); pErr == nil {
					prio = normPrio
				}
			}
			rec, hasRec := existingRecs[recID]
			effectiveForceRetry := item.ForceRetryFailed && !(item.EnqueueSeq > 0 && hasRec && rec.ConsumedForceEnqueueSeq >= item.EnqueueSeq)
			mode := strings.ToLower(strings.TrimSpace(item.Mode))
			if mode == "" {
				mode = m.cfg.EffectiveMode()
				if hasRec && recordAppliesRestrictiveMode(rec, item.IsDraft, effectiveForceRetry, now) {
					mode = MoreRestrictiveReviewMode(mode, rec.Mode)
				}
			}
			indeterminate = append(indeterminate, QueueEntrySnapshot{
				ID:                recID,
				Repo:              normRepo,
				PRNumber:          item.PRNumber,
				HeadSHA:           strings.ToLower(strings.TrimSpace(item.HeadSHA)),
				PRTitle:           strings.TrimSpace(item.PRTitle),
				PRAuthor:          strings.TrimSpace(item.PRAuthor),
				PRURL:             strings.TrimSpace(item.PRURL),
				WaitMs:            waitMsFrom(item.EnqueuedAt, 0, nowMs),
				WaitReason:        "store_sync_indeterminate",
				Source:            strings.ToLower(strings.TrimSpace(item.Source)),
				Priority:          prio,
				PriorityOverride:  item.PriorityOverride,
				PinnedTop:         item.PinnedTop,
				PinSeq:            item.PinSeq,
				EnqueueSeq:        item.EnqueueSeq,
				Mode:              mode,
				Force:             item.Force,
				ForceRetry:        effectiveForceRetry,
				DeferredUntil:     item.DeferredUntil,
				EnqueuedAt:        item.EnqueuedAt,
				SyncIndeterminate: true,
			})
		}
		if len(indeterminate) > 1 {
			sort.Slice(indeterminate, func(i, j int) bool {
				if indeterminate[i].EnqueueSeq != indeterminate[j].EnqueueSeq {
					return indeterminate[i].EnqueueSeq < indeterminate[j].EnqueueSeq
				}
				return indeterminate[i].ID < indeterminate[j].ID
			})
		}
	}

	var parked []QueueEntrySnapshot
	if len(parkedQueueItems) > 0 && len(m.parkedCredQueueIDs) > 0 {
		liveSeen := make(map[string]struct{}, len(running)+len(m.inFlightPermits)+len(queued)+len(indeterminate))
		for _, r := range running {
			liveSeen[r.ID] = struct{}{}
		}
		for id, permits := range m.inFlightPermits {
			if len(permits) > 0 {
				liveSeen[id] = struct{}{}
			}
		}
		for _, q := range queued {
			liveSeen[q.ID] = struct{}{}
		}
		for _, ind := range indeterminate {
			liveSeen[ind.ID] = struct{}{}
		}
		parkedSeen := make(map[string]struct{}, len(parkedQueueItems))
		for _, item := range parkedQueueItems {
			if _, stillParked := m.parkedCredQueueIDs[item.ID]; !stillParked {
				continue
			}
			normRepo := NormalizeRepoPattern(item.Repo)
			if isMalformedPersistedQueueItem(item) {
				continue
			}
			recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
			if _, exists := liveSeen[recID]; exists {
				continue
			}
			if _, exists := parkedSeen[recID]; exists {
				continue
			}
			parkedSeen[recID] = struct{}{}
			prio := m.repoPriorityLocked(normRepo)
			if item.PriorityOverride {
				if normPrio, pErr := normalizeReviewPriority(item.Priority); pErr == nil {
					prio = normPrio
				}
			}
			rec, hasRec := existingRecs[recID]
			effectiveForceRetry := item.ForceRetryFailed && !(item.EnqueueSeq > 0 && hasRec && rec.ConsumedForceEnqueueSeq >= item.EnqueueSeq)
			mode := strings.ToLower(strings.TrimSpace(item.Mode))
			if mode == "" {
				mode = m.cfg.EffectiveMode()
				if hasRec && recordAppliesRestrictiveMode(rec, item.IsDraft, effectiveForceRetry, now) {
					mode = MoreRestrictiveReviewMode(mode, rec.Mode)
				}
			}
			parked = append(parked, QueueEntrySnapshot{
				ID:               recID,
				Repo:             normRepo,
				PRNumber:         item.PRNumber,
				HeadSHA:          strings.ToLower(strings.TrimSpace(item.HeadSHA)),
				PRTitle:          strings.TrimSpace(item.PRTitle),
				PRAuthor:         strings.TrimSpace(item.PRAuthor),
				PRURL:            strings.TrimSpace(item.PRURL),
				WaitMs:           waitMsFrom(item.EnqueuedAt, 0, nowMs),
				WaitReason:       "credential_blocked",
				Source:           strings.ToLower(strings.TrimSpace(item.Source)),
				Priority:         prio,
				PriorityOverride: item.PriorityOverride,
				PinnedTop:        item.PinnedTop,
				PinSeq:           item.PinSeq,
				EnqueueSeq:       item.EnqueueSeq,
				Mode:             mode,
				Force:            item.Force,
				ForceRetry:       effectiveForceRetry,
				EnqueuedAt:       item.EnqueuedAt,
			})
		}
		if len(parked) > 1 {
			sort.Slice(parked, func(i, j int) bool {
				if parked[i].EnqueueSeq != parked[j].EnqueueSeq {
					return parked[i].EnqueueSeq < parked[j].EnqueueSeq
				}
				return parked[i].ID < parked[j].ID
			})
		}
	}
	if m.store != nil {
		counts.ParkedCount = len(parked)
		counts.IndeterminateCount = len(indeterminate)
	} else {
		counts.ParkedCount = m.parkedUnqueuedCountLocked("")
		counts.IndeterminateCount = m.indeterminateUnqueuedCountLocked("")
	}

	return QueueSnapshotResult{
		Paused: m.queuePaused, PauseSyncIndeterminate: m.pauseSyncIndeterminate,
		QuotaPaused: quotaPaused, QuotaCooldownUntil: quotaUntilISO,
		LastQuotaError: m.lastQuotaError, MaxConcurrency: m.maxConcurrency,
		LowMaxConcurrency: m.lowMaxConcurrency, QueueCap: m.queueCap, LowPendingCap: m.queueCap,
		RunningCount: len(running), RunningLow: m.lowInFlight,
		WaitP50Ms: p50, WaitP95Ms: p95, WaitSampleCount: sampleCount,
		Running: running, Queued: queued, Parked: parked, Indeterminate: indeterminate, Counts: counts,
	}
}

func (m *Manager) isIndeterminateQueueIDLocked(recID string) bool {
	if m == nil || recID == "" || len(m.indeterminateQueueIDs) == 0 {
		return false
	}
	_, ok := m.indeterminateQueueIDs[recID]
	return ok
}

// indeterminateUnqueuedCountLocked counts distinct IDs in indeterminateQueueIDs
// that are not already occupying a live pending or quota-deferred slot, so
// repeated durability-sync failures for distinct PR heads cannot bypass queueCap.
func (m *Manager) indeterminateUnqueuedCountLocked(excludeID string) int {
	if m == nil || len(m.indeterminateQueueIDs) == 0 {
		return 0
	}
	n := 0
	for id := range m.indeterminateQueueIDs {
		if id == excludeID {
			continue
		}
		if _, inQ := m.inQueued[id]; inQ {
			continue
		}
		if _, inDef := m.quotaDeferredModes[id]; inDef {
			continue
		}
		if len(m.inFlightPermits[id]) > 0 {
			continue
		}
		if e, armed := m.retryTimers[id]; armed && e != nil {
			continue
		}
		if _, inRetry := m.inFlightRetryCands[id]; inRetry {
			continue
		}
		if _, inOrphan := m.orphanedDeferrals[id]; inOrphan {
			continue
		}
		n++
	}
	return n
}

func (m *Manager) isParkedIDActiveLocked(id string) bool {
	if _, inQ := m.inQueued[id]; inQ {
		return true
	}
	if _, inDef := m.quotaDeferredModes[id]; inDef {
		return true
	}
	if _, inIndet := m.indeterminateQueueIDs[id]; inIndet {
		return true
	}
	if len(m.inFlightPermits[id]) > 0 {
		return true
	}
	if e, armed := m.retryTimers[id]; armed && e != nil {
		return true
	}
	if _, inRetry := m.inFlightRetryCands[id]; inRetry {
		return true
	}
	if _, inOrphan := m.orphanedDeferrals[id]; inOrphan {
		return true
	}
	return false
}

// parkedUnqueuedCountForTierLocked counts distinct credential-blocked queue
// rows parked outside the live queue in the requested priority tier (lowTier
// selects ReviewPriorityLow; !lowTier selects high/normal) so parked rows in
// one tier never consume capacity in the other tier while keeping each tier's
// retained backlog bounded by queueCap.
func (m *Manager) parkedUnqueuedCountForTierLocked(lowTier bool, excludeID string) int {
	if m == nil || len(m.parkedCredQueueIDs) == 0 {
		return 0
	}
	n := 0
	for id, meta := range m.parkedCredQueueIDs {
		if id == excludeID {
			continue
		}
		prio := meta.priority
		if !meta.priorityOverride {
			prio = m.repoPriorityLocked(meta.repo)
		}
		if (prio == ReviewPriorityLow) != lowTier {
			continue
		}
		if m.isParkedIDActiveLocked(id) {
			continue
		}
		n++
	}
	return n
}

// parkedUnqueuedCountLocked counts distinct credential-blocked queue rows parked
// outside the live queue across all priority tiers.
func (m *Manager) parkedUnqueuedCountLocked(excludeID string) int {
	if m == nil || len(m.parkedCredQueueIDs) == 0 {
		return 0
	}
	n := 0
	for id := range m.parkedCredQueueIDs {
		if id == excludeID {
			continue
		}
		if m.isParkedIDActiveLocked(id) {
			continue
		}
		n++
	}
	return n
}

func (m *Manager) isLiveInTierLocked(id string, lowTier bool) bool {
	if ptr := m.findPendingEntryPtrLocked(id); ptr != nil {
		return (ptr.priority == ReviewPriorityLow) == lowTier
	}
	if _, inDef := m.quotaDeferredModes[id]; inDef {
		for i := range m.quotaDeferred {
			if candidateRecordID(m.quotaDeferred[i]) == id {
				return (m.quotaDeferredPriorityLocked(m.quotaDeferred[i], id) == ReviewPriorityLow) == lowTier
			}
		}
	}
	return false
}

// indeterminateTierReserveCountLocked counts live queued/quota-deferred entries
// whose cross-tier SetQueuePriority write returned ErrQueueSyncIndeterminate
// and therefore reserve a slot in the attempted destination tier until their
// stored priority is reconciled or the entry leaves the queue.
func (m *Manager) indeterminateTierReserveCountLocked(lowTier bool, excludeID string) int {
	if m == nil || len(m.indeterminateTierReserves) == 0 {
		return 0
	}
	n := 0
	for id, targetPrio := range m.indeterminateTierReserves {
		if id == excludeID {
			continue
		}
		if (targetPrio == ReviewPriorityLow) != lowTier {
			continue
		}
		if _, stillIndet := m.indeterminateQueueIDs[id]; !stillIndet {
			continue
		}
		_, inQ := m.inQueued[id]
		_, inDef := m.quotaDeferredModes[id]
		if !inQ && !inDef {
			// Unqueued indeterminate entries are already counted by indeterminateUnqueuedCountLocked.
			continue
		}
		if m.isLiveInTierLocked(id, lowTier) {
			continue
		}
		n++
	}
	return n
}

// tierOccupiedCountLocked computes the total retained backlog occupancy for
// lowTier (ReviewPriorityLow) or non-low (high/normal), counting live queued
// entries, unqueued indeterminate writes, parked credential-blocked rows in
// that tier, and cross-tier indeterminate priority reservations targeting that tier.
func (m *Manager) tierOccupiedCountLocked(lowTier bool, excludeID string) int {
	base := m.queuedNonLowCountLocked()
	if lowTier {
		base = m.queuedLowCountLocked()
	}
	return base +
		m.indeterminateUnqueuedCountLocked(excludeID) +
		m.parkedUnqueuedCountForTierLocked(lowTier, excludeID) +
		m.indeterminateTierReserveCountLocked(lowTier, excludeID)
}

// markIndeterminateQueueID annotates recID as having an unconfirmed durability
// sync so QueueSnapshot exposes the uncertainty until the caller retries,
// cancels, or restarts. Consumer-side durability recovery/rollback loops are
// intentionally kept upstream in tree-db/treedb (AGENTS.md, #1093).
func (m *Manager) markIndeterminateQueueID(recID string) {
	if m == nil || recID == "" {
		return
	}
	m.mu.Lock()
	if m.indeterminateQueueIDs == nil {
		m.indeterminateQueueIDs = make(map[string]struct{})
	}
	m.indeterminateQueueIDs[recID] = struct{}{}
	m.mu.Unlock()
}

func (m *Manager) markIndeterminateQueueTier(recID string, targetPrio ReviewPriority) {
	if m == nil || recID == "" {
		return
	}
	m.mu.Lock()
	if m.indeterminateQueueIDs == nil {
		m.indeterminateQueueIDs = make(map[string]struct{})
	}
	m.indeterminateQueueIDs[recID] = struct{}{}
	if m.indeterminateTierReserves == nil {
		m.indeterminateTierReserves = make(map[string]ReviewPriority)
	}
	m.indeterminateTierReserves[recID] = targetPrio
	m.mu.Unlock()
}

func (m *Manager) clearIndeterminateQueueIDLocked(recID string) {
	delete(m.indeterminateQueueIDs, recID)
	delete(m.indeterminateTierReserves, recID)
}

func (m *Manager) queueEntrySnapshotLocked(recID string, now time.Time, existingRecs map[string]ReviewRecord) (QueueEntrySnapshot, bool) {
	for _, e := range m.buildQueueSnapshotLocked(now, nil, nil, false, nil, nil, existingRecs).Queued {
		if e.ID == recID {
			return e, true
		}
	}
	return QueueEntrySnapshot{}, false
}

// QueueSnapshot returns the full live queue snapshot (running reviews,
// prioritized queued items, retry-backoff items, overflowed persisted retries,
// wait percentiles, and counts).
func (m *Manager) QueueSnapshot() QueueSnapshotResult {
	if m == nil {
		return QueueSnapshotResult{Running: []RunningEntrySnapshot{}, Queued: []QueueEntrySnapshot{}}
	}
	persistedItems, failedRecs, failedScanErr, indeterminateItems, parkedItems, existingRecs := m.loadSnapshotStoreInputs()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buildQueueSnapshotLocked(m.now(), persistedItems, failedRecs, failedScanErr, indeterminateItems, parkedItems, existingRecs)
}

// QueueMatchesForPR returns all queued entries matching prNumber (and normalized
// repoFilter when non-empty). Always returns a non-nil slice.
func (m *Manager) QueueMatchesForPR(repoFilter string, prNumber int) []QueueEntrySnapshot {
	matches := []QueueEntrySnapshot{}
	if m == nil || prNumber <= 0 {
		return matches
	}
	rawRepo := strings.TrimSpace(repoFilter)
	normFilter := NormalizeRepoPattern(rawRepo)
	if rawRepo != "" && normFilter == "" {
		return matches
	}
	for _, entry := range m.QueueSnapshot().Queued {
		if entry.PRNumber == prNumber && (normFilter == "" || strings.EqualFold(NormalizeRepoPattern(entry.Repo), normFilter)) {
			matches = append(matches, entry)
		}
	}
	return matches
}

// QueuePaused reports whether operator queue dispatch is currently paused.
func (m *Manager) QueuePaused() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	paused := m.queuePaused
	m.mu.Unlock()
	return paused
}

// SetQueuePaused durably pauses or resumes dispatch of queued reviews.
func (m *Manager) SetQueuePaused(paused bool) error {
	if m == nil {
		return ErrStoreClosed
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return ErrStoreClosed
	}
	needRetryHydrate := !paused && m.hydrationFailed && m.store != nil
	m.mu.Unlock()

	var (
		hydratedItems        []QueueItem
		hydratedCorruptIDs   []string
		hydratedExistingRecs map[string]ReviewRecord
	)
	if needRetryHydrate {
		items, corruptIDs, err := m.store.ListQueueItemsTolerant()
		if err != nil {
			return err
		}
		hydratedItems = items
		hydratedCorruptIDs = corruptIDs
		hydratedExistingRecs = m.loadHydrationExistingRecords(items)
	}

	if m.store != nil {
		if err := m.store.SetQueuePaused(paused); err != nil {
			if errors.Is(err, ErrQueueSyncIndeterminate) {
				m.mu.Lock()
				m.pauseSyncIndeterminate = true
				m.mu.Unlock()
			}
			return err
		}
	}

	var (
		deferredRetries []QueueItem
		invalidIDs      []string
	)
	m.mu.Lock()
	if needRetryHydrate {
		deferredRetries, invalidIDs = m.hydrateQueueItemsLocked(hydratedItems, hydratedExistingRecs)
		m.hydrationFailed = false
	}
	m.queuePaused = paused
	m.pauseSyncIndeterminate = false
	if paused {
		for _, tier := range []*[]queuedCandidate{&m.pendingPinned, &m.pendingHigh, &m.pendingNormal, &m.pendingLow} {
			s := *tier
			for i := range s {
				s[i].cand.waitedWhilePaused = true
			}
		}
		for i := range m.quotaDeferred {
			m.quotaDeferred[i].waitedWhilePaused = true
		}
	}
	if !paused && !m.closed {
		m.notifyQuotaWaitersLocked()
	}
	m.mu.Unlock()
	if len(hydratedCorruptIDs) > 0 {
		invalidIDs = append(invalidIDs, hydratedCorruptIDs...)
	}
	if len(invalidIDs) > 0 {
		m.discardMalformedPersistedQueueItems(invalidIDs)
	}
	if len(deferredRetries) > 0 {
		m.armHydratedDeferredRetries(deferredRetries)
	}
	return nil
}

func (m *Manager) findLiveQueuedItemLocked(recID string) (QueueItem, bool, bool) {
	nowUnix := m.now().Unix()
	for _, slice := range [][]queuedCandidate{m.pendingPinned, m.pendingHigh, m.pendingNormal, m.pendingLow} {
		for _, qc := range slice {
			if qc.recID == recID {
				cand := qc.cand
				if m.inQueuedForce[recID] {
					cand.ForceRetryFailed = true
				}
				return buildQueueItemFromCandidate(cand, recID, qc.priority, qc.priorityOverride, qc.pinnedTop, qc.pinSeq, qc.seq, qc.source, qc.enqueuedAt, nowUnix), true, false
			}
		}
	}
	for _, cand := range m.quotaDeferred {
		if candidateRecordID(cand) == recID {
			if m.inQueuedForce[recID] {
				cand.ForceRetryFailed = true
			}
			meta := m.quotaDeferredMeta[recID]
			return buildQueueItemFromCandidate(cand, recID, m.quotaDeferredPriorityLocked(cand, recID), meta.priorityOverride, meta.pinnedTop, meta.pinSeq, meta.enqueueSeq, meta.source, meta.enqueuedAt, nowUnix), true, true
		}
	}
	return QueueItem{}, false, false
}

func (m *Manager) isMutatingQueueIDLocked(recID string) bool {
	if recID == "" || len(m.mutatingQueueIDs) == 0 {
		return false
	}
	_, ok := m.mutatingQueueIDs[recID]
	return ok
}

func (m *Manager) releaseMutatingQueueID(recID string) {
	if recID == "" {
		return
	}
	m.mu.Lock()
	if len(m.mutatingQueueIDs) > 0 {
		delete(m.mutatingQueueIDs, recID)
	}
	if !m.closed {
		m.notifyQuotaWaitersLocked()
	}
	m.mu.Unlock()
}

func (m *Manager) precheckQueueMutation(recID string) (QueueItem, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		return QueueItem{}, false, ErrStoreClosed
	}
	if m.isRunningLocked(recID) {
		return QueueItem{}, false, ErrQueueItemRunning
	}
	item, found, inQuotaDeferred := m.findLiveQueuedItemLocked(recID)
	if !found {
		return QueueItem{}, false, ErrQueueItemNotFound
	}
	if m.mutatingQueueIDs == nil {
		m.mutatingQueueIDs = make(map[string]struct{})
	}
	m.mutatingQueueIDs[recID] = struct{}{}
	return item, inQuotaDeferred, nil
}

func (m *Manager) mapStoreNotFoundErr(recID string, err error) error {
	if errors.Is(err, ErrQueueItemNotFound) {
		m.mu.Lock()
		running := m.isRunningLocked(recID)
		m.mu.Unlock()
		if running {
			return ErrQueueItemRunning
		}
	}
	return err
}

func removeQueuedByID(slice *[]queuedCandidate, recID string) (queuedCandidate, bool) {
	s := *slice
	for i := range s {
		if s[i].recID == recID {
			item := s[i]
			copy(s[i:], s[i+1:])
			s[len(s)-1] = queuedCandidate{}
			*slice = s[:len(s)-1]
			return item, true
		}
	}
	return queuedCandidate{}, false
}

func effectiveStoredQueueForceRetry(item QueueItem, rec ReviewRecord, hasRec bool) bool {
	return item.ForceRetryFailed && !(item.EnqueueSeq > 0 && hasRec && rec.ConsumedForceEnqueueSeq >= item.EnqueueSeq)
}

// reconcileLiveEntryFromStoredLocked synchronizes a live pending or
// quota-deferred entry in memory with the authoritative persisted QueueItem
// returned by a durable store mutation (MoveToTop, SetQueuePriority, or
// duplicate force-upgrade) before clearing SyncIndeterminate.
func (m *Manager) reconcileLiveEntryFromStoredLocked(recID string, stored QueueItem, effectiveStoredForceRetry bool) bool {
	if m == nil || recID == "" {
		return false
	}
	if stored.PinSeq > m.pinSeq {
		m.pinSeq = stored.PinSeq
	}
	if stored.EnqueueSeq > m.enqueueSeq {
		m.enqueueSeq = stored.EnqueueSeq
	}
	normRepo := NormalizeRepoPattern(stored.Repo)
	storedPrio := m.repoPriorityLocked(normRepo)
	if stored.PriorityOverride {
		if normPrio, pErr := normalizeReviewPriority(stored.Priority); pErr == nil {
			storedPrio = normPrio
		}
	}

	applyStoredToQueued := func(item *queuedCandidate) {
		item.priority = storedPrio
		item.priorityOverride = stored.PriorityOverride
		item.pinnedTop = stored.PinnedTop
		if stored.PinnedTop {
			if stored.PinSeq > item.pinSeq {
				item.pinSeq = stored.PinSeq
			}
		} else {
			item.pinSeq = 0
		}
		if stored.EnqueueSeq > 0 {
			item.seq = stored.EnqueueSeq
		}
		item.cand.Force = item.cand.Force || stored.Force
		item.cand.ForceRetryFailed = item.cand.ForceRetryFailed || effectiveStoredForceRetry
		if item.cand.ForceRetryFailed {
			if _, stillInQ := m.inQueued[recID]; stillInQ {
				if m.inQueuedForce == nil {
					m.inQueuedForce = make(map[string]bool)
				}
				m.inQueuedForce[recID] = true
			}
		}
	}

	for _, tier := range []*[]queuedCandidate{&m.pendingPinned, &m.pendingHigh, &m.pendingNormal, &m.pendingLow} {
		if item, ok := removeQueuedByID(tier, recID); ok {
			applyStoredToQueued(&item)
			if item.pinnedTop {
				m.pendingPinned = append(m.pendingPinned, item)
			} else {
				m.enqueuePendingLocked(item, item.priority)
			}
			sortPinnedCandidates(m.pendingPinned)
			sortQueuedTierBySeq(m.pendingHigh)
			sortQueuedTierBySeq(m.pendingNormal)
			sortQueuedTierBySeq(m.pendingLow)
			return true
		}
	}

	for i := range m.quotaDeferred {
		if candidateRecordID(m.quotaDeferred[i]) == recID {
			meta := m.quotaDeferredMeta[recID]
			meta.priority = storedPrio
			meta.priorityOverride = stored.PriorityOverride
			meta.pinnedTop = stored.PinnedTop
			if stored.PinnedTop {
				if stored.PinSeq > meta.pinSeq {
					meta.pinSeq = stored.PinSeq
				}
			} else {
				meta.pinSeq = 0
			}
			seqChanged := false
			if stored.EnqueueSeq > 0 && meta.enqueueSeq != stored.EnqueueSeq {
				meta.enqueueSeq = stored.EnqueueSeq
				seqChanged = true
			}
			m.quotaDeferredMeta[recID] = meta
			m.quotaDeferred[i].Force = m.quotaDeferred[i].Force || stored.Force
			m.quotaDeferred[i].ForceRetryFailed = m.quotaDeferred[i].ForceRetryFailed || effectiveStoredForceRetry
			if m.quotaDeferred[i].ForceRetryFailed {
				if _, stillDef := m.quotaDeferredModes[recID]; stillDef {
					if m.inQueuedForce == nil {
						m.inQueuedForce = make(map[string]bool)
					}
					m.inQueuedForce[recID] = true
				}
			}
			if seqChanged && len(m.quotaDeferred) > 1 {
				sort.SliceStable(m.quotaDeferred, func(a, b int) bool {
					idA := candidateRecordID(m.quotaDeferred[a])
					idB := candidateRecordID(m.quotaDeferred[b])
					seqA := m.quotaDeferredMeta[idA].enqueueSeq
					seqB := m.quotaDeferredMeta[idB].enqueueSeq
					if seqA != seqB {
						return seqA < seqB
					}
					return idA < idB
				})
			}
			return true
		}
	}
	return false
}

// MoveToTop pins a queued review to Position 1 (LIFO among pinned items) and
// exempts it from the low-priority concurrency cap.
func (m *Manager) MoveToTop(recID string) (QueueEntrySnapshot, error) {
	if m == nil {
		return QueueEntrySnapshot{}, ErrStoreClosed
	}
	recID = strings.TrimSpace(recID)
	if recID == "" {
		return QueueEntrySnapshot{}, ErrQueueItemNotFound
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	qItem, inQuotaDeferred, err := m.precheckQueueMutation(recID)
	if err != nil {
		return QueueEntrySnapshot{}, err
	}
	defer m.releaseMutatingQueueID(recID)
	var (
		newPinSeq  uint64
		storedItem QueueItem
		hasStored  bool
	)
	if m.store != nil {
		m.mu.Lock()
		_, isIndet := m.indeterminateQueueIDs[recID]
		m.mu.Unlock()
		expectedSeq := qItem.EnqueueSeq
		if isIndet {
			if cur, ok, gErr := m.store.GetQueueItem(recID); gErr == nil && ok && !cur.IsPersistedRetry && cur.EnqueueSeq >= qItem.EnqueueSeq {
				expectedSeq = cur.EnqueueSeq
			}
		}
		updated, err := m.store.PromoteQueueItemTopIfSeq(recID, expectedSeq)
		if errors.Is(err, ErrQueueItemNotFound) && inQuotaDeferred {
			qItem.PinnedTop = true
			updated, _, err = m.store.UpsertQueueItemWithOptions(qItem, QueueUpsertOptions{
				RequireAbsent:  true,
				AllocatePinSeq: true,
			})
		}
		if err != nil {
			if errors.Is(err, ErrQueueSyncIndeterminate) {
				m.markIndeterminateQueueID(recID)
			}
			return QueueEntrySnapshot{}, m.mapStoreNotFoundErr(recID, err)
		}
		newPinSeq = updated.PinSeq
		storedItem = updated
		hasStored = true
	}
	var existingRecs map[string]ReviewRecord
	if m.store != nil {
		if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok {
			existingRecs = map[string]ReviewRecord{recID: rec}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked(recID) {
		return QueueEntrySnapshot{}, ErrQueueItemRunning
	}
	if m.store == nil {
		m.pinSeq++
		newPinSeq = m.pinSeq
	} else if newPinSeq > m.pinSeq {
		m.pinSeq = newPinSeq
	}

	updatedMem := false
	if hasStored {
		rec, hasRec := existingRecs[recID]
		updatedMem = m.reconcileLiveEntryFromStoredLocked(recID, storedItem, effectiveStoredQueueForceRetry(storedItem, rec, hasRec))
	} else {
		for i := range m.pendingPinned {
			if m.pendingPinned[i].recID == recID {
				m.pendingPinned[i].pinnedTop, m.pendingPinned[i].pinSeq = true, newPinSeq
				sortPinnedCandidates(m.pendingPinned)
				updatedMem = true
				break
			}
		}
		if !updatedMem {
			for _, tier := range []*[]queuedCandidate{&m.pendingHigh, &m.pendingNormal, &m.pendingLow} {
				if item, ok := removeQueuedByID(tier, recID); ok {
					item.pinnedTop, item.pinSeq = true, newPinSeq
					m.pendingPinned = append(m.pendingPinned, item)
					sortPinnedCandidates(m.pendingPinned)
					updatedMem = true
					break
				}
			}
		}
		if !updatedMem {
			for i := range m.quotaDeferred {
				if candidateRecordID(m.quotaDeferred[i]) == recID {
					meta := m.quotaDeferredMeta[recID]
					if meta.priority == "" {
						meta.priority = m.quotaDeferredPriorityLocked(m.quotaDeferred[i], recID)
					}
					meta.pinnedTop, meta.pinSeq = true, newPinSeq
					m.quotaDeferredMeta[recID] = meta
					updatedMem = true
					break
				}
			}
		}
	}
	if !updatedMem {
		return QueueEntrySnapshot{}, ErrQueueItemNotFound
	}
	delete(m.mutatingQueueIDs, recID)
	m.clearIndeterminateQueueIDLocked(recID)
	m.notifyQuotaWaitersLocked()
	entry, ok := m.queueEntrySnapshotLocked(recID, m.now(), existingRecs)
	if !ok {
		return QueueEntrySnapshot{}, ErrQueueItemNotFound
	}
	return entry, nil
}

// SetQueuePriority overrides the priority tier of a queued review durably.
func (m *Manager) SetQueuePriority(recID string, p ReviewPriority) (QueueEntrySnapshot, error) {
	if m == nil {
		return QueueEntrySnapshot{}, ErrStoreClosed
	}
	normPrio, err := normalizeReviewPriority(p)
	if err != nil {
		return QueueEntrySnapshot{}, err
	}
	recID = strings.TrimSpace(recID)
	if recID == "" {
		return QueueEntrySnapshot{}, ErrQueueItemNotFound
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	qItem, inQuotaDeferred, err := m.precheckQueueMutation(recID)
	if err != nil {
		return QueueEntrySnapshot{}, err
	}
	defer m.releaseMutatingQueueID(recID)
	crossesTier := (qItem.Priority == ReviewPriorityLow) != (normPrio == ReviewPriorityLow)
	if crossesTier {
		m.mu.Lock()
		isLow := normPrio == ReviewPriorityLow
		destFull := m.tierOccupiedCountLocked(isLow, recID) >= m.queueCap
		m.mu.Unlock()
		if destFull {
			return QueueEntrySnapshot{}, ErrQueueFull
		}
	}
	var (
		storedItem QueueItem
		hasStored  bool
	)
	if m.store != nil {
		m.mu.Lock()
		_, isIndet := m.indeterminateQueueIDs[recID]
		m.mu.Unlock()
		expectedSeq := qItem.EnqueueSeq
		if isIndet {
			if cur, ok, gErr := m.store.GetQueueItem(recID); gErr == nil && ok && !cur.IsPersistedRetry && cur.EnqueueSeq >= qItem.EnqueueSeq {
				expectedSeq = cur.EnqueueSeq
			}
		}
		updated, err := m.store.UpdateQueueItemPriorityIfSeq(recID, normPrio, true, expectedSeq)
		if errors.Is(err, ErrQueueItemNotFound) && inQuotaDeferred {
			qItem.Priority, qItem.PriorityOverride = normPrio, true
			updated, _, err = m.store.UpsertQueueItemWithOptions(qItem, QueueUpsertOptions{
				RequireAbsent: true,
			})
		}
		if err != nil {
			if errors.Is(err, ErrQueueSyncIndeterminate) {
				if crossesTier {
					m.markIndeterminateQueueTier(recID, normPrio)
				} else {
					m.markIndeterminateQueueID(recID)
				}
			}
			return QueueEntrySnapshot{}, m.mapStoreNotFoundErr(recID, err)
		}
		storedItem = updated
		hasStored = true
	}
	var existingRecs map[string]ReviewRecord
	if m.store != nil {
		if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok {
			existingRecs = map[string]ReviewRecord{recID: rec}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked(recID) {
		return QueueEntrySnapshot{}, ErrQueueItemRunning
	}
	if hasStored && storedItem.PinSeq > m.pinSeq {
		m.pinSeq = storedItem.PinSeq
	}

	updatedMem := false
	if hasStored {
		rec, hasRec := existingRecs[recID]
		updatedMem = m.reconcileLiveEntryFromStoredLocked(recID, storedItem, effectiveStoredQueueForceRetry(storedItem, rec, hasRec))
	} else {
		for i := range m.pendingPinned {
			if m.pendingPinned[i].recID == recID {
				m.pendingPinned[i].priority, m.pendingPinned[i].priorityOverride = normPrio, true
				sortPinnedCandidates(m.pendingPinned)
				updatedMem = true
				break
			}
		}
		if !updatedMem {
			for _, tier := range []*[]queuedCandidate{&m.pendingHigh, &m.pendingNormal, &m.pendingLow} {
				if item, ok := removeQueuedByID(tier, recID); ok {
					item.priority, item.priorityOverride = normPrio, true
					m.enqueuePendingLocked(item, normPrio)
					sortPinnedCandidates(m.pendingPinned)
					sortQueuedTierBySeq(m.pendingHigh)
					sortQueuedTierBySeq(m.pendingNormal)
					sortQueuedTierBySeq(m.pendingLow)
					updatedMem = true
					break
				}
			}
		}
		if !updatedMem {
			for i := range m.quotaDeferred {
				if candidateRecordID(m.quotaDeferred[i]) == recID {
					meta := m.quotaDeferredMeta[recID]
					meta.priority, meta.priorityOverride = normPrio, true
					m.quotaDeferredMeta[recID] = meta
					updatedMem = true
					break
				}
			}
		}
	}
	if !updatedMem {
		return QueueEntrySnapshot{}, ErrQueueItemNotFound
	}
	delete(m.mutatingQueueIDs, recID)
	m.clearIndeterminateQueueIDLocked(recID)
	m.notifyQuotaWaitersLocked()
	entry, ok := m.queueEntrySnapshotLocked(recID, m.now(), existingRecs)
	if !ok {
		return QueueEntrySnapshot{}, ErrQueueItemNotFound
	}
	return entry, nil
}

func resultUpdateFromRecord(rec ReviewRecord, status string, retryAfter int64, errMsg string, staleReclaimed bool) ResultUpdate {
	return ResultUpdate{
		ExpectedClaimToken:      rec.ClaimToken,
		Status:                  status,
		Mode:                    rec.Mode,
		Runner:                  rec.Runner,
		Provider:                rec.Provider,
		Model:                   rec.Model,
		Effort:                  rec.Effort,
		FollowupRounds:          rec.FollowupRounds,
		Turns:                   rec.Turns,
		ToolCalls:               rec.ToolCalls,
		FindingsCount:           rec.FindingsCount,
		InlineCount:             rec.InlineCount,
		RemovedCount:            rec.RemovedCount,
		Findings:                append([]ReviewFinding(nil), rec.Findings...),
		Summary:                 rec.Summary,
		ReportMarkdown:          rec.ReportMarkdown,
		PostedURL:               rec.PostedURL,
		GitHubReviewID:          rec.GitHubReviewID,
		GitHubCommentID:         rec.GitHubCommentID,
		InputTokens:             rec.InputTokens,
		OutputTokens:            rec.OutputTokens,
		CacheReadTokens:         rec.CacheReadTokens,
		ReasoningTokens:         rec.ReasoningTokens,
		DurationMs:              rec.DurationMs,
		TraceID:                 rec.TraceID,
		Error:                   errMsg,
		StaleReclaimed:          staleReclaimed,
		RetryCount:              rec.RetryCount,
		RetryAfter:              retryAfter,
		ConsumedForceEnqueueSeq: rec.ConsumedForceEnqueueSeq,
	}
}

// CancelQueued removes a pending review from the queue durably.
func (m *Manager) CancelQueued(recID string) error {
	if m == nil {
		return ErrStoreClosed
	}
	recID = strings.TrimSpace(recID)
	if recID == "" {
		return ErrQueueItemNotFound
	}
	var triggerRefill bool
	defer func() {
		if triggerRefill {
			m.refillRetryTimersFromStore()
		}
	}()
	m.mu.Lock()
	closedBeforeLock := m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
	runningBeforeLock := m.isRunningLocked(recID)
	m.mu.Unlock()
	if closedBeforeLock {
		return ErrStoreClosed
	}
	if runningBeforeLock {
		return ErrQueueItemRunning
	}
	unlockRecord := m.lockRecord(recID)
	defer unlockRecord()
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	qItem, _, err := m.precheckQueueMutation(recID)
	timerOnly := false
	persistedRetryOnly := false
	failedRecordRetryOnly := false
	if errors.Is(err, ErrQueueItemNotFound) {
		m.mu.Lock()
		if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
			m.mu.Unlock()
			return ErrStoreClosed
		}
		if m.isRunningLocked(recID) {
			m.mu.Unlock()
			return ErrQueueItemRunning
		}
		if rt, ok := m.retryTimers[recID]; ok && rt != nil {
			timerOnly = true
			prio := m.repoPriorityLocked(rt.cand.Repo)
			nowUnix := m.now().Unix()
			seq := rt.cand.persistedRetrySeq
			if seq == 0 {
				seq = rt.cand.retryMeta.enqueueSeq
			}
			qItem = buildQueueItemFromCandidate(rt.cand, recID, prio, false, false, 0, seq, "retry", rt.enqueuedAt, nowUnix)
			if m.mutatingQueueIDs == nil {
				m.mutatingQueueIDs = make(map[string]struct{})
			}
			m.mutatingQueueIDs[recID] = struct{}{}
			err = nil
		} else if od, ok := m.orphanedDeferrals[recID]; ok {
			timerOnly = true
			prio := m.repoPriorityLocked(od.cand.Repo)
			nowUnix := m.now().Unix()
			seq := od.enqueueSeq
			if seq == 0 {
				seq = od.cand.persistedRetrySeq
			}
			if seq == 0 {
				seq = od.cand.retryMeta.enqueueSeq
			}
			qItem = buildQueueItemFromCandidate(od.cand, recID, prio, false, false, 0, seq, "retry", nowUnix, nowUnix)
			if m.mutatingQueueIDs == nil {
				m.mutatingQueueIDs = make(map[string]struct{})
			}
			m.mutatingQueueIDs[recID] = struct{}{}
			err = nil
		} else if ir, ok := m.inFlightRetryCands[recID]; ok {
			timerOnly = true
			prio := m.repoPriorityLocked(ir.cand.Repo)
			nowUnix := m.now().Unix()
			seq := ir.cand.persistedRetrySeq
			if seq == 0 {
				seq = ir.cand.retryMeta.enqueueSeq
			}
			qItem = buildQueueItemFromCandidate(ir.cand, recID, prio, false, false, 0, seq, "retry", ir.enqueuedAt, nowUnix)
			if m.mutatingQueueIDs == nil {
				m.mutatingQueueIDs = make(map[string]struct{})
			}
			m.mutatingQueueIDs[recID] = struct{}{}
			err = nil
		}
		m.mu.Unlock()
	}
	if errors.Is(err, ErrQueueItemNotFound) && m.store != nil {
		cur, ok, gErr := m.store.GetQueueItem(recID)
		if gErr != nil {
			return gErr
		}
		if ok {
			m.mu.Lock()
			if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
				m.mu.Unlock()
				return ErrStoreClosed
			}
			if m.isRunningLocked(recID) {
				m.mu.Unlock()
				return ErrQueueItemRunning
			}
			persistedRetryOnly = true
			qItem = cur
			if m.mutatingQueueIDs == nil {
				m.mutatingQueueIDs = make(map[string]struct{})
			}
			m.mutatingQueueIDs[recID] = struct{}{}
			err = nil
			m.mu.Unlock()
		}
	}
	if errors.Is(err, ErrQueueItemNotFound) && m.store != nil {
		rec, foundRec, gErr := m.store.Get(recID)
		if gErr != nil {
			return gErr
		}
		if foundRec && rec.Status == StatusFailed && !rec.StaleReclaimed && rec.RetryAfter > 0 && rec.RetryCount <= maxInfraRetries {
			m.mu.Lock()
			if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
				m.mu.Unlock()
				return ErrStoreClosed
			}
			if m.isRunningLocked(recID) {
				m.mu.Unlock()
				return ErrQueueItemRunning
			}
			failedRecordRetryOnly = true
			timerOnly = true
			if m.mutatingQueueIDs == nil {
				m.mutatingQueueIDs = make(map[string]struct{})
			}
			m.mutatingQueueIDs[recID] = struct{}{}
			err = nil
			m.mu.Unlock()
		}
	}
	if err != nil {
		return err
	}
	defer m.releaseMutatingQueueID(recID)
	var deleteErr error
	if m.store != nil {
		prevItem := qItem
		hadPersistedRow := !timerOnly
		if !persistedRetryOnly {
			if cur, ok, gErr := m.store.GetQueueItem(recID); gErr == nil && ok {
				if failedRecordRetryOnly || (timerOnly && qItem.EnqueueSeq == 0 && !cur.IsPersistedRetry) {
					return fmt.Errorf("%w: id=%s unexpected concurrent queue row seq=%d", ErrQueueOwnershipMismatch, recID, cur.EnqueueSeq)
				}
				if qItem.EnqueueSeq > 0 && cur.EnqueueSeq != qItem.EnqueueSeq {
					return fmt.Errorf("%w: id=%s got_seq=%d want_seq=%d", ErrQueueOwnershipMismatch, recID, cur.EnqueueSeq, qItem.EnqueueSeq)
				}
				prevItem = cur
				hadPersistedRow = true
			} else if gErr != nil {
				return gErr
			}
		}
		existing, ok, gErr := m.store.Get(recID)
		if gErr != nil {
			return gErr
		}
		isCancelableFailed := ok && existing.Status == StatusFailed &&
			(existing.RetryAfter > 0 || IsReopenablePausedFailedRecord(existing) || IsCredentialBlockedFailedRecord(existing) || existing.StaleReclaimed)
		var (
			isOrphanedStaleRunning bool
			leaseTimeout           time.Duration
		)
		if ok && existing.Status == StatusRunning {
			if strings.TrimSpace(existing.ClaimToken) == "" {
				return ErrQueueItemRunning
			}
			_, runTimeout, _ := m.runtimeConfigSnapshot()
			leaseTimeout, _ = claimLeasePolicy(runTimeout)
			staleAfter := staleThreshold(leaseTimeout)
			refTime := recordReferenceTime(existing)
			m.mu.Lock()
			isOrphanedStaleRunning = !m.isRunningLocked(recID) && !refTime.IsZero() && m.now().Sub(refTime) > staleAfter
			m.mu.Unlock()
			if !isOrphanedStaleRunning {
				return ErrQueueItemRunning
			}
		}
		// If a persisted queue row carries ForceRetryFailed, durably clear it
		// BEFORE writing the OperatorCanceledError tombstone so a crash or
		// failed DeleteQueueItem cannot replay ForceRetryFailed and reopen the
		// canceled review on restart. Fence every store mutation to the observed
		// EnqueueSeq under the shared store write lock so a concurrent enqueue
		// through another Store handle is never disarmed, tombstoned, or deleted.
		if hadPersistedRow && prevItem.ForceRetryFailed {
			if _, err := m.store.DisarmQueueItemForceRetryOwned(recID, prevItem.EnqueueSeq); err != nil {
				return err
			}
			prevItem.ForceRetryFailed = false
		}
		// Write the cancellation tombstone in auto_reviews BEFORE deleting the
		// queue row so a failed cancellation never strands the head without its
		// queue item, and a subsequent queue-delete failure cannot execute the PR.
		// Atomic multi-collection rollback belongs upstream in tree-db/treedb (#1093).
		if isOrphanedStaleRunning {
			curRec, matched, cErr := cancelStaleRunningViaStoreOwned(m.store, existing, leaseTimeout, m.now(), hadPersistedRow, prevItem.EnqueueSeq, !hadPersistedRow)
			if cErr != nil {
				return cErr
			}
			if !matched {
				if curRec.Status == StatusRunning {
					return ErrQueueItemRunning
				}
				if curRec.ID == "" {
					ok = false
					isCancelableFailed = false
				} else {
					existing = curRec
					isCancelableFailed = existing.Status == StatusFailed &&
						(existing.RetryAfter > 0 || IsReopenablePausedFailedRecord(existing) || IsCredentialBlockedFailedRecord(existing) || existing.StaleReclaimed)
				}
				isOrphanedStaleRunning = false
			}
		}
		if failedRecordRetryOnly && !isCancelableFailed && !isOrphanedStaleRunning {
			return ErrQueueItemNotFound
		}
		if !isOrphanedStaleRunning && isCancelableFailed {
			upd := resultUpdateFromRecord(existing, StatusSkipped, 0, OperatorCanceledError, false)
			if hadPersistedRow {
				if prevItem.EnqueueSeq > upd.ConsumedForceEnqueueSeq {
					upd.ConsumedForceEnqueueSeq = prevItem.EnqueueSeq
				}
				upd.RequireQueueItemSeq = true
				upd.ExpectedQueueItemSeq = prevItem.EnqueueSeq
			} else {
				upd.RequireQueueItemAbsent = true
			}
			if _, mErr := m.store.MarkResult(recID, upd); mErr != nil {
				if errors.Is(mErr, ErrClaimSuperseded) {
					return ErrQueueItemRunning
				}
				return mErr
			}
		} else if !isOrphanedStaleRunning && !ok && prevItem.Repo != "" && prevItem.PRNumber > 0 && prevItem.HeadSHA != "" {
			cancelMode := strings.ToLower(strings.TrimSpace(prevItem.Mode))
			if cancelMode == "" {
				m.mu.Lock()
				cancelMode = m.cfg.EffectiveMode()
				m.mu.Unlock()
			}
			existingRec, inserted, cErr := m.store.RecordCanceledIfAbsent(prevItem.Repo, prevItem.PRNumber, prevItem.HeadSHA, ClaimOptions{
				BaseSHA:                 prevItem.BaseSHA,
				BaseRef:                 prevItem.BaseRef,
				PRTitle:                 prevItem.PRTitle,
				PRAuthor:                prevItem.PRAuthor,
				PRURL:                   prevItem.PRURL,
				Mode:                    cancelMode,
				ConsumedForceEnqueueSeq: prevItem.EnqueueSeq,
				RequireQueueItemSeq:     hadPersistedRow,
				ExpectedQueueItemSeq:    prevItem.EnqueueSeq,
				RequireQueueItemAbsent:  !hadPersistedRow,
			})
			if cErr != nil {
				return cErr
			}
			if !inserted {
				if existingRec.Status == StatusRunning {
					return ErrQueueItemRunning
				}
				if existingRec.Status == StatusFailed &&
					(existingRec.RetryAfter > 0 || IsReopenablePausedFailedRecord(existingRec) || IsCredentialBlockedFailedRecord(existingRec) || existingRec.StaleReclaimed) {
					upd := resultUpdateFromRecord(existingRec, StatusSkipped, 0, OperatorCanceledError, false)
					if hadPersistedRow {
						if prevItem.EnqueueSeq > upd.ConsumedForceEnqueueSeq {
							upd.ConsumedForceEnqueueSeq = prevItem.EnqueueSeq
						}
						upd.RequireQueueItemSeq = true
						upd.ExpectedQueueItemSeq = prevItem.EnqueueSeq
					} else {
						upd.RequireQueueItemAbsent = true
					}
					if _, mErr := m.store.MarkResult(recID, upd); mErr != nil {
						if errors.Is(mErr, ErrClaimSuperseded) {
							return ErrQueueItemRunning
						}
						return mErr
					}
				}
			}
		} else if !isOrphanedStaleRunning && ok {
			if hadPersistedRow {
				if vErr := m.store.VerifyQueueItemSeq(recID, prevItem.EnqueueSeq); vErr != nil {
					return vErr
				}
			} else {
				if vErr := m.store.VerifyQueueItemAbsent(recID); vErr != nil {
					return vErr
				}
			}
			// A prior CancelQueued attempt may have written the tombstone in memory
			// and failed its durability flush. Confirm durability before deleting the
			// queue row or evicting the live entry on a subsequent delete failure.
			if sErr := m.store.SyncDurable(); sErr != nil {
				return sErr
			}
		}
		if hadPersistedRow {
			if _, err := m.store.DeleteQueueItemIfSeqExact(recID, prevItem.EnqueueSeq); err != nil {
				// The cancellation tombstone is already durable (and if another
				// handle replaced the queue row in the window after tombstone
				// persistence, DeleteQueueItemIfSeqExact leaves the replacement
				// intact): still evict the stale live in-memory entry below so
				// unpausing/resuming cannot dispatch the canceled enqueue, then
				// surface the delete error to the caller.
				deleteErr = err
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRunningLocked(recID) {
		return ErrQueueItemRunning
	}
	suppressRetryLocked := func() {
		if m.inFlightRetryCallbacks[recID] > 0 {
			m.retryTimerSeq++
			if m.canceledRetrySeq == nil {
				m.canceledRetrySeq = make(map[string]uint64)
			}
			m.canceledRetrySeq[recID] = m.retryTimerSeq
		}
		if entry, ok := m.retryTimers[recID]; ok {
			if entry != nil && entry.timer != nil && entry.timer.Stop() {
				m.wg.Done()
			}
			delete(m.retryTimers, recID)
			triggerRefill = m.retryOverflowPending
		}
		if _, hadInFlight := m.inFlightRetryCands[recID]; hadInFlight {
			triggerRefill = triggerRefill || m.retryOverflowPending
		}
		delete(m.inFlightRetryCands, recID)
		delete(m.orphanedDeferrals, recID)
		m.clearIndeterminateQueueIDLocked(recID)
		delete(m.parkedCredQueueIDs, recID)
	}
	for _, tier := range []*[]queuedCandidate{&m.pendingPinned, &m.pendingHigh, &m.pendingNormal, &m.pendingLow} {
		if _, ok := removeQueuedByID(tier, recID); ok {
			delete(m.inQueued, recID)
			delete(m.inQueuedForce, recID)
			suppressRetryLocked()
			return deleteErr
		}
	}
	for i := range m.quotaDeferred {
		if candidateRecordID(m.quotaDeferred[i]) == recID {
			copy(m.quotaDeferred[i:], m.quotaDeferred[i+1:])
			m.quotaDeferred[len(m.quotaDeferred)-1] = PRCandidate{}
			m.quotaDeferred = m.quotaDeferred[:len(m.quotaDeferred)-1]
			delete(m.quotaDeferredModes, recID)
			delete(m.quotaDeferredMeta, recID)
			delete(m.inQueuedForce, recID)
			suppressRetryLocked()
			return deleteErr
		}
	}
	if timerOnly || persistedRetryOnly || failedRecordRetryOnly {
		suppressRetryLocked()
		return deleteErr
	}
	if deleteErr != nil {
		return deleteErr
	}
	return ErrQueueItemNotFound
}

func popQueuedSliceHead(q *[]queuedCandidate) (queuedCandidate, bool) {
	s := *q
	if len(s) == 0 {
		return queuedCandidate{}, false
	}
	item := s[0]
	copy(s, s[1:])
	s[len(s)-1] = queuedCandidate{}
	*q = s[:len(s)-1]
	return item, true
}

func providerModelConfigKey(cfg config.AutoReviewConfig) string {
	return strings.Join([]string{
		cfg.EffectiveRunner(),
		strings.TrimSpace(cfg.RunnerBin),
		strings.ToLower(strings.TrimSpace(cfg.RunnerProvider)),
		strings.TrimSpace(cfg.RunnerModel),
		strings.TrimSpace(cfg.RunnerExtension),
	}, "\x00")
}

func (m *Manager) runtimeConfigSnapshot() (config.AutoReviewConfig, time.Duration, Runner) {
	m.mu.Lock()
	cfg := m.cfg
	timeout := m.timeout
	runner := m.runner
	m.mu.Unlock()
	return cfg, timeout, runner
}

func (m *Manager) effectiveQuotaCooldownLocked() time.Duration {
	if m.quotaCooldown > 0 {
		return m.quotaCooldown
	}
	return DefaultProviderQuotaCooldown
}

func (m *Manager) quotaNotifyChanLocked() chan struct{} {
	if m.quotaNotifyCh == nil {
		m.quotaNotifyCh = make(chan struct{})
	}
	return m.quotaNotifyCh
}

func (m *Manager) notifyQuotaWaitersLocked() {
	if m.quotaNotifyCh != nil {
		close(m.quotaNotifyCh)
	}
	m.quotaNotifyCh = make(chan struct{})
}

func (m *Manager) stopQuotaTimerLocked() {
	m.quotaTimerSeq++
	if m.quotaTimer != nil {
		if m.quotaTimer.Stop() {
			m.wg.Done()
		}
		m.quotaTimer = nil
	}
}

func (m *Manager) ensureQuotaTimerLocked(now time.Time) {
	if !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		return
	}
	if !m.quotaTripped || !now.Before(m.quotaCooldownUntil) {
		return
	}
	if m.quotaTimer != nil {
		return
	}
	delay := m.quotaCooldownUntil.Sub(now)
	if delay < 0 {
		delay = 0
	}
	m.quotaTimerSeq++
	seq := m.quotaTimerSeq
	m.wg.Add(1)
	m.quotaTimer = time.AfterFunc(delay, func() {
		defer m.wg.Done()
		m.mu.Lock()
		defer m.mu.Unlock()
		nowFire := m.now()
		if m.quotaTimerSeq == seq {
			m.quotaTimer = nil
		}
		if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) || !m.quotaTripped {
			return
		}
		if nowFire.Before(m.quotaCooldownUntil) {
			if m.nowFn.Load() == nil {
				m.ensureQuotaTimerLocked(nowFire)
			}
			return
		}
		if !m.quotaProbeInFlight {
			m.notifyQuotaWaitersLocked()
		}
	})
}

func (m *Manager) tripQuotaCircuitBreaker(quotaErr error) time.Time {
	return m.tripQuotaCircuitBreakerForPermit(quotaErr, nil)
}

func (m *Manager) tripQuotaCircuitBreakerForPermit(quotaErr error, inFlight *inFlightWorkerPermit) time.Time {
	m.mu.Lock()
	now := m.now()
	cooldown := m.effectiveQuotaCooldownLocked()
	until := now.Add(cooldown)
	if m.quotaTripped && m.quotaCooldownUntil.After(until) {
		until = m.quotaCooldownUntil
	}
	wasCooling := m.quotaTripped && now.Before(m.quotaCooldownUntil)
	m.quotaTripped = true
	m.quotaProbeInFlight = false
	m.quotaEpoch++
	m.quotaCooldownUntil = until
	for _, tier := range []*[]queuedCandidate{&m.pendingPinned, &m.pendingHigh, &m.pendingNormal, &m.pendingLow} {
		s := *tier
		for i := range s {
			s[i].cand.waitedOnQuota = true
		}
	}
	for i := range m.quotaDeferred {
		m.quotaDeferred[i].waitedOnQuota = true
	}
	if quotaErr != nil {
		m.lastQuotaError = strings.TrimSpace(quotaErr.Error())
	}
	if inFlight != nil {
		inFlight.quotaAborting = true
	}
	m.stopQuotaTimerLocked()
	m.ensureQuotaTimerLocked(now)
	m.notifyQuotaWaitersLocked()
	m.mu.Unlock()

	if !wasCooling {
		m.log("autoreview: provider quota circuit breaker paused reviews until %s (%s): %v",
			until.UTC().Format(time.RFC3339), cooldown, quotaErr)
	}
	return until
}

func (m *Manager) clearQuotaCircuitBreakerLocked() {
	if !m.quotaTripped && !m.quotaProbeInFlight && m.quotaCooldownUntil.IsZero() && m.lastQuotaError == "" {
		return
	}
	m.quotaTripped = false
	m.quotaProbeInFlight = false
	m.quotaCooldownUntil = time.Time{}
	m.lastQuotaError = ""
	m.quotaEpoch++
	m.stopQuotaTimerLocked()
	m.notifyQuotaWaitersLocked()
}

func (m *Manager) clearQuotaCircuitBreakerIfEpoch(probeEpoch uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.quotaTripped && m.quotaEpoch == probeEpoch {
		m.clearQuotaCircuitBreakerLocked()
	}
	m.mu.Unlock()
}

func (m *Manager) acquireOrVerifyQuotaPermit(fromWorker, isProbe bool, probeEpoch uint64) (allowed, acquiredDirect bool, epoch uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if !m.quotaTripped {
		return true, false, m.quotaEpoch
	}
	if isProbe && m.quotaProbeInFlight && m.quotaEpoch == probeEpoch {
		return true, false, probeEpoch
	}
	if !fromWorker && !now.Before(m.quotaCooldownUntil) && !m.quotaProbeInFlight {
		m.quotaProbeInFlight = true
		return true, true, m.quotaEpoch
	}
	return false, false, 0
}

func (m *Manager) releaseDirectProbeIfUnresolved(probeEpoch uint64) {
	m.mu.Lock()
	if m.quotaProbeInFlight && m.quotaEpoch == probeEpoch {
		m.quotaProbeInFlight = false
		m.notifyQuotaWaitersLocked()
	}
	m.mu.Unlock()
}

func (m *Manager) allowRunnerInvoke(isProbe bool, probeEpoch uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.quotaTripped {
		return true
	}
	return isProbe && m.quotaProbeInFlight && m.quotaEpoch == probeEpoch
}

func (m *Manager) enterRunnerUnderQuotaGate(isProbe bool, probeEpoch uint64, inFlight *inFlightWorkerPermit) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.quotaTripped && !(isProbe && m.quotaProbeInFlight && m.quotaEpoch == probeEpoch) {
		return false
	}
	if inFlight != nil {
		inFlight.enteredRunner = true
	}
	return true
}

func (m *Manager) newWorkerPermitLocked(cand PRCandidate, recID, effMode string, priority ReviewPriority, meta queuedMeta, isProbe bool, epoch uint64, now time.Time) workerPermit {
	if priority == "" {
		priority = ReviewPriorityNormal
	}
	cand.retryMeta = meta
	cand.retryMeta.priority = priority
	countedAsLow := !meta.pinnedTop && priority == ReviewPriorityLow
	if countedAsLow {
		m.lowInFlight++
	}
	m.recordWaitSampleLocked(meta.enqueuedAt, meta.enqueuedAtMs, now)
	var inFlight *inFlightWorkerPermit
	if recID != "" {
		m.inFlightRetries[recID]++
		inFlight = &inFlightWorkerPermit{
			cand:       cand,
			recID:      recID,
			effMode:    effMode,
			priority:   priority,
			meta:       meta,
			enqueueSeq: meta.enqueueSeq,
			isProbe:    isProbe,
			epoch:      epoch,
		}
		if m.inFlightPermits == nil {
			m.inFlightPermits = make(map[string][]*inFlightWorkerPermit)
		}
		m.inFlightPermits[recID] = append(m.inFlightPermits[recID], inFlight)
		if m.runningEntries == nil {
			m.runningEntries = make(map[*inFlightWorkerPermit]*runningEntry)
		}
		normRepo := NormalizeRepoPattern(cand.Repo)
		if normRepo == "" {
			normRepo = cand.Repo
		}
		m.runningEntries[inFlight] = &runningEntry{
			id:          recID,
			repo:        normRepo,
			prNumber:    cand.PRNumber,
			headSHA:     strings.ToLower(strings.TrimSpace(cand.HeadSHA)),
			prTitle:     strings.TrimSpace(cand.PRTitle),
			prURL:       strings.TrimSpace(cand.PRURL),
			mode:        effMode,
			priority:    priority,
			pinnedTop:   meta.pinnedTop,
			runnerModel: strings.TrimSpace(m.cfg.RunnerModel),
			startedAt:   now,
			permit:      inFlight,
		}
	}
	return workerPermit{
		cand:         cand,
		recID:        recID,
		effMode:      effMode,
		priority:     priority,
		meta:         meta,
		countedAsLow: countedAsLow,
		isProbe:      isProbe,
		epoch:        epoch,
		inFlight:     inFlight,
	}
}

func (m *Manager) removeInFlightPermitLocked(recID string, target *inFlightWorkerPermit) {
	if target == nil || recID == "" || len(m.inFlightPermits) == 0 {
		return
	}
	list := m.inFlightPermits[recID]
	for i, p := range list {
		if p == target {
			copy(list[i:], list[i+1:])
			list[len(list)-1] = nil
			list = list[:len(list)-1]
			if len(list) == 0 {
				delete(m.inFlightPermits, recID)
			} else {
				m.inFlightPermits[recID] = list
			}
			return
		}
	}
}

func (m *Manager) findWindingDownQuotaPermitLocked(recID string) *inFlightWorkerPermit {
	if !m.quotaTripped || recID == "" || len(m.inFlightPermits) == 0 {
		return nil
	}
	for _, p := range m.inFlightPermits[recID] {
		if p == nil {
			continue
		}
		if p.quotaAborting {
			return p
		}
		if !p.enteredRunner && !(p.isProbe && m.quotaProbeInFlight && p.epoch == m.quotaEpoch) {
			return p
		}
	}
	return nil
}

func (m *Manager) deferQuotaCandidateLocked(cand PRCandidate, recID, effMode string) {
	m.deferQuotaCandidateWithMetaLocked(cand, recID, effMode, queuedMeta{})
}

func (m *Manager) deferQuotaCandidateWithMetaLocked(cand PRCandidate, recID, effMode string, meta queuedMeta) {
	if recID == "" {
		return
	}
	if effMode == "" {
		effMode = strings.ToLower(strings.TrimSpace(cand.Mode))
		if effMode == "" {
			effMode = m.cfg.EffectiveMode()
		}
	}
	if _, inQ := m.inQueued[recID]; inQ {
		if cand.ForceRetryFailed {
			m.inQueuedForce[recID] = true
		}
		return
	}
	if _, inDef := m.quotaDeferredModes[recID]; inDef {
		if cand.ForceRetryFailed {
			m.inQueuedForce[recID] = true
		}
		return
	}
	capLimit := max(m.queueCap*2, 256) + max(m.maxConcurrency, 1)
	if len(m.quotaDeferred) >= capLimit {
		return
	}
	if m.queuePaused {
		cand.waitedWhilePaused = true
	}
	cand.waitedOnQuota = true
	m.quotaDeferred = append(m.quotaDeferred, cand)
	m.quotaDeferredModes[recID] = effMode
	if meta.priority != "" || meta.pinnedTop || meta.priorityOverride || meta.enqueueSeq > 0 || meta.source != "" || meta.enqueuedAt > 0 || meta.enqueuedAtMs > 0 {
		if m.quotaDeferredMeta == nil {
			m.quotaDeferredMeta = make(map[string]queuedMeta)
		}
		m.quotaDeferredMeta[recID] = meta
	}
}

func (m *Manager) popQuotaDeferredAtLocked(idx int) (PRCandidate, string, string, ReviewPriority, queuedMeta) {
	cand := m.quotaDeferred[idx]
	copy(m.quotaDeferred[idx:], m.quotaDeferred[idx+1:])
	m.quotaDeferred[len(m.quotaDeferred)-1] = PRCandidate{}
	m.quotaDeferred = m.quotaDeferred[:len(m.quotaDeferred)-1]

	recID := candidateRecordID(cand)
	prio := m.quotaDeferredPriorityLocked(cand, recID)
	meta := m.quotaDeferredMeta[recID]
	meta.priority = prio
	delete(m.quotaDeferredMeta, recID)
	delete(m.quotaDeferredModes, recID)
	if m.inQueuedForce[recID] {
		cand.ForceRetryFailed = true
		delete(m.inQueuedForce, recID)
	}
	effMode := strings.ToLower(strings.TrimSpace(cand.Mode))
	if effMode == "" {
		effMode = m.cfg.EffectiveMode()
		if strings.TrimSpace(cand.storedRetryMode) != "" {
			effMode = MoreRestrictiveReviewMode(effMode, cand.storedRetryMode)
		}
	}
	return cand, recID, effMode, prio, meta
}

func (m *Manager) isDispatchBlockedLocked(recID string) bool {
	return m.isMutatingQueueIDLocked(recID) || len(m.inFlightPermits[recID]) > 0
}

func (m *Manager) popQuotaDeferredTierLocked(target ReviewPriority) (PRCandidate, string, string, queuedMeta, bool) {
	idx := -1
	for i := range m.quotaDeferred {
		recID := candidateRecordID(m.quotaDeferred[i])
		if m.isDispatchBlockedLocked(recID) {
			continue
		}
		if m.quotaDeferredMeta[recID].pinnedTop {
			continue
		}
		if m.quotaDeferredPriorityLocked(m.quotaDeferred[i], recID) == target {
			idx = i
			break
		}
	}
	if idx < 0 {
		return PRCandidate{}, "", "", queuedMeta{}, false
	}
	cand, recID, effMode, _, meta := m.popQuotaDeferredAtLocked(idx)
	return cand, recID, effMode, meta, true
}

func (m *Manager) popPendingTierAtLocked(tier *[]queuedCandidate, idx int) (PRCandidate, string, string, ReviewPriority, queuedMeta) {
	s := *tier
	item := s[idx]
	copy(s[idx:], s[idx+1:])
	s[len(s)-1] = queuedCandidate{}
	*tier = s[:len(s)-1]

	cand := item.cand
	recID := item.recID
	if recID == "" {
		recID = candidateRecordID(cand)
	}
	delete(m.inQueued, recID)
	if m.inQueuedForce[recID] {
		cand.ForceRetryFailed = true
		delete(m.inQueuedForce, recID)
	}
	effMode := strings.ToLower(strings.TrimSpace(cand.Mode))
	if effMode == "" {
		effMode = m.cfg.EffectiveMode()
		if strings.TrimSpace(cand.storedRetryMode) != "" {
			effMode = MoreRestrictiveReviewMode(effMode, cand.storedRetryMode)
		}
	}
	prio := item.priority
	if prio == "" {
		prio = m.repoPriorityLocked(cand.Repo)
	}
	meta := queuedMeta{
		priority:         prio,
		priorityOverride: item.priorityOverride,
		pinnedTop:        item.pinnedTop,
		pinSeq:           item.pinSeq,
		enqueueSeq:       item.seq,
		source:           item.source,
		enqueuedAt:       item.enqueuedAt,
		enqueuedAtMs:     item.enqueuedAtMs,
	}
	return cand, recID, effMode, prio, meta
}

func (m *Manager) popPendingTierLocked(tier *[]queuedCandidate) (PRCandidate, string, string, ReviewPriority, queuedMeta, bool) {
	s := *tier
	for i := range s {
		recID := s[i].recID
		if recID == "" {
			recID = candidateRecordID(s[i].cand)
		}
		if m.isDispatchBlockedLocked(recID) {
			continue
		}
		cand, id, effMode, prio, meta := m.popPendingTierAtLocked(tier, i)
		return cand, id, effMode, prio, meta, true
	}
	return PRCandidate{}, "", "", "", queuedMeta{}, false
}

func (m *Manager) popPinnedCandidateLocked() (PRCandidate, string, string, ReviewPriority, queuedMeta, bool) {
	bestDefIdx := -1
	var bestDefMeta queuedMeta
	var bestDefID string
	for i := range m.quotaDeferred {
		recID := candidateRecordID(m.quotaDeferred[i])
		if m.isDispatchBlockedLocked(recID) {
			continue
		}
		meta, ok := m.quotaDeferredMeta[recID]
		if !ok || !meta.pinnedTop {
			continue
		}
		if bestDefIdx < 0 ||
			meta.pinSeq > bestDefMeta.pinSeq ||
			(meta.pinSeq == bestDefMeta.pinSeq && meta.enqueueSeq < bestDefMeta.enqueueSeq) ||
			(meta.pinSeq == bestDefMeta.pinSeq && meta.enqueueSeq == bestDefMeta.enqueueSeq && recID < bestDefID) {
			bestDefIdx = i
			bestDefMeta = meta
			bestDefID = recID
		}
	}
	bestPendingIdx := -1
	for i := range m.pendingPinned {
		recID := m.pendingPinned[i].recID
		if recID == "" {
			recID = candidateRecordID(m.pendingPinned[i].cand)
		}
		if m.isDispatchBlockedLocked(recID) {
			continue
		}
		bestPendingIdx = i
		break
	}
	if bestDefIdx < 0 && bestPendingIdx < 0 {
		return PRCandidate{}, "", "", "", queuedMeta{}, false
	}
	if bestDefIdx >= 0 && (bestPendingIdx < 0 ||
		bestDefMeta.pinSeq > m.pendingPinned[bestPendingIdx].pinSeq ||
		(bestDefMeta.pinSeq == m.pendingPinned[bestPendingIdx].pinSeq && bestDefMeta.enqueueSeq <= m.pendingPinned[bestPendingIdx].seq)) {
		cand, recID, effMode, prio, meta := m.popQuotaDeferredAtLocked(bestDefIdx)
		return cand, recID, effMode, prio, meta, true
	}
	cand, recID, effMode, prio, meta := m.popPendingTierAtLocked(&m.pendingPinned, bestPendingIdx)
	return cand, recID, effMode, prio, meta, true
}

func (m *Manager) popReadyCandidateLocked() (PRCandidate, string, string, ReviewPriority, queuedMeta, bool) {
	// Pinned items run first (PinSeq DESC / LIFO) and are exempt from LowMaxConcurrency.
	if cand, recID, effMode, prio, meta, ok := m.popPinnedCandidateLocked(); ok {
		return cand, recID, effMode, prio, meta, true
	}
	if cand, recID, effMode, meta, ok := m.popQuotaDeferredTierLocked(ReviewPriorityHigh); ok {
		return cand, recID, effMode, ReviewPriorityHigh, meta, true
	}
	if cand, recID, effMode, prio, meta, ok := m.popPendingTierLocked(&m.pendingHigh); ok {
		return cand, recID, effMode, prio, meta, true
	}
	if cand, recID, effMode, meta, ok := m.popQuotaDeferredTierLocked(ReviewPriorityNormal); ok {
		return cand, recID, effMode, ReviewPriorityNormal, meta, true
	}
	if cand, recID, effMode, prio, meta, ok := m.popPendingTierLocked(&m.pendingNormal); ok {
		return cand, recID, effMode, prio, meta, true
	}
	if m.lowInFlight < m.lowMaxConcurrency {
		if cand, recID, effMode, meta, ok := m.popQuotaDeferredTierLocked(ReviewPriorityLow); ok {
			return cand, recID, effMode, ReviewPriorityLow, meta, true
		}
		if cand, recID, effMode, prio, meta, ok := m.popPendingTierLocked(&m.pendingLow); ok {
			return cand, recID, effMode, prio, meta, true
		}
	}
	return PRCandidate{}, "", "", "", queuedMeta{}, false
}

func (m *Manager) nextWorkerPermit(ctx context.Context) (workerPermit, bool) {
	for {
		if ctx.Err() != nil {
			return workerPermit{}, false
		}
		m.mu.Lock()
		if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
			m.mu.Unlock()
			return workerPermit{}, false
		}
		notifyCh := m.quotaNotifyChanLocked()
		if m.queuePaused {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return workerPermit{}, false
			case <-m.stopCh:
				return workerPermit{}, false
			case <-notifyCh:
				continue
			}
		}
		now := m.now()

		if m.quotaTripped {
			if now.Before(m.quotaCooldownUntil) {
				m.ensureQuotaTimerLocked(now)
				m.mu.Unlock()
				select {
				case <-ctx.Done():
					return workerPermit{}, false
				case <-m.stopCh:
					return workerPermit{}, false
				case <-notifyCh:
					continue
				}
			}
			if m.quotaProbeInFlight {
				m.mu.Unlock()
				select {
				case <-ctx.Done():
					return workerPermit{}, false
				case <-m.stopCh:
					return workerPermit{}, false
				case <-notifyCh:
					continue
				}
			}
			cand, recID, effMode, prio, meta, ok := m.popReadyCandidateLocked()
			if ok {
				m.quotaProbeInFlight = true
				epoch := m.quotaEpoch
				permit := m.newWorkerPermitLocked(cand, recID, effMode, prio, meta, true, epoch, now)
				m.mu.Unlock()
				return permit, true
			}
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return workerPermit{}, false
			case <-m.stopCh:
				return workerPermit{}, false
			case <-notifyCh:
				continue
			}
		}

		if cand, recID, effMode, prio, meta, ok := m.popReadyCandidateLocked(); ok {
			epoch := m.quotaEpoch
			permit := m.newWorkerPermitLocked(cand, recID, effMode, prio, meta, false, epoch, now)
			m.mu.Unlock()
			return permit, true
		}
		m.mu.Unlock()

		select {
		case <-ctx.Done():
			return workerPermit{}, false
		case <-m.stopCh:
			return workerPermit{}, false
		case <-notifyCh:
			continue
		}
	}
}

func (m *Manager) releaseWorkerPermit(permit workerPermit, reQueueForQuota, triggerRefill bool) {
	if m == nil {
		return
	}
	limit := m.effectiveMaxRetryTimers()
	shouldRefill := false
	m.mu.Lock()
	p := permit.inFlight
	if p != nil && p.meta.enqueueSeq > permit.meta.enqueueSeq {
		permit.meta.enqueueSeq = p.meta.enqueueSeq
	}
	if p != nil && p.hasFallbackResubmit {
		if p.fallbackCand.Force {
			permit.cand.Force = true
		}
		if p.fallbackCand.ForceRetryFailed {
			permit.cand.ForceRetryFailed = true
		}
	}
	liveMgr := !m.closed && (m.workerCtx == nil || m.workerCtx.Err() == nil)
	var (
		rePersistQuota bool
		rePersistItem  QueueItem
	)
	buildRePersistItemLocked := func(c PRCandidate) QueueItem {
		prio := permit.meta.priority
		if prio == "" {
			prio = permit.priority
		}
		if prio == "" {
			prio = m.repoPriorityLocked(c.Repo)
		}
		nowUnix := m.now().Unix()
		enqAt := permit.meta.enqueuedAt
		if enqAt <= 0 {
			enqAt = nowUnix
		}
		return buildQueueItemFromCandidate(
			c,
			permit.recID,
			prio,
			permit.meta.priorityOverride,
			permit.meta.pinnedTop,
			permit.meta.pinSeq,
			permit.meta.enqueueSeq,
			permit.meta.source,
			enqAt,
			nowUnix,
		)
	}
	newerOrQueued := false
	if permit.recID != "" {
		if _, q := m.inQueued[permit.recID]; q {
			newerOrQueued = true
		} else if _, d := m.quotaDeferredModes[permit.recID]; d {
			newerOrQueued = true
		} else {
			for _, other := range m.inFlightPermits[permit.recID] {
				if other != nil && other != p && other.enqueueSeq > permit.meta.enqueueSeq {
					newerOrQueued = true
					break
				}
			}
		}
	}
	if reQueueForQuota && liveMgr && !newerOrQueued {
		m.deferQuotaCandidateWithMetaLocked(permit.cand, permit.recID, permit.effMode, permit.meta)
		if m.store != nil && permit.recID != "" {
			rePersistItem = buildRePersistItemLocked(permit.cand)
			rePersistQuota = true
		}
		if !m.quotaTripped || (!m.quotaProbeInFlight && !m.now().Before(m.quotaCooldownUntil)) {
			m.notifyQuotaWaitersLocked()
		}
	} else if !reQueueForQuota && p != nil && p.hasFallbackResubmit && (!p.enteredRunner || p.quotaAborting) && liveMgr && !newerOrQueued {
		m.deferQuotaCandidateWithMetaLocked(p.fallbackCand, permit.recID, p.fallbackEffMode, permit.meta)
		if m.store != nil && permit.recID != "" {
			rePersistItem = buildRePersistItemLocked(p.fallbackCand)
			rePersistQuota = true
		}
		m.notifyQuotaWaitersLocked()
	}
	m.removeInFlightPermitLocked(permit.recID, p)
	if permit.recID != "" && len(m.inFlightPermits[permit.recID]) == 0 && !m.closed {
		_, queued := m.inQueued[permit.recID]
		_, deferred := m.quotaDeferredModes[permit.recID]
		if queued || deferred {
			m.notifyQuotaWaitersLocked()
		}
	}
	if p != nil {
		delete(m.runningEntries, p)
	}
	if permit.countedAsLow {
		if m.lowInFlight > 0 {
			m.lowInFlight--
		}
		m.notifyQuotaWaitersLocked()
	}
	if permit.isProbe && m.quotaProbeInFlight && m.quotaEpoch == permit.epoch {
		m.quotaProbeInFlight = false
		m.notifyQuotaWaitersLocked()
	}
	if permit.recID != "" {
		if n := m.inFlightRetries[permit.recID]; n <= 1 {
			delete(m.inFlightRetries, permit.recID)
		} else {
			m.inFlightRetries[permit.recID] = n - 1
		}
	}
	if triggerRefill && m.retryOverflowPending && m.started && liveMgr && (len(m.retryTimers) < limit || len(m.orphanedDeferrals) > 0) {
		shouldRefill = true
	}
	m.mu.Unlock()
	if rePersistQuota {
		m.repersistQuotaDeferredItem(rePersistItem)
	}
	if shouldRefill {
		m.refillRetryTimersFromStore()
	}
}

func (m *Manager) repersistQuotaDeferredItem(item QueueItem) {
	if m == nil || m.store == nil || item.ID == "" {
		return
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	liveItem, found, inQuotaDef := m.findLiveQueuedItemLocked(item.ID)
	if !found || !inQuotaDef {
		m.mu.Unlock()
		return
	}
	item = liveItem
	if m.mutatingQueueIDs == nil {
		m.mutatingQueueIDs = make(map[string]struct{})
	}
	m.mutatingQueueIDs[item.ID] = struct{}{}
	m.mu.Unlock()
	defer m.releaseMutatingQueueID(item.ID)

	cur, ok, gErr := m.store.GetQueueItem(item.ID)
	if gErr != nil {
		if !errors.Is(gErr, ErrStoreClosed) {
			m.log("autoreview: failed to verify ownership before repersisting quota-deferred queue item %s: %v", item.ID, gErr)
		}
		return
	}
	if ok && item.EnqueueSeq > 0 && cur.EnqueueSeq > item.EnqueueSeq {
		return
	}
	if _, _, err := m.store.UpsertQueueItemWithOptions(item, QueueUpsertOptions{
		AllocateEnqueueSeq: item.EnqueueSeq == 0,
		OnlyIfSeqNotNewer:  item.EnqueueSeq > 0,
	}); err != nil && !errors.Is(err, ErrStoreClosed) {
		m.log("autoreview: failed to repersist quota-deferred queue item %s: %v", item.ID, err)
	}
}

func (m *Manager) log(format string, args ...any) {
	if m != nil && m.logf != nil {
		m.logf(format, args...)
	}
}

func (m *Manager) lockRecord(recID string) func() {
	if m == nil || recID == "" {
		return func() {}
	}
	m.recordLocksMu.Lock()
	if m.recordLocks == nil {
		m.recordLocks = make(map[string]*recordLockEntry)
	}
	entry, ok := m.recordLocks[recID]
	if !ok {
		entry = &recordLockEntry{}
		m.recordLocks[recID] = entry
	}
	entry.refs++
	m.recordLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		m.recordLocksMu.Lock()
		entry.refs--
		if entry.refs <= 0 && m.recordLocks[recID] == entry {
			delete(m.recordLocks, recID)
		}
		m.recordLocksMu.Unlock()
	}
}

func (m *Manager) handleSupersededClaim(recID string, fallback ReviewRecord, cause error) (ReviewRecord, bool, error) {
	m.log("autoreview: claim superseded for %s; exiting stale attempt without overwriting: %v", recID, cause)
	if m != nil && m.store != nil {
		if cur, ok, gErr := m.store.Get(recID); gErr == nil && ok {
			return cur, false, cause
		}
	}
	return fallback, false, cause
}

// runStaticAnalysis executes registered static analyzers for changed languages
// in fail-open mode so missing toolchains, errors, or timeouts surface as
// warning notes without aborting the review.
func (m *Manager) runStaticAnalysis(
	ctx context.Context,
	repo, repoDir, baseSHA, headSHA, diffText string,
	hunks map[string][]DiffHunk,
) []StaticAnalyzeResult {
	if m == nil || m.staticAnalyzers == nil {
		return nil
	}
	changedFiles := collectChangedFilesFromDirectDiff(ctx, repoDir, baseSHA, headSHA, hunks)
	if len(changedFiles) == 0 {
		return nil
	}
	langs := detectDistinctCodeLanguages(changedFiles)
	if len(langs) == 0 {
		return nil
	}

	cfgSnap, _, _ := m.runtimeConfigSnapshot()
	saTimeout, err := cfgSnap.EffectiveStaticAnalysisTimeout()
	if err != nil {
		saTimeout = config.DefaultAutoReviewStaticAnalysisTimeout
	}
	saCtx, cancel := context.WithTimeout(ctx, saTimeout)
	defer cancel()

	var results []StaticAnalyzeResult
	for _, lang := range langs {
		if len(m.staticAnalyzers.LookupByLanguage(lang)) == 0 {
			continue
		}
		if saCtx.Err() != nil {
			results = append(results, StaticAnalyzeResult{
				Language:   lang,
				Skipped:    true,
				SkipReason: fmt.Sprintf("static analysis timed out/canceled: %v", saCtx.Err()),
			})
			break
		}
		langRes, dErr := m.staticAnalyzers.DispatchByLanguage(saCtx, StaticAnalyzeRequest{
			Repo:         repo,
			RepoDir:      repoDir,
			BaseSHA:      baseSHA,
			HeadSHA:      headSHA,
			Language:     lang,
			ChangedFiles: changedFiles,
			DiffHunks:    hunks,
			Diff:         diffText,
		})
		if len(langRes) > 0 {
			results = append(results, langRes...)
		}
		if dErr != nil {
			m.log("autoreview: static analysis warning for %s@%s (%s): %v", repo, shortSHA(headSHA), lang, dErr)
			results = append(results, StaticAnalyzeResult{
				Language:   lang,
				Skipped:    true,
				SkipReason: dErr.Error(),
			})
		}
	}
	return results
}

func changedFileLinesFromDiff(diffText string, hunks map[string][]DiffHunk) []ChangedFileLines {
	counts := make(map[string]int, len(hunks))
	var curFile string
	inHunk := false
	for _, line := range strings.Split(diffText, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			curFile = ""
			inHunk = false
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			if p == "/dev/null" {
				// Keep curFile if set from "--- a/..." for deleted files.
			} else if after, ok := strings.CutPrefix(p, "b/"); ok {
				curFile = after
			}
			inHunk = false
		case strings.HasPrefix(line, "--- "):
			p := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
			if p != "/dev/null" && curFile == "" {
				if after, ok := strings.CutPrefix(p, "a/"); ok {
					curFile = after
				}
			}
			inHunk = false
		case strings.HasPrefix(line, "@@ "):
			inHunk = curFile != ""
		case inHunk && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			counts[curFile]++
		}
	}
	for p, hs := range hunks {
		if counts[p] > 0 {
			continue
		}
		total := 0
		for _, h := range hs {
			if h.NewCount > 0 {
				total += h.NewCount
			} else if h.OldCount > 0 {
				total += h.OldCount
			}
		}
		if total > 0 {
			counts[p] = total
		}
	}
	if len(counts) == 0 {
		return nil
	}
	out := make([]ChangedFileLines, 0, len(counts))
	for p, n := range counts {
		if n > 0 {
			out = append(out, ChangedFileLines{Path: p, ChangedLines: n})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func collectChangedFilesFromDiff(ctx context.Context, repoDir, baseSHA, headSHA string, hunks map[string][]DiffHunk) []string {
	return collectChangedFilesFromDiffWithMode(ctx, repoDir, baseSHA, headSHA, hunks, true)
}

func collectChangedFilesFromDirectDiff(ctx context.Context, repoDir, baseSHA, headSHA string, hunks map[string][]DiffHunk) []string {
	return collectChangedFilesFromDiffWithMode(ctx, repoDir, baseSHA, headSHA, hunks, false)
}

func collectChangedFilesFromDiffWithMode(ctx context.Context, repoDir, baseSHA, headSHA string, hunks map[string][]DiffHunk, useMergeBase bool) []string {
	seen := make(map[string]struct{}, len(hunks))
	if IsValidCommitSHA(baseSHA) && IsValidCommitSHA(headSHA) {
		args := []string{"diff", "--name-only", "-z"}
		if useMergeBase {
			args = append(args, "--merge-base")
		}
		args = append(args, baseSHA, headSHA, "--")
		if out, err := runGitCommand(ctx, repoDir, args...); err == nil {
			for _, entry := range strings.Split(string(out), "\x00") {
				if entry == "" {
					continue
				}
				clean, ok := validateCitedPath(entry)
				if ok {
					seen[clean] = struct{}{}
				}
			}
		}
	}
	if len(seen) == 0 {
		for f := range hunks {
			clean, ok := validateCitedPath(f)
			if ok {
				seen[clean] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	sort.Strings(files)
	return files
}

func detectDistinctCodeLanguages(files []string) []string {
	seen := make(map[string]struct{})
	for _, f := range files {
		if lang := codeLanguageFromPath(f); lang != "" {
			seen[lang] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	langs := make([]string, 0, len(seen))
	for lang := range seen {
		langs = append(langs, lang)
	}
	sort.Strings(langs)
	return langs
}

func isValidOptionalCommitSHA(sha string) bool {
	trimmed := strings.TrimSpace(sha)
	return trimmed == "" || IsValidCommitSHA(trimmed)
}

func isMalformedPersistedQueueItem(item QueueItem) bool {
	normRepo := NormalizeRepoPattern(item.Repo)
	if _, sErr := config.ValidateGitHubRepoSlug(normRepo); sErr != nil {
		return true
	}
	return item.PRNumber <= 0 || !IsValidCommitSHA(item.HeadSHA) || !isValidOptionalCommitSHA(item.BaseSHA)
}

func (m *Manager) discardMalformedPersistedQueueItems(ids []string) {
	if m == nil || m.store == nil || len(ids) == 0 {
		return
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err := m.store.DeleteQueueItemIfInvalid(id, isMalformedPersistedQueueItem); err != nil && !errors.Is(err, ErrStoreClosed) {
			m.log("autoreview: failed to discard malformed persisted queue item %s: %v", id, err)
		}
	}
}

func (m *Manager) loadHydrationExistingRecords(items []QueueItem) map[string]ReviewRecord {
	if m == nil || m.store == nil || len(items) == 0 {
		return nil
	}
	var existingRecs map[string]ReviewRecord
	for _, item := range items {
		if strings.TrimSpace(item.Mode) != "" && !(item.ForceRetryFailed && item.EnqueueSeq > 0) {
			continue
		}
		normRepo := NormalizeRepoPattern(item.Repo)
		if isMalformedPersistedQueueItem(item) {
			continue
		}
		recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
		if _, seen := existingRecs[recID]; seen {
			continue
		}
		if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok {
			if existingRecs == nil {
				existingRecs = make(map[string]ReviewRecord)
			}
			existingRecs[recID] = rec
		}
	}
	return existingRecs
}

func (m *Manager) hydrateQueueItemsLocked(items []QueueItem, existingRecs map[string]ReviewRecord) ([]QueueItem, []string) {
	if len(items) == 0 {
		return nil, nil
	}
	now := m.now()
	nowUnix := now.Unix()
	sorted := make([]QueueItem, len(items))
	copy(sorted, items)
	for i := range sorted {
		normRepo := NormalizeRepoPattern(sorted[i].Repo)
		if normRepo != "" {
			sorted[i].Repo = normRepo
		}
		if !sorted[i].PriorityOverride {
			sorted[i].Priority = m.repoPriorityLocked(sorted[i].Repo)
		} else if normPrio, pErr := normalizeReviewPriority(sorted[i].Priority); pErr == nil {
			sorted[i].Priority = normPrio
		} else {
			sorted[i].Priority = m.repoPriorityLocked(sorted[i].Repo)
		}
	}
	SortQueueItems(sorted)

	var (
		deferredRetries []QueueItem
		invalidIDs      []string
	)
	for _, item := range sorted {
		if item.EnqueueSeq > m.enqueueSeq {
			m.enqueueSeq = item.EnqueueSeq
		}
		if item.PinSeq > m.pinSeq {
			m.pinSeq = item.PinSeq
		}
		normRepo := NormalizeRepoPattern(item.Repo)
		if isMalformedPersistedQueueItem(item) {
			if strings.TrimSpace(item.ID) != "" {
				invalidIDs = append(invalidIDs, item.ID)
			}
			continue
		}
		recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
		if _, exists := m.inQueued[recID]; exists {
			continue
		}
		if _, exists := m.quotaDeferredModes[recID]; exists {
			continue
		}
		if item.IsPersistedRetry && item.DeferredUntil > nowUnix {
			deferredRetries = append(deferredRetries, item)
			continue
		}
		prio, pErr := normalizeReviewPriority(item.Priority)
		if pErr != nil {
			prio = m.repoPriorityLocked(normRepo)
		}
		explicitMode := strings.ToLower(strings.TrimSpace(item.Mode))
		forceRetryFailed := item.ForceRetryFailed
		if forceRetryFailed && item.EnqueueSeq > 0 {
			if rec, ok := existingRecs[recID]; ok && rec.ConsumedForceEnqueueSeq >= item.EnqueueSeq {
				forceRetryFailed = false
			}
		}
		cand := PRCandidate{
			Repo:                  normRepo,
			PRNumber:              item.PRNumber,
			BaseSHA:               strings.ToLower(strings.TrimSpace(item.BaseSHA)),
			BaseRef:               strings.TrimSpace(item.BaseRef),
			HeadSHA:               strings.ToLower(strings.TrimSpace(item.HeadSHA)),
			PRTitle:               strings.TrimSpace(item.PRTitle),
			PRAuthor:              strings.TrimSpace(item.PRAuthor),
			PRURL:                 strings.TrimSpace(item.PRURL),
			IsDraft:               item.IsDraft,
			IsBot:                 item.IsBot,
			Mode:                  explicitMode,
			Force:                 item.Force,
			ForceRetryFailed:      forceRetryFailed,
			preClaimRetries:       item.PreClaimRetries,
			metadataFailureStreak: item.MetadataFailureStreak,
			fromPersistedQueue:    true,
		}
		if item.PRCreatedAt > 0 {
			cand.CreatedAt = time.Unix(item.PRCreatedAt, 0).UTC()
		}
		if item.PRUpdatedAt > 0 {
			cand.UpdatedAt = time.Unix(item.PRUpdatedAt, 0).UTC()
		}
		displayMode := m.effectiveDisplayModeLocked(recID, cand, cand.ForceRetryFailed, existingRecs, now)
		qc := queuedCandidate{
			cand:             cand,
			recID:            recID,
			seq:              item.EnqueueSeq,
			priority:         prio,
			priorityOverride: item.PriorityOverride,
			pinnedTop:        item.PinnedTop,
			pinSeq:           item.PinSeq,
			source:           strings.ToLower(strings.TrimSpace(item.Source)),
			enqueuedAt:       item.EnqueuedAt,
			enqueuedAtMs:     item.EnqueuedAt * 1000,
		}
		m.enqueuePendingLocked(qc, prio)
		m.inQueued[recID] = displayMode
		if cand.ForceRetryFailed {
			m.inQueuedForce[recID] = true
		}
	}
	sortPinnedCandidates(m.pendingPinned)
	sortQueuedTierBySeq(m.pendingHigh)
	sortQueuedTierBySeq(m.pendingNormal)
	sortQueuedTierBySeq(m.pendingLow)
	return deferredRetries, invalidIDs
}

func (m *Manager) armHydratedDeferredRetries(items []QueueItem) {
	if len(items) == 0 {
		return
	}
	ordered := make([]QueueItem, len(items))
	copy(ordered, items)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].DeferredUntil != ordered[j].DeferredUntil {
			return ordered[i].DeferredUntil < ordered[j].DeferredUntil
		}
		if ordered[i].EnqueueSeq != ordered[j].EnqueueSeq {
			return ordered[i].EnqueueSeq < ordered[j].EnqueueSeq
		}
		return ordered[i].ID < ordered[j].ID
	})
	for _, item := range ordered {
		normRepo := NormalizeRepoPattern(item.Repo)
		if isMalformedPersistedQueueItem(item) {
			continue
		}
		recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
		cand := PRCandidate{
			Repo:                  normRepo,
			PRNumber:              item.PRNumber,
			BaseSHA:               strings.ToLower(strings.TrimSpace(item.BaseSHA)),
			BaseRef:               strings.TrimSpace(item.BaseRef),
			HeadSHA:               strings.ToLower(strings.TrimSpace(item.HeadSHA)),
			PRTitle:               strings.TrimSpace(item.PRTitle),
			PRAuthor:              strings.TrimSpace(item.PRAuthor),
			PRURL:                 strings.TrimSpace(item.PRURL),
			IsDraft:               item.IsDraft,
			IsBot:                 item.IsBot,
			Mode:                  strings.ToLower(strings.TrimSpace(item.Mode)),
			Force:                 item.Force,
			ForceRetryFailed:      item.ForceRetryFailed,
			preClaimRetries:       item.PreClaimRetries,
			metadataFailureStreak: item.MetadataFailureStreak,
			fromPersistedQueue:    true,
			persistedRetrySeq:     item.EnqueueSeq,
			retryMeta: queuedMeta{
				priority:         item.Priority,
				priorityOverride: item.PriorityOverride,
				pinnedTop:        item.PinnedTop,
				pinSeq:           item.PinSeq,
				enqueueSeq:       item.EnqueueSeq,
				source:           item.Source,
				enqueuedAt:       item.EnqueuedAt,
			},
		}
		if item.PRCreatedAt > 0 {
			cand.CreatedAt = time.Unix(item.PRCreatedAt, 0).UTC()
		}
		if item.PRUpdatedAt > 0 {
			cand.UpdatedAt = time.Unix(item.PRUpdatedAt, 0).UTC()
		}
		if cand.Mode == "" && m.store != nil {
			if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok && rec.Status == StatusFailed && !rec.StaleReclaimed && rec.RetryAfter > 0 && strings.TrimSpace(rec.Mode) != "" {
				cand.storedRetryMode = strings.TrimSpace(rec.Mode)
			}
		}
		fireAt := time.Unix(item.DeferredUntil, 0).UTC()
		if _, _, armed := m.scheduleRetryAt(cand, recID, cand.HeadSHA, fireAt, 0, true, false, false); !armed {
			m.markRetryOverflow()
		}
	}
}

func (m *Manager) markRetryOverflow() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.retryOverflowPending = true
	m.retryOverflowGen++
	m.mu.Unlock()
}

func (m *Manager) hasOtherInFlightPermitLocked(recID string, self *inFlightWorkerPermit, minSeq uint64) bool {
	if self != nil && minSeq == 0 {
		minSeq = self.enqueueSeq
	}
	for _, p := range m.inFlightPermits[recID] {
		if p != nil && p != self && (minSeq == 0 || p.enqueueSeq >= minSeq) {
			return true
		}
	}
	return false
}

func (m *Manager) hasOtherInFlightPermit(recID string, self *inFlightWorkerPermit, minSeq uint64) bool {
	if m == nil || recID == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasOtherInFlightPermitLocked(recID, self, minSeq)
}

func (m *Manager) checkOrphanedPermitOwnership(recID string, self *inFlightWorkerPermit) (uint64, bool) {
	if m == nil || recID == "" {
		return 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var minSeq uint64
	if self != nil {
		if self.hasFallbackResubmit {
			return 0, true
		}
		minSeq = self.enqueueSeq
	}
	for _, p := range m.inFlightPermits[recID] {
		if p != nil && p != self && (minSeq == 0 || p.enqueueSeq >= minSeq) {
			return minSeq, true
		}
	}
	return minSeq, false
}

func (m *Manager) persistOrphanedRunningDeferral(recKey string, deferredUntil int64, self *inFlightWorkerPermit, fallbackMinSeq uint64, requireOrphanEntry bool) (uint64, bool) {
	if m == nil || m.store == nil || recKey == "" {
		return 0, false
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	if !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return 0, true
	}
	curSeq := fallbackMinSeq
	if self != nil {
		if self.hasFallbackResubmit {
			m.mu.Unlock()
			return 0, true
		}
		curSeq = self.enqueueSeq
	} else if requireOrphanEntry {
		if cur, ok := m.orphanedDeferrals[recKey]; !ok || cur.enqueueSeq != fallbackMinSeq {
			m.mu.Unlock()
			return 0, true
		}
	}
	for _, p := range m.inFlightPermits[recKey] {
		if p != nil && p != self && (curSeq == 0 || p.enqueueSeq >= curSeq) {
			m.mu.Unlock()
			return 0, true
		}
	}
	_, inQ := m.inQueued[recKey]
	_, inDef := m.quotaDeferredModes[recKey]
	if inQ || inDef {
		m.mu.Unlock()
		return 0, true
	}
	nowUnix := m.now().Unix()
	m.mu.Unlock()

	item, found, gErr := m.store.GetQueueItem(recKey)
	if gErr != nil || !found {
		return 0, false
	}
	if curSeq > 0 && item.EnqueueSeq > curSeq {
		return 0, true
	}
	item.IsPersistedRetry = true
	item.DeferredUntil = deferredUntil
	item.UpdatedAt = nowUnix
	persisted, _, uErr := m.store.UpsertQueueItemWithOptions(item, QueueUpsertOptions{
		RequireExpectedSeq: true,
		ExpectedSeq:        item.EnqueueSeq,
	})
	if uErr != nil {
		if errors.Is(uErr, ErrQueueOwnershipMismatch) {
			return 0, true
		}
		if !errors.Is(uErr, ErrStoreClosed) {
			m.log("autoreview: failed to persist orphaned running deferral for %s: %v", recKey, uErr)
		}
		return 0, false
	}
	return persisted.EnqueueSeq, false
}

func (m *Manager) deferOrphanedFreshRunning(
	cand PRCandidate,
	normRepo, baseNorm, headNorm, recKey string,
	existing ReviewRecord,
	staleAfter time.Duration,
	self *inFlightWorkerPermit,
) {
	if m == nil || recKey == "" {
		return
	}
	if _, superseded := m.checkOrphanedPermitOwnership(recKey, self); superseded {
		return
	}
	now := m.now()
	pad := min(time.Second, max(50*time.Millisecond, staleAfter/4))
	refTime := recordReferenceTime(existing)
	var fireAt time.Time
	if refTime.IsZero() {
		fireAt = now.Add(max(pad, min(time.Second, staleAfter)))
	} else {
		fireAt = refTime.Add(staleAfter + pad)
		if !fireAt.After(now) {
			fireAt = now.Add(pad)
		}
	}
	deferredUntil := fireAt.Unix()
	if fireAt.Nanosecond() > 0 {
		deferredUntil++
	}
	persistedSeq, superseded := m.persistOrphanedRunningDeferral(recKey, deferredUntil, self, 0, false)
	if superseded {
		return
	}
	retryCand := cand
	retryCand.Repo = normRepo
	retryCand.BaseSHA = baseNorm
	retryCand.HeadSHA = headNorm
	retryCand.persistedRetrySeq = persistedSeq
	if _, _, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, fireAt, 0, true, false, false); !armed {
		if persistedSeq == 0 {
			m.mu.Lock()
			if !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
				m.mu.Unlock()
				return
			}
			if _, inQ := m.inQueued[recKey]; inQ {
				m.mu.Unlock()
				return
			}
			if _, inDef := m.quotaDeferredModes[recKey]; inDef {
				m.mu.Unlock()
				return
			}
			var curSeq uint64
			if self != nil {
				if self.hasFallbackResubmit {
					m.mu.Unlock()
					return
				}
				curSeq = self.enqueueSeq
			}
			for _, p := range m.inFlightPermits[recKey] {
				if p != nil && p != self && (curSeq == 0 || p.enqueueSeq >= curSeq) {
					m.mu.Unlock()
					return
				}
			}
			if m.orphanedDeferrals == nil {
				m.orphanedDeferrals = make(map[string]orphanedDeferralEntry)
			}
			m.orphanedDeferrals[recKey] = orphanedDeferralEntry{
				cand:       retryCand,
				fireAt:     fireAt,
				enqueueSeq: curSeq,
			}
			m.retryOverflowPending = true
			m.retryOverflowGen++
			m.scheduleRefillBackoffTimerLocked()
			m.mu.Unlock()
		} else {
			m.markRetryOverflow()
		}
	}
}

func (m *Manager) disarmPersistedForceRetryBeforeResult(recID string, expectedEnqueueSeq uint64) {
	if m == nil || m.store == nil || recID == "" {
		return
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	_, stillQueued := m.inQueued[recID]
	_, stillDeferred := m.quotaDeferredModes[recID]
	hasFallback := false
	for _, p := range m.inFlightPermits[recID] {
		if p != nil && p.hasFallbackResubmit {
			hasFallback = true
			break
		}
	}
	m.mu.Unlock()
	if stillQueued || stillDeferred || hasFallback {
		return
	}
	if _, err := m.store.DisarmQueueItemForceRetryIfMatch(recID, expectedEnqueueSeq); err != nil && !errors.Is(err, ErrStoreClosed) {
		m.log("autoreview: failed to disarm force_retry_failed for %s: %v", recID, err)
	}
}

func isTokenExchangeTransportError(err error) bool {
	if err == nil || strings.Contains(err.Error(), "autoreview: refusing") {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	return IsRetryableInfraError(err)
}

func isTokenProviderCredentialError(err error) bool {
	if err == nil || isTokenExchangeTransportError(err) {
		return false
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "rate limit") || strings.Contains(low, "secondary rate") || strings.Contains(low, "abuse detection") {
		return false
	}
	return strings.Contains(low, "nil apptokenprovider") ||
		strings.Contains(low, "app_id must be > 0") ||
		strings.Contains(low, "installation_id must be > 0") ||
		strings.Contains(low, "private key") ||
		strings.Contains(low, "private_key") ||
		strings.Contains(low, "sign jwt") ||
		strings.Contains(low, "no pem block") ||
		strings.Contains(low, "bad credentials") ||
		strings.Contains(low, "invalid jwt") ||
		strings.Contains(low, "http 401") ||
		strings.Contains(low, "http 403") ||
		strings.Contains(low, "installation suspended") ||
		strings.Contains(low, "installation not found")
}

func isCredentialBlockedAPIError(err error) bool {
	if err == nil {
		return false
	}
	var ghErr *GitHubAPIError
	if errors.As(err, &ghErr) {
		return ghErr.StatusCode == http.StatusUnauthorized ||
			(ghErr.StatusCode == http.StatusForbidden && !ghErr.IsRateLimited)
	}
	var texErr *githubauth.TokenExchangeError
	if errors.As(err, &texErr) {
		return !texErr.IsTransient()
	}
	if errors.Is(err, ErrUntrustedPosterIdentity) {
		return false
	}
	return isTokenProviderCredentialError(err)
}

func isRetryableMarkerLookupError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var texErr *githubauth.TokenExchangeError
	if errors.As(err, &texErr) {
		return texErr.IsTransient()
	}
	var ghErr *GitHubAPIError
	if errors.As(err, &ghErr) {
		return ghErr.IsRateLimited ||
			ghErr.StatusCode == http.StatusTooManyRequests ||
			ghErr.StatusCode == http.StatusRequestTimeout ||
			ghErr.StatusCode >= 500
	}
	return isTokenExchangeTransportError(err)
}

func isGitHubNotFoundAPIError(err error) bool {
	var ghErr *GitHubAPIError
	return errors.As(err, &ghErr) && ghErr.StatusCode == http.StatusNotFound
}

func tokenExchangeRateLimitHeader(texErr *githubauth.TokenExchangeError) http.Header {
	if texErr == nil {
		return nil
	}
	ra := strings.TrimSpace(texErr.RetryAfter)
	isRateLimited := texErr.RateLimited || texErr.StatusCode == http.StatusTooManyRequests
	var rs string
	if isRateLimited {
		rs = strings.TrimSpace(texErr.RateLimitReset)
	}
	if ra == "" && rs == "" && !isRateLimited {
		return nil
	}
	hdr := make(http.Header)
	if ra != "" {
		hdr.Set("Retry-After", ra)
	}
	if rs != "" {
		hdr.Set("X-RateLimit-Reset", rs)
	}
	if texErr.RateLimited && texErr.StatusCode == http.StatusForbidden {
		hdr.Set("X-RateLimit-Remaining", "0")
	}
	return hdr
}

type prMetadataRefreshResult struct {
	draftKnown           bool
	stateKnown           bool
	baseKnown            bool
	headKnown            bool
	isClosed             bool
	headMismatch         bool
	baseMismatch         bool
	liveBaseSHA          string
	liveBaseRef          string
	quotaUntil           time.Time
	transient            bool
	anonymousAuthFailure bool
	credentialBlocked    bool
	accessConfirmed      bool
	err                  error
}

func (m *Manager) resolveStaticGitHubToken() string {
	if m == nil {
		return ""
	}
	if m.githubTokenResolver != nil {
		return strings.TrimSpace(m.githubTokenResolver())
	}
	return m.githubToken
}

func (m *Manager) rehydratePersistedPRMetadata(ctx context.Context, normRepo string, cand *PRCandidate, forceFetch bool) prMetadataRefreshResult {
	if m == nil || cand == nil || (!forceFetch && strings.TrimSpace(cand.PRBody) != "" && strings.TrimSpace(cand.BaseRef) != "") {
		return prMetadataRefreshResult{}
	}
	if m.githubTokenProvider == nil && m.githubTokenResolver == nil && m.githubToken == "" && m.githubAPIBase == "" {
		// Offline / unconfigured GitHub metadata client: do not block draft/state checks.
		return prMetadataRefreshResult{draftKnown: true, stateKnown: true, baseKnown: true, headKnown: true}
	}
	if m.quotaGovernor != nil {
		if until, limited := m.quotaGovernor.BackoffUntil(); limited {
			m.log("autoreview: skipping PR body rehydration for %s#%d during GitHub quota backoff until %s",
				normRepo, cand.PRNumber, until.UTC().Format(time.RFC3339))
			return prMetadataRefreshResult{quotaUntil: until}
		}
	}
	owner, repoName, ok := strings.Cut(normRepo, "/")
	if !ok || owner == "" || repoName == "" {
		return prMetadataRefreshResult{}
	}

	var (
		retriedAuthRefresh bool
		prevRejectedToken  string
		rawBody            []byte
	)
	for {
		var token string
		if m.githubTokenProvider != nil {
			tok, err := m.githubTokenProvider(ctx)
			if err != nil {
				var quotaUntil time.Time
				if m.quotaGovernor != nil {
					if until, limited := m.quotaGovernor.BackoffUntil(); limited {
						quotaUntil = until
					}
				}
				if ctx.Err() == nil {
					m.log("autoreview: warning: resolve GitHub token for PR body rehydration %s#%d: %v", normRepo, cand.PRNumber, err)
				}
				var texErr *githubauth.TokenExchangeError
				if errors.As(err, &texErr) {
					if texErr.IsTransient() {
						hdr := tokenExchangeRateLimitHeader(texErr)
						if m.quotaGovernor != nil && (texErr.RateLimited || texErr.StatusCode == http.StatusTooManyRequests || (hdr != nil && (hdr.Get("Retry-After") != "" || hdr.Get("X-RateLimit-Reset") != ""))) {
							m.quotaGovernor.Observe(texErr.StatusCode, hdr, texErr.Body)
							if until, limited := m.quotaGovernor.BackoffUntil(); limited && until.After(quotaUntil) {
								quotaUntil = until
							}
						}
						if hdr != nil && (hdr.Get("Retry-After") != "" || hdr.Get("X-RateLimit-Reset") != "") {
							if parsed := parseGitHubRateLimitReset(m.now(), hdr); parsed.After(quotaUntil) {
								quotaUntil = parsed
							}
						} else if texErr.RateLimited && quotaUntil.IsZero() {
							quotaUntil = parseGitHubRateLimitReset(m.now(), hdr)
						}
						return prMetadataRefreshResult{quotaUntil: quotaUntil, err: err, transient: true}
					}
					return prMetadataRefreshResult{quotaUntil: quotaUntil, err: err, transient: false, credentialBlocked: ctx.Err() == nil}
				}
				if ctx.Err() != nil {
					return prMetadataRefreshResult{quotaUntil: quotaUntil, err: err}
				}
				if isTokenProviderCredentialError(err) {
					return prMetadataRefreshResult{quotaUntil: quotaUntil, err: err, transient: false, credentialBlocked: true}
				}
				return prMetadataRefreshResult{quotaUntil: quotaUntil, err: err, transient: true}
			}
			token = strings.TrimSpace(tok)
			if retriedAuthRefresh && (token == "" || token == prevRejectedToken) {
				return prMetadataRefreshResult{
					err:               errors.New("HTTP 401: refreshed GitHub token unavailable or unchanged"),
					transient:         false,
					credentialBlocked: true,
				}
			}
		} else {
			token = m.resolveStaticGitHubToken()
			allowRevalidate := cand.ForceRetryFailed || (cand.Force && !cand.fromPersistedQueue && !cand.fromRetryTimer)
			if token != "" && !allowRevalidate {
				m.mu.Lock()
				staticRejected := m.rejectedStaticToken != "" && m.rejectedStaticToken == token
				m.mu.Unlock()
				if staticRejected {
					return prMetadataRefreshResult{
						err:               errors.New("HTTP 401: static GitHub token previously rejected"),
						transient:         false,
						credentialBlocked: true,
					}
				}
			}
		}
		apiBase := m.githubAPIBase
		if token == "" && apiBase == "" {
			// Offline / unconfigured GitHub metadata client: do not block draft/state checks.
			return prMetadataRefreshResult{draftKnown: true, stateKnown: true, baseKnown: true, headKnown: true}
		}
		if apiBase == "" {
			apiBase = DefaultGitHubAPIBase
		}
		if m.quotaGovernor != nil {
			if until, limited := m.quotaGovernor.BackoffUntil(); limited {
				m.log("autoreview: skipping PR body rehydration for %s#%d during GitHub quota backoff until %s",
					normRepo, cand.PRNumber, until.UTC().Format(time.RFC3339))
				return prMetadataRefreshResult{quotaUntil: until}
			}
		}
		rawURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", strings.TrimRight(apiBase, "/"), url.PathEscape(owner), url.PathEscape(repoName), cand.PRNumber)

		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			m.log("autoreview: warning: build PR body rehydration request for %s#%d: %v", normRepo, cand.PRNumber, err)
			return prMetadataRefreshResult{}
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "treedb-repo-mcp-autoreview")
		if token != "" {
			if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") {
				cancel()
				m.log("autoreview: warning: refusing to send GitHub token over non-HTTPS URL for PR body rehydration %s#%d", normRepo, cand.PRNumber)
				return prMetadataRefreshResult{}
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}

		baseClient := m.githubHTTPClient
		if baseClient == nil {
			baseClient = &http.Client{Timeout: 10 * time.Second}
		}
		originU, originErr := url.Parse(apiBase)
		client := *baseClient
		origCheck := baseClient.CheckRedirect
		client.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			if token != "" && (r.URL == nil || !strings.EqualFold(r.URL.Scheme, "https")) {
				return errors.New("autoreview: refusing non-HTTPS redirect with GitHub token")
			}
			if originErr != nil || r.URL == nil ||
				!strings.EqualFold(r.URL.Scheme, originU.Scheme) ||
				!strings.EqualFold(r.URL.Host, originU.Host) {
				return errors.New("autoreview: refusing cross-origin GitHub redirect")
			}
			if origCheck != nil {
				return origCheck(r, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			if ctx.Err() == nil {
				m.log("autoreview: warning: refetch PR body for %s#%d failed: %v", normRepo, cand.PRNumber, err)
			}
			transient := !strings.Contains(err.Error(), "autoreview: refusing")
			return prMetadataRefreshResult{err: err, transient: transient}
		}
		bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			if ctx.Err() == nil {
				m.log("autoreview: warning: read PR body response for %s#%d failed: %v", normRepo, cand.PRNumber, readErr)
			}
			return prMetadataRefreshResult{err: readErr, transient: true}
		}
		if resp.StatusCode == http.StatusUnauthorized && token != "" && m.githubTokenProvider != nil && m.githubTokenInvalidator != nil && !retriedAuthRefresh {
			m.githubTokenInvalidator(token)
			prevRejectedToken = token
			retriedAuthRefresh = true
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			var quotaUntil time.Time
			if m.quotaGovernor != nil {
				m.quotaGovernor.Observe(resp.StatusCode, resp.Header, string(bodyBytes))
				if until, limited := m.quotaGovernor.BackoffUntil(); limited {
					quotaUntil = until
				}
			}
			if ctx.Err() == nil {
				m.log("autoreview: warning: refetch PR body for %s#%d returned HTTP %d", normRepo, cand.PRNumber, resp.StatusCode)
			}
			if token != "" && resp.StatusCode == http.StatusNotFound {
				// GitHub returns 404 when the token lacks Pull requests: read access
				// (even if GET /repos/{owner}/{repo} succeeds via repository metadata
				// access). Probe GET /repos/{owner}/{repo}/pulls?state=all&per_page=1
				// with the same token to distinguish a confirmed missing PR (probe 2xx)
				// from an access-masked 404 or inconclusive probe error.
				if !quotaUntil.IsZero() {
					return prMetadataRefreshResult{
						quotaUntil: quotaUntil,
						transient:  true,
						err:        fmt.Errorf("HTTP 404 (PR access probe deferred by GitHub quota backoff)"),
					}
				}
				prProbeURL := fmt.Sprintf("%s/repos/%s/%s/pulls?state=all&per_page=1", strings.TrimRight(apiBase, "/"), url.PathEscape(owner), url.PathEscape(repoName))
				probeCtx, probeCancel := context.WithTimeout(ctx, 10*time.Second)
				probeReq, pErr := http.NewRequestWithContext(probeCtx, http.MethodGet, prProbeURL, nil)
				if pErr != nil {
					probeCancel()
					return prMetadataRefreshResult{quotaUntil: quotaUntil, transient: true, err: fmt.Errorf("HTTP 404 (build PR access probe: %w)", pErr)}
				}
				probeReq.Header.Set("Accept", "application/vnd.github+json")
				probeReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
				probeReq.Header.Set("User-Agent", "treedb-repo-mcp-autoreview")
				probeReq.Header.Set("Authorization", "Bearer "+token)
				probeResp, pErr := client.Do(probeReq)
				if pErr != nil {
					probeCancel()
					if ctx.Err() != nil {
						return prMetadataRefreshResult{err: ctx.Err()}
					}
					return prMetadataRefreshResult{
						quotaUntil: quotaUntil,
						transient:  !strings.Contains(pErr.Error(), "autoreview: refusing"),
						err:        fmt.Errorf("HTTP 404 (PR access probe failed: %w)", pErr),
					}
				}
				probeBody, probeReadErr := io.ReadAll(io.LimitReader(probeResp.Body, 256<<10))
				_ = probeResp.Body.Close()
				probeCancel()
				if probeReadErr != nil {
					if ctx.Err() != nil {
						return prMetadataRefreshResult{err: ctx.Err()}
					}
					return prMetadataRefreshResult{quotaUntil: quotaUntil, transient: true, err: fmt.Errorf("HTTP 404 (read PR access probe: %w)", probeReadErr)}
				}
				if probeResp.StatusCode == http.StatusUnauthorized && m.githubTokenProvider != nil && m.githubTokenInvalidator != nil && !retriedAuthRefresh {
					m.githubTokenInvalidator(token)
					prevRejectedToken = token
					retriedAuthRefresh = true
					continue
				}
				if probeResp.StatusCode >= 200 && probeResp.StatusCode < 300 {
					if m.githubTokenProvider == nil && token != "" {
						m.mu.Lock()
						if m.rejectedStaticToken != "" {
							m.rejectedStaticToken = ""
						}
						m.mu.Unlock()
					}
					if m.quotaGovernor != nil {
						m.quotaGovernor.Observe(probeResp.StatusCode, probeResp.Header, "")
					}
					return prMetadataRefreshResult{
						quotaUntil:      quotaUntil,
						transient:       false,
						accessConfirmed: true,
						err:             fmt.Errorf("HTTP 404"),
					}
				}
				if m.quotaGovernor != nil {
					m.quotaGovernor.Observe(probeResp.StatusCode, probeResp.Header, string(probeBody))
					if until, limited := m.quotaGovernor.BackoffUntil(); limited && until.After(quotaUntil) {
						quotaUntil = until
					}
				}
				probeLower := strings.ToLower(string(probeBody))
				probeRateLimited403 := probeResp.StatusCode == http.StatusForbidden && (!quotaUntil.IsZero() ||
					strings.TrimSpace(probeResp.Header.Get("X-RateLimit-Remaining")) == "0" ||
					strings.TrimSpace(probeResp.Header.Get("Retry-After")) != "" ||
					strings.Contains(probeLower, "rate limit") ||
					strings.Contains(probeLower, "abuse detection"))
				if probeResp.StatusCode == http.StatusUnauthorized {
					if m.githubTokenProvider == nil {
						m.mu.Lock()
						m.rejectedStaticToken = token
						m.mu.Unlock()
					}
					return prMetadataRefreshResult{
						quotaUntil:        quotaUntil,
						credentialBlocked: true,
						err:               fmt.Errorf("HTTP 401: GitHub token rejected while verifying PR access for 404 PR"),
					}
				}
				if probeResp.StatusCode == http.StatusNotFound || (probeResp.StatusCode == http.StatusForbidden && !probeRateLimited403) {
					return prMetadataRefreshResult{
						quotaUntil:        quotaUntil,
						credentialBlocked: true,
						err:               fmt.Errorf("HTTP %d: pull requests for %s inaccessible with current GitHub credentials (PR returned 404)", probeResp.StatusCode, normRepo),
					}
				}
				return prMetadataRefreshResult{
					quotaUntil: quotaUntil,
					transient:  true,
					err:        fmt.Errorf("HTTP 404 (PR access probe returned HTTP %d)", probeResp.StatusCode),
				}
			}
			lowerBody := strings.ToLower(string(bodyBytes))
			isRateLimited403 := resp.StatusCode == http.StatusForbidden && (!quotaUntil.IsZero() ||
				strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
				strings.TrimSpace(resp.Header.Get("Retry-After")) != "" ||
				strings.Contains(lowerBody, "rate limit") ||
				strings.Contains(lowerBody, "abuse detection"))
			anonymousAuthError := token == "" && (resp.StatusCode == http.StatusNotFound ||
				resp.StatusCode == http.StatusUnauthorized ||
				(resp.StatusCode == http.StatusForbidden && !isRateLimited403))
			staticUnauthorized := m.githubTokenProvider == nil && token != "" && resp.StatusCode == http.StatusUnauthorized
			if staticUnauthorized {
				m.mu.Lock()
				m.rejectedStaticToken = token
				m.mu.Unlock()
			}
			authUnauthorized := token != "" && resp.StatusCode == http.StatusUnauthorized
			authPermissionDenied := token != "" && resp.StatusCode == http.StatusForbidden && !isRateLimited403
			credentialBlocked := authUnauthorized || authPermissionDenied
			transient := anonymousAuthError ||
				isRateLimited403 ||
				resp.StatusCode == http.StatusTooManyRequests ||
				resp.StatusCode == http.StatusRequestTimeout ||
				resp.StatusCode >= 500
			errMsg := fmt.Errorf("HTTP %d", resp.StatusCode)
			if anonymousAuthError {
				errMsg = fmt.Errorf("HTTP %d without GitHub REST credentials", resp.StatusCode)
			} else if staticUnauthorized {
				errMsg = fmt.Errorf("HTTP 401: static GitHub token rejected")
			} else if authUnauthorized {
				errMsg = fmt.Errorf("HTTP 401: GitHub authentication token rejected")
			} else if authPermissionDenied {
				errMsg = fmt.Errorf("HTTP 403: GitHub token lacks PR access")
			}
			return prMetadataRefreshResult{
				quotaUntil:           quotaUntil,
				transient:            transient,
				anonymousAuthFailure: anonymousAuthError,
				credentialBlocked:    credentialBlocked,
				err:                  errMsg,
			}
		}
		if m.githubTokenProvider == nil && token != "" {
			m.mu.Lock()
			if m.rejectedStaticToken != "" {
				m.rejectedStaticToken = ""
			}
			m.mu.Unlock()
		}
		if m.quotaGovernor != nil {
			m.quotaGovernor.Observe(resp.StatusCode, resp.Header, "")
		}
		rawBody = bodyBytes
		break
	}
	var res prMetadataRefreshResult
	if val, dt, _, gErr := jsonparser.Get(rawBody, "body"); gErr == nil {
		switch dt {
		case jsonparser.String:
			if parsed, pErr := jsonparser.ParseString(val); pErr == nil {
				cand.PRBody = parsed
			}
		case jsonparser.Null:
			cand.PRBody = ""
		}
	}
	if val, dt, _, gErr := jsonparser.Get(rawBody, "draft"); gErr == nil && dt == jsonparser.Boolean {
		if isDraft, pErr := jsonparser.ParseBoolean(val); pErr == nil {
			cand.IsDraft = isDraft
			res.draftKnown = true
		}
	}
	if val, dt, _, gErr := jsonparser.Get(rawBody, "state"); gErr == nil && dt == jsonparser.String {
		if parsed, pErr := jsonparser.ParseString(val); pErr == nil {
			switch strings.ToLower(strings.TrimSpace(parsed)) {
			case "open":
				res.stateKnown = true
				res.isClosed = false
			case "closed":
				res.stateKnown = true
				res.isClosed = true
			}
		}
	}
	if val, dt, _, gErr := jsonparser.Get(rawBody, "head", "sha"); gErr == nil && dt == jsonparser.String {
		if parsed, pErr := jsonparser.ParseString(val); pErr == nil {
			liveHead := strings.ToLower(strings.TrimSpace(parsed))
			if IsValidCommitSHA(liveHead) {
				res.headKnown = true
				if strings.TrimSpace(cand.HeadSHA) != "" && !strings.EqualFold(liveHead, strings.TrimSpace(cand.HeadSHA)) {
					res.headMismatch = true
				}
			}
		}
	}
	if strings.TrimSpace(cand.PRTitle) == "" {
		if val, dt, _, gErr := jsonparser.Get(rawBody, "title"); gErr == nil && dt == jsonparser.String {
			if parsed, pErr := jsonparser.ParseString(val); pErr == nil {
				cand.PRTitle = strings.TrimSpace(parsed)
			}
		}
	}
	if strings.TrimSpace(cand.PRURL) == "" {
		if val, dt, _, gErr := jsonparser.Get(rawBody, "html_url"); gErr == nil && dt == jsonparser.String {
			if parsed, pErr := jsonparser.ParseString(val); pErr == nil {
				cand.PRURL = strings.TrimSpace(parsed)
			}
		}
	}
	var liveBaseSHA, liveBaseRef string
	if val, dt, _, gErr := jsonparser.Get(rawBody, "base", "sha"); gErr == nil && dt == jsonparser.String {
		if parsed, pErr := jsonparser.ParseString(val); pErr == nil {
			liveBaseSHA = strings.ToLower(strings.TrimSpace(parsed))
		}
	}
	if val, dt, _, gErr := jsonparser.Get(rawBody, "base", "ref"); gErr == nil && dt == jsonparser.String {
		if parsed, pErr := jsonparser.ParseString(val); pErr == nil {
			liveBaseRef = strings.TrimSpace(parsed)
		}
	}
	if IsValidCommitSHA(liveBaseSHA) {
		res.baseKnown = true
	}
	if !res.headMismatch && res.baseKnown {
		if strings.TrimSpace(cand.BaseSHA) == "" {
			res.liveBaseSHA = liveBaseSHA
			res.liveBaseRef = liveBaseRef
			if liveBaseRef != "" {
				cand.BaseRef = liveBaseRef
			}
		} else if !strings.EqualFold(liveBaseSHA, strings.TrimSpace(cand.BaseSHA)) {
			res.baseMismatch = true
			res.liveBaseSHA = liveBaseSHA
			res.liveBaseRef = liveBaseRef
		} else if liveBaseRef != "" {
			cand.BaseRef = liveBaseRef
		}
	} else if !res.headMismatch && liveBaseRef != "" && strings.TrimSpace(cand.BaseSHA) == "" {
		cand.BaseRef = liveBaseRef
	}
	return res
}

// probePRAccessForMarker404 runs a PR-scoped GET /repos/{owner}/{repo}/pulls?state=all&per_page=1
// probe after a marker lookup returns HTTP 404 to distinguish confirmed missing PRs
// from access-masked 404s or inconclusive transient errors.
func (m *Manager) probePRAccessForMarker404(ctx context.Context, normRepo string, allowRevalidate bool) (prMetadataRefreshResult, bool) {
	if m == nil || (m.githubTokenProvider == nil && m.githubTokenResolver == nil && m.githubToken == "" && m.githubAPIBase == "") {
		return prMetadataRefreshResult{}, false
	}
	owner, repoName, ok := strings.Cut(normRepo, "/")
	if !ok || owner == "" || repoName == "" {
		return prMetadataRefreshResult{}, false
	}
	var (
		retriedAuthRefresh bool
		prevRejectedToken  string
	)
	for {
		if m.quotaGovernor != nil {
			if until, limited := m.quotaGovernor.BackoffUntil(); limited {
				return prMetadataRefreshResult{
					quotaUntil: until,
					transient:  true,
					err:        fmt.Errorf("HTTP 404 (PR access probe deferred by GitHub quota backoff)"),
				}, true
			}
		}
		var token string
		if m.githubTokenProvider != nil {
			tok, err := m.githubTokenProvider(ctx)
			if err != nil {
				var quotaUntil time.Time
				if m.quotaGovernor != nil {
					if until, limited := m.quotaGovernor.BackoffUntil(); limited {
						quotaUntil = until
					}
				}
				var texErr *githubauth.TokenExchangeError
				if errors.As(err, &texErr) {
					if texErr.IsTransient() {
						hdr := tokenExchangeRateLimitHeader(texErr)
						if m.quotaGovernor != nil && (texErr.RateLimited || texErr.StatusCode == http.StatusTooManyRequests || (hdr != nil && (hdr.Get("Retry-After") != "" || hdr.Get("X-RateLimit-Reset") != ""))) {
							m.quotaGovernor.Observe(texErr.StatusCode, hdr, texErr.Body)
							if until, limited := m.quotaGovernor.BackoffUntil(); limited && until.After(quotaUntil) {
								quotaUntil = until
							}
						}
						if hdr != nil && (hdr.Get("Retry-After") != "" || hdr.Get("X-RateLimit-Reset") != "") {
							if parsed := parseGitHubRateLimitReset(m.now(), hdr); parsed.After(quotaUntil) {
								quotaUntil = parsed
							}
						} else if texErr.RateLimited && quotaUntil.IsZero() {
							quotaUntil = parseGitHubRateLimitReset(m.now(), hdr)
						}
						return prMetadataRefreshResult{quotaUntil: quotaUntil, transient: true, err: err}, true
					}
					return prMetadataRefreshResult{quotaUntil: quotaUntil, credentialBlocked: ctx.Err() == nil, err: err}, true
				}
				if ctx.Err() != nil {
					return prMetadataRefreshResult{err: ctx.Err()}, true
				}
				if isTokenProviderCredentialError(err) {
					return prMetadataRefreshResult{quotaUntil: quotaUntil, credentialBlocked: true, err: err}, true
				}
				return prMetadataRefreshResult{quotaUntil: quotaUntil, transient: true, err: err}, true
			}
			token = strings.TrimSpace(tok)
			if retriedAuthRefresh && (token == "" || token == prevRejectedToken) {
				return prMetadataRefreshResult{
					credentialBlocked: true,
					err:               errors.New("HTTP 401: refreshed GitHub token unavailable or unchanged"),
				}, true
			}
		} else {
			token = m.resolveStaticGitHubToken()
			if token != "" && !allowRevalidate {
				m.mu.Lock()
				staticRejected := m.rejectedStaticToken != "" && m.rejectedStaticToken == token
				m.mu.Unlock()
				if staticRejected {
					return prMetadataRefreshResult{
						credentialBlocked: true,
						err:               errors.New("HTTP 401: static GitHub token previously rejected"),
					}, true
				}
			}
		}
		if token == "" {
			return prMetadataRefreshResult{
				transient: true,
				err:       errors.New("HTTP 404 without GitHub REST credentials"),
			}, true
		}
		apiBase := m.githubAPIBase
		if apiBase == "" {
			apiBase = DefaultGitHubAPIBase
		}
		prProbeURL := fmt.Sprintf("%s/repos/%s/%s/pulls?state=all&per_page=1", strings.TrimRight(apiBase, "/"), url.PathEscape(owner), url.PathEscape(repoName))
		probeCtx, probeCancel := context.WithTimeout(ctx, 10*time.Second)
		probeReq, pErr := http.NewRequestWithContext(probeCtx, http.MethodGet, prProbeURL, nil)
		if pErr != nil {
			probeCancel()
			return prMetadataRefreshResult{transient: true, err: fmt.Errorf("HTTP 404 (build PR access probe: %w)", pErr)}, true
		}
		if probeReq.URL == nil || !strings.EqualFold(probeReq.URL.Scheme, "https") {
			probeCancel()
			return prMetadataRefreshResult{}, false
		}
		probeReq.Header.Set("Accept", "application/vnd.github+json")
		probeReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		probeReq.Header.Set("User-Agent", "treedb-repo-mcp-autoreview")
		probeReq.Header.Set("Authorization", "Bearer "+token)

		baseClient := m.githubHTTPClient
		if baseClient == nil {
			baseClient = &http.Client{Timeout: 10 * time.Second}
		}
		originU, originErr := url.Parse(apiBase)
		client := *baseClient
		origCheck := baseClient.CheckRedirect
		client.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			if r.URL == nil || !strings.EqualFold(r.URL.Scheme, "https") {
				return errors.New("autoreview: refusing non-HTTPS redirect with GitHub token")
			}
			if originErr != nil || !strings.EqualFold(r.URL.Scheme, originU.Scheme) || !strings.EqualFold(r.URL.Host, originU.Host) {
				return errors.New("autoreview: refusing cross-origin GitHub redirect")
			}
			if origCheck != nil {
				return origCheck(r, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
		probeResp, pErr := client.Do(probeReq)
		if pErr != nil {
			probeCancel()
			if ctx.Err() != nil {
				return prMetadataRefreshResult{err: ctx.Err()}, true
			}
			return prMetadataRefreshResult{
				transient: !strings.Contains(pErr.Error(), "autoreview: refusing"),
				err:       fmt.Errorf("HTTP 404 (PR access probe failed: %w)", pErr),
			}, true
		}
		probeBody, probeReadErr := io.ReadAll(io.LimitReader(probeResp.Body, 256<<10))
		_ = probeResp.Body.Close()
		probeCancel()
		if probeReadErr != nil {
			if ctx.Err() != nil {
				return prMetadataRefreshResult{err: ctx.Err()}, true
			}
			return prMetadataRefreshResult{transient: true, err: fmt.Errorf("HTTP 404 (read PR access probe: %w)", probeReadErr)}, true
		}
		if probeResp.StatusCode == http.StatusUnauthorized && m.githubTokenProvider != nil && m.githubTokenInvalidator != nil && !retriedAuthRefresh {
			m.githubTokenInvalidator(token)
			prevRejectedToken = token
			retriedAuthRefresh = true
			continue
		}
		if probeResp.StatusCode >= 200 && probeResp.StatusCode < 300 {
			if m.githubTokenProvider == nil && token != "" {
				m.mu.Lock()
				if m.rejectedStaticToken != "" {
					m.rejectedStaticToken = ""
				}
				m.mu.Unlock()
			}
			if m.quotaGovernor != nil {
				m.quotaGovernor.Observe(probeResp.StatusCode, probeResp.Header, "")
			}
			return prMetadataRefreshResult{transient: false, accessConfirmed: true, err: fmt.Errorf("HTTP 404")}, true
		}
		var quotaUntil time.Time
		if m.quotaGovernor != nil {
			m.quotaGovernor.Observe(probeResp.StatusCode, probeResp.Header, string(probeBody))
			if until, limited := m.quotaGovernor.BackoffUntil(); limited {
				quotaUntil = until
			}
		}
		probeLower := strings.ToLower(string(probeBody))
		probeRateLimited403 := probeResp.StatusCode == http.StatusForbidden && (!quotaUntil.IsZero() ||
			strings.TrimSpace(probeResp.Header.Get("X-RateLimit-Remaining")) == "0" ||
			strings.TrimSpace(probeResp.Header.Get("Retry-After")) != "" ||
			strings.Contains(probeLower, "rate limit") ||
			strings.Contains(probeLower, "abuse detection"))
		if probeResp.StatusCode == http.StatusTooManyRequests || probeRateLimited403 {
			if parsed := parseGitHubRateLimitReset(m.now(), probeResp.Header); parsed.After(quotaUntil) {
				quotaUntil = parsed
			}
		}
		if probeResp.StatusCode == http.StatusUnauthorized {
			if m.githubTokenProvider == nil {
				m.mu.Lock()
				m.rejectedStaticToken = token
				m.mu.Unlock()
			}
			return prMetadataRefreshResult{
				quotaUntil:        quotaUntil,
				credentialBlocked: true,
				err:               fmt.Errorf("HTTP 401: GitHub token rejected while verifying PR access for 404 marker lookup"),
			}, true
		}
		if probeResp.StatusCode == http.StatusNotFound || (probeResp.StatusCode == http.StatusForbidden && !probeRateLimited403) {
			return prMetadataRefreshResult{
				quotaUntil:        quotaUntil,
				credentialBlocked: true,
				err:               fmt.Errorf("HTTP %d: pull requests for %s inaccessible with current GitHub credentials (marker lookup returned 404)", probeResp.StatusCode, normRepo),
			}, true
		}
		return prMetadataRefreshResult{
			quotaUntil: quotaUntil,
			transient:  true,
			err:        fmt.Errorf("HTTP 404 (PR access probe returned HTTP %d)", probeResp.StatusCode),
		}, true
	}
}

// Start launches the bounded worker pool consuming submitted PR candidates.
// Calling Start more than once or after Close is a safe no-op.
func (m *Manager) Start(ctx context.Context) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	var (
		loadedPaused     bool
		loadedItems      []QueueItem
		loadedCorruptIDs []string
		hydrateOK        bool
		failClosed       bool
	)
	if m.store != nil {
		paused, pErr := m.store.QueuePaused()
		if pErr != nil {
			if !errors.Is(pErr, ErrStoreClosed) {
				failClosed = true
				m.log("autoreview: failed to load persisted queue paused state (failing closed): %v", pErr)
			}
		} else {
			items, corruptIDs, lErr := m.store.ListQueueItemsTolerant()
			if lErr != nil {
				if !errors.Is(lErr, ErrStoreClosed) {
					failClosed = true
					m.log("autoreview: failed to load persisted queue items (failing closed): %v", lErr)
				}
			} else {
				loadedPaused = paused
				loadedItems = items
				loadedCorruptIDs = corruptIDs
				hydrateOK = true
			}
		}
	}

	var loadedExistingRecs map[string]ReviewRecord
	if hydrateOK && len(loadedItems) > 0 {
		loadedExistingRecs = m.loadHydrationExistingRecords(loadedItems)
	}
	var (
		deferredRetries []QueueItem
		invalidIDs      []string
	)
	m.mu.Lock()
	if m.started || m.closed {
		m.mu.Unlock()
		return
	}
	if failClosed {
		m.queuePaused = true
		m.hydrationFailed = true
	} else if hydrateOK {
		m.queuePaused = loadedPaused
		m.hydrationFailed = false
		deferredRetries, invalidIDs = m.hydrateQueueItemsLocked(loadedItems, loadedExistingRecs)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	m.workerCtx = workerCtx
	m.cancel = cancel
	m.started = true
	m.retryOverflowPending = true
	m.retryOverflowGen++
	m.stopRetryWatch = context.AfterFunc(workerCtx, m.cancelRetryTimers)
	for i := 0; i < m.maxConcurrency; i++ {
		m.wg.Add(1)
		go m.workerLoop(workerCtx)
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.refillRetryTimersFromStore()
	}()
	m.mu.Unlock()
	if len(loadedCorruptIDs) > 0 {
		invalidIDs = append(invalidIDs, loadedCorruptIDs...)
	}
	if len(invalidIDs) > 0 {
		m.discardMalformedPersistedQueueItems(invalidIDs)
	}
	if len(deferredRetries) > 0 {
		m.armHydratedDeferredRetries(deferredRetries)
	}
}

func (m *Manager) workerLoop(ctx context.Context) {
	defer m.wg.Done()
	for {
		permit, ok := m.nextWorkerPermit(ctx)
		if !ok {
			return
		}
		if !m.runWorkerPermit(ctx, permit) {
			return
		}
	}
}

func (m *Manager) deletePersistedQueueItemOnDispatch(ctx context.Context, recID string, expectedEnqueueSeq uint64) {
	if m == nil || m.store == nil || recID == "" {
		return
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	closing := m.closed || (ctx != nil && ctx.Err() != nil) || (m.workerCtx != nil && m.workerCtx.Err() != nil)
	_, stillQueued := m.inQueued[recID]
	_, stillDeferred := m.quotaDeferredModes[recID]
	hasFallback := false
	for _, p := range m.inFlightPermits[recID] {
		if p != nil && p.hasFallbackResubmit {
			hasFallback = true
			break
		}
	}
	m.mu.Unlock()
	if closing || stillQueued || stillDeferred || hasFallback {
		return
	}
	if expectedEnqueueSeq > 0 {
		deleted, err := m.store.DeleteQueueItemIfSeqMatch(recID, expectedEnqueueSeq)
		if err != nil {
			if !errors.Is(err, ErrStoreClosed) {
				m.log("autoreview: failed to delete dispatched queue item %s: %v", recID, err)
			}
			return
		}
		if !deleted {
			return
		}
	} else {
		if _, err := m.store.DeleteQueueItem(recID); err != nil {
			if !errors.Is(err, ErrStoreClosed) {
				m.log("autoreview: failed to delete dispatched queue item %s: %v", recID, err)
			}
			return
		}
	}
	m.mu.Lock()
	m.clearIndeterminateQueueIDLocked(recID)
	delete(m.parkedCredQueueIDs, recID)
	m.mu.Unlock()
}

func (m *Manager) runWorkerPermit(ctx context.Context, permit workerPermit) bool {
	quotaDeferred := false
	triggerRefill := false
	defer func() {
		m.releaseWorkerPermit(permit, quotaDeferred && ctx.Err() == nil, triggerRefill)
	}()
	if ctx.Err() != nil {
		return false
	}
	triggerRefill = true
	cand := permit.cand
	cand.retryMeta = permit.meta
	_, deferred, err := m.runOnceInternal(ctx, cand, workerRunContext{
		fromWorker:         true,
		deleteQueueOnClaim: true,
		queueEnqueueSeq:    permit.meta.enqueueSeq,
		isProbe:            permit.isProbe,
		probeEpoch:         permit.epoch,
		inFlight:           permit.inFlight,
	})
	quotaDeferred = deferred
	if err != nil && !errors.Is(err, ErrHeadSHAMismatch) && !errors.Is(err, ErrProviderQuotaPaused) && !errors.Is(err, ErrClaimSuperseded) && !quotaDeferred {
		m.log("autoreview: worker error for %s#%d@%s: %v", permit.cand.Repo, permit.cand.PRNumber, shortSHA(permit.cand.HeadSHA), err)
	}
	return true
}

// SubmitResult classifies the outcome of a non-blocking Manager.TrySubmit call.
type SubmitResult string

const (
	SubmitQueued            SubmitResult = "queued"
	SubmitDuplicate         SubmitResult = "duplicate"
	SubmitQueueFull         SubmitResult = "queue_full"
	SubmitStoreError        SubmitResult = "store_error"
	SubmitSyncIndeterminate SubmitResult = "store_sync_indeterminate"
	SubmitClosed            SubmitResult = "closed"
	SubmitInvalid           SubmitResult = "invalid"
)

// TrySubmit performs a non-blocking bounded enqueue of cand and distinguishes
// fresh enqueues from duplicates (returning the retained mode), queue exhaustion,
// closed manager, or invalid inputs.
func (m *Manager) TrySubmit(cand PRCandidate) (SubmitResult, string) {
	return m.TrySubmitWithSource(cand, "", "")
}

// TrySubmitWithDisplayMode behaves like TrySubmit while recording displayMode
// (if non-empty) as the retained effective mode returned to duplicate callers.
// cand.Mode itself is preserved unchanged for RunOnce.
func (m *Manager) TrySubmitWithDisplayMode(cand PRCandidate, displayMode string) (SubmitResult, string) {
	return m.TrySubmitWithSource(cand, displayMode, "")
}

func (m *Manager) findPendingEntryPtrLocked(recID string) *queuedCandidate {
	for _, slice := range [][]queuedCandidate{m.pendingPinned, m.pendingHigh, m.pendingNormal, m.pendingLow} {
		for i := range slice {
			if slice[i].recID == recID {
				return &slice[i]
			}
		}
	}
	return nil
}

func (m *Manager) resolveDuplicateDisplayMode(recID string, retainedCand PRCandidate, forceRetry bool, cfgMode, fallback string) string {
	if explicit := strings.ToLower(strings.TrimSpace(retainedCand.Mode)); explicit != "" {
		return explicit
	}
	mode := strings.ToLower(strings.TrimSpace(fallback))
	if mode == "" {
		mode = cfgMode
	}
	if m == nil || m.store == nil {
		return mode
	}
	if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok {
		if recordAppliesRestrictiveMode(rec, retainedCand.IsDraft, forceRetry, m.now()) {
			return MoreRestrictiveReviewMode(mode, rec.Mode)
		}
		return mode
	}
	if strings.TrimSpace(retainedCand.storedRetryMode) != "" {
		return MoreRestrictiveReviewMode(mode, retainedCand.storedRetryMode)
	}
	return mode
}

// TrySubmitWithSource behaves like TrySubmitWithDisplayMode while also
// recording the submission source ("poll", "webhook", "manual", "retry", or "")
// and writing through to TreeDB when a store is configured.
func (m *Manager) TrySubmitWithSource(cand PRCandidate, displayMode, source string) (SubmitResult, string) {
	res, mode, _ := m.trySubmitWithSource(cand, displayMode, source, 0, 0)
	return res, mode
}

func (m *Manager) trySubmitWithSource(cand PRCandidate, displayMode, source string, retrySeqGuard, requirePersistedRetrySeq uint64) (SubmitResult, string, bool) {
	if m == nil {
		return SubmitClosed, "", false
	}
	normRepo := NormalizeRepoPattern(cand.Repo)
	allowEmptyBase := cand.fromPersistedQueue && strings.TrimSpace(cand.BaseSHA) == ""
	if _, err := config.ValidateGitHubRepoSlug(normRepo); err != nil || cand.PRNumber <= 0 || !IsValidCommitSHA(cand.HeadSHA) || (!allowEmptyBase && !IsValidCommitSHA(cand.BaseSHA)) {
		return SubmitInvalid, "", false
	}
	recID := ReviewRecordID(normRepo, cand.PRNumber, cand.HeadSHA)
	if m.onSubmitHook != nil {
		m.onSubmitHook(recID)
	}
	effMode := strings.ToLower(strings.TrimSpace(displayMode))
	if effMode == "" {
		effMode = strings.ToLower(strings.TrimSpace(cand.Mode))
	}
	normSource := strings.ToLower(strings.TrimSpace(source))

	var triggerRefill bool
	defer func() {
		if triggerRefill {
			m.refillRetryTimersFromStore()
		}
	}()
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	if effMode == "" {
		effMode = m.cfg.EffectiveMode()
	}
	if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return SubmitClosed, "", false
	}
	if m.hydrationFailed {
		m.mu.Unlock()
		return SubmitStoreError, "", false
	}
	if retrySeqGuard > 0 && retrySeqGuard <= m.canceledRetrySeq[recID] {
		m.mu.Unlock()
		return SubmitClosed, "", true
	}
	if requirePersistedRetrySeq > 0 {
		store := m.store
		m.mu.Unlock()
		if store == nil {
			return SubmitDuplicate, "", false
		}
		cur, ok, gErr := store.GetQueueItem(recID)
		if gErr != nil {
			if errors.Is(gErr, ErrStoreClosed) {
				return SubmitClosed, "", false
			}
			m.log("autoreview: failed to verify persisted retry %s: %v", recID, gErr)
			return SubmitStoreError, "", false
		}
		if !ok || cur.EnqueueSeq != requirePersistedRetrySeq ||
			(!cur.IsPersistedRetry && !(retrySeqGuard > 0 && cur.DeferredUntil == 0)) ||
			(retrySeqGuard == 0 && normSource == "retry" && cur.DeferredUntil > m.now().Unix()) {
			return SubmitDuplicate, "", false
		}
		m.mu.Lock()
		if !cur.IsPersistedRetry && m.isRunningLocked(recID) {
			m.mu.Unlock()
			return SubmitDuplicate, "", false
		}
		if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
			m.mu.Unlock()
			return SubmitClosed, "", false
		}
		if retrySeqGuard > 0 && retrySeqGuard <= m.canceledRetrySeq[recID] {
			m.mu.Unlock()
			return SubmitClosed, "", true
		}
	}
	if existingMode, exists := m.inQueued[recID]; exists {
		ptr := m.findPendingEntryPtrLocked(recID)
		needUpgrade := ptr != nil &&
			((cand.Force && !ptr.cand.Force) || (cand.ForceRetryFailed && !ptr.cand.ForceRetryFailed && !m.inQueuedForce[recID]))
		if !needUpgrade {
			if cand.ForceRetryFailed {
				m.inQueuedForce[recID] = true
			}
			retainedCand := cand
			forceRetry := cand.ForceRetryFailed || m.inQueuedForce[recID]
			if ptr != nil {
				retainedCand = ptr.cand
				forceRetry = forceRetry || ptr.cand.ForceRetryFailed
			}
			cfgMode := m.cfg.EffectiveMode()
			m.mu.Unlock()
			return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
		}
		nowUnix := m.now().Unix()
		prevCand := ptr.cand
		if m.inQueuedForce[recID] {
			prevCand.ForceRetryFailed = true
		}
		prevItem := buildQueueItemFromCandidate(
			prevCand,
			recID,
			ptr.priority,
			ptr.priorityOverride,
			ptr.pinnedTop,
			ptr.pinSeq,
			ptr.seq,
			ptr.source,
			ptr.enqueuedAt,
			nowUnix,
		)
		upgradedItem := prevItem
		upgradedItem.Force = upgradedItem.Force || cand.Force
		upgradedItem.ForceRetryFailed = upgradedItem.ForceRetryFailed || cand.ForceRetryFailed
		if m.mutatingQueueIDs == nil {
			m.mutatingQueueIDs = make(map[string]struct{})
		}
		m.mutatingQueueIDs[recID] = struct{}{}
		m.mu.Unlock()
		defer m.releaseMutatingQueueID(recID)

		var (
			persistedUp        QueueItem
			hasStoredUp        bool
			effStoredUpForceRt bool
		)
		if m.store != nil {
			localSeq := prevItem.EnqueueSeq
			m.mu.Lock()
			_, isIndet := m.indeterminateQueueIDs[recID]
			m.mu.Unlock()
			rec, hasRec, _ := m.store.Get(recID)
			curStored, ok, gErr := m.store.GetQueueItem(recID)
			if gErr != nil {
				if errors.Is(gErr, ErrStoreClosed) {
					return SubmitClosed, "", false
				}
				m.log("autoreview: failed to read stored queue row for duplicate upgrade %s: %v", recID, gErr)
				return SubmitStoreError, "", false
			}
			if !ok || (curStored.EnqueueSeq != localSeq && !(isIndet && !curStored.IsPersistedRetry && curStored.EnqueueSeq >= localSeq)) {
				return SubmitStoreError, "", false
			}
			upgradedItem = curStored
			upgradedItem.IsPersistedRetry = false
			upgradedItem.DeferredUntil = 0
			upgradedItem.Force = upgradedItem.Force || cand.Force
			upgradedItem.ForceRetryFailed = effectiveStoredQueueForceRetry(curStored, rec, hasRec) || cand.ForceRetryFailed
			upgradedItem.UpdatedAt = nowUnix
			allocSeq := upgradedItem.EnqueueSeq == 0 || (cand.ForceRetryFailed && hasRec && rec.ConsumedForceEnqueueSeq >= upgradedItem.EnqueueSeq)
			var err error
			persistedUp, _, err = m.store.UpsertQueueItemWithOptions(upgradedItem, QueueUpsertOptions{
				AllocateEnqueueSeq: allocSeq,
				RequireExpectedSeq: true,
				ExpectedSeq:        curStored.EnqueueSeq,
				RequireUnchanged:   &curStored,
			})
			if err != nil {
				if errors.Is(err, ErrStoreClosed) {
					return SubmitClosed, "", false
				}
				if errors.Is(err, ErrQueueOwnershipMismatch) {
					return SubmitStoreError, "", false
				}
				m.log("autoreview: failed to persist duplicate upgrade for %s: %v", recID, err)
				if errors.Is(err, ErrQueueSyncIndeterminate) {
					m.markIndeterminateQueueID(recID)
					return SubmitSyncIndeterminate, "", false
				}
				return SubmitStoreError, "", false
			}
			hasStoredUp = true
			effStoredUpForceRt = effectiveStoredQueueForceRetry(persistedUp, rec, hasRec)
		}

		m.mu.Lock()
		retainedCand := prevCand
		retainedCand.Force = retainedCand.Force || cand.Force
		retainedCand.ForceRetryFailed = retainedCand.ForceRetryFailed || cand.ForceRetryFailed
		if hasStoredUp {
			m.reconcileLiveEntryFromStoredLocked(recID, persistedUp, effStoredUpForceRt)
			if cur := m.findPendingEntryPtrLocked(recID); cur != nil {
				retainedCand = cur.cand
			} else {
				retainedCand.Force = retainedCand.Force || persistedUp.Force
				retainedCand.ForceRetryFailed = retainedCand.ForceRetryFailed || effStoredUpForceRt
			}
		} else {
			if cur := m.findPendingEntryPtrLocked(recID); cur != nil {
				cur.cand.Force = cur.cand.Force || cand.Force
				cur.cand.ForceRetryFailed = cur.cand.ForceRetryFailed || cand.ForceRetryFailed
				retainedCand = cur.cand
			}
			if cand.ForceRetryFailed {
				if _, stillInQ := m.inQueued[recID]; stillInQ {
					m.inQueuedForce[recID] = true
				}
			}
		}
		m.clearIndeterminateQueueIDLocked(recID)
		forceRetry := retainedCand.ForceRetryFailed || m.inQueuedForce[recID]
		cfgMode := m.cfg.EffectiveMode()
		m.mu.Unlock()
		return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
	}
	if existingMode, exists := m.quotaDeferredModes[recID]; exists {
		defIdx := -1
		for i := range m.quotaDeferred {
			if candidateRecordID(m.quotaDeferred[i]) == recID {
				defIdx = i
				break
			}
		}
		needUpgrade := defIdx >= 0 &&
			((cand.Force && !m.quotaDeferred[defIdx].Force) ||
				(cand.ForceRetryFailed && !m.quotaDeferred[defIdx].ForceRetryFailed && !m.inQueuedForce[recID]))
		if !needUpgrade {
			if cand.ForceRetryFailed {
				m.inQueuedForce[recID] = true
			}
			retainedCand := cand
			forceRetry := cand.ForceRetryFailed || m.inQueuedForce[recID]
			if defIdx >= 0 {
				retainedCand = m.quotaDeferred[defIdx]
				forceRetry = forceRetry || retainedCand.ForceRetryFailed
			}
			cfgMode := m.cfg.EffectiveMode()
			m.mu.Unlock()
			return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
		}
		nowUnix := m.now().Unix()
		prevItem, _, _ := m.findLiveQueuedItemLocked(recID)
		upgradedItem := prevItem
		upgradedItem.Force = upgradedItem.Force || cand.Force
		upgradedItem.ForceRetryFailed = upgradedItem.ForceRetryFailed || cand.ForceRetryFailed
		if m.mutatingQueueIDs == nil {
			m.mutatingQueueIDs = make(map[string]struct{})
		}
		m.mutatingQueueIDs[recID] = struct{}{}
		m.mu.Unlock()
		defer m.releaseMutatingQueueID(recID)

		var (
			persistedDef        QueueItem
			hasStoredDef        bool
			effStoredDefForceRt bool
		)
		if m.store != nil {
			localSeq := prevItem.EnqueueSeq
			m.mu.Lock()
			_, isIndet := m.indeterminateQueueIDs[recID]
			m.mu.Unlock()
			rec, hasRec, _ := m.store.Get(recID)
			curStored, ok, gErr := m.store.GetQueueItem(recID)
			if gErr != nil {
				if errors.Is(gErr, ErrStoreClosed) {
					return SubmitClosed, "", false
				}
				m.log("autoreview: failed to read stored queue row for quota-deferred upgrade %s: %v", recID, gErr)
				return SubmitStoreError, "", false
			}
			var upsertOpts QueueUpsertOptions
			if ok {
				if curStored.EnqueueSeq != localSeq && !(isIndet && !curStored.IsPersistedRetry && curStored.EnqueueSeq >= localSeq) {
					return SubmitStoreError, "", false
				}
				upgradedItem = curStored
				upgradedItem.IsPersistedRetry = false
				upgradedItem.DeferredUntil = 0
				upgradedItem.Force = upgradedItem.Force || cand.Force
				upgradedItem.ForceRetryFailed = effectiveStoredQueueForceRetry(curStored, rec, hasRec) || cand.ForceRetryFailed
				upgradedItem.UpdatedAt = nowUnix
				upsertOpts.RequireExpectedSeq = true
				upsertOpts.ExpectedSeq = curStored.EnqueueSeq
				upsertOpts.RequireUnchanged = &curStored
			} else {
				upsertOpts.RequireAbsent = true
			}
			upsertOpts.AllocateEnqueueSeq = upgradedItem.EnqueueSeq == 0 || (cand.ForceRetryFailed && hasRec && rec.ConsumedForceEnqueueSeq >= upgradedItem.EnqueueSeq)
			var err error
			persistedDef, _, err = m.store.UpsertQueueItemWithOptions(upgradedItem, upsertOpts)
			if err != nil {
				if errors.Is(err, ErrStoreClosed) {
					return SubmitClosed, "", false
				}
				if errors.Is(err, ErrQueueOwnershipMismatch) {
					return SubmitStoreError, "", false
				}
				m.log("autoreview: failed to persist quota-deferred upgrade for %s: %v", recID, err)
				if errors.Is(err, ErrQueueSyncIndeterminate) {
					m.markIndeterminateQueueID(recID)
					return SubmitSyncIndeterminate, "", false
				}
				return SubmitStoreError, "", false
			}
			hasStoredDef = true
			effStoredDefForceRt = effectiveStoredQueueForceRetry(persistedDef, rec, hasRec)
		}

		m.mu.Lock()
		retainedCand := cand
		if hasStoredDef {
			m.reconcileLiveEntryFromStoredLocked(recID, persistedDef, effStoredDefForceRt)
			for i := range m.quotaDeferred {
				if candidateRecordID(m.quotaDeferred[i]) == recID {
					retainedCand = m.quotaDeferred[i]
					break
				}
			}
		} else {
			for i := range m.quotaDeferred {
				if candidateRecordID(m.quotaDeferred[i]) == recID {
					m.quotaDeferred[i].Force = m.quotaDeferred[i].Force || cand.Force
					m.quotaDeferred[i].ForceRetryFailed = m.quotaDeferred[i].ForceRetryFailed || cand.ForceRetryFailed
					retainedCand = m.quotaDeferred[i]
					break
				}
			}
			if cand.ForceRetryFailed {
				if _, stillDef := m.quotaDeferredModes[recID]; stillDef {
					m.inQueuedForce[recID] = true
				}
			}
		}
		m.clearIndeterminateQueueIDLocked(recID)
		forceRetry := retainedCand.ForceRetryFailed || m.inQueuedForce[recID]
		cfgMode := m.cfg.EffectiveMode()
		m.mu.Unlock()
		return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
	}
	if m.quotaTripped {
		if p := m.findWindingDownQuotaPermitLocked(recID); p != nil {
			fallback := p.cand
			if p.hasFallbackResubmit {
				fallback = p.fallbackCand
			}
			prevForce := fallback.Force
			prevForceRetry := fallback.ForceRetryFailed
			fallback.Force = fallback.Force || cand.Force
			fallback.ForceRetryFailed = fallback.ForceRetryFailed || cand.ForceRetryFailed
			retMode := p.effMode
			needPersist := m.store != nil && (fallback.Force != prevForce || fallback.ForceRetryFailed != prevForceRetry || (!p.hasFallbackResubmit && (cand.Force || cand.ForceRetryFailed)))
			if !needPersist {
				p.hasFallbackResubmit = true
				p.fallbackCand = fallback
				p.fallbackEffMode = retMode
				m.mu.Unlock()
				return SubmitDuplicate, retMode, false
			}
			permitSeq := p.enqueueSeq
			permitMeta := p.meta
			permitPrio := permitMeta.priority
			if permitPrio == "" {
				permitPrio = p.priority
			}
			if permitPrio == "" {
				permitPrio = m.repoPriorityLocked(normRepo)
			}
			nowUnix := m.now().Unix()
			enqAt := permitMeta.enqueuedAt
			if enqAt <= 0 {
				enqAt = nowUnix
			}
			if m.mutatingQueueIDs == nil {
				m.mutatingQueueIDs = make(map[string]struct{})
			}
			m.mutatingQueueIDs[recID] = struct{}{}
			m.mu.Unlock()
			defer m.releaseMutatingQueueID(recID)

			m.mu.Lock()
			_, isIndet := m.indeterminateQueueIDs[recID]
			m.mu.Unlock()
			existingItem, existedBefore, gErr := m.store.GetQueueItem(recID)
			if gErr != nil {
				if errors.Is(gErr, ErrStoreClosed) {
					return SubmitClosed, "", false
				}
				m.log("autoreview: failed to load queue item for quota-winding upgrade %s: %v", recID, gErr)
				return SubmitStoreError, "", false
			}
			var (
				upgradedItem QueueItem
				upsertOpts   = QueueUpsertOptions{AllocateEnqueueSeq: true}
			)
			if existedBefore {
				if existingItem.EnqueueSeq != permitSeq && !(isIndet && !existingItem.IsPersistedRetry && existingItem.EnqueueSeq >= permitSeq) {
					return SubmitStoreError, "", false
				}
				upgradedItem = existingItem
				upgradedItem.Force = upgradedItem.Force || fallback.Force
				upgradedItem.ForceRetryFailed = upgradedItem.ForceRetryFailed || fallback.ForceRetryFailed
				upgradedItem.IsPersistedRetry = false
				upgradedItem.DeferredUntil = 0
				upgradedItem.UpdatedAt = nowUnix
				upsertOpts.RequireExpectedSeq = true
				upsertOpts.ExpectedSeq = existingItem.EnqueueSeq
				upsertOpts.RequireUnchanged = &existingItem
			} else {
				upgradedItem = buildQueueItemFromCandidate(
					fallback,
					recID,
					permitPrio,
					permitMeta.priorityOverride,
					permitMeta.pinnedTop,
					permitMeta.pinSeq,
					0,
					permitMeta.source,
					enqAt,
					nowUnix,
				)
				upsertOpts.RequireAbsent = true
			}
			persisted, _, uErr := m.store.UpsertQueueItemWithOptions(upgradedItem, upsertOpts)
			if uErr != nil {
				if errors.Is(uErr, ErrStoreClosed) {
					return SubmitClosed, "", false
				}
				if errors.Is(uErr, ErrQueueOwnershipMismatch) {
					return SubmitStoreError, "", false
				}
				m.log("autoreview: failed to persist quota-winding upgrade for %s: %v", recID, uErr)
				if errors.Is(uErr, ErrQueueSyncIndeterminate) {
					m.markIndeterminateQueueID(recID)
					return SubmitSyncIndeterminate, "", false
				}
				return SubmitStoreError, "", false
			}

			m.mu.Lock()
			m.clearIndeterminateQueueIDLocked(recID)
			if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
				m.mu.Unlock()
				return SubmitDuplicate, retMode, false
			}
			if persisted.EnqueueSeq > m.enqueueSeq {
				m.enqueueSeq = persisted.EnqueueSeq
			}
			if persisted.PinSeq > m.pinSeq {
				m.pinSeq = persisted.PinSeq
			}
			stillInFlight := false
			for _, curP := range m.inFlightPermits[recID] {
				if curP == p {
					stillInFlight = true
					break
				}
			}
			if stillInFlight {
				p.hasFallbackResubmit = true
				p.fallbackCand = fallback
				p.fallbackEffMode = retMode
				if persisted.EnqueueSeq > p.enqueueSeq {
					p.enqueueSeq = persisted.EnqueueSeq
					p.meta.enqueueSeq = persisted.EnqueueSeq
				}
				m.mu.Unlock()
				return SubmitDuplicate, retMode, false
			}
			if _, inDef := m.quotaDeferredModes[recID]; inDef {
				meta := m.quotaDeferredMeta[recID]
				if persisted.EnqueueSeq > meta.enqueueSeq {
					meta.enqueueSeq = persisted.EnqueueSeq
				}
				if persisted.PinnedTop {
					meta.pinnedTop = true
					if persisted.PinSeq > meta.pinSeq {
						meta.pinSeq = persisted.PinSeq
					}
				}
				if persisted.PriorityOverride {
					if normPrio, pErr := normalizeReviewPriority(persisted.Priority); pErr == nil {
						meta.priority = normPrio
						meta.priorityOverride = true
					}
				}
				m.quotaDeferredMeta[recID] = meta
				for i := range m.quotaDeferred {
					if candidateRecordID(m.quotaDeferred[i]) == recID {
						m.quotaDeferred[i].Force = m.quotaDeferred[i].Force || fallback.Force
						m.quotaDeferred[i].ForceRetryFailed = m.quotaDeferred[i].ForceRetryFailed || fallback.ForceRetryFailed
						break
					}
				}
				if fallback.ForceRetryFailed {
					m.inQueuedForce[recID] = true
				}
				m.mu.Unlock()
				return SubmitDuplicate, retMode, false
			}
			if _, inQ := m.inQueued[recID]; inQ {
				for _, tier := range []*[]queuedCandidate{&m.pendingPinned, &m.pendingHigh, &m.pendingNormal, &m.pendingLow} {
					for i := range *tier {
						if (*tier)[i].recID == recID {
							(*tier)[i].cand.Force = (*tier)[i].cand.Force || fallback.Force
							(*tier)[i].cand.ForceRetryFailed = (*tier)[i].cand.ForceRetryFailed || fallback.ForceRetryFailed
						}
					}
				}
				if fallback.ForceRetryFailed {
					m.inQueuedForce[recID] = true
				}
				m.mu.Unlock()
				return SubmitDuplicate, retMode, false
			}
			curPrio := permitPrio
			if persisted.PriorityOverride {
				if normPrio, pErr := normalizeReviewPriority(persisted.Priority); pErr == nil {
					curPrio = normPrio
				}
			}
			liveMeta := permitMeta
			liveMeta.enqueueSeq = persisted.EnqueueSeq
			liveMeta.priority = curPrio
			liveMeta.priorityOverride = persisted.PriorityOverride
			liveMeta.pinnedTop = persisted.PinnedTop
			liveMeta.pinSeq = persisted.PinSeq
			liveMeta.enqueuedAt = persisted.EnqueuedAt
			if persisted.EnqueuedAt > 0 && (liveMeta.enqueuedAtMs <= 0 || liveMeta.enqueuedAtMs/1000 != persisted.EnqueuedAt) {
				liveMeta.enqueuedAtMs = persisted.EnqueuedAt * 1000
			} else if liveMeta.enqueuedAtMs <= 0 {
				liveMeta.enqueuedAtMs = m.now().UnixMilli()
			}
			if m.quotaTripped {
				m.deferQuotaCandidateWithMetaLocked(fallback, recID, retMode, liveMeta)
				if m.cancelRetryTimerOnEnqueueLocked(recID, true) {
					triggerRefill = true
				}
			} else {
				if m.queuePaused {
					fallback.waitedWhilePaused = true
				}
				if m.quotaTripped {
					fallback.waitedOnQuota = true
				}
				qc := queuedCandidate{
					cand:             fallback,
					recID:            recID,
					seq:              persisted.EnqueueSeq,
					priority:         curPrio,
					priorityOverride: persisted.PriorityOverride,
					pinnedTop:        persisted.PinnedTop,
					pinSeq:           persisted.PinSeq,
					source:           persisted.Source,
					enqueuedAt:       persisted.EnqueuedAt,
					enqueuedAtMs:     liveMeta.enqueuedAtMs,
				}
				m.enqueuePendingLocked(qc, curPrio)
				if !qc.pinnedTop {
					switch curPrio {
					case ReviewPriorityHigh:
						sortQueuedTierBySeq(m.pendingHigh)
					case ReviewPriorityLow:
						sortQueuedTierBySeq(m.pendingLow)
					default:
						sortQueuedTierBySeq(m.pendingNormal)
					}
				}
				if m.cancelRetryTimerOnEnqueueLocked(recID, true) {
					triggerRefill = true
				}
				m.inQueued[recID] = retMode
				if fallback.ForceRetryFailed {
					m.inQueuedForce[recID] = true
				}
			}
			m.notifyQuotaWaitersLocked()
			m.mu.Unlock()
			return SubmitDuplicate, retMode, false
		}
	}
	prio := m.repoPriorityLocked(normRepo)
	now := m.now()
	enqueuedAt := now.Unix()
	enqueuedAtMs := now.UnixMilli()
	if m.store == nil {
		if requirePersistedRetrySeq > 0 {
			m.mu.Unlock()
			return SubmitDuplicate, "", false
		}
		if prio == ReviewPriorityLow {
			if m.queuedLowCountLocked() >= m.queueCap {
				m.mu.Unlock()
				return SubmitQueueFull, "", false
			}
		} else {
			if m.queuedNonLowCountLocked() >= m.queueCap {
				m.mu.Unlock()
				return SubmitQueueFull, "", false
			}
		}
		cand.persistedRetrySeq = 0
		if m.queuePaused {
			cand.waitedWhilePaused = true
		}
		if m.quotaTripped {
			cand.waitedOnQuota = true
		}
		m.enqueueSeq++
		m.enqueuePendingLocked(queuedCandidate{
			cand:         cand,
			recID:        recID,
			seq:          m.enqueueSeq,
			priority:     prio,
			source:       normSource,
			enqueuedAt:   enqueuedAt,
			enqueuedAtMs: enqueuedAtMs,
		}, prio)
		if m.cancelRetryTimerOnEnqueueLocked(recID, retrySeqGuard == 0) {
			triggerRefill = true
		}
		if retrySeqGuard > 0 {
			if cur, ok := m.inFlightRetryCands[recID]; ok && cur.seq == retrySeqGuard {
				delete(m.inFlightRetryCands, recID)
			}
		}
		m.inQueued[recID] = effMode
		if cand.ForceRetryFailed {
			m.inQueuedForce[recID] = true
		}
		m.notifyQuotaWaitersLocked()
		m.mu.Unlock()
		return SubmitQueued, effMode, false
	}
	runningBefore := m.isRunningLocked(recID)
	m.mu.Unlock()

	origCand := cand
	origEffMode := effMode
	var (
		persisted       QueueItem
		effPrio         ReviewPriority
		effPrioOverride bool
		effPinnedTop    bool
		effPinSeq       uint64
		effEnqueuedAt   int64
	)
	for submitAttempt := 0; submitAttempt < 3; submitAttempt++ {
		if submitAttempt > 0 {
			cand = origCand
			effMode = origEffMode
			m.mu.Lock()
			if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
				m.mu.Unlock()
				return SubmitClosed, "", false
			}
			if existingMode, exists := m.inQueued[recID]; exists {
				ptr := m.findPendingEntryPtrLocked(recID)
				needUpgrade := ptr != nil &&
					((origCand.Force && !ptr.cand.Force) ||
						(origCand.ForceRetryFailed && !ptr.cand.ForceRetryFailed && !m.inQueuedForce[recID]))
				if needUpgrade {
					m.mu.Unlock()
					return SubmitStoreError, "", false
				}
				retainedCand := origCand
				forceRetry := origCand.ForceRetryFailed || m.inQueuedForce[recID]
				if ptr != nil {
					retainedCand = ptr.cand
					forceRetry = forceRetry || ptr.cand.ForceRetryFailed
				}
				cfgMode := m.cfg.EffectiveMode()
				m.mu.Unlock()
				return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
			}
			if existingMode, exists := m.quotaDeferredModes[recID]; exists {
				defIdx := -1
				for i := range m.quotaDeferred {
					if candidateRecordID(m.quotaDeferred[i]) == recID {
						defIdx = i
						break
					}
				}
				needUpgrade := defIdx >= 0 &&
					((origCand.Force && !m.quotaDeferred[defIdx].Force) ||
						(origCand.ForceRetryFailed && !m.quotaDeferred[defIdx].ForceRetryFailed && !m.inQueuedForce[recID]))
				if needUpgrade {
					m.mu.Unlock()
					return SubmitStoreError, "", false
				}
				retainedCand := origCand
				forceRetry := origCand.ForceRetryFailed || m.inQueuedForce[recID]
				if defIdx >= 0 {
					retainedCand = m.quotaDeferred[defIdx]
					forceRetry = forceRetry || retainedCand.ForceRetryFailed
				}
				cfgMode := m.cfg.EffectiveMode()
				m.mu.Unlock()
				return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
			}
			if m.quotaTripped {
				if p := m.findWindingDownQuotaPermitLocked(recID); p != nil {
					fallback := p.cand
					if p.hasFallbackResubmit {
						fallback = p.fallbackCand
					}
					needUpgrade := (origCand.Force && !fallback.Force) || (origCand.ForceRetryFailed && !fallback.ForceRetryFailed)
					if needUpgrade {
						m.mu.Unlock()
						return SubmitStoreError, "", false
					}
					retMode := p.effMode
					m.mu.Unlock()
					return SubmitDuplicate, retMode, false
				}
			}
			runningBefore = m.isRunningLocked(recID)
			m.mu.Unlock()
		}
		existingItem, existedBefore, gErr := m.store.GetQueueItem(recID)
		if gErr != nil {
			if errors.Is(gErr, ErrStoreClosed) {
				return SubmitClosed, "", false
			}
			m.log("autoreview: failed to check existing queue item %s: %v", recID, gErr)
			return SubmitStoreError, "", false
		}
		if requirePersistedRetrySeq > 0 {
			if !existedBefore || existingItem.EnqueueSeq != requirePersistedRetrySeq ||
				(!existingItem.IsPersistedRetry && !(retrySeqGuard > 0 && existingItem.DeferredUntil == 0 && !runningBefore)) ||
				(retrySeqGuard == 0 && normSource == "retry" && existingItem.DeferredUntil > m.now().Unix()) {
				return SubmitDuplicate, "", false
			}
		}
		if existedBefore && existingItem.IsPersistedRetry && existingItem.DeferredUntil > m.now().Unix() &&
			!cand.Force && !cand.ForceRetryFailed && normSource != "manual" && retrySeqGuard == 0 {
			existingMode := strings.ToLower(strings.TrimSpace(existingItem.Mode))
			if existingMode == "" {
				existingMode = effMode
			}
			m.mu.Lock()
			_, alreadyArmed := m.retryTimers[recID]
			m.mu.Unlock()
			if !alreadyArmed {
				retryCand := cand
				retryCand.Repo = normRepo
				if base := strings.ToLower(strings.TrimSpace(existingItem.BaseSHA)); IsValidCommitSHA(base) {
					retryCand.BaseSHA = base
					retryCand.BaseRef = strings.TrimSpace(existingItem.BaseRef)
				} else {
					retryCand.BaseSHA = strings.ToLower(strings.TrimSpace(cand.BaseSHA))
					if baseRef := strings.TrimSpace(existingItem.BaseRef); baseRef != "" && strings.TrimSpace(cand.BaseRef) == "" {
						retryCand.BaseRef = baseRef
					}
				}
				retryCand.HeadSHA = strings.ToLower(strings.TrimSpace(cand.HeadSHA))
				if existingModeRaw := strings.ToLower(strings.TrimSpace(existingItem.Mode)); existingModeRaw != "" {
					retryCand.Mode = existingModeRaw
				}
				if title := strings.TrimSpace(existingItem.PRTitle); title != "" {
					retryCand.PRTitle = title
				}
				if prURL := strings.TrimSpace(existingItem.PRURL); prURL != "" {
					retryCand.PRURL = prURL
				}
				existingForceRetry := existingItem.ForceRetryFailed
				if existingForceRetry && existingItem.EnqueueSeq > 0 && m.store != nil {
					if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok && rec.ConsumedForceEnqueueSeq >= existingItem.EnqueueSeq {
						existingForceRetry = false
					}
				}
				retryCand.Force = existingItem.Force
				retryCand.ForceRetryFailed = existingForceRetry
				retryCand.preClaimRetries = existingItem.PreClaimRetries
				retryCand.metadataFailureStreak = existingItem.MetadataFailureStreak
				retryCand.fromPersistedQueue = true
				retryCand.persistedRetrySeq = existingItem.EnqueueSeq
				itemPrio := ReviewPriorityNormal
				if normPrio, pErr := normalizeReviewPriority(existingItem.Priority); pErr == nil {
					itemPrio = normPrio
				}
				retryCand.retryMeta = queuedMeta{
					priority:         itemPrio,
					priorityOverride: existingItem.PriorityOverride,
					pinnedTop:        existingItem.PinnedTop,
					pinSeq:           existingItem.PinSeq,
					enqueueSeq:       existingItem.EnqueueSeq,
					source:           existingItem.Source,
					enqueuedAt:       existingItem.EnqueuedAt,
				}
				fireAt := time.Unix(existingItem.DeferredUntil, 0).UTC()
				if _, _, armed := m.scheduleRetryAt(retryCand, recID, retryCand.HeadSHA, fireAt, 0, true, false, false); !armed {
					m.markRetryOverflow()
				}
			}
			m.mu.Lock()
			cfgMode := m.cfg.EffectiveMode()
			m.mu.Unlock()
			dupCand := cand
			dupCand.Mode = strings.ToLower(strings.TrimSpace(existingItem.Mode))
			dupCand.IsDraft = existingItem.IsDraft
			dupForceRetry := existingItem.ForceRetryFailed
			if dupForceRetry && existingItem.EnqueueSeq > 0 && m.store != nil {
				if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok && rec.ConsumedForceEnqueueSeq >= existingItem.EnqueueSeq {
					dupForceRetry = false
				}
			}
			return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, dupCand, dupForceRetry, cfgMode, existingMode), false
		}

		// Resolve final effective mode, priority, pin, and force flags BEFORE checking tier capacity.
		explicitForce := cand.Force
		explicitForceRetry := cand.ForceRetryFailed
		effPrio = prio
		effPrioOverride = false
		effPinnedTop = false
		effPinSeq = 0
		effEnqueuedAt = enqueuedAt
		continuingExisting := existedBefore && (existingItem.IsPersistedRetry || !runningBefore)
		if continuingExisting && strings.TrimSpace(cand.Mode) == "" {
			if preservedMode := strings.ToLower(strings.TrimSpace(existingItem.Mode)); preservedMode != "" {
				cand.Mode = preservedMode
				effMode = preservedMode
			}
		}
		if continuingExisting {
			cand.fromPersistedQueue = true
			if strings.TrimSpace(cand.BaseRef) == "" &&
				(strings.TrimSpace(cand.BaseSHA) == "" || strings.EqualFold(strings.TrimSpace(cand.BaseSHA), strings.TrimSpace(existingItem.BaseSHA))) {
				if preservedBaseRef := strings.TrimSpace(existingItem.BaseRef); preservedBaseRef != "" {
					cand.BaseRef = preservedBaseRef
				}
			}
			if existingItem.PinnedTop {
				effPinnedTop = true
				effPinSeq = existingItem.PinSeq
			}
			if existingItem.PriorityOverride {
				if normPrio, pErr := normalizeReviewPriority(existingItem.Priority); pErr == nil {
					effPrio = normPrio
					effPrioOverride = true
				}
			}
			if existingItem.EnqueuedAt > 0 {
				effEnqueuedAt = existingItem.EnqueuedAt
			}
			cand.Force = cand.Force || existingItem.Force
			if !runningBefore && existingItem.ForceRetryFailed && !cand.ForceRetryFailed {
				inheritForceRetry := true
				if existingItem.EnqueueSeq > 0 && m.store != nil {
					if rec, ok, gErr := m.store.Get(recID); gErr == nil && ok && rec.ConsumedForceEnqueueSeq >= existingItem.EnqueueSeq {
						inheritForceRetry = false
					}
				}
				if inheritForceRetry {
					cand.ForceRetryFailed = true
				}
			}
		}
		if existedBefore && runningBefore {
			if existingItem.PinnedTop {
				effPinnedTop = true
				if existingItem.PinSeq > effPinSeq {
					effPinSeq = existingItem.PinSeq
				}
			}
			if existingItem.PriorityOverride {
				if normPrio, pErr := normalizeReviewPriority(existingItem.Priority); pErr == nil {
					effPrio = normPrio
					effPrioOverride = true
				}
			}
			if existingItem.PreClaimRetries > cand.preClaimRetries {
				cand.preClaimRetries = existingItem.PreClaimRetries
			}
			if normSource == "retry" && existingItem.MetadataFailureStreak > cand.metadataFailureStreak {
				cand.metadataFailureStreak = existingItem.MetadataFailureStreak
			}
		}
		if existedBefore && (normSource == "retry" || (!explicitForce && !explicitForceRetry)) {
			if existingItem.PreClaimRetries > cand.preClaimRetries {
				cand.preClaimRetries = existingItem.PreClaimRetries
			}
			if existingItem.MetadataFailureStreak > cand.metadataFailureStreak {
				cand.metadataFailureStreak = existingItem.MetadataFailureStreak
			}
		}
		if !effPinnedTop && cand.retryMeta.pinnedTop {
			effPinnedTop = true
			effPinSeq = cand.retryMeta.pinSeq
		}
		if !effPrioOverride && cand.retryMeta.priorityOverride {
			if normPrio, pErr := normalizeReviewPriority(cand.retryMeta.priority); pErr == nil {
				effPrio = normPrio
				effPrioOverride = true
			}
		}
		if effEnqueuedAt <= 0 && cand.retryMeta.enqueuedAt > 0 {
			effEnqueuedAt = cand.retryMeta.enqueuedAt
		}

		m.mu.Lock()
		if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
			m.mu.Unlock()
			return SubmitClosed, "", false
		}
		if !effPrioOverride {
			effPrio = m.repoPriorityLocked(normRepo)
		}
		isLow := effPrio == ReviewPriorityLow
		var tierFull bool
		wasParkedSameTier := false
		if meta, ok := m.parkedCredQueueIDs[recID]; ok {
			if !explicitForce && !explicitForceRetry && normSource != "manual" && normSource != "retry" && retrySeqGuard == 0 {
				cfgMode := m.cfg.EffectiveMode()
				m.mu.Unlock()
				dupCand := cand
				if existedBefore {
					if mStr := strings.ToLower(strings.TrimSpace(existingItem.Mode)); mStr != "" {
						dupCand.Mode = mStr
					}
					dupCand.IsDraft = existingItem.IsDraft
				}
				return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, dupCand, false, cfgMode, effMode), false
			}
			pPrio := meta.priority
			if !meta.priorityOverride {
				pPrio = m.repoPriorityLocked(meta.repo)
			}
			wasParkedSameTier = (pPrio == ReviewPriorityLow) == isLow && !m.isParkedIDActiveLocked(recID)
		}
		if wasParkedSameTier {
			// Re-queueing an already-parked row in the same tier is a 1-for-1 swap
			// (parked -> queued) and never increases retained backlog; only require
			// room in the live pending queue itself.
			liveBase := m.queuedNonLowCountLocked()
			if isLow {
				liveBase = m.queuedLowCountLocked()
			}
			tierFull = liveBase+m.indeterminateUnqueuedCountLocked(recID)+m.indeterminateTierReserveCountLocked(isLow, recID) >= m.queueCap
		} else {
			tierFull = m.tierOccupiedCountLocked(isLow, recID) >= m.queueCap
		}
		m.mu.Unlock()
		if tierFull {
			return SubmitQueueFull, "", false
		}

		var (
			seq         uint64
			allocateSeq bool
		)
		if existedBefore && (!existingItem.IsPersistedRetry || normSource == "retry") && existingItem.EnqueueSeq > 0 && !runningBefore && (!explicitForceRetry || normSource == "retry") {
			seq = existingItem.EnqueueSeq
		} else {
			allocateSeq = true
		}
		qItem := buildQueueItemFromCandidate(cand, recID, effPrio, effPrioOverride, effPinnedTop, effPinSeq, seq, normSource, effEnqueuedAt, enqueuedAt)
		upsertOpts := QueueUpsertOptions{
			AllocateEnqueueSeq: allocateSeq,
		}
		if requirePersistedRetrySeq > 0 {
			upsertOpts.RequireExpectedSeq = true
			upsertOpts.ExpectedSeq = requirePersistedRetrySeq
			upsertOpts.RequireUnchanged = &existingItem
		} else if existedBefore {
			upsertOpts.RequireExpectedSeq = true
			upsertOpts.ExpectedSeq = existingItem.EnqueueSeq
			upsertOpts.RequireUnchanged = &existingItem
		} else {
			upsertOpts.RequireAbsent = true
		}
		var uErr error
		persisted, _, uErr = m.store.UpsertQueueItemWithOptions(qItem, upsertOpts)
		if uErr == nil {
			break
		}
		if errors.Is(uErr, ErrStoreClosed) {
			return SubmitClosed, "", false
		}
		if errors.Is(uErr, ErrQueueOwnershipMismatch) {
			if requirePersistedRetrySeq > 0 {
				return SubmitDuplicate, "", false
			}
			if submitAttempt < 2 {
				continue
			}
			return SubmitStoreError, "", false
		}
		m.log("autoreview: failed to persist queue item %s: %v", recID, uErr)
		if errors.Is(uErr, ErrQueueSyncIndeterminate) {
			m.markIndeterminateQueueID(recID)
			return SubmitSyncIndeterminate, "", false
		}
		return SubmitStoreError, "", false
	}

	m.mu.Lock()
	m.clearIndeterminateQueueIDLocked(recID)
	delete(m.parkedCredQueueIDs, recID)
	if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return SubmitQueued, effMode, false
	}
	if existingMode, exists := m.inQueued[recID]; exists {
		if persisted.EnqueueSeq > m.enqueueSeq {
			m.enqueueSeq = persisted.EnqueueSeq
		}
		if persisted.PinSeq > m.pinSeq {
			m.pinSeq = persisted.PinSeq
		}
		ptr := m.findPendingEntryPtrLocked(recID)
		effForceRetry := cand.ForceRetryFailed || persisted.ForceRetryFailed || m.inQueuedForce[recID]
		if ptr != nil {
			if persisted.EnqueueSeq > ptr.seq {
				m.reconcileLiveEntryFromStoredLocked(recID, persisted, effForceRetry)
			} else if persisted.EnqueueSeq == ptr.seq {
				if cand.Force || persisted.Force {
					ptr.cand.Force = true
				}
				if effForceRetry {
					ptr.cand.ForceRetryFailed = true
				}
				if persisted.PinnedTop && persisted.PinSeq > ptr.pinSeq {
					m.reconcileLiveEntryFromStoredLocked(recID, persisted, effForceRetry)
				}
			}
		}
		if effForceRetry && (ptr == nil || persisted.EnqueueSeq >= ptr.seq) {
			m.inQueuedForce[recID] = true
		}
		retainedCand := cand
		forceRetry := effForceRetry
		if cur := m.findPendingEntryPtrLocked(recID); cur != nil {
			retainedCand = cur.cand
			forceRetry = cur.cand.ForceRetryFailed || m.inQueuedForce[recID]
		}
		cfgMode := m.cfg.EffectiveMode()
		m.mu.Unlock()
		return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
	}
	if existingMode, exists := m.quotaDeferredModes[recID]; exists {
		if persisted.EnqueueSeq > m.enqueueSeq {
			m.enqueueSeq = persisted.EnqueueSeq
		}
		if persisted.PinSeq > m.pinSeq {
			m.pinSeq = persisted.PinSeq
		}
		meta := m.quotaDeferredMeta[recID]
		if persisted.EnqueueSeq > meta.enqueueSeq {
			meta.enqueueSeq = persisted.EnqueueSeq
		}
		if persisted.PinnedTop {
			meta.pinnedTop = true
			if persisted.PinSeq > meta.pinSeq {
				meta.pinSeq = persisted.PinSeq
			}
		}
		if persisted.PriorityOverride {
			if normPrio, pErr := normalizeReviewPriority(persisted.Priority); pErr == nil {
				meta.priority = normPrio
				meta.priorityOverride = true
			}
		}
		m.quotaDeferredMeta[recID] = meta
		if cand.ForceRetryFailed {
			m.inQueuedForce[recID] = true
		}
		retainedCand := cand
		for i := range m.quotaDeferred {
			if candidateRecordID(m.quotaDeferred[i]) == recID {
				if cand.Force || cand.ForceRetryFailed {
					m.quotaDeferred[i].Force = m.quotaDeferred[i].Force || cand.Force
					m.quotaDeferred[i].ForceRetryFailed = m.quotaDeferred[i].ForceRetryFailed || cand.ForceRetryFailed
				}
				retainedCand = m.quotaDeferred[i]
				break
			}
		}
		forceRetry := retainedCand.ForceRetryFailed || m.inQueuedForce[recID]
		cfgMode := m.cfg.EffectiveMode()
		m.mu.Unlock()
		return SubmitDuplicate, m.resolveDuplicateDisplayMode(recID, retainedCand, forceRetry, cfgMode, existingMode), false
	}
	defer m.mu.Unlock()
	if persisted.EnqueueSeq > m.enqueueSeq {
		m.enqueueSeq = persisted.EnqueueSeq
	}
	if persisted.PinSeq > m.pinSeq {
		m.pinSeq = persisted.PinSeq
	}
	curPrio := m.repoPriorityLocked(normRepo)
	if persisted.PriorityOverride {
		if normPrio, pErr := normalizeReviewPriority(persisted.Priority); pErr == nil {
			curPrio = normPrio
		}
	}
	cand.persistedRetrySeq = 0
	if m.queuePaused {
		cand.waitedWhilePaused = true
	}
	if m.quotaTripped {
		cand.waitedOnQuota = true
	}
	qcEnqueuedAtMs := enqueuedAtMs
	if persisted.EnqueuedAt > 0 && persisted.EnqueuedAt != enqueuedAt {
		qcEnqueuedAtMs = persisted.EnqueuedAt * 1000
	}
	qc := queuedCandidate{
		cand:             cand,
		recID:            recID,
		seq:              persisted.EnqueueSeq,
		priority:         curPrio,
		priorityOverride: persisted.PriorityOverride,
		pinnedTop:        persisted.PinnedTop,
		pinSeq:           persisted.PinSeq,
		source:           normSource,
		enqueuedAt:       persisted.EnqueuedAt,
		enqueuedAtMs:     qcEnqueuedAtMs,
	}
	m.enqueuePendingLocked(qc, curPrio)
	if !qc.pinnedTop {
		switch curPrio {
		case ReviewPriorityHigh:
			sortQueuedTierBySeq(m.pendingHigh)
		case ReviewPriorityLow:
			sortQueuedTierBySeq(m.pendingLow)
		default:
			sortQueuedTierBySeq(m.pendingNormal)
		}
	}
	if m.cancelRetryTimerOnEnqueueLocked(recID, retrySeqGuard == 0) {
		triggerRefill = true
	}
	if retrySeqGuard > 0 {
		if cur, ok := m.inFlightRetryCands[recID]; ok && cur.seq == retrySeqGuard {
			delete(m.inFlightRetryCands, recID)
		}
	}
	m.inQueued[recID] = effMode
	if cand.ForceRetryFailed {
		m.inQueuedForce[recID] = true
	}
	m.notifyQuotaWaitersLocked()
	return SubmitQueued, effMode, false
}

func (m *Manager) updateRunningEntryMode(p *inFlightWorkerPermit, mode string) {
	if m == nil || p == nil {
		return
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return
	}
	m.mu.Lock()
	if re, ok := m.runningEntries[p]; ok && re != nil {
		re.mode = mode
	}
	m.mu.Unlock()
}

func (m *Manager) cancelRetryTimerOnEnqueueLocked(recID string, suppressInFlight bool) bool {
	freedTimer := false
	if entry, ok := m.retryTimers[recID]; ok {
		if entry != nil && entry.timer != nil && entry.timer.Stop() {
			m.wg.Done()
		}
		delete(m.retryTimers, recID)
		freedTimer = m.retryOverflowPending
	}
	delete(m.orphanedDeferrals, recID)
	if suppressInFlight {
		delete(m.inFlightRetryCands, recID)
		if m.inFlightRetryCallbacks[recID] > 0 {
			m.retryTimerSeq++
			if m.canceledRetrySeq == nil {
				m.canceledRetrySeq = make(map[string]uint64)
			}
			m.canceledRetrySeq[recID] = m.retryTimerSeq
		}
	}
	return freedTimer
}

// Submit performs a non-blocking bounded enqueue of cand for background review.
// Returns false if the manager is closed, the candidate is invalid/duplicate in
// the queue, or the queue is full.
func (m *Manager) Submit(cand PRCandidate) bool {
	res, _ := m.TrySubmit(cand)
	return res == SubmitQueued
}

// Stop stops all background workers and cancels any pending retry timers.
func (m *Manager) Stop() {
	m.Close()
}

// Close stops all background workers, cancels any pending retry timers, and
// waits for in-flight reviews and retry callbacks to finish.
// Calling Close multiple times is safe.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.stopCh)
		if m.stopRetryWatch != nil {
			m.stopRetryWatch()
			m.stopRetryWatch = nil
		}
		if m.cancel != nil {
			m.cancel()
		}
		m.cancelRetryTimersLocked()
	}
	m.mu.Unlock()
	m.wg.Wait()
	// Drain any in-flight queue control mutation before returning.
	m.queueOpMu.Lock()
	m.queueOpMu.Unlock()
}

// RunOnce synchronously executes the full auto-review pipeline for a single PR
// commit: policy check -> Store.TryClaim -> GitHub marker dedup -> safe PR-ref
// fetch -> bounded diff & hunks -> sandboxed runner -> head_sha citation
// grounding -> GitHub posting (or shadow/dry_run persistence) -> Store.MarkResult.
func (m *Manager) RunOnce(ctx context.Context, cand PRCandidate) (ReviewRecord, error) {
	rec, _, err := m.runOnceInternal(ctx, cand, workerRunContext{})
	return rec, err
}

func (m *Manager) runOnceInternal(ctx context.Context, cand PRCandidate, wctx workerRunContext) (ReviewRecord, bool, error) {
	if m == nil {
		return ReviewRecord{}, false, errors.New("autoreview: nil manager")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	normRepo := NormalizeRepoPattern(cand.Repo)
	if _, err := config.ValidateGitHubRepoSlug(normRepo); err != nil {
		return ReviewRecord{}, false, fmt.Errorf("autoreview: %w", err)
	}
	if cand.PRNumber <= 0 {
		return ReviewRecord{}, false, fmt.Errorf("autoreview: pr_number must be > 0, got %d", cand.PRNumber)
	}
	var baseNorm string
	if cand.fromPersistedQueue && strings.TrimSpace(cand.BaseSHA) == "" {
		baseNorm = ""
	} else {
		var bErr error
		baseNorm, bErr = normalizeCommitSHA("base_sha", cand.BaseSHA)
		if bErr != nil {
			return ReviewRecord{}, false, bErr
		}
	}
	headNorm, err := normalizeCommitSHA("head_sha", cand.HeadSHA)
	if err != nil {
		return ReviewRecord{}, false, err
	}

	arCfg, runTimeout, curRunner := m.runtimeConfigSnapshot()
	recKey := ReviewRecordID(normRepo, cand.PRNumber, headNorm)
	deleteQueueOnTerminal := func(id string) {
		if wctx.deleteQueueOnClaim && id != "" {
			m.deletePersistedQueueItemOnDispatch(ctx, id, wctx.queueEnqueueSeq)
		}
	}
	disarmForceRetryOnTerminal := func(id string) {
		if wctx.deleteQueueOnClaim && cand.ForceRetryFailed && ctx.Err() == nil && id != "" {
			m.disarmPersistedForceRetryBeforeResult(id, wctx.queueEnqueueSeq)
		}
	}

	// Non-persistent pre-claim skips (so a draft PR can still be reviewed once marked ready).
	needsLiveRefresh := cand.fromPersistedQueue || cand.waitedWhilePaused || cand.waitedOnQuota || cand.fromRetryTimer
	rehydratedMetadata := false
	if !cand.Force {
		if !needsLiveRefresh && cand.IsDraft && arCfg.EffectiveSkipDrafts() {
			deleteQueueOnTerminal(recKey)
			return ReviewRecord{
				ID:       recKey,
				Repo:     normRepo,
				PRNumber: cand.PRNumber,
				HeadSHA:  headNorm,
				BaseSHA:  baseNorm,
				Status:   StatusSkipped,
				Error:    "draft PR skipped",
			}, false, nil
		}
		if cand.IsBot && arCfg.EffectiveSkipBots() {
			deleteQueueOnTerminal(recKey)
			return ReviewRecord{
				ID:       recKey,
				Repo:     normRepo,
				PRNumber: cand.PRNumber,
				HeadSHA:  headNorm,
				BaseSHA:  baseNorm,
				Status:   StatusSkipped,
				Error:    "bot-authored PR skipped",
			}, false, nil
		}
	}
	// Enforce repository allowlist/denylist on non-forced reviews AND on persisted
	// reviews hydrated across restarts (so newly denied repos cannot execute after restart).
	if (!cand.Force || cand.fromPersistedQueue) &&
		(len(arCfg.Allowlist) > 0 || len(arCfg.Denylist) > 0) &&
		!MatchAllowlist(normRepo, arCfg.Allowlist, arCfg.Denylist) {
		deleteQueueOnTerminal(recKey)
		return ReviewRecord{
			ID:       recKey,
			Repo:     normRepo,
			PRNumber: cand.PRNumber,
			HeadSHA:  headNorm,
			BaseSHA:  baseNorm,
			Status:   StatusSkipped,
			Error:    "repo not matched by allowlist/denylist",
		}, false, nil
	}

	if err := ctx.Err(); err != nil {
		return ReviewRecord{}, false, err
	}

	mode := arCfg.EffectiveMode()
	hasExplicitMode := false
	if ovMode := strings.ToLower(strings.TrimSpace(cand.Mode)); ovMode != "" {
		switch ovMode {
		case config.AutoReviewModeDryRun, config.AutoReviewModeShadow, config.AutoReviewModeComment:
			mode = ovMode
			hasExplicitMode = true
		default:
			deleteQueueOnTerminal(recKey)
			return ReviewRecord{}, false, fmt.Errorf("autoreview: invalid mode override %q", cand.Mode)
		}
	}

	activeProbe := wctx.isProbe
	probeEpoch := wctx.probeEpoch
	directAcquiredProbe := false
	if allowed, acq, ep := m.acquireOrVerifyQuotaPermit(wctx.fromWorker, activeProbe, probeEpoch); !allowed {
		return ReviewRecord{}, true, ErrProviderQuotaPaused
	} else if acq {
		activeProbe = true
		probeEpoch = ep
		directAcquiredProbe = true
	}
	if directAcquiredProbe {
		defer m.releaseDirectProbeIfUnresolved(probeEpoch)
	}

	runnerName := arCfg.EffectiveRunner()
	providerName := strings.TrimSpace(arCfg.RunnerProvider)
	modelName := strings.TrimSpace(arCfg.RunnerModel)
	effortName := strings.ToLower(strings.TrimSpace(arCfg.RunnerEffort))
	minSev := arCfg.EffectiveMinSeverity()
	profile := arCfg.EffectiveMCPProfile()
	leaseTimeout, hbInterval := claimLeasePolicy(runTimeout)
	staleAfter := staleThreshold(leaseTimeout)

	// Retry any previously failed canceled-claim release for this head before
	// inspecting or claiming it. releaseRunningClaim only deletes the exact
	// orphaned running record (matching StatusRunning + CreatedAtISO).
	if err := m.retryPendingRelease(recKey); err != nil {
		return ReviewRecord{}, false, err
	}

	// Fast-path check for existing records before hitting GitHub:
	// - Fresh StatusRunning returns immediately without touching GitHub.
	// - Terminal records return immediately (with conditional stale reconciliation
	//   for StatusFailed+StaleReclaimed in comment mode).
	// - Stale StatusRunning skips preflight GitHub lookup so TryClaim transitions
	//   it atomically into the stale-reconciliation path.
	isExistingStaleRunning := false
	preAlreadyPosted := false
	hasExistingRecord := false
	isDueRetryableExisting := false
	resumeDraftPaused := false
	var dueExisting ReviewRecord
	if existing, found, gErr := m.store.Get(recKey); gErr == nil && found {
		hasExistingRecord = true
		if baseNorm == "" && IsValidCommitSHA(existing.BaseSHA) {
			baseNorm = strings.ToLower(strings.TrimSpace(existing.BaseSHA))
			cand.BaseSHA = baseNorm
			if strings.TrimSpace(cand.BaseRef) == "" && strings.TrimSpace(existing.BaseRef) != "" {
				cand.BaseRef = strings.TrimSpace(existing.BaseRef)
			}
		}
		if cand.ForceRetryFailed && wctx.queueEnqueueSeq > 0 && existing.ConsumedForceEnqueueSeq >= wctx.queueEnqueueSeq {
			cand.ForceRetryFailed = false
		}
		nowRef := m.now()
		if existing.Status == StatusRunning {
			refTime := recordReferenceTime(existing)
			if refTime.IsZero() || nowRef.Sub(refTime) <= staleAfter {
				if cand.fromPersistedQueue || wctx.fromWorker {
					m.deferOrphanedFreshRunning(cand, normRepo, baseNorm, headNorm, recKey, existing, staleAfter, wctx.inFlight)
				}
				return existing, false, nil
			}
			isExistingStaleRunning = true
			dueExisting = existing
		} else if IsRetryableFailedRecord(existing, nowRef) {
			isDueRetryableExisting = true
			dueExisting = existing
			// On automatic retries, pick the more restrictive of the persisted and
			// currently configured modes so dry_run/shadow never promotes to comment
			// and comment never overrides a subsequent downgrade to shadow/dry_run.
			if !hasExplicitMode && strings.TrimSpace(existing.Mode) != "" {
				mode = MoreRestrictiveReviewMode(mode, existing.Mode)
			}
			// Fall through to preflight marker check and TryClaim(AllowRetryFailed: true).
		} else if !cand.IsDraft && IsReopenablePausedFailedRecord(existing) {
			resumeDraftPaused = true
			dueExisting = existing
			if !hasExplicitMode && strings.TrimSpace(existing.Mode) != "" {
				mode = MoreRestrictiveReviewMode(mode, existing.Mode)
			}
			// Fall through to preflight marker check and tryClaimPausedResumeViaStore
			// while keeping cand.Force unchanged so policy/draft checks still apply.
		} else if cand.fromPersistedQueue && IsCredentialBlockedFailedRecord(existing) {
			resumeDraftPaused = true
			dueExisting = existing
			if !hasExplicitMode && strings.TrimSpace(existing.Mode) != "" {
				mode = MoreRestrictiveReviewMode(mode, existing.Mode)
			}
			// Re-verify live metadata on restart (e.g. after credentials changed)
			// while keeping the queue row retained if credentials are still rejected.
		} else if cand.ForceRetryFailed && (existing.Status == StatusFailed || existing.Status == StatusSkipped) {
			// Apply the stored restrictive mode before any comment-mode GitHub marker
			// check so dry_run/shadow retries never fail on unnecessary GitHub lookups
			// or get finalized as skipped_already_posted.
			if !hasExplicitMode && strings.TrimSpace(existing.Mode) != "" {
				mode = MoreRestrictiveReviewMode(mode, existing.Mode)
			}
			// Fall through to preflight marker check (if resulting mode is comment) and TryClaim(ForceRetryFailed: true).
		} else {
			if existing.Status == StatusFailed && existing.StaleReclaimed && mode == config.AutoReviewModeComment {
				posted, pErr := m.poster.HasPostedReview(ctx, normRepo, cand.PRNumber, headNorm)
				if pErr != nil {
					if cur, ok, gErr := m.store.Get(recKey); gErr == nil && ok &&
						(cur.Status != StatusFailed || !cur.StaleReclaimed || cur.UpdatedAtISO != existing.UpdatedAtISO) {
						deleteQueueOnTerminal(recKey)
						return cur, false, nil
					}
					if ctx.Err() == nil {
						credBlocked := isCredentialBlockedAPIError(pErr)
						retryable := !credBlocked && isRetryableMarkerLookupError(pErr)
						retryErr := pErr
						unconfirmedProbe404 := false
						if !credBlocked && !retryable && isGitHubNotFoundAPIError(pErr) {
							allowRevalidate := cand.ForceRetryFailed || (cand.Force && !cand.fromPersistedQueue && !cand.fromRetryTimer)
							if probeRes, probed := m.probePRAccessForMarker404(ctx, normRepo, allowRevalidate); probed {
								if ctx.Err() != nil {
									return existing, false, ctx.Err()
								}
								if probeRes.credentialBlocked {
									credBlocked = true
								} else if !probeRes.quotaUntil.IsZero() || probeRes.transient {
									retryable = true
									if !probeRes.quotaUntil.IsZero() {
										retryErr = &GitHubAPIError{StatusCode: http.StatusTooManyRequests, IsRateLimited: true, RateLimitReset: probeRes.quotaUntil, Message: probeRes.err.Error()}
									} else if probeRes.err != nil {
										retryErr = probeRes.err
									}
								} else if !probeRes.accessConfirmed {
									unconfirmedProbe404 = true
								}
							}
						}
						if credBlocked || unconfirmedProbe404 {
							if wctx.deleteQueueOnClaim {
								m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
							}
						} else if retryable {
							rearmed, retainedRow, persistErr := m.rearmPreClaimRetry(cand, normRepo, baseNorm, headNorm, recKey, mode, existing, false, true, retryErr, wctx.queueEnqueueSeq)
							if persistErr == nil && !retainedRow && !rearmed {
								deleteQueueOnTerminal(recKey)
							}
						} else {
							deleteQueueOnTerminal(recKey)
						}
					}
					return existing, false, pErr
				}
				if posted {
					updated, _, mErr := reconcileStaleClaimAsPosted(m.store, existing, mode)
					if mErr != nil {
						return existing, false, mErr
					}
					deleteQueueOnTerminal(recKey)
					return updated, false, nil
				}
				if cur, ok, gErr := m.store.Get(recKey); gErr == nil && ok &&
					(cur.Status != StatusFailed || !cur.StaleReclaimed || cur.UpdatedAtISO != existing.UpdatedAtISO) {
					deleteQueueOnTerminal(recKey)
					return cur, false, nil
				}
			}
			if existing.Status == StatusFailed && !existing.StaleReclaimed && existing.RetryAfter > 0 && existing.RetryCount <= maxInfraRetries {
				m.ensureRetryTimerForRecord(cand, normRepo, baseNorm, headNorm, existing)
			}
			deleteQueueOnTerminal(recKey)
			return existing, false, nil
		}
	}
	m.updateRunningEntryMode(wctx.inFlight, mode)

	if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
		return ReviewRecord{}, true, ErrProviderQuotaPaused
	}

	resumingCredBlocked := resumeDraftPaused && IsCredentialBlockedFailedRecord(dueExisting)
	if (needsLiveRefresh || resumeDraftPaused) && (!isExistingStaleRunning || baseNorm == "") {
		enforceLivePRState := !cand.Force || (resumeDraftPaused && !cand.ForceRetryFailed)
		requireLiveNonDraft := resumeDraftPaused && !cand.ForceRetryFailed && !resumingCredBlocked
		checkLiveDraft := enforceLivePRState && (arCfg.EffectiveSkipDrafts() || requireLiveNonDraft)
		requireLiveBase := needsLiveRefresh || requireLiveNonDraft || baseNorm == ""
		requireLiveHead := needsLiveRefresh || baseNorm == "" || (requireLiveNonDraft && dueExisting.Error == SupersededPausedRetryError)
		metaRes := m.rehydratePersistedPRMetadata(ctx, normRepo, &cand, true)
		rehydratedMetadata = true
		if cErr := ctx.Err(); cErr != nil {
			return ReviewRecord{}, false, cErr
		}
		if enforceLivePRState && metaRes.stateKnown && metaRes.isClosed {
			if isDueRetryableExisting || (resumeDraftPaused && dueExisting.Error != ClosedPausedRetryError) {
				if _, _, aErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, ClosedPausedRetryError); aErr != nil {
					return ReviewRecord{}, false, aErr
				}
			}
			deleteQueueOnTerminal(recKey)
			return ReviewRecord{
				ID:       recKey,
				Repo:     normRepo,
				PRNumber: cand.PRNumber,
				HeadSHA:  headNorm,
				BaseSHA:  baseNorm,
				Status:   StatusSkipped,
				Error:    "PR is no longer open",
			}, false, nil
		}
		if metaRes.headMismatch {
			if isDueRetryableExisting || resumeDraftPaused {
				if _, _, aErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, SupersededPausedRetryError); aErr != nil {
					return ReviewRecord{}, false, aErr
				}
			}
			deleteQueueOnTerminal(recKey)
			return ReviewRecord{
				ID:       recKey,
				Repo:     normRepo,
				PRNumber: cand.PRNumber,
				HeadSHA:  headNorm,
				BaseSHA:  baseNorm,
				Status:   StatusSkipped,
				Error:    "PR head SHA changed while queued",
			}, false, nil
		}
		missingMetadata := (requireLiveBase && !metaRes.baseKnown) ||
			(requireLiveHead && !metaRes.headKnown) ||
			(enforceLivePRState && (!metaRes.stateKnown || (checkLiveDraft && !metaRes.draftKnown)))
		if missingMetadata {
			var refreshErr error
			if !metaRes.quotaUntil.IsZero() {
				refreshErr = fmt.Errorf("autoreview: GitHub quota backoff active until %s while verifying PR state for %s#%d",
					metaRes.quotaUntil.UTC().Format(time.RFC3339), normRepo, cand.PRNumber)
			} else if metaRes.err != nil {
				refreshErr = fmt.Errorf("autoreview: unable to verify live PR metadata for %s#%d: %w", normRepo, cand.PRNumber, metaRes.err)
			} else {
				refreshErr = fmt.Errorf("autoreview: unable to verify live PR metadata for %s#%d", normRepo, cand.PRNumber)
			}
			anonExhausted := metaRes.anonymousAuthFailure && metaRes.quotaUntil.IsZero() &&
				((isDueRetryableExisting && !cand.ForceRetryFailed && dueExisting.MetadataFailureStreak >= maxInfraRetries) ||
					((!isDueRetryableExisting || cand.ForceRetryFailed) && cand.metadataFailureStreak >= maxInfraRetries))
			if (!metaRes.quotaUntil.IsZero() || metaRes.transient) && !anonExhausted {
				retryCand := cand
				retryCand.Repo = normRepo
				retryCand.BaseSHA = baseNorm
				retryCand.HeadSHA = headNorm
				if isDueRetryableExisting && !cand.ForceRetryFailed {
					retryCand.ForceRetryFailed = false
					nextStreak := dueExisting.MetadataFailureStreak
					deferUntil := metaRes.quotaUntil
					if deferUntil.IsZero() {
						nextStreak = min(nextStreak+1, maxMetadataFailureStreak)
						deferUntil, _ = m.computeNextRetryDeadline(nextStreak, refreshErr)
					}
					deferredUntil := deferUntil.Unix()
					if deferUntil.Nanosecond() > 0 {
						deferredUntil++
					}
					if deferredUntil <= 0 {
						deferredUntil = m.now().Unix() + 1
					}
					if deferredUntil < dueExisting.RetryAfter {
						deferredUntil = dueExisting.RetryAfter
					}
					persistErrMsg := dueExisting.Error
					if strings.TrimSpace(persistErrMsg) == "" {
						persistErrMsg = refreshErr.Error()
					}
					updatedDue, matched, aErr := advanceDuePreClaimRetryWithMetadataStreak(m.store, dueExisting, mode, dueExisting.RetryCount, deferredUntil, nextStreak, persistErrMsg)
					if aErr == nil {
						if !matched {
							deleteQueueOnTerminal(recKey)
							return ReviewRecord{}, false, refreshErr
						}
						retainedRow := false
						if retryCand.retryMeta.pinnedTop || retryCand.retryMeta.priorityOverride {
							if pSeq, ok := m.persistExecutionRetryMeta(retryCand, updatedDue, wctx.queueEnqueueSeq); ok {
								retryCand.persistedRetrySeq = pSeq
								retainedRow = true
							}
						}
						if !retainedRow {
							deleteQueueOnTerminal(recKey)
						}
					} else if !errors.Is(aErr, ErrStoreClosed) {
						m.log("autoreview: warning: persist metadata defer for due retry %s failed: %v", recKey, aErr)
					}
					fireAt := time.Unix(deferredUntil, 0).Add(10 * time.Millisecond)
					if _, _, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, fireAt, 0, false, true, false); !armed {
						m.markRetryOverflow()
					}
				} else {
					nextStreak := cand.metadataFailureStreak
					deferUntil := metaRes.quotaUntil
					if deferUntil.IsZero() {
						nextStreak = min(nextStreak+1, maxMetadataFailureStreak)
						deferUntil, _ = m.computeNextRetryDeadline(nextStreak, refreshErr)
					}
					retryCand.metadataFailureStreak = nextStreak
					deferredUntil := deferUntil.Unix()
					if deferUntil.Nanosecond() > 0 {
						deferredUntil++
					}
					if deferredUntil <= 0 {
						deferredUntil = m.now().Unix() + 1
					}
					persistedSeq, pErr := m.persistPreClaimRetryProgress(retryCand, recKey, deferredUntil, wctx.queueEnqueueSeq)
					if !errors.Is(pErr, errStaleQueueOwner) {
						if pErr == nil && persistedSeq > 0 {
							retryCand.persistedRetrySeq = persistedSeq
						}
						if _, _, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, deferUntil, 0, true, true, false); !armed {
							if m.store != nil && pErr != nil {
								m.recordPreClaimRetryFallback(recKey, retryCand, deferUntil, wctx.queueEnqueueSeq)
							} else {
								m.markRetryOverflow()
							}
						}
					}
				}
				return ReviewRecord{}, false, refreshErr
			}
			if metaRes.credentialBlocked || anonExhausted {
				// Park the review in a credential-blocked state without consuming
				// retry budget or deleting the persisted queue row, so restarting
				// with updated credentials or an explicit operator retry can resume it.
				credErrMsg := fmt.Sprintf("%s (%v)", CredentialBlockedPausedRetryError, refreshErr)
				if isDueRetryableExisting || resumingCredBlocked {
					if _, matched, aErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, credErrMsg); aErr == nil {
						if !matched {
							deleteQueueOnTerminal(recKey)
							return ReviewRecord{}, false, refreshErr
						}
						m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, isDueRetryableExisting)
					}
				} else if !hasExistingRecord && m.store != nil && wctx.deleteQueueOnClaim && ctx.Err() == nil {
					credCand := cand
					credCand.preClaimRetries = 0
					credCand.ForceRetryFailed = false
					_, _ = m.recordTerminalPreClaimMetadataFailure(normRepo, baseNorm, headNorm, recKey, mode, runnerName, providerName, modelName, effortName, credCand, errors.New(credErrMsg), wctx)
					m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
				} else if wctx.deleteQueueOnClaim {
					m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
				}
				return ReviewRecord{}, false, refreshErr
			}
			if metaRes.accessConfirmed {
				// GitHub confirmed repository access succeeded while the PR lookup
				// returned HTTP 404: the PR is genuinely missing, so terminate the
				// failed record and delete the queue row instead of retrying or re-parking.
				if isDueRetryableExisting || resumeDraftPaused {
					preAdvanceSeq := m.currentRetryTimerSeq()
					if _, matched, aErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, refreshErr.Error()); aErr == nil {
						if matched {
							m.cancelRetryTimerMaxSeq(recKey, preAdvanceSeq)
						}
						deleteQueueOnTerminal(recKey)
					} else if !errors.Is(aErr, ErrStoreClosed) {
						m.log("autoreview: warning: persist confirmed-missing PR %s failed: %v", recKey, aErr)
						if resumingCredBlocked {
							m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, isDueRetryableExisting)
						} else if isDueRetryableExisting {
							retryCand := cand
							retryCand.Repo = normRepo
							retryCand.BaseSHA = baseNorm
							retryCand.HeadSHA = headNorm
							deferUntil, _ := m.computeNextRetryDeadline(1, aErr)
							if _, _, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, deferUntil, 0, false, true, false); !armed {
								m.markRetryOverflow()
							}
						} else if wctx.deleteQueueOnClaim {
							if cand.preClaimRetries >= maxInfraRetries {
								deleteQueueOnTerminal(recKey)
							} else {
								retryCand := cand
								retryCand.Repo = normRepo
								retryCand.BaseSHA = baseNorm
								retryCand.HeadSHA = headNorm
								retryCand.ForceRetryFailed = false
								retryCand.preClaimRetries = cand.preClaimRetries + 1
								if wctx.queueEnqueueSeq > 0 {
									retryCand.retryMeta.enqueueSeq = wctx.queueEnqueueSeq
								}
								deferUntil, deferredUntil := m.computeNextRetryDeadline(retryCand.preClaimRetries, aErr)
								persistedSeq, pErr := m.persistPreClaimRetryProgress(retryCand, recKey, deferredUntil, wctx.queueEnqueueSeq)
								if !errors.Is(pErr, errStaleQueueOwner) {
									if pErr == nil && persistedSeq > 0 {
										retryCand.persistedRetrySeq = persistedSeq
									} else if errors.Is(pErr, ErrQueueSyncIndeterminate) && wctx.queueEnqueueSeq > 0 {
										retryCand.persistedRetrySeq = wctx.queueEnqueueSeq
									} else {
										retryCand.persistedRetrySeq = 0
									}
									if _, _, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, deferUntil, 0, true, true, false); !armed {
										if m.store != nil && pErr != nil {
											m.recordPreClaimRetryFallback(recKey, retryCand, deferUntil, wctx.queueEnqueueSeq)
										} else {
											m.markRetryOverflow()
										}
									}
								}
							}
						}
					}
					return ReviewRecord{}, false, refreshErr
				}
				if !hasExistingRecord && m.store != nil && wctx.deleteQueueOnClaim && ctx.Err() == nil {
					recorded, recErr := m.recordTerminalPreClaimMetadataFailure(normRepo, baseNorm, headNorm, recKey, mode, runnerName, providerName, modelName, effortName, cand, refreshErr, wctx)
					if recorded {
						deleteQueueOnTerminal(recKey)
					} else if recErr != nil {
						retryCand := cand
						retryCand.Repo = normRepo
						retryCand.BaseSHA = baseNorm
						retryCand.HeadSHA = headNorm
						deferUntil, deferredUntil := m.computeNextRetryDeadline(1, recErr)
						persistedSeq, pErr := m.persistPreClaimRetryProgress(retryCand, recKey, deferredUntil, wctx.queueEnqueueSeq)
						if !errors.Is(pErr, errStaleQueueOwner) {
							if pErr == nil && persistedSeq > 0 {
								retryCand.persistedRetrySeq = persistedSeq
							}
							if _, _, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, deferUntil, 0, true, true, false); !armed {
								if m.store != nil && pErr != nil {
									m.recordPreClaimRetryFallback(recKey, retryCand, deferUntil, wctx.queueEnqueueSeq)
								} else {
									m.markRetryOverflow()
								}
							}
						}
					}
					return ReviewRecord{}, false, refreshErr
				}
				deleteQueueOnTerminal(recKey)
				return ReviewRecord{}, false, refreshErr
			}
			rearmed, retainedRow, persistErr := m.rearmPreClaimRetry(cand, normRepo, baseNorm, headNorm, recKey, mode, dueExisting, isDueRetryableExisting, hasExistingRecord, refreshErr, wctx.queueEnqueueSeq)
			if persistErr == nil && !retainedRow && (isDueRetryableExisting || (!rearmed && !resumingCredBlocked)) {
				if !isDueRetryableExisting && !rearmed && !hasExistingRecord && m.store != nil && wctx.deleteQueueOnClaim && ctx.Err() == nil {
					recorded, recErr := m.recordTerminalPreClaimMetadataFailure(normRepo, baseNorm, headNorm, recKey, mode, runnerName, providerName, modelName, effortName, cand, refreshErr, wctx)
					if recorded {
						deleteQueueOnTerminal(recKey)
					} else if recErr != nil {
						// Storage failed before confirming the terminal record; schedule a
						// persisted/in-memory retry so the retained queue row is not stranded.
						retryCand := cand
						retryCand.Repo = normRepo
						retryCand.BaseSHA = baseNorm
						retryCand.HeadSHA = headNorm
						deferUntil, deferredUntil := m.computeNextRetryDeadline(1, recErr)
						persistedSeq, pErr := m.persistPreClaimRetryProgress(retryCand, recKey, deferredUntil, wctx.queueEnqueueSeq)
						if !errors.Is(pErr, errStaleQueueOwner) {
							if pErr == nil && persistedSeq > 0 {
								retryCand.persistedRetrySeq = persistedSeq
							}
							if _, _, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, deferUntil, 0, true, true, false); !armed {
								if m.store != nil && pErr != nil {
									m.recordPreClaimRetryFallback(recKey, retryCand, deferUntil, wctx.queueEnqueueSeq)
								} else {
									m.markRetryOverflow()
								}
							}
						}
					}
					return ReviewRecord{}, false, refreshErr
				}
				deleteQueueOnTerminal(recKey)
			} else if persistErr == nil && !retainedRow && !rearmed && resumingCredBlocked {
				m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
			}
			return ReviewRecord{}, false, refreshErr
		}
		cand.metadataFailureStreak = 0
		if metaRes.baseMismatch || (baseNorm == "" && IsValidCommitSHA(metaRes.liveBaseSHA)) {
			cand.BaseSHA = metaRes.liveBaseSHA
			baseNorm = metaRes.liveBaseSHA
			if metaRes.baseMismatch || metaRes.liveBaseRef != "" {
				cand.BaseRef = metaRes.liveBaseRef
			}
		}
		if checkLiveDraft && cand.IsDraft {
			if isDueRetryableExisting || (resumeDraftPaused && dueExisting.Error != DraftPausedRetryError) {
				if _, _, aErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, DraftPausedRetryError); aErr != nil {
					return ReviewRecord{}, false, aErr
				}
			}
			deleteQueueOnTerminal(recKey)
			return ReviewRecord{
				ID:       recKey,
				Repo:     normRepo,
				PRNumber: cand.PRNumber,
				HeadSHA:  headNorm,
				BaseSHA:  baseNorm,
				Status:   StatusSkipped,
				Error:    "draft PR skipped",
			}, false, nil
		}
		if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
			return ReviewRecord{}, true, ErrProviderQuotaPaused
		}
	}

	// In comment mode for a new claim, resolve trusted GitHub identity and check
	// for an existing review marker BEFORE claiming the head in Store so transient
	// GitHub/identity lookup errors (e.g. 502 on GET /user) never poison the head.
	if mode == config.AutoReviewModeComment && !isExistingStaleRunning {
		preflightSeq := m.currentRetryTimerSeq()
		posted, pErr := m.poster.HasPostedReview(ctx, normRepo, cand.PRNumber, headNorm)
		if pErr != nil {
			if ctx.Err() == nil {
				credBlocked := isCredentialBlockedAPIError(pErr)
				credErr := pErr
				retryable := !credBlocked && isRetryableMarkerLookupError(pErr)
				retryErr := pErr
				confirmedMissing404 := false
				unconfirmedProbe404 := false
				if !credBlocked && !retryable && isGitHubNotFoundAPIError(pErr) {
					allowRevalidate := cand.ForceRetryFailed || (cand.Force && !cand.fromPersistedQueue && !cand.fromRetryTimer)
					if probeRes, probed := m.probePRAccessForMarker404(ctx, normRepo, allowRevalidate); probed {
						if ctx.Err() != nil {
							return ReviewRecord{}, false, ctx.Err()
						}
						if probeRes.credentialBlocked {
							credBlocked = true
							if probeRes.err != nil {
								credErr = probeRes.err
							}
						} else if !probeRes.quotaUntil.IsZero() || probeRes.transient {
							retryable = true
							if !probeRes.quotaUntil.IsZero() {
								retryErr = &GitHubAPIError{StatusCode: http.StatusTooManyRequests, IsRateLimited: true, RateLimitReset: probeRes.quotaUntil, Message: probeRes.err.Error()}
							} else if probeRes.err != nil {
								retryErr = probeRes.err
							}
						} else if probeRes.accessConfirmed {
							confirmedMissing404 = true
						} else {
							unconfirmedProbe404 = true
						}
					}
				}
				if credBlocked {
					credErrMsg := fmt.Sprintf("%s (%v)", CredentialBlockedPausedRetryError, credErr)
					if isDueRetryableExisting || resumingCredBlocked {
						if _, matched, uErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, credErrMsg); uErr == nil {
							if !matched {
								deleteQueueOnTerminal(recKey)
							} else {
								m.cancelRetryTimerMaxSeq(recKey, preflightSeq)
								m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, isDueRetryableExisting)
							}
						}
					} else if !hasExistingRecord && m.store != nil && wctx.deleteQueueOnClaim {
						credCand := cand
						credCand.preClaimRetries = 0
						credCand.ForceRetryFailed = false
						_, _ = m.recordTerminalPreClaimMetadataFailure(normRepo, baseNorm, headNorm, recKey, mode, runnerName, providerName, modelName, effortName, credCand, errors.New(credErrMsg), wctx)
						m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
					} else if wctx.deleteQueueOnClaim {
						m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
					}
				} else if retryable {
					rearmed, retainedRow, persistErr := m.rearmPreClaimRetry(cand, normRepo, baseNorm, headNorm, recKey, mode, dueExisting, isDueRetryableExisting, hasExistingRecord, retryErr, wctx.queueEnqueueSeq)
					if persistErr == nil && !retainedRow && (isDueRetryableExisting || (!rearmed && !resumingCredBlocked)) {
						deleteQueueOnTerminal(recKey)
					} else if persistErr == nil && !retainedRow && !rearmed && resumingCredBlocked {
						m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
					}
				} else if unconfirmedProbe404 {
					if wctx.deleteQueueOnClaim {
						m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
					}
				} else if isDueRetryableExisting || (resumingCredBlocked && confirmedMissing404) {
					if _, matched, uErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, pErr.Error()); uErr == nil {
						if matched {
							m.cancelRetryTimerMaxSeq(recKey, preflightSeq)
						}
						deleteQueueOnTerminal(recKey)
					}
				} else if !resumingCredBlocked {
					deleteQueueOnTerminal(recKey)
				} else {
					m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
				}
			}
			return ReviewRecord{}, false, pErr
		}
		preAlreadyPosted = posted
	}

	if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
		return ReviewRecord{}, true, ErrProviderQuotaPaused
	}

	if !preAlreadyPosted && !rehydratedMetadata && !isExistingStaleRunning {
		if isDueRetryableExisting && strings.TrimSpace(cand.BaseRef) == "" && strings.TrimSpace(dueExisting.BaseRef) != "" &&
			strings.EqualFold(strings.TrimSpace(dueExisting.BaseSHA), baseNorm) {
			cand.BaseRef = strings.TrimSpace(dueExisting.BaseRef)
		}
		if (cand.fromPersistedQueue && (strings.TrimSpace(cand.PRBody) == "" || strings.TrimSpace(cand.BaseRef) == "")) ||
			(isDueRetryableExisting && strings.TrimSpace(cand.BaseRef) == "") {
			metaRes := m.rehydratePersistedPRMetadata(ctx, normRepo, &cand, false)
			if cErr := ctx.Err(); cErr != nil {
				return ReviewRecord{}, false, cErr
			}
			if metaRes.headMismatch {
				if isDueRetryableExisting || resumeDraftPaused {
					if _, _, aErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, dueExisting.RetryCount, 0, SupersededPausedRetryError); aErr != nil {
						return ReviewRecord{}, false, aErr
					}
				}
				deleteQueueOnTerminal(recKey)
				return ReviewRecord{
					ID:       recKey,
					Repo:     normRepo,
					PRNumber: cand.PRNumber,
					HeadSHA:  headNorm,
					BaseSHA:  baseNorm,
					Status:   StatusSkipped,
					Error:    "PR head SHA changed while queued",
				}, false, nil
			}
			if metaRes.baseMismatch || (baseNorm == "" && IsValidCommitSHA(metaRes.liveBaseSHA)) {
				cand.BaseSHA = metaRes.liveBaseSHA
				baseNorm = metaRes.liveBaseSHA
				if metaRes.baseMismatch || metaRes.liveBaseRef != "" {
					cand.BaseRef = metaRes.liveBaseRef
				}
			}
			if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
				return ReviewRecord{}, true, ErrProviderQuotaPaused
			}
		}
	}

	if !IsValidCommitSHA(baseNorm) {
		deleteQueueOnTerminal(recKey)
		return ReviewRecord{}, false, fmt.Errorf("autoreview: unable to resolve valid base_sha for %s#%d", normRepo, cand.PRNumber)
	}

	unlockClaim := m.lockRecord(recKey)
	claimOpts := ClaimOptions{
		BaseSHA:          baseNorm,
		BaseRef:          cand.BaseRef,
		PRTitle:          cand.PRTitle,
		PRAuthor:         cand.PRAuthor,
		PRURL:            cand.PRURL,
		Mode:             mode,
		Runner:           runnerName,
		Provider:         providerName,
		Model:            modelName,
		Effort:           effortName,
		Timeout:          leaseTimeout,
		AllowRetryFailed: true,
		ForceRetryFailed: cand.ForceRetryFailed,
	}
	if cand.ForceRetryFailed && wctx.queueEnqueueSeq > 0 {
		claimOpts.ConsumedForceEnqueueSeq = wctx.queueEnqueueSeq
	}
	if resumeDraftPaused && !cand.ForceRetryFailed {
		claimOpts.AllowRetryFailed = false
		claimOpts.AllowResumePausedFailed = true
		claimOpts.ExpectedClaimToken = dueExisting.ClaimToken
		claimOpts.ExpectedUpdatedAtISO = dueExisting.UpdatedAtISO
	}
	outcome, err := m.store.TryClaim(normRepo, cand.PRNumber, headNorm, claimOpts)
	unlockClaim()
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, ErrStoreClosed) {
			rearmed, retainedRow, persistErr := m.rearmPreClaimRetry(cand, normRepo, baseNorm, headNorm, recKey, mode, dueExisting, isDueRetryableExisting, hasExistingRecord, err, wctx.queueEnqueueSeq)
			if persistErr == nil && !retainedRow && (isDueRetryableExisting || (!rearmed && cand.preClaimRetries >= maxInfraRetries && !resumingCredBlocked)) {
				deleteQueueOnTerminal(recKey)
			} else if persistErr == nil && !retainedRow && !rearmed && resumingCredBlocked {
				m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
			}
		}
		return ReviewRecord{}, false, err
	}
	if !outcome.Claimed {
		if outcome.Record.Status == StatusRunning {
			if cand.fromPersistedQueue || wctx.fromWorker {
				m.deferOrphanedFreshRunning(cand, normRepo, baseNorm, headNorm, recKey, outcome.Record, staleAfter, wctx.inFlight)
			}
			return outcome.Record, false, nil
		}
		if outcome.StaleReclaimed && mode == config.AutoReviewModeComment {
			posted, pErr := m.poster.HasPostedReview(ctx, normRepo, cand.PRNumber, headNorm)
			if pErr != nil {
				if cur, ok, gErr := m.store.Get(recKey); gErr == nil && ok &&
					(cur.Status != StatusFailed || !cur.StaleReclaimed || cur.UpdatedAtISO != outcome.Record.UpdatedAtISO) {
					deleteQueueOnTerminal(recKey)
					return cur, false, nil
				}
				if ctx.Err() == nil {
					credBlocked := isCredentialBlockedAPIError(pErr)
					retryable := !credBlocked && isRetryableMarkerLookupError(pErr)
					retryErr := pErr
					unconfirmedProbe404 := false
					if !credBlocked && !retryable && isGitHubNotFoundAPIError(pErr) {
						allowRevalidate := cand.ForceRetryFailed || (cand.Force && !cand.fromPersistedQueue && !cand.fromRetryTimer)
						if probeRes, probed := m.probePRAccessForMarker404(ctx, normRepo, allowRevalidate); probed {
							if ctx.Err() != nil {
								return outcome.Record, false, ctx.Err()
							}
							if probeRes.credentialBlocked {
								credBlocked = true
							} else if !probeRes.quotaUntil.IsZero() || probeRes.transient {
								retryable = true
								if !probeRes.quotaUntil.IsZero() {
									retryErr = &GitHubAPIError{StatusCode: http.StatusTooManyRequests, IsRateLimited: true, RateLimitReset: probeRes.quotaUntil, Message: probeRes.err.Error()}
								} else if probeRes.err != nil {
									retryErr = probeRes.err
								}
							} else if !probeRes.accessConfirmed {
								unconfirmedProbe404 = true
							}
						}
					}
					if credBlocked || unconfirmedProbe404 {
						if wctx.deleteQueueOnClaim {
							m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recKey, mode, wctx.queueEnqueueSeq, false)
						}
					} else if retryable {
						rearmed, retainedRow, persistErr := m.rearmPreClaimRetry(cand, normRepo, baseNorm, headNorm, recKey, mode, outcome.Record, false, true, retryErr, wctx.queueEnqueueSeq)
						if persistErr == nil && !retainedRow && !rearmed {
							deleteQueueOnTerminal(recKey)
						}
					} else {
						deleteQueueOnTerminal(recKey)
					}
				}
				return outcome.Record, false, pErr
			}
			if posted {
				updated, _, mErr := reconcileStaleClaimAsPosted(m.store, outcome.Record, mode)
				if mErr != nil {
					return outcome.Record, false, mErr
				}
				deleteQueueOnTerminal(recKey)
				return updated, false, nil
			}
			if cur, ok, gErr := m.store.Get(recKey); gErr == nil && ok &&
				(cur.Status != StatusFailed || !cur.StaleReclaimed || cur.UpdatedAtISO != outcome.Record.UpdatedAtISO) {
				deleteQueueOnTerminal(recKey)
				return cur, false, nil
			}
		}
		if outcome.Record.Status == StatusFailed && !outcome.Record.StaleReclaimed && outcome.Record.RetryAfter > 0 && outcome.Record.RetryCount <= maxInfraRetries {
			m.ensureRetryTimerForRecord(cand, normRepo, baseNorm, headNorm, outcome.Record)
		}
		deleteQueueOnTerminal(recKey)
		return outcome.Record, false, nil
	}
	if strings.TrimSpace(outcome.Record.Mode) != "" {
		m.updateRunningEntryMode(wctx.inFlight, outcome.Record.Mode)
	}

	if outcome.PreviousFailed != nil && !hasExplicitMode && strings.TrimSpace(outcome.PreviousFailed.Mode) != "" {
		// Re-sync mode in case another caller/race reclaimed between pre-read and TryClaim.
		mode = MoreRestrictiveReviewMode(mode, outcome.PreviousFailed.Mode)
	}

	releaseCanceledClaim := func(cErr error) (ReviewRecord, error) {
		if acted, relErr := releaseOrRestoreRunningClaim(m.store, outcome.Record, outcome.PreviousFailed); relErr != nil {
			m.recordPendingRelease(outcome.Record, outcome.PreviousFailed, acted)
			return ReviewRecord{}, errors.Join(cErr, fmt.Errorf("autoreview: release canceled claim %s: %w", outcome.Record.ID, relErr))
		}
		return ReviewRecord{}, cErr
	}

	// If ctx was canceled while TryClaim waited for the store lock, release the
	// running claim immediately so a subsequent live call can review this head.
	if cErr := ctx.Err(); cErr != nil {
		rec, rErr := releaseCanceledClaim(cErr)
		return rec, false, rErr
	}

	recID := outcome.Record.ID
	claimToken := outcome.Record.ClaimToken
	traceID := newRandomTraceID()
	start := time.Now()
	effectiveBaseRef := strings.TrimSpace(outcome.Record.BaseRef)
	retryCand := cand
	retryCand.Repo = normRepo
	retryCand.BaseSHA = baseNorm
	retryCand.BaseRef = effectiveBaseRef
	retryCand.HeadSHA = headNorm
	retryCand.ForceRetryFailed = false
	retryCand.preClaimRetries = 0

	if preAlreadyPosted {
		disarmForceRetryOnTerminal(recID)
		preMarkSeq := m.currentRetryTimerSeq()
		rec, mErr := m.store.MarkResult(recID, ResultUpdate{
			ExpectedClaimToken: claimToken,
			Status:             StatusSkippedAlreadyPosted,
			Mode:               mode,
			Runner:             runnerName,
			Model:              modelName,
			DurationMs:         time.Since(start).Milliseconds(),
		})
		if errors.Is(mErr, ErrClaimSuperseded) {
			return m.handleSupersededClaim(recID, outcome.Record, mErr)
		}
		if mErr == nil {
			m.cancelRetryTimerMaxSeq(recID, preMarkSeq)
			deleteQueueOnTerminal(recID)
		}
		return rec, false, mErr
	}

	// Keep the running lease fresh across setup (repo resolution, fetch, diffs)
	// and execution so live work is never falsely marked stale by a concurrent caller.
	stopHeartbeat := startRunningClaimHeartbeat(m.store, outcome.Record, hbInterval)
	defer stopHeartbeat()

	handleStepErr := func(stepErr error, out ReviewOutput, findings []ReviewFinding, reportMD string, allowCredentialBlock bool) (ReviewRecord, bool, error) {
		stopHeartbeat()
		// Parent context cancellation must release the claim rather than persisting
		// a permanent StatusFailed record so a subsequent live call can review the head.
		if cErr := ctx.Err(); cErr != nil {
			rec, rErr := releaseCanceledClaim(cErr)
			return rec, false, rErr
		}
		durMs := out.DurationMs
		if durMs <= 0 {
			durMs = time.Since(start).Milliseconds()
		}
		rName := strings.TrimSpace(out.Runner)
		if rName == "" {
			rName = runnerName
		}
		prov := strings.TrimSpace(out.Provider)
		if prov == "" {
			prov = providerName
		}
		mdl := strings.TrimSpace(out.Model)
		if mdl == "" {
			mdl = modelName
		}
		eff := strings.ToLower(strings.TrimSpace(out.Effort))
		if eff == "" {
			eff = effortName
		}
		// Only publish a trace link when the runner confirmed spans were persisted.
		tid := strings.ToLower(strings.TrimSpace(out.TraceID))
		retryCount := outcome.Record.RetryCount
		var (
			retryAfter int64
			retryAt    time.Time
		)
		credBlocked := allowCredentialBlock && isCredentialBlockedAPIError(stepErr)
		retryableErr := IsRetryableInfraError(stepErr) || (allowCredentialBlock && isPosterMarkerLookupError(stepErr) && isRetryableMarkerLookupError(stepErr))
		errText := stepErr.Error()
		if credBlocked {
			errText = fmt.Sprintf("%s (%v)", CredentialBlockedPausedRetryError, stepErr)
		} else if retryableErr && retryCount < maxInfraRetries {
			retryCount++
			retryAt, retryAfter = m.computeNextRetryDeadline(retryCount, stepErr)
		}
		preMarkSeq := m.currentRetryTimerSeq()
		disarmForceRetryOnTerminal(recID)
		rec, mErr := m.store.MarkResult(recID, ResultUpdate{
			ExpectedClaimToken: claimToken,
			Status:             StatusFailed,
			Mode:               mode,
			Runner:             rName,
			Provider:           prov,
			Model:              mdl,
			Effort:             eff,
			FollowupRounds:     out.FollowupRounds,
			Turns:              out.Turns,
			ToolCalls:          out.ToolCalls,
			RemovedCount:       out.RemovedCount,
			FindingsCount:      len(findings),
			Findings:           findings,
			Summary:            out.Summary,
			ReportMarkdown:     reportMD,
			InputTokens:        out.InputTokens,
			OutputTokens:       out.OutputTokens,
			CacheReadTokens:    out.CacheReadTokens,
			ReasoningTokens:    out.ReasoningTokens,
			DurationMs:         durMs,
			TraceID:            tid,
			Error:              errText,
			RetryCount:         retryCount,
			RetryAfter:         retryAfter,
		})
		if mErr != nil {
			if errors.Is(mErr, ErrClaimSuperseded) {
				return m.handleSupersededClaim(recID, outcome.Record, mErr)
			}
			return outcome.Record, false, fmt.Errorf("%w (also failed to persist failure state: %v)", stepErr, mErr)
		}
		if credBlocked {
			m.cancelRetryTimerMaxSeq(recID, preMarkSeq)
			ensureRow := wctx.deleteQueueOnClaim || wctx.fromWorker || cand.fromPersistedQueue || cand.fromRetryTimer
			m.parkCredentialBlockedQueueRow(cand, normRepo, baseNorm, headNorm, recID, mode, wctx.queueEnqueueSeq, ensureRow)
		} else if rec.RetryAfter > 0 && rec.RetryCount <= maxInfraRetries {
			persistedMeta := false
			if retryCand.retryMeta.pinnedTop || retryCand.retryMeta.priorityOverride {
				if pSeq, ok := m.persistExecutionRetryMeta(retryCand, rec, wctx.queueEnqueueSeq); ok {
					retryCand.persistedRetrySeq = pSeq
					persistedMeta = true
				}
			}
			m.scheduleRetry(retryCand, rec, retryAt, maxInfraRetries)
			if !persistedMeta {
				deleteQueueOnTerminal(recID)
			}
		} else {
			m.cancelRetryTimerMaxSeq(recID, preMarkSeq)
			deleteQueueOnTerminal(recID)
		}
		return rec, false, stepErr
	}

	abortForQuota := func() (ReviewRecord, bool, error) {
		stopHeartbeat()
		_, relErr := releaseCanceledClaim(ErrProviderQuotaPaused)
		return ReviewRecord{}, true, relErr
	}

	if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
		return abortForQuota()
	}

	repoDir, err := m.repoDirResolver(ctx, normRepo)
	if err != nil {
		return handleStepErr(fmt.Errorf("resolve repo dir: %w", err), ReviewOutput{}, nil, "", false)
	}
	if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
		return abortForQuota()
	}

	isManaged := m.isManagedMirror != nil && m.isManagedMirror(normRepo, repoDir)
	fetchBaseRef := ""
	if isManaged {
		fetchBaseRef = effectiveBaseRef
	}
	if err := fetchPRHeadWithRetryAndBaseRef(ctx, repoDir, cand.PRNumber, fetchBaseRef, baseNorm, headNorm, fetchPRHeadRetryDelays, true); err != nil {
		if cErr := ctx.Err(); cErr != nil {
			stopHeartbeat()
			rec, rErr := releaseCanceledClaim(cErr)
			return rec, false, rErr
		}
		if errors.Is(err, ErrHeadSHAMismatch) {
			stopHeartbeat()
			if !errors.Is(err, errHeadSHASuperseded) && outcome.Record.RetryCount < maxHeadSHAMismatchRetries {
				retryCount := outcome.Record.RetryCount + 1
				now := m.now()
				retryAt := now.Add(m.effectiveHeadMismatchRetryBackoff(retryCount))
				retryAfter := retryAt.Unix()
				disarmForceRetryOnTerminal(recID)
				rec, mErr := m.store.MarkResult(recID, ResultUpdate{
					ExpectedClaimToken: claimToken,
					Status:             StatusFailed,
					Mode:               mode,
					Runner:             runnerName,
					Model:              modelName,
					DurationMs:         time.Since(start).Milliseconds(),
					Error:              err.Error(),
					RetryCount:         retryCount,
					RetryAfter:         retryAfter,
				})
				if mErr != nil {
					if errors.Is(mErr, ErrClaimSuperseded) {
						return m.handleSupersededClaim(recID, outcome.Record, mErr)
					}
					return outcome.Record, false, errors.Join(err, mErr)
				}
				if rec.RetryAfter > 0 && rec.RetryCount <= maxInfraRetries {
					persistedMeta := false
					if retryCand.retryMeta.pinnedTop || retryCand.retryMeta.priorityOverride {
						if pSeq, ok := m.persistExecutionRetryMeta(retryCand, rec, wctx.queueEnqueueSeq); ok {
							retryCand.persistedRetrySeq = pSeq
							persistedMeta = true
						}
					}
					m.scheduleRetry(retryCand, rec, retryAt, maxHeadSHAMismatchRetries)
					if !persistedMeta {
						deleteQueueOnTerminal(recID)
					}
				} else {
					deleteQueueOnTerminal(recID)
				}
				m.log("autoreview: PR ref lag for %s#%d@%s (retry %d/%d scheduled): %v", normRepo, cand.PRNumber, shortSHA(headNorm), retryCount, maxHeadSHAMismatchRetries, err)
				return rec, false, err
			}
			preMarkSeq := m.currentRetryTimerSeq()
			disarmForceRetryOnTerminal(recID)
			update := ResultUpdate{
				ExpectedClaimToken: claimToken,
				Status:             StatusSkipped,
				Mode:               mode,
				Runner:             runnerName,
				Model:              modelName,
				DurationMs:         time.Since(start).Milliseconds(),
				Error:              fmt.Sprintf("superseded: %v", err),
			}
			if errors.Is(err, errHeadSHASuperseded) && (isDueRetryableExisting || resumeDraftPaused || outcome.Record.RetryCount > 0) && outcome.Record.RetryCount <= maxInfraRetries {
				update.Status = StatusFailed
				update.Error = SupersededPausedRetryError
				update.RetryCount = outcome.Record.RetryCount
				update.RetryAfter = 0
			}
			rec, mErr := m.store.MarkResult(recID, update)
			if mErr != nil {
				if errors.Is(mErr, ErrClaimSuperseded) {
					return m.handleSupersededClaim(recID, outcome.Record, mErr)
				}
				return outcome.Record, false, errors.Join(err, mErr)
			}
			m.cancelRetryTimerMaxSeq(recID, preMarkSeq)
			deleteQueueOnTerminal(recID)
			return rec, false, err
		}
		return handleStepErr(err, ReviewOutput{}, nil, "", false)
	}
	if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
		return abortForQuota()
	}

	// The target tip is retained for the record and poster. The reviewer
	// needs the same unique merge base as the PR diff, including after
	// target-only commits. Reject ambiguous, grafted, or shallow-boundary
	// merge bases fail-closed before marking BaseVerified=true. For
	// daemon-managed shallow mirrors, deepen within a bounded budget and
	// re-verify before failing closed; never deepen user-managed checkouts.
	reviewBase, err := search.ResolveUniqueMergeBase(ctx, repoDir, baseNorm, headNorm)
	if err != nil && errors.Is(err, search.ErrShallowHistoryUncertain) && m.isManagedMirror != nil && m.isManagedMirror(normRepo, repoDir) {
		reviewBase, err = deepenManagedMirrorForMergeBase(ctx, repoDir, cand.PRNumber, effectiveBaseRef, baseNorm, headNorm)
	}
	if err != nil {
		return handleStepErr(err, ReviewOutput{}, nil, "", false)
	}
	if !IsValidCommitSHA(reviewBase) {
		return handleStepErr(errors.New("review requires one merge base"), ReviewOutput{}, nil, "", false)
	}
	diffText, truncated, err := GetBoundedDirectDiff(ctx, repoDir, reviewBase, headNorm, DefaultMaxDiffBytes)
	if err != nil {
		return handleStepErr(err, ReviewOutput{}, nil, "", false)
	}
	hunks, err := GetDirectDiffHunks(ctx, repoDir, reviewBase, headNorm)
	if err != nil {
		return handleStepErr(err, ReviewOutput{}, nil, "", false)
	}

	var staticResults []StaticAnalyzeResult
	if arCfg.StaticAnalysisEnabled && m.staticAnalyzers != nil {
		if !m.allowRunnerInvoke(activeProbe, probeEpoch) {
			return abortForQuota()
		}
		staticResults = m.runStaticAnalysis(ctx, normRepo, repoDir, reviewBase, headNorm, diffText, hunks)
		if cErr := ctx.Err(); cErr != nil {
			rec, rErr := releaseCanceledClaim(cErr)
			return rec, false, rErr
		}
	}

	if !m.enterRunnerUnderQuotaGate(activeProbe, probeEpoch, wctx.inFlight) {
		return abortForQuota()
	}

	runCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()

	runReq := ReviewRequest{
		Repo:           normRepo,
		RepoDir:        repoDir,
		PRNumber:       cand.PRNumber,
		TargetSHA:      baseNorm,
		BaseSHA:        reviewBase,
		BaseVerified:   true,
		HeadSHA:        headNorm,
		PRTitle:        cand.PRTitle,
		PRBody:         cand.PRBody,
		PRAuthor:       cand.PRAuthor,
		PRURL:          cand.PRURL,
		Diff:           diffText,
		DiffTruncated:  truncated,
		DiffHunks:      hunks,
		StaticAnalysis: staticResults,
		MCPURL:         m.mcpBaseURL,
		MCPProfile:     profile,
		MinSeverity:    minSev,
		TraceID:        traceID,
		Timeout:        runTimeout,
	}

	out, err := curRunner.Review(runCtx, runReq)
	if err != nil {
		if ctx.Err() == nil && IsProviderQuotaExhaustedError(err) {
			stopHeartbeat()
			m.tripQuotaCircuitBreakerForPermit(err, wctx.inFlight)
			_, relErr := releaseCanceledClaim(err)
			return ReviewRecord{}, true, relErr
		}
		if activeProbe && ctx.Err() == nil {
			m.clearQuotaCircuitBreakerIfEpoch(probeEpoch)
		}
		return handleStepErr(err, out, nil, "", false)
	}
	if activeProbe {
		m.clearQuotaCircuitBreakerIfEpoch(probeEpoch)
	}

	// Enforce citation grounding against head_sha regardless of which Runner was used.
	verified, dropped, err := VerifyFindingCitations(ctx, repoDir, headNorm, out.Findings, hunks)
	if err != nil {
		return handleStepErr(err, out, nil, "", false)
	}
	if dropped > 0 {
		m.log("autoreview: dropped %d ungrounded finding(s) for %s#%d@%s", dropped, normRepo, cand.PRNumber, shortSHA(headNorm))
	}

	filtered := FilterFindingsBySeverity(verified, minSev)
	effRunner := strings.TrimSpace(out.Runner)
	if effRunner == "" {
		effRunner = runnerName
	}
	effProvider := strings.TrimSpace(out.Provider)
	if effProvider == "" {
		effProvider = providerName
	}
	effModel := strings.TrimSpace(out.Model)
	if effModel == "" {
		effModel = modelName
	}
	effEffort := strings.ToLower(strings.TrimSpace(out.Effort))
	if effEffort == "" {
		effEffort = effortName
	}
	// Only publish a trace link when the runner confirmed spans were persisted.
	effTraceID := strings.ToLower(strings.TrimSpace(out.TraceID))

	pkgGraphDiff := computeGoPackageGraphDirectDiff(ctx, repoDir, reviewBase, headNorm, hunks)
	primaryLang := DetectPrimaryPRLanguage(changedFileLinesFromDiff(diffText, hunks))

	var (
		postRes    PostResult
		rec        ReviewRecord
		verifyErr  error
		postErr    error
		markErr    error
		preMarkSeq uint64
	)
	func() {
		m.mu.Lock()
		if m.postingRuns == nil {
			m.postingRuns = make(map[string]int)
		}
		m.postingRuns[recID]++
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			if n := m.postingRuns[recID]; n <= 1 {
				delete(m.postingRuns, recID)
			} else {
				m.postingRuns[recID] = n - 1
			}
			m.mu.Unlock()
		}()

		unlockPost := m.lockRecord(recID)
		defer unlockPost()

		if verifyErr = m.store.VerifyActiveClaim(recID, claimToken); verifyErr != nil {
			return
		}

		postRes, postErr = m.poster.PostReview(ctx, PostRequest{
			Repo:             normRepo,
			PRNumber:         cand.PRNumber,
			HeadSHA:          headNorm,
			BaseSHA:          baseNorm,
			Mode:             mode,
			MinSeverity:      minSev,
			Runner:           effRunner,
			Model:            effModel,
			Summary:          out.Summary,
			Findings:         filtered,
			DiffHunks:        hunks,
			PackageGraphDiff: pkgGraphDiff,
			PrimaryLanguage:  primaryLang,
		})
		if postErr != nil {
			return
		}

		status := StatusCompleted
		switch {
		case postRes.AlreadyPosted:
			status = StatusSkippedAlreadyPosted
		case mode == config.AutoReviewModeShadow:
			status = StatusShadow
		case mode == config.AutoReviewModeDryRun:
			status = StatusDryRun
		}

		durMs := out.DurationMs
		if durMs <= 0 {
			durMs = time.Since(start).Milliseconds()
		}

		stopHeartbeat()
		disarmForceRetryOnTerminal(recID)
		preMarkSeq = m.currentRetryTimerSeq()
		rec, markErr = m.store.MarkResult(recID, ResultUpdate{
			ExpectedClaimToken: claimToken,
			Status:             status,
			Mode:               mode,
			Runner:             effRunner,
			Provider:           effProvider,
			Model:              effModel,
			Effort:             effEffort,
			FollowupRounds:     out.FollowupRounds,
			Turns:              out.Turns,
			ToolCalls:          out.ToolCalls,
			RemovedCount:       out.RemovedCount,
			FindingsCount:      postRes.FindingsCount,
			InlineCount:        postRes.InlineCount,
			Findings:           filtered,
			Summary:            out.Summary,
			ReportMarkdown:     postRes.ReportMarkdown,
			PostedURL:          postRes.PostedURL,
			GitHubReviewID:     postRes.GitHubReviewID,
			GitHubCommentID:    postRes.GitHubCommentID,
			InputTokens:        out.InputTokens,
			OutputTokens:       out.OutputTokens,
			CacheReadTokens:    out.CacheReadTokens,
			ReasoningTokens:    out.ReasoningTokens,
			DurationMs:         durMs,
			TraceID:            effTraceID,
		})
	}()

	if verifyErr != nil {
		stopHeartbeat()
		if errors.Is(verifyErr, ErrClaimSuperseded) {
			return m.handleSupersededClaim(recID, outcome.Record, verifyErr)
		}
		if errors.Is(verifyErr, ErrReviewNotFound) {
			m.log("autoreview: claim record missing for %s before PostReview; exiting attempt: %v", recID, verifyErr)
			return outcome.Record, false, verifyErr
		}
		return handleStepErr(verifyErr, out, filtered, "", false)
	}
	if postErr != nil {
		if ctx.Err() == nil && isPosterMarkerLookupError(postErr) && isGitHubNotFoundAPIError(postErr) {
			allowRevalidate := cand.ForceRetryFailed || (cand.Force && !cand.fromPersistedQueue && !cand.fromRetryTimer)
			if probeRes, probed := m.probePRAccessForMarker404(ctx, normRepo, allowRevalidate); probed {
				if ctx.Err() != nil {
					return handleStepErr(ctx.Err(), out, filtered, postRes.ReportMarkdown, true)
				}
				if probeRes.credentialBlocked {
					if probeRes.err != nil && isCredentialBlockedAPIError(probeRes.err) {
						postErr = &posterMarkerLookupError{err: probeRes.err}
					} else {
						msg := "PR access probe failed after marker lookup 404"
						if probeRes.err != nil {
							msg = probeRes.err.Error()
						}
						postErr = &posterMarkerLookupError{err: &GitHubAPIError{StatusCode: http.StatusForbidden, Message: msg}}
					}
				} else if !probeRes.quotaUntil.IsZero() {
					msg := "github REST rate limit backoff active"
					if probeRes.err != nil {
						msg = probeRes.err.Error()
					}
					postErr = &posterMarkerLookupError{err: &GitHubAPIError{StatusCode: http.StatusTooManyRequests, IsRateLimited: true, RateLimitReset: probeRes.quotaUntil, Message: msg}}
				} else if probeRes.transient {
					err := probeRes.err
					if err == nil {
						err = io.ErrUnexpectedEOF
					} else if !IsRetryableInfraError(err) && !isRetryableMarkerLookupError(err) {
						err = &GitHubAPIError{Method: http.MethodGet, StatusCode: http.StatusServiceUnavailable, Message: err.Error()}
					}
					postErr = &posterMarkerLookupError{err: err}
				} else if !probeRes.accessConfirmed {
					msg := "unconfirmed repository access after marker lookup 404"
					if probeRes.err != nil {
						msg = probeRes.err.Error()
					}
					postErr = &posterMarkerLookupError{err: &GitHubAPIError{StatusCode: http.StatusForbidden, Message: msg}}
				}
			}
		}
		return handleStepErr(postErr, out, filtered, postRes.ReportMarkdown, true)
	}
	if markErr != nil {
		if errors.Is(markErr, ErrClaimSuperseded) {
			return m.handleSupersededClaim(recID, outcome.Record, markErr)
		}
		return rec, false, markErr
	}
	m.cancelRetryTimerMaxSeq(recID, preMarkSeq)
	deleteQueueOnTerminal(recID)

	if m.remediationDispatcher != nil && m.remediationRecipient != "" && mode != config.AutoReviewModeDryRun && !postRes.AlreadyPosted {
		var touched []TouchedInvariant
		if m.invariantMatcher != nil {
			matched, mErr := m.invariantMatcher(ctx, runReq)
			if mErr != nil {
				m.log("autoreview: warning: match touched invariants for %s#%d failed: %v", normRepo, cand.PRNumber, mErr)
			} else {
				touched = matched
			}
		}
		if pkt, ok := BuildRemediationPacket(RemediationBuildInput{
			Repo:              normRepo,
			PRNumber:          cand.PRNumber,
			HeadSHA:           headNorm,
			BaseSHA:           baseNorm,
			Summary:           out.Summary,
			Findings:          filtered,
			TouchedInvariants: touched,
		}); ok {
			_, _ = DispatchRemediationPacket(ctx, m.remediationDispatcher, m.remediationRecipient, mode, pkt, m.log)
		}
	}
	return rec, false, nil
}

const (
	minClaimLeaseTimeout      = 150 * time.Millisecond
	maxClaimHeartbeatInterval = 30 * time.Second
	maxPendingReleaseEntries  = 64
	maxInfraRetries           = 3
	maxHeadSHAMismatchRetries = 1
	defaultMaxRetryTimers     = 256
	defaultRetryQueueFullWait = 5 * time.Second
	maxRetryQueueFullWait     = 30 * time.Second
	maxMetadataFailureStreak  = 8
)

func (m *Manager) effectiveInfraRetryBackoff(attempt int, err error) time.Duration {
	if m != nil && m.retryBackoffFn != nil {
		return m.retryBackoffFn(attempt, err)
	}
	return infraRetryBackoffForError(attempt, err)
}

func (m *Manager) effectiveHeadMismatchRetryBackoff(attempt int) time.Duration {
	if m != nil && m.retryBackoffFn != nil {
		return m.retryBackoffFn(attempt, ErrHeadSHAMismatch)
	}
	return infraRetryBackoff(attempt)
}

func (m *Manager) effectiveRetryQueueFullWait(attempt int) time.Duration {
	base := defaultRetryQueueFullWait
	capWait := maxRetryQueueFullWait
	if m != nil && m.retryQueueFullWait > 0 {
		base = m.retryQueueFullWait
		capWait = max(m.retryQueueFullWait*6, m.retryQueueFullWait)
		if capWait > maxRetryQueueFullWait {
			capWait = maxRetryQueueFullWait
		}
	}
	wait := base
	for i := 0; i < attempt && wait < capWait; i++ {
		if wait > capWait/2 {
			wait = capWait
			break
		}
		wait *= 2
	}
	if wait > capWait {
		wait = capWait
	}
	return wait
}

func (m *Manager) effectiveMaxRetryTimers() int {
	if m != nil && m.maxRetryTimers > 0 {
		return m.maxRetryTimers
	}
	qCap := 0
	if m != nil {
		qCap = m.queueCap * 4
	}
	return max(defaultMaxRetryTimers, qCap)
}

func (m *Manager) cancelRetryTimers() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cancelRetryTimersLocked()
	m.mu.Unlock()
}

func (m *Manager) currentRetryTimerSeq() uint64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	seq := m.retryTimerSeq
	m.mu.Unlock()
	return seq
}

func (m *Manager) cancelRetryTimersLocked() {
	m.retryOverflowPending = false
	m.retryRefillRequested = false
	m.retryRefillFailures = 0
	m.stopQuotaTimerLocked()
	m.notifyQuotaWaitersLocked()
	if m.retryRefillTimer != nil {
		if m.retryRefillTimer.Stop() {
			m.wg.Done()
		}
		m.retryRefillTimer = nil
		m.retryRefillFireAt = time.Time{}
	}
	for id, entry := range m.retryTimers {
		if entry != nil && entry.timer != nil && entry.timer.Stop() {
			m.wg.Done()
		}
		delete(m.retryTimers, id)
	}
}

func (m *Manager) releaseInFlightRetry(recID string, triggerRefill bool) {
	if m == nil || recID == "" {
		return
	}
	limit := m.effectiveMaxRetryTimers()
	shouldRefill := false
	m.mu.Lock()
	if n := m.inFlightRetries[recID]; n <= 1 {
		delete(m.inFlightRetries, recID)
	} else {
		m.inFlightRetries[recID] = n - 1
	}
	if triggerRefill && m.retryOverflowPending && m.started && !m.closed && (m.workerCtx == nil || m.workerCtx.Err() == nil) && len(m.retryTimers) < limit {
		shouldRefill = true
	}
	m.mu.Unlock()
	if shouldRefill {
		m.refillRetryTimersFromStore()
	}
}

func (m *Manager) effectiveRefillRetryDelay(attempt int) time.Duration {
	base := time.Second
	capWait := maxRetryQueueFullWait
	if m != nil && m.retryRefillRetryDelay > 0 {
		base = m.retryRefillRetryDelay
		capWait = max(m.retryRefillRetryDelay*6, m.retryRefillRetryDelay)
		if capWait > maxRetryQueueFullWait {
			capWait = maxRetryQueueFullWait
		}
	}
	wait := base
	for i := 0; i < attempt && wait < capWait; i++ {
		if wait > capWait/2 {
			wait = capWait
			break
		}
		wait *= 2
	}
	if wait > capWait {
		wait = capWait
	}
	return wait
}

func (m *Manager) listFailedRecordsForRefill() ([]ReviewRecord, error) {
	if m != nil && m.retryListFailedFn != nil {
		return m.retryListFailedFn(ListFilter{Status: StatusFailed})
	}
	return m.store.List(ListFilter{Status: StatusFailed})
}

func (m *Manager) cancelRetryTimer(recID string) {
	m.cancelRetryTimerMaxSeq(recID, ^uint64(0))
}

func (m *Manager) cancelRetryTimerMaxSeq(recID string, maxSeq uint64) {
	if m == nil || recID == "" {
		return
	}
	removed := false
	m.mu.Lock()
	if entry, ok := m.retryTimers[recID]; ok && (entry == nil || entry.seq <= maxSeq) {
		if entry != nil && entry.timer != nil && entry.timer.Stop() {
			m.wg.Done()
		}
		delete(m.retryTimers, recID)
		removed = true
	}
	m.mu.Unlock()
	if removed {
		m.refillRetryTimersFromStore()
	}
}

func (m *Manager) computeNextRetryDeadline(attempt int, stepErr error) (retryAt time.Time, retryAfter int64) {
	now := m.now()
	retryAt = now.Add(m.effectiveInfraRetryBackoff(attempt, stepErr))
	retryAfter = retryAt.Unix()
	var ghErr *GitHubAPIError
	if errors.As(stepErr, &ghErr) && ghErr.IsRateLimited && !ghErr.RateLimitReset.IsZero() && ghErr.RateLimitReset.Unix() > retryAfter {
		retryAfter = ghErr.RateLimitReset.Unix()
		if ghErr.RateLimitReset.After(retryAt) {
			retryAt = ghErr.RateLimitReset
		}
	}
	var texErr *githubauth.TokenExchangeError
	if errors.As(stepErr, &texErr) && texErr.IsTransient() {
		if hdr := tokenExchangeRateLimitHeader(texErr); hdr != nil {
			parsed := parseGitHubRateLimitReset(now, hdr)
			if parsed.Unix() > retryAfter {
				retryAfter = parsed.Unix()
			}
			if parsed.After(retryAt) {
				retryAt = parsed
			}
		}
	}
	if minUnixAt := time.Unix(retryAfter, 0); minUnixAt.After(retryAt) {
		retryAt = minUnixAt
	}
	return retryAt, retryAfter
}

func (m *Manager) ensureRetryTimerForRecord(cand PRCandidate, normRepo, baseNorm, headNorm string, rec ReviewRecord) {
	if m == nil || rec.ID == "" || rec.RetryAfter <= 0 || rec.RetryCount > maxInfraRetries {
		return
	}
	retryCand := cand
	retryCand.Repo = normRepo
	retryCand.BaseSHA = baseNorm
	if strings.TrimSpace(retryCand.BaseRef) == "" && strings.EqualFold(strings.TrimSpace(rec.BaseSHA), baseNorm) {
		retryCand.BaseRef = strings.TrimSpace(rec.BaseRef)
	}
	retryCand.HeadSHA = headNorm
	retryCand.ForceRetryFailed = false
	retryCand.storedRetryMode = strings.TrimSpace(rec.Mode)
	fireAt := time.Unix(rec.RetryAfter, 0).Add(10 * time.Millisecond)
	if delay, inserted, _ := m.scheduleRetryAt(retryCand, rec.ID, rec.HeadSHA, fireAt, 0, false, false, false); inserted {
		m.log("autoreview: scheduled retry %d/%d for %s#%d@%s in %s",
			rec.RetryCount, maxInfraRetries, retryCand.Repo, retryCand.PRNumber, shortSHA(rec.HeadSHA), delay.Round(time.Millisecond))
	}
}

func (m *Manager) persistExecutionRetryMeta(cand PRCandidate, rec ReviewRecord, expectedEnqueueSeq uint64) (uint64, bool) {
	if m == nil || m.store == nil || rec.ID == "" || rec.RetryAfter <= 0 {
		return 0, false
	}
	if !cand.retryMeta.pinnedTop && !cand.retryMeta.priorityOverride {
		return 0, false
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	if !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return 0, false
	}
	if _, inQ := m.inQueued[rec.ID]; inQ {
		m.mu.Unlock()
		return 0, false
	}
	if _, inDef := m.quotaDeferredModes[rec.ID]; inDef {
		m.mu.Unlock()
		return 0, false
	}
	if expectedEnqueueSeq > 0 {
		for _, p := range m.inFlightPermits[rec.ID] {
			if p != nil && (p.enqueueSeq > expectedEnqueueSeq || p.hasFallbackResubmit) {
				m.mu.Unlock()
				return 0, false
			}
		}
	}
	defaultPrio := m.repoPriorityLocked(cand.Repo)
	nowUnix := m.now().Unix()
	m.mu.Unlock()

	item, found, gErr := m.store.GetQueueItem(rec.ID)
	if gErr != nil {
		if !errors.Is(gErr, ErrStoreClosed) {
			m.log("autoreview: warning: load queue item for execution retry %s failed: %v", rec.ID, gErr)
		}
		return 0, false
	}
	if found && expectedEnqueueSeq > 0 && item.EnqueueSeq != expectedEnqueueSeq {
		return 0, false
	}
	prio := defaultPrio
	if cand.retryMeta.priorityOverride {
		if normPrio, pErr := normalizeReviewPriority(cand.retryMeta.priority); pErr == nil {
			prio = normPrio
		}
	}
	var upsertOpts QueueUpsertOptions
	if !found {
		enqAt := cand.retryMeta.enqueuedAt
		if enqAt <= 0 {
			enqAt = nowUnix
		}
		src := cand.retryMeta.source
		if strings.TrimSpace(src) == "" {
			src = "retry"
		}
		item = buildQueueItemFromCandidate(cand, rec.ID, prio, cand.retryMeta.priorityOverride, cand.retryMeta.pinnedTop, cand.retryMeta.pinSeq, 0, src, enqAt, nowUnix)
		upsertOpts = QueueUpsertOptions{
			AllocateEnqueueSeq: true,
			RequireAbsent:      true,
		}
	} else {
		upsertOpts = QueueUpsertOptions{
			RequireExpectedSeq: true,
			ExpectedSeq:        item.EnqueueSeq,
		}
	}
	if cand.retryMeta.priorityOverride {
		item.Priority = prio
		item.PriorityOverride = true
	}
	if cand.retryMeta.pinnedTop {
		item.PinnedTop = true
		if cand.retryMeta.pinSeq > item.PinSeq {
			item.PinSeq = cand.retryMeta.pinSeq
		}
	}
	item.PreClaimRetries = 0
	item.MetadataFailureStreak = 0
	item.ForceRetryFailed = false
	item.IsPersistedRetry = true
	item.DeferredUntil = rec.RetryAfter
	item.UpdatedAt = nowUnix
	persisted, _, uErr := m.store.UpsertQueueItemWithOptions(item, upsertOpts)
	if uErr != nil {
		if errors.Is(uErr, ErrQueueOwnershipMismatch) {
			return 0, false
		}
		if !errors.Is(uErr, ErrStoreClosed) {
			m.log("autoreview: warning: persist execution retry metadata for %s failed: %v", rec.ID, uErr)
		}
		return 0, false
	}
	return persisted.EnqueueSeq, true
}

func (m *Manager) persistPreClaimRetryProgress(cand PRCandidate, recKey string, deferredUntil int64, expectedEnqueueSeq uint64) (uint64, error) {
	return m.persistPreClaimRetryProgressWithGuard(cand, recKey, deferredUntil, expectedEnqueueSeq, false)
}

func (m *Manager) persistPreClaimRetryProgressWithGuard(cand PRCandidate, recKey string, deferredUntil int64, expectedEnqueueSeq uint64, requireOrphanEntry bool) (uint64, error) {
	if m == nil || m.store == nil || recKey == "" {
		return 0, nil
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return 0, ErrStoreClosed
	}
	if requireOrphanEntry {
		if cur, ok := m.orphanedDeferrals[recKey]; !ok || !cur.preClaimRetry || cur.enqueueSeq != expectedEnqueueSeq {
			m.mu.Unlock()
			return 0, errStaleQueueOwner
		}
	}
	if expectedEnqueueSeq > 0 {
		for _, p := range m.inFlightPermits[recKey] {
			if p != nil && (p.enqueueSeq > expectedEnqueueSeq || p.hasFallbackResubmit) {
				m.mu.Unlock()
				return 0, errStaleQueueOwner
			}
		}
	}
	_, inQ := m.inQueued[recKey]
	_, inDef := m.quotaDeferredModes[recKey]
	if !m.started {
		m.mu.Unlock()
		return 0, nil
	}
	if inQ || inDef {
		m.mu.Unlock()
		return 0, errStaleQueueOwner
	}
	prio := m.repoPriorityLocked(cand.Repo)
	nowUnix := m.now().Unix()
	m.mu.Unlock()

	item, found, gErr := m.store.GetQueueItem(recKey)
	if gErr != nil {
		return 0, gErr
	}
	if expectedEnqueueSeq > 0 && (!found || item.EnqueueSeq != expectedEnqueueSeq) {
		return 0, errStaleQueueOwner
	}
	var upsertOpts QueueUpsertOptions
	if !found {
		item = buildQueueItemFromCandidate(cand, recKey, prio, false, false, 0, 0, "retry", nowUnix, nowUnix)
		upsertOpts = QueueUpsertOptions{
			AllocateEnqueueSeq: true,
			RequireAbsent:      true,
		}
	} else {
		upsertOpts = QueueUpsertOptions{
			RequireExpectedSeq: true,
			ExpectedSeq:        item.EnqueueSeq,
		}
	}
	item.PreClaimRetries = cand.preClaimRetries
	item.MetadataFailureStreak = cand.metadataFailureStreak
	item.Force = item.Force || cand.Force
	item.ForceRetryFailed = cand.ForceRetryFailed
	item.IsPersistedRetry = true
	item.DeferredUntil = deferredUntil
	item.UpdatedAt = nowUnix
	persisted, _, uErr := m.store.UpsertQueueItemWithOptions(item, upsertOpts)
	if uErr != nil {
		if errors.Is(uErr, ErrQueueOwnershipMismatch) {
			return 0, errStaleQueueOwner
		}
		return 0, uErr
	}
	return persisted.EnqueueSeq, nil
}

func (m *Manager) parkCredentialBlockedQueueRow(cand PRCandidate, normRepo, baseNorm, headNorm, recKey, mode string, expectedEnqueueSeq uint64, ensureIfMissing bool) {
	if m == nil || m.store == nil || recKey == "" {
		return
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return
	}
	if _, inQ := m.inQueued[recKey]; inQ {
		m.mu.Unlock()
		return
	}
	if _, inDef := m.quotaDeferredModes[recKey]; inDef {
		m.mu.Unlock()
		return
	}
	if _, armed := m.retryTimers[recKey]; armed {
		m.mu.Unlock()
		return
	}
	if _, inRetry := m.inFlightRetryCands[recKey]; inRetry {
		m.mu.Unlock()
		return
	}
	if _, inOrphan := m.orphanedDeferrals[recKey]; inOrphan {
		m.mu.Unlock()
		return
	}
	for _, p := range m.inFlightPermits[recKey] {
		if p != nil && (p.hasFallbackResubmit || p.enqueueSeq > expectedEnqueueSeq) {
			m.mu.Unlock()
			return
		}
	}
	defaultPrio := m.repoPriorityLocked(normRepo)
	nowUnix := m.now().Unix()
	m.mu.Unlock()

	markParked := func(prio ReviewPriority, prioOverride bool, flushed bool) {
		m.mu.Lock()
		if !m.closed && (m.workerCtx == nil || m.workerCtx.Err() == nil) {
			if flushed {
				m.clearIndeterminateQueueIDLocked(recKey)
			}
			if _, inQ := m.inQueued[recKey]; !inQ {
				if _, inDef := m.quotaDeferredModes[recKey]; !inDef {
					if m.parkedCredQueueIDs == nil {
						m.parkedCredQueueIDs = make(map[string]parkedCredMeta)
					}
					m.parkedCredQueueIDs[recKey] = parkedCredMeta{
						repo:             normRepo,
						priority:         prio,
						priorityOverride: prioOverride,
					}
				}
			}
		}
		m.mu.Unlock()
	}

	markParkIndeterminate := func() {
		m.mu.Lock()
		delete(m.parkedCredQueueIDs, recKey)
		if m.indeterminateQueueIDs == nil {
			m.indeterminateQueueIDs = make(map[string]struct{})
		}
		m.indeterminateQueueIDs[recKey] = struct{}{}
		m.mu.Unlock()
	}

	item, found, gErr := m.store.GetQueueItem(recKey)
	if gErr != nil {
		return
	}
	if !found {
		if !ensureIfMissing {
			return
		}
		effPrio := defaultPrio
		effPrioOverride := false
		effPinnedTop := false
		effPinSeq := uint64(0)
		if cand.retryMeta.priorityOverride {
			if normPrio, pErr := normalizeReviewPriority(cand.retryMeta.priority); pErr == nil {
				effPrio = normPrio
				effPrioOverride = true
			}
		}
		if cand.retryMeta.pinnedTop {
			effPinnedTop = true
			effPinSeq = cand.retryMeta.pinSeq
		}
		m.mu.Lock()
		if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		parkCand := cand
		parkCand.Repo = normRepo
		parkCand.BaseSHA = baseNorm
		parkCand.HeadSHA = headNorm
		// Preserve empty Mode unless the candidate already carried an explicit
		// override so restart/resume continues to apply MoreRestrictiveReviewMode
		// against the current configured mode (e.g. comment -> dry_run).
		parkCand.Mode = strings.ToLower(strings.TrimSpace(cand.Mode))
		parkCand.preClaimRetries = 0
		parkCand.metadataFailureStreak = 0
		parkCand.ForceRetryFailed = false
		item = buildQueueItemFromCandidate(parkCand, recKey, effPrio, effPrioOverride, effPinnedTop, effPinSeq, 0, "retry", nowUnix, nowUnix)
		if _, _, uErr := m.store.UpsertQueueItemWithOptions(item, QueueUpsertOptions{
			AllocateEnqueueSeq: true,
			RequireAbsent:      true,
		}); uErr != nil {
			if errors.Is(uErr, ErrQueueOwnershipMismatch) {
				return
			}
			if errors.Is(uErr, ErrQueueSyncIndeterminate) {
				markParkIndeterminate()
			}
			if !errors.Is(uErr, ErrStoreClosed) {
				m.log("autoreview: warning: persist parked credential-blocked queue item %s failed: %v", recKey, uErr)
			}
			return
		}
		markParked(effPrio, effPrioOverride, true)
		return
	}
	if item.EnqueueSeq != expectedEnqueueSeq {
		return
	}
	effPrio := defaultPrio
	effPrioOverride := false
	if item.PriorityOverride {
		if normPrio, pErr := normalizeReviewPriority(item.Priority); pErr == nil {
			effPrio = normPrio
			effPrioOverride = true
		}
	}
	if !item.IsPersistedRetry && item.DeferredUntil == 0 && item.PreClaimRetries == 0 && item.MetadataFailureStreak == 0 {
		markParked(effPrio, effPrioOverride, false)
		return
	}
	item.IsPersistedRetry = false
	item.DeferredUntil = 0
	item.PreClaimRetries = 0
	item.MetadataFailureStreak = 0
	item.UpdatedAt = nowUnix
	if _, _, uErr := m.store.UpsertQueueItemWithOptions(item, QueueUpsertOptions{
		RequireExpectedSeq: true,
		ExpectedSeq:        item.EnqueueSeq,
	}); uErr != nil {
		if errors.Is(uErr, ErrQueueOwnershipMismatch) {
			return
		}
		if errors.Is(uErr, ErrQueueSyncIndeterminate) {
			markParkIndeterminate()
		}
		if !errors.Is(uErr, ErrStoreClosed) {
			m.log("autoreview: warning: park credential-blocked queue item %s failed: %v", recKey, uErr)
		}
		return
	}
	markParked(effPrio, effPrioOverride, true)
}

func (m *Manager) recordPreClaimRetryFallback(recKey string, retryCand PRCandidate, fireAt time.Time, expectedEnqueueSeq uint64) {
	m.recordPreClaimRetryFallbackGuarded(0, recKey, retryCand, fireAt, expectedEnqueueSeq)
}

func (m *Manager) recordPreClaimRetryFallbackFromCallback(callbackSeq uint64, recKey string, retryCand PRCandidate, fireAt time.Time) bool {
	return m.recordPreClaimRetryFallbackGuarded(callbackSeq, recKey, retryCand, fireAt, retryCand.retryMeta.enqueueSeq)
}

func (m *Manager) recordPreClaimRetryFallbackGuarded(callbackSeq uint64, recKey string, retryCand PRCandidate, fireAt time.Time, expectedEnqueueSeq uint64) bool {
	if m == nil || recKey == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		return false
	}
	if callbackSeq > 0 && m.canceledRetrySeq[recKey] >= callbackSeq {
		return false
	}
	if _, inQ := m.inQueued[recKey]; inQ {
		return false
	}
	if _, inDef := m.quotaDeferredModes[recKey]; inDef {
		return false
	}
	for _, p := range m.inFlightPermits[recKey] {
		if p != nil && (p.hasFallbackResubmit || p.enqueueSeq > expectedEnqueueSeq) {
			return false
		}
	}
	if m.orphanedDeferrals == nil {
		m.orphanedDeferrals = make(map[string]orphanedDeferralEntry)
	}
	m.orphanedDeferrals[recKey] = orphanedDeferralEntry{
		cand:          retryCand,
		fireAt:        fireAt,
		enqueueSeq:    expectedEnqueueSeq,
		preClaimRetry: true,
	}
	m.retryOverflowPending = true
	m.retryOverflowGen++
	m.scheduleRefillBackoffTimerLocked()
	return true
}

func (m *Manager) rearmPreClaimRetry(
	cand PRCandidate,
	normRepo, baseNorm, headNorm, recKey, mode string,
	dueExisting ReviewRecord,
	isDueRetryableExisting, hasExistingRecord bool,
	preErr error,
	expectedEnqueueSeq uint64,
) (bool, bool, error) {
	if m == nil || preErr == nil {
		return false, false, nil
	}
	retryCand := cand
	retryCand.Repo = normRepo
	retryCand.BaseSHA = baseNorm
	retryCand.HeadSHA = headNorm
	preserveStaleReconcile := hasExistingRecord && !isDueRetryableExisting &&
		((dueExisting.Status == StatusFailed && dueExisting.StaleReclaimed) || dueExisting.Status == StatusRunning)
	preserveForcedRetry := !preserveStaleReconcile && hasExistingRecord && cand.ForceRetryFailed
	preserveDraftResume := !preserveStaleReconcile && hasExistingRecord && !isDueRetryableExisting && !cand.IsDraft && IsReopenablePausedFailedRecord(dueExisting)
	preserveCredBlockedResume := !preserveStaleReconcile && hasExistingRecord && !isDueRetryableExisting && cand.fromPersistedQueue && IsCredentialBlockedFailedRecord(dueExisting)
	if !preserveForcedRetry {
		retryCand.ForceRetryFailed = false
	}

	if isDueRetryableExisting && !preserveForcedRetry {
		retryCand.preClaimRetries = 0
		nextCount := dueExisting.RetryCount
		var (
			retryAt    time.Time
			retryAfter int64
		)
		if nextCount < maxInfraRetries {
			nextCount++
			retryAt, retryAfter = m.computeNextRetryDeadline(nextCount, preErr)
		}
		preAdvanceSeq := m.currentRetryTimerSeq()
		updated, matched, uErr := advanceDuePreClaimRetry(m.store, dueExisting, mode, nextCount, retryAfter, preErr.Error())
		if uErr == nil {
			if !matched {
				return false, false, nil
			}
			if updated.RetryAfter > 0 && updated.RetryCount <= maxInfraRetries {
				retainedRow := false
				if retryCand.retryMeta.pinnedTop || retryCand.retryMeta.priorityOverride {
					if pSeq, ok := m.persistExecutionRetryMeta(retryCand, updated, expectedEnqueueSeq); ok {
						retryCand.persistedRetrySeq = pSeq
						retainedRow = true
					}
				}
				m.scheduleRetry(retryCand, updated, retryAt, maxInfraRetries)
				return true, retainedRow, nil
			}
			m.cancelRetryTimerMaxSeq(recKey, preAdvanceSeq)
			return false, false, nil
		}
		// Fallback when Store flush itself failed transiently: re-arm bounded in-memory
		// retry against dueExisting so the due retry is not stranded.
		if cand.preClaimRetries < maxInfraRetries {
			retryCand.preClaimRetries = cand.preClaimRetries + 1
			fbAt, _ := m.computeNextRetryDeadline(retryCand.preClaimRetries, preErr)
			m.scheduleRetry(retryCand, dueExisting, fbAt, maxInfraRetries)
			return true, false, uErr
		}
		return false, false, uErr
	}

	if (!hasExistingRecord || preserveForcedRetry || preserveDraftResume || preserveCredBlockedResume || preserveStaleReconcile) && cand.preClaimRetries < maxInfraRetries {
		m.mu.Lock()
		started := m.started && !m.closed && (m.workerCtx == nil || m.workerCtx.Err() == nil)
		m.mu.Unlock()
		if !started {
			return false, false, nil
		}
		retryCand.preClaimRetries = cand.preClaimRetries + 1
		retryAt, _ := m.computeNextRetryDeadline(retryCand.preClaimRetries, preErr)
		deferredUntil := retryAt.Unix()
		if retryAt.Nanosecond() > 0 {
			deferredUntil++
		}
		var persistErr error
		if m.store != nil {
			persistedSeq, err := m.persistPreClaimRetryProgress(retryCand, recKey, deferredUntil, expectedEnqueueSeq)
			if err != nil {
				if errors.Is(err, errStaleQueueOwner) {
					return false, false, errStaleQueueOwner
				}
				persistErr = err
				if !errors.Is(err, ErrStoreClosed) {
					m.log("autoreview: warning: persist pre-claim retry progress for %s failed: %v", recKey, err)
				}
			} else if persistedSeq > 0 {
				retryCand.persistedRetrySeq = persistedSeq
			}
		}
		delay, inserted, armed := m.scheduleRetryAt(retryCand, recKey, headNorm, retryAt, 0, true, true, false)
		if inserted {
			m.log("autoreview: scheduled pre-claim retry %d/%d for %s#%d@%s in %s: %v",
				retryCand.preClaimRetries, maxInfraRetries, normRepo, cand.PRNumber, shortSHA(headNorm), delay.Round(time.Millisecond), preErr)
		}
		if !armed {
			if m.store != nil && persistErr != nil {
				m.recordPreClaimRetryFallback(recKey, retryCand, retryAt, expectedEnqueueSeq)
			} else {
				m.markRetryOverflow()
			}
		}
		if m.store != nil && persistErr == nil {
			return true, true, nil
		}
		return armed, false, persistErr
	}
	return false, false, nil
}

func (m *Manager) recordTerminalPreClaimMetadataFailure(
	normRepo, baseNorm, headNorm, recKey, mode, runnerName, providerName, modelName, effortName string,
	cand PRCandidate,
	refreshErr error,
	wctx workerRunContext,
) (bool, error) {
	if m == nil || m.store == nil || recKey == "" || refreshErr == nil {
		return false, nil
	}
	if wctx.queueEnqueueSeq > 0 {
		curItem, ok, gErr := m.store.GetQueueItem(recKey)
		if gErr != nil {
			return false, gErr
		}
		if !ok || curItem.EnqueueSeq != wctx.queueEnqueueSeq {
			return false, nil
		}
	}
	m.mu.Lock()
	owned := !m.closed && (m.workerCtx == nil || m.workerCtx.Err() == nil)
	if owned {
		if _, inQ := m.inQueued[recKey]; inQ {
			owned = false
		} else if _, inDef := m.quotaDeferredModes[recKey]; inDef {
			owned = false
		} else if m.hasOtherInFlightPermitLocked(recKey, wctx.inFlight, wctx.queueEnqueueSeq) {
			owned = false
		}
	}
	m.mu.Unlock()
	if !owned {
		return false, nil
	}

	unlockClaim := m.lockRecord(recKey)
	defer unlockClaim()
	if wctx.queueEnqueueSeq > 0 {
		curItem, ok, gErr := m.store.GetQueueItem(recKey)
		if gErr != nil {
			return false, gErr
		}
		if !ok || curItem.EnqueueSeq != wctx.queueEnqueueSeq {
			return false, nil
		}
	}
	var preClaimConsumedForceSeq uint64
	if cand.ForceRetryFailed && wctx.queueEnqueueSeq > 0 {
		preClaimConsumedForceSeq = wctx.queueEnqueueSeq
	}
	rec, inserted, fErr := m.store.RecordFailedIfAbsent(normRepo, cand.PRNumber, headNorm, ClaimOptions{
		BaseSHA:                 baseNorm,
		BaseRef:                 cand.BaseRef,
		PRTitle:                 cand.PRTitle,
		PRAuthor:                cand.PRAuthor,
		PRURL:                   cand.PRURL,
		Mode:                    mode,
		Runner:                  runnerName,
		Provider:                providerName,
		Model:                   modelName,
		Effort:                  effortName,
		ForceRetryFailed:        cand.ForceRetryFailed,
		ConsumedForceEnqueueSeq: preClaimConsumedForceSeq,
		RequireQueueItemSeq:     wctx.queueEnqueueSeq > 0,
		ExpectedQueueItemSeq:    wctx.queueEnqueueSeq,
	}, refreshErr.Error(), cand.preClaimRetries)
	if fErr != nil {
		if errors.Is(fErr, ErrQueueOwnershipMismatch) {
			return false, nil
		}
		return false, fErr
	}
	if !inserted {
		return rec.Status != StatusRunning, nil
	}
	return true, nil
}

func cancelStaleRunningViaStore(s *Store, existing ReviewRecord, leaseTimeout time.Duration, now time.Time) (ReviewRecord, bool, error) {
	return cancelStaleRunningViaStoreOwned(s, existing, leaseTimeout, now, false, 0, false)
}

func cancelStaleRunningViaStoreOwned(s *Store, existing ReviewRecord, leaseTimeout time.Duration, now time.Time, requireQueueSeq bool, expectedQueueSeq uint64, requireQueueAbsent bool) (ReviewRecord, bool, error) {
	if s == nil {
		return ReviewRecord{}, false, ErrStoreClosed
	}
	if strings.TrimSpace(existing.ID) == "" || strings.TrimSpace(existing.ClaimToken) == "" {
		return ReviewRecord{}, false, nil
	}
	reclaim, err := s.TryClaim(existing.Repo, existing.PRNumber, existing.HeadSHA, ClaimOptions{
		BaseSHA:                 existing.BaseSHA,
		BaseRef:                 existing.BaseRef,
		PRTitle:                 existing.PRTitle,
		PRAuthor:                existing.PRAuthor,
		PRURL:                   existing.PRURL,
		Mode:                    existing.Mode,
		Timeout:                 leaseTimeout,
		Now:                     now,
		OnlyReclaimStaleRunning: true,
		RequireQueueItemSeq:     requireQueueSeq,
		ExpectedQueueItemSeq:    expectedQueueSeq,
		RequireQueueItemAbsent:  requireQueueAbsent,
	})
	if err != nil {
		return ReviewRecord{}, false, err
	}
	if reclaim.StaleReclaimed {
		upd := resultUpdateFromRecord(reclaim.Record, StatusSkipped, 0, OperatorCanceledError, false)
		if requireQueueSeq {
			if expectedQueueSeq > upd.ConsumedForceEnqueueSeq {
				upd.ConsumedForceEnqueueSeq = expectedQueueSeq
			}
			upd.RequireQueueItemSeq = true
			upd.ExpectedQueueItemSeq = expectedQueueSeq
		} else if requireQueueAbsent {
			upd.RequireQueueItemAbsent = true
		}
		canceled, mErr := s.MarkResult(reclaim.Record.ID, upd)
		if mErr != nil {
			return reclaim.Record, true, mErr
		}
		return canceled, true, nil
	}
	if reclaim.Claimed {
		upd := ResultUpdate{
			ExpectedClaimToken:     reclaim.Record.ClaimToken,
			Status:                 StatusSkipped,
			Mode:                   reclaim.Record.Mode,
			Error:                  OperatorCanceledError,
			RequireQueueItemAbsent: requireQueueAbsent,
		}
		if requireQueueSeq {
			upd.ConsumedForceEnqueueSeq = expectedQueueSeq
		}
		canceled, mErr := s.MarkResult(reclaim.Record.ID, upd)
		if mErr != nil {
			return reclaim.Record, true, mErr
		}
		return canceled, true, nil
	}
	return reclaim.Record, false, nil
}

func advanceDuePreClaimRetry(s *Store, expected ReviewRecord, mode string, retryCount int, retryAfter int64, errMsg string) (ReviewRecord, bool, error) {
	return advanceDuePreClaimRetryWithMetadataStreak(s, expected, mode, retryCount, retryAfter, 0, errMsg)
}

func advanceDuePreClaimRetryWithMetadataStreak(s *Store, expected ReviewRecord, mode string, retryCount int, retryAfter int64, metadataStreak int, errMsg string) (ReviewRecord, bool, error) {
	if s == nil {
		return expected, false, ErrStoreClosed
	}
	if strings.TrimSpace(expected.ID) == "" {
		return expected, false, errors.New("autoreview: record id is required")
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		result  ReviewRecord
		matched bool
		opErr   error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			opErr = ErrStoreClosed
			return
		}
		raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(expected.ID))
		if gErr != nil {
			opErr = fmt.Errorf("autoreview: read record %q for pre-claim retry: %w", expected.ID, gErr)
			return
		}
		if len(raw) == 0 {
			return
		}
		var cur ReviewRecord
		if dErr := decodeReviewRecordJSON(raw, &cur); dErr != nil {
			opErr = fmt.Errorf("autoreview: decode record %q for pre-claim retry: %w", expected.ID, dErr)
			return
		}
		if cur.Status != StatusFailed || cur.StaleReclaimed || cur.UpdatedAtISO != expected.UpdatedAtISO ||
			(expected.ClaimToken != "" && cur.ClaimToken != expected.ClaimToken) {
			result = cur
			return
		}
		now := s.now()
		if m := strings.ToLower(strings.TrimSpace(mode)); m != "" {
			cur.Mode = m
		}
		cur.RetryCount = retryCount
		cur.RetryAfter = retryAfter
		cur.MetadataFailureStreak = metadataStreak
		if errMsg != "" {
			cur.Error = errMsg
		}
		cur.UpdatedAt = now.Unix()
		cur.UpdatedAtISO = now.Format(time.RFC3339Nano)
		cur.CompletedAt = now.Unix()
		cur.CompletedAtISO = now.Format(time.RFC3339Nano)
		payload, mErr := jsoncodec.Marshal(cur)
		if mErr != nil {
			opErr = fmt.Errorf("autoreview: encode pre-claim retry record %q: %w", expected.ID, mErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.reviewsCol, []byte(expected.ID), payload); uErr != nil {
			opErr = fmt.Errorf("autoreview: persist pre-claim retry record %q: %w", expected.ID, uErr)
			return
		}
		result = cur
		matched = true
	}()
	if opErr != nil {
		return expected, false, opErr
	}
	if matched {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			return result, true, fmt.Errorf("autoreview: flush pre-claim retry record %q: %w", expected.ID, fErr)
		}
	}
	return result, matched, nil
}

func (m *Manager) scheduleRetry(cand PRCandidate, rec ReviewRecord, fireAt time.Time, maxTries int) {
	if m == nil || rec.ID == "" || rec.RetryAfter <= 0 || rec.RetryCount > maxInfraRetries {
		return
	}
	cand.storedRetryMode = strings.TrimSpace(rec.Mode)
	if delay, inserted, _ := m.scheduleRetryAt(cand, rec.ID, rec.HeadSHA, fireAt, 0, false, true, false); inserted {
		m.log("autoreview: scheduled retry %d/%d for %s#%d@%s in %s",
			rec.RetryCount, maxTries, cand.Repo, cand.PRNumber, shortSHA(rec.HeadSHA), delay.Round(time.Millisecond))
	}
}

func (m *Manager) scheduleRetryAt(cand PRCandidate, recID, expectedHeadSHA string, fireAt time.Time, queueFullAttempt int, allowUnclaimed, replaceExisting, fromOverflowRefill bool) (time.Duration, bool, bool) {
	if m == nil || recID == "" || expectedHeadSHA == "" {
		return 0, false, false
	}
	limit := m.effectiveMaxRetryTimers()
	m.mu.Lock()
	delay, inserted, armed, evictedID, deferredAt := m.scheduleRetryAtLocked(cand, recID, expectedHeadSHA, fireAt, queueFullAttempt, allowUnclaimed, replaceExisting, fromOverflowRefill, limit)
	m.mu.Unlock()

	if deferredAt {
		m.log("autoreview: retry timer cap (%d) reached; deferred %s to persisted overflow recovery", limit, recID)
	}
	if evictedID != "" {
		m.log("autoreview: retry timer cap (%d) reached; moved %s to persisted overflow recovery", limit, evictedID)
	}
	return delay, inserted, armed
}

func (m *Manager) scheduleRetryAtLocked(cand PRCandidate, recID, expectedHeadSHA string, fireAt time.Time, queueFullAttempt int, allowUnclaimed, replaceExisting, fromOverflowRefill bool, limit int) (time.Duration, bool, bool, string, bool) {
	now := m.now()
	delay := fireAt.Sub(now)
	if delay < 0 {
		delay = 0
	}
	var (
		evictedID  string
		deferredAt bool
	)
	if !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		return 0, false, false, "", false
	}
	if fromOverflowRefill {
		if _, mutating := m.mutatingQueueIDs[recID]; mutating {
			return 0, false, false, "", false
		}
		if _, exists := m.retryTimers[recID]; exists {
			return 0, false, true, "", false
		}
		if _, queued := m.inQueued[recID]; queued {
			return 0, false, true, "", false
		}
		if _, deferred := m.quotaDeferredModes[recID]; deferred {
			return 0, false, true, "", false
		}
		if m.inFlightRetries[recID] > 0 {
			return 0, false, true, "", false
		}
	}
	if prev, exists := m.retryTimers[recID]; exists {
		if !replaceExisting {
			return 0, false, true, "", false
		}
		m.retryScheduleCalls++
		if prev != nil && prev.timer != nil && prev.timer.Stop() {
			m.wg.Done()
		}
		delete(m.retryTimers, recID)
	} else if len(m.retryTimers) >= limit {
		m.retryScheduleCalls++
		var (
			victimID    string
			victimEntry *retryTimerEntry
		)
		for id, entry := range m.retryTimers {
			if entry == nil || (entry.allowUnclaimed && entry.cand.persistedRetrySeq == 0) {
				continue
			}
			if victimEntry == nil || entry.fireAt.After(victimEntry.fireAt) || (entry.fireAt.Equal(victimEntry.fireAt) && entry.seq > victimEntry.seq) {
				victimID = id
				victimEntry = entry
			}
		}
		incomingPersisted := !allowUnclaimed || cand.persistedRetrySeq > 0
		if incomingPersisted {
			m.retryOverflowPending = true
			m.retryOverflowGen++
		}
		if victimEntry == nil || (incomingPersisted && !fireAt.Before(victimEntry.fireAt)) {
			deferredAt = !allowUnclaimed
			if allowUnclaimed && cand.persistedRetrySeq > 0 {
				if earliestArmed, hasArmed := m.earliestArmedRetryFireAtLocked(); !hasArmed || fireAt.Before(earliestArmed) {
					m.scheduleRefillAtLocked(fireAt, now)
				}
			}
			return delay, false, false, "", deferredAt
		}
		if victimID != "" {
			if victimEntry.timer != nil && victimEntry.timer.Stop() {
				m.wg.Done()
			}
			if !victimEntry.allowUnclaimed || victimEntry.cand.persistedRetrySeq > 0 {
				m.retryOverflowPending = true
				m.retryOverflowGen++
			}
			delete(m.retryTimers, victimID)
			evictedID = victimID
		}
	} else {
		m.retryScheduleCalls++
	}

	m.retryTimerSeq++
	seq := m.retryTimerSeq
	entry := &retryTimerEntry{
		seq:            seq,
		fireAt:         fireAt,
		allowUnclaimed: allowUnclaimed,
		cand:           cand,
		enqueuedAt:     now.Unix(),
		enqueuedAtMs:   now.UnixMilli(),
	}
	m.wg.Add(1)
	entry.timer = time.AfterFunc(delay, func() {
		defer m.wg.Done()
		m.onRetryTimer(seq, cand, recID, expectedHeadSHA, queueFullAttempt, allowUnclaimed)
	})
	m.retryTimers[recID] = entry
	return delay, true, true, evictedID, false
}

func (m *Manager) refillRetryTimersFromStore() {
	if m == nil || m.store == nil {
		return
	}
	limit := m.effectiveMaxRetryTimers()

	m.mu.Lock()
	if !m.retryOverflowPending || !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		m.mu.Unlock()
		return
	}
	if m.retryRefilling {
		m.retryRefillRequested = true
		m.mu.Unlock()
		return
	}
	m.retryRefilling = true
	m.retryRefillRequested = false
	m.mu.Unlock()

	finishRefill := func() {
		m.mu.Lock()
		m.retryRefilling = false
		m.retryRefillRequested = false
		m.mu.Unlock()
	}

	scheduleRefillBackoff := func(logPrefix string, scanErr error) {
		isClosedErr := errors.Is(scanErr, ErrStoreClosed)
		if !isClosedErr {
			m.log("%s: %v", logPrefix, scanErr)
		}
		m.mu.Lock()
		m.retryRefilling = false
		m.retryRefillRequested = false
		if !isClosedErr {
			m.scheduleRefillBackoffTimerLocked()
		}
		m.mu.Unlock()
	}

	for {
		m.mu.Lock()
		if !m.retryOverflowPending || !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
			m.retryRefilling = false
			m.retryRefillRequested = false
			m.mu.Unlock()
			return
		}
		m.retryRefillRequested = false
		gen := m.retryOverflowGen
		m.mu.Unlock()

		failedRecs, err := m.listFailedRecordsForRefill()
		if err != nil {
			scheduleRefillBackoff("autoreview: overflow retry timer scan failed", err)
			return
		}
		var queueItems []QueueItem
		if m.store != nil {
			var (
				corruptIDs []string
				qErr       error
			)
			queueItems, corruptIDs, qErr = m.store.ListQueueItemsTolerant()
			if qErr != nil {
				scheduleRefillBackoff("autoreview: overflow persisted pre-claim retry scan failed", qErr)
				return
			}
			if len(corruptIDs) > 0 {
				m.discardMalformedPersistedQueueItems(corruptIDs)
			}
		}

		now := m.now()
		m.mu.Lock()
		if m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
			m.retryRefilling = false
			m.retryRefillRequested = false
			m.mu.Unlock()
			return
		}
		if m.retryRefillTimer != nil {
			if m.retryRefillTimer.Stop() {
				m.wg.Done()
			}
			m.retryRefillTimer = nil
			m.retryRefillFireAt = time.Time{}
		}
		var candidates []ReviewRecord
		skippedInFlight := false
		for _, rec := range failedRecs {
			if rec.Status != StatusFailed || rec.StaleReclaimed || rec.RetryAfter <= 0 || rec.RetryCount > maxInfraRetries {
				continue
			}
			normRepo := NormalizeRepoPattern(rec.Repo)
			if strings.TrimSpace(rec.ID) == "" || rec.PRNumber <= 0 || !IsValidCommitSHA(rec.HeadSHA) || !IsValidCommitSHA(rec.BaseSHA) {
				continue
			}
			if _, sErr := config.ValidateGitHubRepoSlug(normRepo); sErr != nil {
				continue
			}
			if (len(m.cfg.Allowlist) > 0 || len(m.cfg.Denylist) > 0) &&
				!MatchAllowlist(normRepo, m.cfg.Allowlist, m.cfg.Denylist) {
				continue
			}
			if m.cfg.EffectiveSkipBots() && strings.HasSuffix(strings.ToLower(strings.TrimSpace(rec.PRAuthor)), "[bot]") {
				continue
			}
			if _, armed := m.retryTimers[rec.ID]; armed {
				continue
			}
			if _, queued := m.inQueued[rec.ID]; queued {
				continue
			}
			if _, deferred := m.quotaDeferredModes[rec.ID]; deferred {
				continue
			}
			if m.inFlightRetries[rec.ID] > 0 {
				skippedInFlight = true
				continue
			}
			candidates = append(candidates, rec)
		}
		m.mu.Unlock()

		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].RetryAfter != candidates[j].RetryAfter {
				return candidates[i].RetryAfter < candidates[j].RetryAfter
			}
			return candidates[i].ID < candidates[j].ID
		})

		unscheduled := 0
		madeProgress := false
		var earliestUnscheduled time.Time
		noteUnscheduledAt := func(at time.Time) {
			if at.IsZero() {
				return
			}
			if earliestUnscheduled.IsZero() || at.Before(earliestUnscheduled) {
				earliestUnscheduled = at
			}
		}
		for _, rec := range candidates {
			m.queueOpMu.Lock()
			cur, ok, gErr := m.store.Get(rec.ID)
			if gErr != nil {
				m.queueOpMu.Unlock()
				if errors.Is(gErr, ErrStoreClosed) {
					finishRefill()
					return
				}
				scheduleRefillBackoff("autoreview: verify failed retry candidate failed", gErr)
				return
			}
			if !ok || cur.Status != StatusFailed || cur.StaleReclaimed ||
				cur.RetryAfter <= 0 || cur.RetryCount > maxInfraRetries ||
				cur.UpdatedAtISO != rec.UpdatedAtISO ||
				(rec.ClaimToken != "" && cur.ClaimToken != rec.ClaimToken) {
				m.queueOpMu.Unlock()
				continue
			}
			qItem, qOK, qErr := m.store.GetQueueItem(cur.ID)
			if qErr != nil {
				m.queueOpMu.Unlock()
				if errors.Is(qErr, ErrStoreClosed) {
					finishRefill()
					return
				}
				scheduleRefillBackoff("autoreview: verify persisted retry row for failed record failed", qErr)
				return
			}
			if qOK && qItem.IsPersistedRetry &&
				(qItem.Force || qItem.ForceRetryFailed || qItem.PreClaimRetries > 0 || qItem.MetadataFailureStreak > 0 || (qItem.DeferredUntil > 0 && qItem.DeferredUntil != cur.RetryAfter)) {
				// Let the persisted pre-claim retry recovery loop own scheduling so
				// its DeferredUntil and Force flags are honored instead of the old RetryAfter.
				m.queueOpMu.Unlock()
				continue
			}
			fireAt := time.Unix(cur.RetryAfter, 0).Add(10 * time.Millisecond)
			if fireAt.Before(now) {
				fireAt = now
			}
			m.mu.Lock()
			full := len(m.retryTimers) >= limit
			canEvict := false
			if full {
				if latestEvict, hasEvict := m.latestEvictableRetryFireAtLocked(); hasEvict && fireAt.Before(latestEvict) {
					canEvict = true
				}
			}
			stopped := m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
			if stopped {
				m.mu.Unlock()
				m.queueOpMu.Unlock()
				finishRefill()
				return
			}
			if full && !canEvict {
				if _, armed := m.retryTimers[cur.ID]; !armed {
					if _, queued := m.inQueued[cur.ID]; !queued {
						if _, deferred := m.quotaDeferredModes[cur.ID]; !deferred {
							unscheduled++
						}
					}
				}
				m.mu.Unlock()
				m.queueOpMu.Unlock()
				continue
			}
			m.mu.Unlock()

			normRepo := NormalizeRepoPattern(cur.Repo)
			cand := PRCandidate{
				Repo:               normRepo,
				PRNumber:           cur.PRNumber,
				BaseSHA:            cur.BaseSHA,
				BaseRef:            cur.BaseRef,
				HeadSHA:            cur.HeadSHA,
				PRTitle:            cur.PRTitle,
				PRAuthor:           cur.PRAuthor,
				PRURL:              cur.PRURL,
				IsBot:              strings.HasSuffix(strings.ToLower(strings.TrimSpace(cur.PRAuthor)), "[bot]"),
				fromPersistedQueue: true,
				storedRetryMode:    strings.TrimSpace(cur.Mode),
			}
			if qErr == nil && qOK && qItem.IsPersistedRetry {
				itemPrio := ReviewPriorityNormal
				if normPrio, pErr := normalizeReviewPriority(qItem.Priority); pErr == nil {
					itemPrio = normPrio
				}
				cand.persistedRetrySeq = qItem.EnqueueSeq
				cand.retryMeta = queuedMeta{
					priority:         itemPrio,
					priorityOverride: qItem.PriorityOverride,
					pinnedTop:        qItem.PinnedTop,
					pinSeq:           qItem.PinSeq,
					enqueueSeq:       qItem.EnqueueSeq,
					source:           qItem.Source,
					enqueuedAt:       qItem.EnqueuedAt,
				}
			}
			if _, inserted, armed := m.scheduleRetryAt(cand, cur.ID, cur.HeadSHA, fireAt, 0, false, false, true); !armed {
				unscheduled++
			} else if inserted {
				madeProgress = true
			}
			m.queueOpMu.Unlock()
		}

		// Also recover overflowed persisted pre-claim retries from auto_review_queue.
		if len(queueItems) > 0 {
			m.mu.Lock()
			var deferredQueueItems []QueueItem
			for _, item := range queueItems {
				if !item.IsPersistedRetry || item.DeferredUntil <= 0 {
					continue
				}
				normRepo := NormalizeRepoPattern(item.Repo)
				if isMalformedPersistedQueueItem(item) {
					continue
				}
				if (len(m.cfg.Allowlist) > 0 || len(m.cfg.Denylist) > 0) &&
					!MatchAllowlist(normRepo, m.cfg.Allowlist, m.cfg.Denylist) {
					continue
				}
				if !item.Force && m.cfg.EffectiveSkipBots() && (item.IsBot || strings.HasSuffix(strings.ToLower(strings.TrimSpace(item.PRAuthor)), "[bot]")) {
					continue
				}
				recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
				if _, armed := m.retryTimers[recID]; armed {
					continue
				}
				if _, queued := m.inQueued[recID]; queued {
					continue
				}
				if _, deferred := m.quotaDeferredModes[recID]; deferred {
					continue
				}
				if m.inFlightRetries[recID] > 0 {
					skippedInFlight = true
					continue
				}
				deferredQueueItems = append(deferredQueueItems, item)
			}
			effDefaultMode := m.cfg.EffectiveMode()
			m.mu.Unlock()

			sort.Slice(deferredQueueItems, func(i, j int) bool {
				if deferredQueueItems[i].DeferredUntil != deferredQueueItems[j].DeferredUntil {
					return deferredQueueItems[i].DeferredUntil < deferredQueueItems[j].DeferredUntil
				}
				return deferredQueueItems[i].ID < deferredQueueItems[j].ID
			})

			nowUnix := now.Unix()
			for i, item := range deferredQueueItems {
				m.mu.Lock()
				full := len(m.retryTimers) >= limit
				stopped := m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
				m.mu.Unlock()
				if stopped {
					finishRefill()
					return
				}
				normRepo := NormalizeRepoPattern(item.Repo)
				recID := ReviewRecordID(normRepo, item.PRNumber, item.HeadSHA)
				itemPrioInit := ReviewPriorityNormal
				if normPrio, pErr := normalizeReviewPriority(item.Priority); pErr == nil {
					itemPrioInit = normPrio
				}
				cand := PRCandidate{
					Repo:                  normRepo,
					PRNumber:              item.PRNumber,
					BaseSHA:               strings.ToLower(strings.TrimSpace(item.BaseSHA)),
					BaseRef:               strings.TrimSpace(item.BaseRef),
					HeadSHA:               strings.ToLower(strings.TrimSpace(item.HeadSHA)),
					PRTitle:               strings.TrimSpace(item.PRTitle),
					PRAuthor:              strings.TrimSpace(item.PRAuthor),
					PRURL:                 strings.TrimSpace(item.PRURL),
					IsDraft:               item.IsDraft,
					IsBot:                 item.IsBot,
					Mode:                  strings.ToLower(strings.TrimSpace(item.Mode)),
					Force:                 item.Force,
					ForceRetryFailed:      item.ForceRetryFailed,
					preClaimRetries:       item.PreClaimRetries,
					metadataFailureStreak: item.MetadataFailureStreak,
					fromPersistedQueue:    true,
					persistedRetrySeq:     item.EnqueueSeq,
					retryMeta: queuedMeta{
						priority:         itemPrioInit,
						priorityOverride: item.PriorityOverride,
						pinnedTop:        item.PinnedTop,
						pinSeq:           item.PinSeq,
						enqueueSeq:       item.EnqueueSeq,
						source:           item.Source,
						enqueuedAt:       item.EnqueuedAt,
					},
				}
				if item.PRCreatedAt > 0 {
					cand.CreatedAt = time.Unix(item.PRCreatedAt, 0).UTC()
				}
				if item.PRUpdatedAt > 0 {
					cand.UpdatedAt = time.Unix(item.PRUpdatedAt, 0).UTC()
				}
				if item.DeferredUntil <= nowUnix {
					displayMode := cand.Mode
					if displayMode == "" {
						displayMode = effDefaultMode
					}
					subRes, _, _ := m.trySubmitWithSource(cand, displayMode, "retry", 0, item.EnqueueSeq)
					if subRes == SubmitClosed {
						finishRefill()
						return
					}
					if subRes == SubmitQueued || subRes == SubmitDuplicate {
						madeProgress = true
					}
					if subRes == SubmitQueueFull || subRes == SubmitStoreError || subRes == SubmitSyncIndeterminate {
						wait := m.effectiveRetryQueueFullWait(0)
						nextAt := now.Add(wait)
						if _, inserted, armed := m.scheduleRetryAt(cand, recID, cand.HeadSHA, nextAt, 1, true, false, true); !armed {
							unscheduled++
							noteUnscheduledAt(nextAt)
						} else if inserted {
							madeProgress = true
						}
					}
					continue
				}
				fireAt := time.Unix(item.DeferredUntil, 0).UTC()
				if full {
					m.mu.Lock()
					latestEvict, hasEvict := m.latestEvictableRetryFireAtLocked()
					m.mu.Unlock()
					if !hasEvict || !fireAt.Before(latestEvict) {
						noteUnscheduledAt(fireAt)
						unscheduled += len(deferredQueueItems) - i
						break
					}
				}
				m.queueOpMu.Lock()
				curItem, ok, gErr := m.store.GetQueueItem(recID)
				if gErr != nil {
					m.queueOpMu.Unlock()
					if errors.Is(gErr, ErrStoreClosed) {
						finishRefill()
						return
					}
					scheduleRefillBackoff("autoreview: verify persisted pre-claim retry failed", gErr)
					return
				}
				if !ok || !curItem.IsPersistedRetry || curItem.EnqueueSeq != item.EnqueueSeq {
					m.queueOpMu.Unlock()
					continue
				}
				itemPrio := ReviewPriorityNormal
				if normPrio, pErr := normalizeReviewPriority(curItem.Priority); pErr == nil {
					itemPrio = normPrio
				}
				cand.retryMeta = queuedMeta{
					priority:         itemPrio,
					priorityOverride: curItem.PriorityOverride,
					pinnedTop:        curItem.PinnedTop,
					pinSeq:           curItem.PinSeq,
					enqueueSeq:       curItem.EnqueueSeq,
					source:           curItem.Source,
					enqueuedAt:       curItem.EnqueuedAt,
				}
				curFireAt := time.Unix(curItem.DeferredUntil, 0).UTC()
				if _, inserted, armed := m.scheduleRetryAt(cand, recID, cand.HeadSHA, curFireAt, 0, true, false, true); !armed {
					unscheduled++
					noteUnscheduledAt(curFireAt)
				} else if inserted {
					madeProgress = true
				}
				m.queueOpMu.Unlock()
			}
		}

		// Drain any in-memory orphaned-running deferrals whose durable persistence
		// AND timer scheduling both failed transiently.
		m.mu.Lock()
		var pendingOrphans []struct {
			recID string
			entry orphanedDeferralEntry
		}
		for id, entry := range m.orphanedDeferrals {
			pendingOrphans = append(pendingOrphans, struct {
				recID string
				entry orphanedDeferralEntry
			}{recID: id, entry: entry})
		}
		m.mu.Unlock()
		orphanBackoffNeeded := false
		for _, po := range pendingOrphans {
			m.mu.Lock()
			stopped := m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
			curOrphan, stillOrphan := m.orphanedDeferrals[po.recID]
			if !stopped && (!stillOrphan || curOrphan.enqueueSeq != po.entry.enqueueSeq) {
				m.mu.Unlock()
				continue
			}
			_, armed := m.retryTimers[po.recID]
			_, queued := m.inQueued[po.recID]
			_, deferred := m.quotaDeferredModes[po.recID]
			_, mutating := m.mutatingQueueIDs[po.recID]
			newerPermitInFlight := false
			for _, p := range m.inFlightPermits[po.recID] {
				if p != nil && p.enqueueSeq > po.entry.enqueueSeq {
					newerPermitInFlight = true
					break
				}
			}
			inFlight := m.inFlightRetries[po.recID] > 0
			if !stopped && (armed || queued || deferred || newerPermitInFlight) {
				delete(m.orphanedDeferrals, po.recID)
				m.mu.Unlock()
				continue
			}
			if !stopped && (inFlight || mutating) {
				m.mu.Unlock()
				orphanBackoffNeeded = true
				continue
			}
			m.mu.Unlock()
			if stopped {
				finishRefill()
				return
			}
			deferredUntil := po.entry.fireAt.Unix()
			if po.entry.fireAt.Nanosecond() > 0 {
				deferredUntil++
			}
			var (
				persistedSeq uint64
				superseded   bool
			)
			if po.entry.preClaimRetry {
				pSeq, pErr := m.persistPreClaimRetryProgressWithGuard(po.entry.cand, po.recID, deferredUntil, po.entry.enqueueSeq, true)
				if errors.Is(pErr, errStaleQueueOwner) || errors.Is(pErr, ErrStoreClosed) {
					superseded = true
				} else if pErr == nil {
					persistedSeq = pSeq
				} else {
					m.log("autoreview: warning: refill pre-claim retry persistence for %s failed: %v", po.recID, pErr)
				}
			} else {
				persistedSeq, superseded = m.persistOrphanedRunningDeferral(po.recID, deferredUntil, nil, po.entry.enqueueSeq, true)
			}
			if superseded {
				m.mu.Lock()
				if cur, ok := m.orphanedDeferrals[po.recID]; ok && cur.enqueueSeq == po.entry.enqueueSeq && cur.preClaimRetry == po.entry.preClaimRetry {
					delete(m.orphanedDeferrals, po.recID)
				}
				m.mu.Unlock()
				madeProgress = true
				continue
			}
			cand := po.entry.cand
			cand.persistedRetrySeq = persistedSeq
			m.mu.Lock()
			if cur, ok := m.orphanedDeferrals[po.recID]; !ok || cur.enqueueSeq != po.entry.enqueueSeq || cur.preClaimRetry != po.entry.preClaimRetry {
				m.mu.Unlock()
				continue
			}
			if _, mut := m.mutatingQueueIDs[po.recID]; mut {
				m.mu.Unlock()
				orphanBackoffNeeded = true
				continue
			}
			_, _, armedNow, evictedID, _ := m.scheduleRetryAtLocked(cand, po.recID, cand.HeadSHA, po.entry.fireAt, 0, true, false, true, limit)
			if persistedSeq > 0 || armedNow {
				delete(m.orphanedDeferrals, po.recID)
				m.mu.Unlock()
				madeProgress = true
				if evictedID != "" {
					m.log("autoreview: retry timer cap (%d) reached; moved %s to persisted overflow recovery", limit, evictedID)
				}
				if !armedNow {
					unscheduled++
				}
			} else {
				m.mu.Unlock()
				orphanBackoffNeeded = true
			}
		}
		if orphanBackoffNeeded {
			scheduleRefillBackoff("autoreview: orphaned deferral persistence and timer retry deferred", errors.New("storage and timer pool unavailable"))
			return
		}

		if m.retryRefillAfterScheduleHook != nil {
			m.retryRefillAfterScheduleHook(unscheduled)
		}

		m.mu.Lock()
		stopped := !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
		if stopped {
			m.retryRefilling = false
			m.retryRefillRequested = false
			m.mu.Unlock()
			return
		}
		hasPending := unscheduled > 0 || skippedInFlight || m.retryOverflowGen != gen || m.retryRefillRequested
		if !hasPending {
			m.retryRefillFailures = 0
			m.retryOverflowPending = false
			m.retryRefilling = false
			m.retryRefillRequested = false
			m.mu.Unlock()
			return
		}
		m.retryOverflowPending = true
		if len(m.retryTimers) < limit && hasPending {
			if madeProgress || m.retryOverflowGen != gen || m.retryRefillRequested || (skippedInFlight && len(m.inFlightRetries) == 0) {
				m.retryRefillFailures = 0
				m.retryRefillRequested = false
				m.mu.Unlock()
				continue
			}
			m.retryRefilling = false
			m.retryRefillRequested = false
			m.scheduleRefillBackoffTimerLocked()
			m.mu.Unlock()
			return
		}
		if !earliestUnscheduled.IsZero() {
			if earliestArmed, hasArmed := m.earliestArmedRetryFireAtLocked(); !hasArmed || earliestUnscheduled.Before(earliestArmed) {
				m.scheduleRefillAtLocked(earliestUnscheduled, m.now())
			} else {
				m.retryRefillFailures = 0
			}
		} else {
			m.retryRefillFailures = 0
		}
		m.retryRefilling = false
		m.retryRefillRequested = false
		m.mu.Unlock()
		return
	}
}

func (m *Manager) earliestArmedRetryFireAtLocked() (time.Time, bool) {
	var (
		earliest time.Time
		ok       bool
	)
	for _, entry := range m.retryTimers {
		if entry == nil {
			continue
		}
		if !ok || entry.fireAt.Before(earliest) {
			earliest = entry.fireAt
			ok = true
		}
	}
	return earliest, ok
}

func (m *Manager) latestEvictableRetryFireAtLocked() (time.Time, bool) {
	var (
		latest time.Time
		ok     bool
	)
	for _, entry := range m.retryTimers {
		if entry == nil || (entry.allowUnclaimed && entry.cand.persistedRetrySeq == 0) {
			continue
		}
		if !ok || entry.fireAt.After(latest) {
			latest = entry.fireAt
			ok = true
		}
	}
	return latest, ok
}

func (m *Manager) scheduleRefillAtLocked(fireAt, now time.Time) {
	if !m.retryOverflowPending || !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) {
		return
	}
	wait := fireAt.Sub(now)
	if wait <= 0 {
		wait = m.effectiveRefillRetryDelay(m.retryRefillFailures)
		m.retryRefillFailures = min(m.retryRefillFailures+1, 32)
	} else {
		m.retryRefillFailures = 0
	}
	target := now.Add(wait)
	if m.retryRefillTimer != nil {
		if !m.retryRefillFireAt.IsZero() && !target.Before(m.retryRefillFireAt) {
			return
		}
		if m.retryRefillTimer.Stop() {
			m.wg.Done()
		}
		m.retryRefillTimer = nil
		m.retryRefillFireAt = time.Time{}
	}
	m.retryRefillTimerSeq++
	seq := m.retryRefillTimerSeq
	m.retryRefillFireAt = target
	m.wg.Add(1)
	m.retryRefillTimer = time.AfterFunc(wait, func() {
		defer m.wg.Done()
		m.mu.Lock()
		if m.retryRefillTimerSeq == seq {
			m.retryRefillTimer = nil
			m.retryRefillFireAt = time.Time{}
		}
		stopped := !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
		m.mu.Unlock()
		if stopped {
			return
		}
		m.refillRetryTimersFromStore()
	})
}

func (m *Manager) scheduleRefillBackoffTimerLocked() {
	if !m.retryOverflowPending || !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil) || m.retryRefillTimer != nil {
		return
	}
	wait := m.effectiveRefillRetryDelay(m.retryRefillFailures)
	m.retryRefillFailures = min(m.retryRefillFailures+1, 32)
	m.retryRefillTimerSeq++
	seq := m.retryRefillTimerSeq
	m.retryRefillFireAt = m.now().Add(wait)
	m.wg.Add(1)
	m.retryRefillTimer = time.AfterFunc(wait, func() {
		defer m.wg.Done()
		m.mu.Lock()
		if m.retryRefillTimerSeq == seq {
			m.retryRefillTimer = nil
			m.retryRefillFireAt = time.Time{}
		}
		stopped := !m.started || m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
		m.mu.Unlock()
		if stopped {
			return
		}
		m.refillRetryTimersFromStore()
	})
}

func (m *Manager) deleteStalePersistedRetryRow(recID string, expectedSeq, callbackSeq uint64) {
	if m == nil || m.store == nil || recID == "" || expectedSeq == 0 {
		return
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	closing := m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
	canceled := callbackSeq > 0 && m.canceledRetrySeq[recID] >= callbackSeq
	_, queued := m.inQueued[recID]
	_, deferred := m.quotaDeferredModes[recID]
	_, armed := m.retryTimers[recID]
	m.mu.Unlock()
	if closing || canceled || queued || deferred || armed {
		return
	}
	if _, err := m.store.DeletePersistedRetryQueueItemIfMatch(recID, expectedSeq); err != nil && !errors.Is(err, ErrStoreClosed) {
		m.log("autoreview: failed to delete terminal persisted retry row %s: %v", recID, err)
	}
}

func (m *Manager) deleteStaleQueueRowBySeq(recID string, expectedSeq, callbackSeq uint64) {
	if m == nil || m.store == nil || recID == "" || expectedSeq == 0 {
		return
	}
	m.queueOpMu.Lock()
	defer m.queueOpMu.Unlock()

	m.mu.Lock()
	closing := m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
	canceled := callbackSeq > 0 && m.canceledRetrySeq[recID] >= callbackSeq
	_, queued := m.inQueued[recID]
	_, deferred := m.quotaDeferredModes[recID]
	_, armed := m.retryTimers[recID]
	inFlight := len(m.inFlightPermits[recID]) > 0
	m.mu.Unlock()
	if closing || canceled || queued || deferred || armed || inFlight {
		return
	}
	deleted, dErr := m.store.DeleteQueueItemIfSeqMatch(recID, expectedSeq)
	if dErr != nil {
		if !errors.Is(dErr, ErrStoreClosed) {
			m.log("autoreview: failed to delete terminal queue row %s: %v", recID, dErr)
		}
		return
	}
	if !deleted {
		return
	}
	m.mu.Lock()
	m.clearIndeterminateQueueIDLocked(recID)
	delete(m.parkedCredQueueIDs, recID)
	m.mu.Unlock()
}

func (m *Manager) scheduleRetryFromCallback(seq uint64, cand PRCandidate, recID, expectedHeadSHA string, fireAt time.Time, queueFullAttempt int, allowUnclaimed bool) (bool, bool) {
	if m == nil || recID == "" || expectedHeadSHA == "" {
		return false, false
	}
	limit := m.effectiveMaxRetryTimers()
	m.mu.Lock()
	if m.canceledRetrySeq[recID] >= seq {
		m.mu.Unlock()
		return false, true
	}
	_, _, armed, evictedID, deferredAt := m.scheduleRetryAtLocked(cand, recID, expectedHeadSHA, fireAt, queueFullAttempt, allowUnclaimed, true, false, limit)
	m.mu.Unlock()
	if deferredAt {
		m.log("autoreview: retry timer cap (%d) reached; deferred %s to persisted overflow recovery", limit, recID)
	}
	if evictedID != "" {
		m.log("autoreview: retry timer cap (%d) reached; moved %s to persisted overflow recovery", limit, evictedID)
	}
	return armed, false
}

func (m *Manager) onRetryTimer(seq uint64, cand PRCandidate, recID, expectedHeadSHA string, queueFullAttempt int, allowUnclaimed bool) {
	m.mu.Lock()
	if m.inFlightRetryCallbacks == nil {
		m.inFlightRetryCallbacks = make(map[string]int)
	}
	m.inFlightRetryCallbacks[recID]++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if cur, ok := m.inFlightRetryCands[recID]; ok && cur.seq == seq {
			delete(m.inFlightRetryCands, recID)
		}
		if n := m.inFlightRetryCallbacks[recID]; n <= 1 {
			delete(m.inFlightRetryCallbacks, recID)
			delete(m.canceledRetrySeq, recID)
		} else {
			m.inFlightRetryCallbacks[recID] = n - 1
		}
		m.mu.Unlock()
	}()

	if m.retryTimerBeforeFireHook != nil {
		m.retryTimerBeforeFireHook(recID)
	}
	m.mu.Lock()
	curEntry, ok := m.retryTimers[recID]
	active := ok && curEntry != nil && curEntry.seq == seq
	if active {
		delete(m.retryTimers, recID)
	}
	stopped := m.closed || (m.workerCtx != nil && m.workerCtx.Err() != nil)
	if active && !stopped {
		m.inFlightRetries[recID]++
		if m.inFlightRetryCands == nil {
			m.inFlightRetryCands = make(map[string]inFlightRetryEntry)
		}
		m.inFlightRetryCands[recID] = inFlightRetryEntry{
			seq:            seq,
			fireAt:         curEntry.fireAt,
			allowUnclaimed: curEntry.allowUnclaimed,
			cand:           cand,
			enqueuedAt:     curEntry.enqueuedAt,
			enqueuedAtMs:   curEntry.enqueuedAtMs,
		}
	}
	m.mu.Unlock()
	if !active || stopped {
		return
	}
	if m.retryTimerAfterPopHook != nil {
		m.retryTimerAfterPopHook(recID)
	}

	inFlightHeld := true
	releaseInFlight := func() {
		if inFlightHeld {
			inFlightHeld = false
			m.mu.Lock()
			if cur, ok := m.inFlightRetryCands[recID]; ok && cur.seq == seq {
				delete(m.inFlightRetryCands, recID)
			}
			m.mu.Unlock()
			m.releaseInFlightRetry(recID, false)
		}
	}
	defer releaseInFlight()

	cur, found, err := m.store.Get(recID)
	if err != nil {
		if !errors.Is(err, ErrStoreClosed) {
			m.log("autoreview: retry timer store lookup failed for %s: %v", recID, err)
			if allowUnclaimed && cand.persistedRetrySeq == 0 {
				wait := m.effectiveRetryQueueFullWait(queueFullAttempt)
				nextAttempt := min(queueFullAttempt+1, 32)
				nextAt := m.now().Add(wait)
				armed, cbCanceled := m.scheduleRetryFromCallback(seq, cand, recID, expectedHeadSHA, nextAt, nextAttempt, true)
				if !cbCanceled && !armed {
					m.recordPreClaimRetryFallbackFromCallback(seq, recID, cand, nextAt)
				}
				releaseInFlight()
				if cbCanceled {
					m.refillRetryTimersFromStore()
				}
				return
			}
			m.mu.Lock()
			m.retryOverflowPending = true
			m.retryOverflowGen++
			m.mu.Unlock()
		}
		releaseInFlight()
		m.refillRetryTimersFromStore()
		return
	}
	cfgSnap, _, _ := m.runtimeConfigSnapshot()
	if !found {
		if !allowUnclaimed {
			releaseInFlight()
			m.refillRetryTimersFromStore()
			return
		}
		displayMode := strings.ToLower(strings.TrimSpace(cand.Mode))
		if displayMode == "" {
			displayMode = cfgSnap.EffectiveMode()
		}
		cand.ForceRetryFailed = false
		cand.fromRetryTimer = true
		subRes, _, canceled := m.trySubmitWithSource(cand, displayMode, "retry", seq, cand.persistedRetrySeq)
		if canceled {
			releaseInFlight()
			m.refillRetryTimersFromStore()
			return
		}
		if subRes == SubmitQueueFull || subRes == SubmitStoreError || subRes == SubmitSyncIndeterminate {
			wait := m.effectiveRetryQueueFullWait(queueFullAttempt)
			nextAttempt := min(queueFullAttempt+1, 32)
			nextAt := m.now().Add(wait)
			armed, cbCanceled := m.scheduleRetryFromCallback(seq, cand, recID, expectedHeadSHA, nextAt, nextAttempt, true)
			if cbCanceled {
				releaseInFlight()
				m.refillRetryTimersFromStore()
				return
			}
			if !armed {
				if cand.persistedRetrySeq == 0 {
					m.recordPreClaimRetryFallbackFromCallback(seq, recID, cand, nextAt)
				} else {
					m.markRetryOverflow()
				}
			}
			releaseInFlight()
			return
		}
		releaseInFlight()
		m.refillRetryTimersFromStore()
		return
	}
	if found && allowUnclaimed &&
		(cur.Status == StatusRunning ||
			(cand.ForceRetryFailed && (cur.Status == StatusFailed || cur.Status == StatusSkipped)) ||
			(!cand.IsDraft && IsReopenablePausedFailedRecord(cur)) ||
			((cand.persistedRetrySeq > 0 || cand.fromPersistedQueue) && IsCredentialBlockedFailedRecord(cur)) ||
			(cur.Status == StatusFailed && cur.StaleReclaimed)) &&
		strings.EqualFold(strings.TrimSpace(cur.HeadSHA), strings.TrimSpace(expectedHeadSHA)) {
		displayMode := strings.ToLower(strings.TrimSpace(cand.Mode))
		if displayMode == "" {
			displayMode = cfgSnap.EffectiveMode()
		}
		if IsCredentialBlockedFailedRecord(cur) {
			cand.fromPersistedQueue = true
		}
		cand.fromRetryTimer = true
		subRes, _, canceled := m.trySubmitWithSource(cand, displayMode, "retry", seq, cand.persistedRetrySeq)
		if canceled {
			releaseInFlight()
			m.refillRetryTimersFromStore()
			return
		}
		if subRes == SubmitQueueFull || subRes == SubmitStoreError || subRes == SubmitSyncIndeterminate {
			wait := m.effectiveRetryQueueFullWait(queueFullAttempt)
			nextAttempt := min(queueFullAttempt+1, 32)
			nextAt := m.now().Add(wait)
			armed, cbCanceled := m.scheduleRetryFromCallback(seq, cand, recID, expectedHeadSHA, nextAt, nextAttempt, true)
			if cbCanceled {
				releaseInFlight()
				m.refillRetryTimersFromStore()
				return
			}
			if !armed {
				if cand.persistedRetrySeq == 0 {
					m.recordPreClaimRetryFallbackFromCallback(seq, recID, cand, nextAt)
				} else {
					m.markRetryOverflow()
				}
			}
			releaseInFlight()
			return
		}
		releaseInFlight()
		m.refillRetryTimersFromStore()
		return
	}
	if cur.Status != StatusFailed ||
		cur.StaleReclaimed ||
		!strings.EqualFold(strings.TrimSpace(cur.HeadSHA), strings.TrimSpace(expectedHeadSHA)) ||
		cur.RetryAfter <= 0 ||
		cur.RetryCount > maxInfraRetries {
		if m.retryTimerAfterTerminalReadHook != nil {
			m.retryTimerAfterTerminalReadHook(recID)
		}
		if cand.persistedRetrySeq > 0 {
			m.deleteStalePersistedRetryRow(recID, cand.persistedRetrySeq, seq)
		} else if allowUnclaimed && cand.retryMeta.enqueueSeq > 0 {
			m.deleteStaleQueueRowBySeq(recID, cand.retryMeta.enqueueSeq, seq)
		}
		releaseInFlight()
		m.refillRetryTimersFromStore()
		return
	}

	cand.storedRetryMode = strings.TrimSpace(cur.Mode)
	now := m.now()
	if now.Unix() < cur.RetryAfter {
		nextAt := time.Unix(cur.RetryAfter, 0).Add(10 * time.Millisecond)
		if !nextAt.After(now) {
			nextAt = now.Add(10 * time.Millisecond)
		}
		_, _ = m.scheduleRetryFromCallback(seq, cand, recID, expectedHeadSHA, nextAt, queueFullAttempt, false)
		releaseInFlight()
		m.refillRetryTimersFromStore()
		return
	}

	displayMode := strings.ToLower(strings.TrimSpace(cand.Mode))
	if displayMode == "" {
		if strings.TrimSpace(cur.Mode) != "" {
			displayMode = MoreRestrictiveReviewMode(cfgSnap.EffectiveMode(), cur.Mode)
		} else {
			displayMode = cfgSnap.EffectiveMode()
		}
	}

	cand.ForceRetryFailed = false
	cand.fromRetryTimer = true
	subRes, _, canceled := m.trySubmitWithSource(cand, displayMode, "retry", seq, 0)
	if canceled {
		releaseInFlight()
		m.refillRetryTimersFromStore()
		return
	}
	if subRes == SubmitQueueFull || subRes == SubmitStoreError || subRes == SubmitSyncIndeterminate {
		wait := m.effectiveRetryQueueFullWait(queueFullAttempt)
		nextAttempt := min(queueFullAttempt+1, 32)
		if _, cbCanceled := m.scheduleRetryFromCallback(seq, cand, recID, expectedHeadSHA, m.now().Add(wait), nextAttempt, false); cbCanceled {
			releaseInFlight()
			m.refillRetryTimersFromStore()
			return
		}
		releaseInFlight()
		return
	}
	releaseInFlight()
	m.refillRetryTimersFromStore()
}

func infraRetryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 30 * time.Second
	case 2:
		return 2 * time.Minute
	default:
		return 10 * time.Minute
	}
}

func infraRetryBackoffForError(attempt int, err error) time.Duration {
	if err != nil && isMidSyncBaseInvalidation(err.Error()) {
		switch attempt {
		case 1:
			return 15 * time.Second
		case 2:
			return 30 * time.Second
		default:
			return 60 * time.Second
		}
	}
	return infraRetryBackoff(attempt)
}

func reviewModeRank(mode string) int {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case config.AutoReviewModeDryRun:
		return 0
	case config.AutoReviewModeShadow:
		return 1
	case config.AutoReviewModeComment:
		return 2
	default:
		return 0
	}
}

// MoreRestrictiveReviewMode returns the more restrictive of review modes a and b
// (dry_run < shadow < comment).
func MoreRestrictiveReviewMode(a, b string) string {
	normA := strings.ToLower(strings.TrimSpace(a))
	normB := strings.ToLower(strings.TrimSpace(b))
	if normA == "" {
		return normB
	}
	if normB == "" {
		return normA
	}
	if reviewModeRank(normB) < reviewModeRank(normA) {
		return normB
	}
	return normA
}

// IsRetryableFailedRecord reports whether rec is a persisted retryable failed
// review whose backoff window has elapsed and retry budget remains available.
func IsRetryableFailedRecord(rec ReviewRecord, now time.Time) bool {
	return rec.Status == StatusFailed &&
		!rec.StaleReclaimed &&
		rec.RetryCount <= maxInfraRetries &&
		rec.RetryAfter > 0 &&
		now.Unix() >= rec.RetryAfter
}

// claimLeasePolicy derives a compatible store claim lease timeout and heartbeat
// interval from the configured runner timeout so the heartbeat interval is
// always strictly below the store's stale threshold (2 * leaseTimeout), even
// when a caller configures a very short runner timeout such as 10ms.
func claimLeasePolicy(runTimeout time.Duration) (leaseTimeout, heartbeatInterval time.Duration) {
	if runTimeout <= 0 {
		runTimeout = config.DefaultAutoReviewTimeout
	}
	leaseTimeout = runTimeout
	if leaseTimeout < minClaimLeaseTimeout {
		leaseTimeout = minClaimLeaseTimeout
	}
	heartbeatInterval = leaseTimeout / 2
	if heartbeatInterval > maxClaimHeartbeatInterval {
		heartbeatInterval = maxClaimHeartbeatInterval
	}
	return leaseTimeout, heartbeatInterval
}

func (m *Manager) recordPendingRelease(claimed ReviewRecord, restore *ReviewRecord, flushOnly bool) {
	if m == nil || claimed.ID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pendingReleases) >= maxPendingReleaseEntries {
		for k := range m.pendingReleases {
			delete(m.pendingReleases, k)
			break
		}
	}
	m.pendingReleases[claimed.ID] = pendingReleaseEntry{record: claimed, restore: restore, flushOnly: flushOnly}
}

func (m *Manager) retryPendingRelease(recKey string) error {
	if m == nil || recKey == "" {
		return nil
	}
	m.mu.Lock()
	pending, ok := m.pendingReleases[recKey]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	if pending.flushOnly {
		if err := flushReleasedClaim(m.store, recKey); err != nil {
			return fmt.Errorf("autoreview: retry flush of canceled claim %s: %w", recKey, err)
		}
	} else if acted, err := releaseOrRestoreRunningClaim(m.store, pending.record, pending.restore); err != nil {
		if acted {
			m.mu.Lock()
			if cur, exists := m.pendingReleases[recKey]; exists &&
				cur.record.CreatedAtISO == pending.record.CreatedAtISO &&
				cur.record.ClaimToken == pending.record.ClaimToken {
				cur.flushOnly = true
				m.pendingReleases[recKey] = cur
			}
			m.mu.Unlock()
		}
		return fmt.Errorf("autoreview: retry release of canceled claim %s: %w", recKey, err)
	}
	m.mu.Lock()
	if cur, exists := m.pendingReleases[recKey]; exists &&
		cur.record.CreatedAtISO == pending.record.CreatedAtISO &&
		cur.record.ClaimToken == pending.record.ClaimToken {
		delete(m.pendingReleases, recKey)
	}
	m.mu.Unlock()
	return nil
}

// startRunningClaimHeartbeat periodically refreshes UpdatedAtISO on claimed
// while active work runs so Store.TryClaim never marks a live review stale.
// The returned stop func is idempotent and waits for the goroutine to exit.
// newRandomTraceID generates a non-zero lowercase 32-hex W3C trace ID unique
// per claimed review attempt (independent of RetryCount or cancellation resets).
func newRandomTraceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return traces.DeriveTraceID(fmt.Sprintf("autoreview:%d", time.Now().UnixNano()))
	}
	allZero := true
	for _, v := range b {
		if v != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		b[15] = 1
	}
	return hex.EncodeToString(b[:])
}

func startRunningClaimHeartbeat(s *Store, claimed ReviewRecord, interval time.Duration) func() {
	if s == nil || claimed.ID == "" {
		return func() {}
	}
	if interval <= 0 {
		_, interval = claimLeasePolicy(0)
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				_ = touchRunningClaim(s, claimed)
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
}

func touchRunningClaim(s *Store, claimed ReviewRecord) error {
	if s == nil || claimed.ID == "" {
		return nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var updated bool
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			return
		}
		raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(claimed.ID))
		if gErr != nil || len(raw) == 0 {
			return
		}
		var cur ReviewRecord
		if decodeReviewRecordJSON(raw, &cur) != nil {
			return
		}
		if cur.Status != StatusRunning || cur.CreatedAtISO != claimed.CreatedAtISO ||
			(claimed.ClaimToken != "" && cur.ClaimToken != claimed.ClaimToken) {
			return
		}
		now := s.now()
		cur.UpdatedAt = now.Unix()
		cur.UpdatedAtISO = now.Format(time.RFC3339Nano)
		payload, mErr := jsoncodec.Marshal(cur)
		if mErr != nil {
			return
		}
		if upsertJSONWithRetry(s.reviewsCol, []byte(claimed.ID), payload) == nil {
			updated = true
		}
	}()
	if updated {
		return s.flushHoldingCloseRLock()
	}
	return nil
}

// reconcileStaleClaimAsPosted conditionally transitions expected from
// StatusFailed+StaleReclaimed to StatusSkippedAlreadyPosted under the store
// write lock. If the original owner completed or otherwise changed the record
// while the GitHub marker lookup was in flight, the current record is preserved
// intact and returned with reconciled=false.
func reconcileStaleClaimAsPosted(s *Store, expected ReviewRecord, mode string) (ReviewRecord, bool, error) {
	if s == nil {
		return expected, false, ErrStoreClosed
	}
	if strings.TrimSpace(expected.ID) == "" {
		return expected, false, errors.New("autoreview: record id is required")
	}

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		result     ReviewRecord
		reconciled bool
		opErr      error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			opErr = ErrStoreClosed
			return
		}
		raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(expected.ID))
		if gErr != nil {
			opErr = fmt.Errorf("autoreview: read record %q for stale reconcile: %w", expected.ID, gErr)
			return
		}
		if len(raw) == 0 {
			result = expected
			return
		}
		var cur ReviewRecord
		if dErr := decodeReviewRecordJSON(raw, &cur); dErr != nil {
			opErr = fmt.Errorf("autoreview: decode record %q for stale reconcile: %w", expected.ID, dErr)
			return
		}
		if cur.Status != StatusFailed || !cur.StaleReclaimed || cur.UpdatedAtISO != expected.UpdatedAtISO ||
			(expected.ClaimToken != "" && cur.ClaimToken != expected.ClaimToken) {
			result = cur
			return
		}
		now := s.now()
		cur.Status = StatusSkippedAlreadyPosted
		if m := strings.ToLower(strings.TrimSpace(mode)); m != "" {
			cur.Mode = m
		}
		cur.Error = ""
		cur.UpdatedAt = now.Unix()
		cur.UpdatedAtISO = now.Format(time.RFC3339Nano)
		cur.CompletedAt = now.Unix()
		cur.CompletedAtISO = now.Format(time.RFC3339Nano)
		payload, mErr := jsoncodec.Marshal(cur)
		if mErr != nil {
			opErr = fmt.Errorf("autoreview: encode reconciled record %q: %w", expected.ID, mErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.reviewsCol, []byte(expected.ID), payload); uErr != nil {
			opErr = fmt.Errorf("autoreview: persist reconciled record %q: %w", expected.ID, uErr)
			return
		}
		result = cur
		reconciled = true
	}()
	if opErr != nil {
		return expected, false, opErr
	}
	if reconciled {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			return result, true, fmt.Errorf("autoreview: flush reconciled record %q: %w", expected.ID, fErr)
		}
	}
	return result, reconciled, nil
}

func flushReleasedClaim(s *Store, recKey string) error {
	if s == nil {
		return ErrStoreClosed
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		return fmt.Errorf("autoreview: flush released claim %q: %w", recKey, fErr)
	}
	return nil
}

// releaseRunningClaim deletes a claimed StatusRunning record ONLY if it still
// belongs to claimed (matching StatusRunning + CreatedAtISO). Returns whether
// the record was deleted in-store plus any read/decode/delete/flush/closed error.
func releaseRunningClaim(s *Store, claimed ReviewRecord) (bool, error) {
	return releaseOrRestoreRunningClaim(s, claimed, nil)
}

// releaseOrRestoreRunningClaim deletes claimed when restore is nil, or restores
// *restore (preserving retry count, backoff, mode, and error) when releasing a
// canceled reclaimed retry attempt.
func releaseOrRestoreRunningClaim(s *Store, claimed ReviewRecord, restore *ReviewRecord) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	if claimed.ID == "" {
		return false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		acted bool
		opErr error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			opErr = ErrStoreClosed
			return
		}
		raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(claimed.ID))
		if gErr != nil {
			opErr = fmt.Errorf("autoreview: read claim %q for release: %w", claimed.ID, gErr)
			return
		}
		if len(raw) == 0 {
			return
		}
		var cur ReviewRecord
		if dErr := decodeReviewRecordJSON(raw, &cur); dErr != nil {
			opErr = fmt.Errorf("autoreview: decode claim %q for release: %w", claimed.ID, dErr)
			return
		}
		if cur.Status != StatusRunning || cur.CreatedAtISO != claimed.CreatedAtISO ||
			(claimed.ClaimToken != "" && cur.ClaimToken != claimed.ClaimToken) {
			return
		}
		if restore != nil {
			payload, mErr := jsoncodec.Marshal(*restore)
			if mErr != nil {
				opErr = fmt.Errorf("autoreview: encode restored claim %q: %w", claimed.ID, mErr)
				return
			}
			if uErr := upsertJSONWithRetry(s.reviewsCol, []byte(claimed.ID), payload); uErr != nil {
				opErr = fmt.Errorf("autoreview: restore claim %q for release: %w", claimed.ID, uErr)
				return
			}
		} else {
			if dErr := deleteDocumentWithRetry(s.reviewsCol, []byte(claimed.ID)); dErr != nil {
				opErr = fmt.Errorf("autoreview: delete claim %q for release: %w", claimed.ID, dErr)
				return
			}
		}
		acted = true
	}()
	if opErr != nil {
		return false, opErr
	}
	if acted {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			return true, fmt.Errorf("autoreview: flush released claim %q: %w", claimed.ID, fErr)
		}
	}
	return acted, nil
}
