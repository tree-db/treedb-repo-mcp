package autoreview

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	randv2 "math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	ColAutoReviews     = "auto_reviews"
	ColAutoReviewMeta  = "auto_review_meta"
	ColAutoReviewQueue = "auto_review_queue"

	autoReviewMetaDocID      = "auto_review_meta"
	autoReviewQueueMetaDocID = "auto_review_queue_meta"

	StatusRunning              = "running"
	StatusCompleted            = "completed"
	StatusShadow               = "shadow"
	StatusDryRun               = "dry_run"
	StatusSkippedAlreadyPosted = "skipped_already_posted"
	StatusSkipped              = "skipped"
	StatusFailed               = "failed"
)

var (
	ErrStoreClosed     = errors.New("autoreview: store is closed")
	ErrReviewNotFound  = errors.New("autoreview: review record not found")
	ErrClaimSuperseded = errors.New("autoreview: review claim superseded")
	ErrInvalidFilter   = errors.New("autoreview: invalid filter")
)

var claimTokenSeq atomic.Uint64

func newClaimToken(now time.Time) string {
	seq := claimTokenSeq.Add(1)
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%016x-%016x", uint64(now.UnixNano()), seq)
	}
	return fmt.Sprintf("%s-%016x", hex.EncodeToString(b[:]), seq)
}

// ReviewFinding captures one grounded review finding persisted in ReviewRecord.
type ReviewFinding struct {
	Path        string           `json:"path"`
	Line        int              `json:"line,omitempty"`
	EndLine     int              `json:"end_line,omitempty"`
	Severity    string           `json:"severity,omitempty"`
	Category    string           `json:"category,omitempty"`
	Title       string           `json:"title,omitempty"`
	Body        string           `json:"body"`
	Suggestion  string           `json:"suggestion,omitempty"`
	InDiffHunk  bool             `json:"in_diff_hunk,omitempty"`
	FindingKind string           `json:"finding_kind,omitempty"`
	Epistemic   string           `json:"epistemic,omitempty"`
	BlastRadius string           `json:"blast_radius,omitempty"`
	Evidence    []EvidenceRef    `json:"evidence,omitempty"`
	TestSpec    *MissingTestSpec `json:"test_spec,omitempty"`
}

// ReviewRecord is one idempotent PR auto-review execution record persisted in
// control.db's auto_reviews collection.
type ReviewRecord struct {
	ID                    string          `json:"id"`
	Repo                  string          `json:"repo"`
	PRNumber              int             `json:"pr_number"`
	HeadSHA               string          `json:"head_sha"`
	BaseSHA               string          `json:"base_sha,omitempty"`
	BaseRef               string          `json:"base_ref,omitempty"`
	PRTitle               string          `json:"pr_title,omitempty"`
	PRAuthor              string          `json:"pr_author,omitempty"`
	PRURL                 string          `json:"pr_url,omitempty"`
	Mode                  string          `json:"mode,omitempty"`
	Status                string          `json:"status"`
	ClaimToken            string          `json:"claim_token,omitempty"`
	Runner                string          `json:"runner,omitempty"`
	Provider              string          `json:"provider,omitempty"`
	Model                 string          `json:"model,omitempty"`
	Effort                string          `json:"effort,omitempty"`
	FollowupRounds        int             `json:"followup_rounds,omitempty"`
	Turns                 int             `json:"turns,omitempty"`
	ToolCalls             int             `json:"tool_calls,omitempty"`
	FindingsCount         int             `json:"findings_count,omitempty"`
	InlineCount           int             `json:"inline_count,omitempty"`
	RemovedCount          int             `json:"removed_count,omitempty"`
	Findings              []ReviewFinding `json:"findings,omitempty"`
	Summary               string          `json:"summary,omitempty"`
	ReportMarkdown        string          `json:"report_markdown,omitempty"`
	PostedURL             string          `json:"posted_url,omitempty"`
	GitHubReviewID        int64           `json:"github_review_id,omitempty"`
	GitHubCommentID       int64           `json:"github_comment_id,omitempty"`
	InputTokens           int64           `json:"input_tokens,omitempty"`
	OutputTokens          int64           `json:"output_tokens,omitempty"`
	CacheReadTokens       int64           `json:"cache_read_tokens,omitempty"`
	ReasoningTokens       int64           `json:"reasoning_tokens,omitempty"`
	DurationMs            int64           `json:"duration_ms,omitempty"`
	TraceID               string          `json:"trace_id,omitempty"`
	Error                 string          `json:"error,omitempty"`
	StaleReclaimed        bool            `json:"stale_reclaimed,omitempty"`
	RetryCount              int             `json:"retry_count,omitempty"`
	RetryAfter              int64           `json:"retry_after,omitempty"`
	MetadataFailureStreak   int             `json:"metadata_failure_streak,omitempty"`
	ConsumedForceEnqueueSeq uint64          `json:"consumed_force_enqueue_seq,omitempty"`
	CreatedAt               int64           `json:"created_at"`
	CreatedAtISO          string          `json:"created_at_iso"`
	UpdatedAt             int64           `json:"updated_at"`
	UpdatedAtISO          string          `json:"updated_at_iso"`
	CompletedAt           int64           `json:"completed_at,omitempty"`
	CompletedAtISO        string          `json:"completed_at_iso,omitempty"`
}

// ClaimOptions supplies optional metadata and timeout settings for TryClaim.
type ClaimOptions struct {
	BaseSHA                 string
	BaseRef                 string
	PRTitle                 string
	PRAuthor                string
	PRURL                   string
	Mode                    string
	Runner                  string
	Provider                string
	Model                   string
	Effort                  string
	TraceID                 string
	Timeout                 time.Duration // defaults to config.DefaultAutoReviewTimeout (8m) if <= 0
	Now                     time.Time     // defaults to current UTC time if zero
	AllowRetryFailed        bool
	AllowResumePausedFailed bool // atomically re-claim StatusFailed only when IsReopenablePausedFailedRecord matches optional ExpectedClaimToken/ExpectedUpdatedAtISO
	ExpectedClaimToken      string
	ExpectedUpdatedAtISO    string
	ForceRetryFailed        bool // manually re-claim StatusFailed (including exhausted/future-backoff/stale-reclaimed) or StatusSkipped; never steals active StatusRunning or overwrites completed/shadow/dry_run/skipped_already_posted
	OnlyReclaimStaleRunning bool // do not insert a new StatusRunning claim if no record exists
	ConsumedForceEnqueueSeq uint64
	RequireQueueItemSeq     bool
	ExpectedQueueItemSeq    uint64
	RequireQueueItemAbsent  bool
}

// ClaimOutcome reports the result of an atomic TryClaim call.
type ClaimOutcome struct {
	Claimed        bool
	StaleReclaimed bool
	Record         ReviewRecord
	PreviousFailed *ReviewRecord
}

// ResultUpdate supplies terminal or progress updates for MarkResult.
type ResultUpdate struct {
	ExpectedClaimToken    string
	Status                string
	Mode                  string
	Runner                string
	Provider              string
	Model                 string
	Effort                string
	FollowupRounds        int
	Turns                 int
	ToolCalls             int
	FindingsCount         int
	InlineCount           int
	RemovedCount          int
	Findings              []ReviewFinding
	Summary               string
	ReportMarkdown        string
	PostedURL             string
	GitHubReviewID        int64
	GitHubCommentID       int64
	InputTokens           int64
	OutputTokens          int64
	CacheReadTokens       int64
	ReasoningTokens       int64
	DurationMs            int64
	TraceID               string
	Error                 string
	StaleReclaimed        bool
	RetryCount              int
	RetryAfter              int64
	MetadataFailureStreak   int
	ConsumedForceEnqueueSeq uint64
	RequireQueueItemSeq     bool
	ExpectedQueueItemSeq    uint64
	RequireQueueItemAbsent  bool
	Now                     time.Time
}

// ListFilter filters List/ListPage/Summarize queries using TreeDB secondary indexes where available.
type ListFilter struct {
	Repo       string
	PRNumber   int
	HeadSHA    string // exact match when len == 40, case-insensitive prefix match when len < 40
	Status     string
	Runner     string
	Model      string
	EmptyModel bool
	Query      string // case-insensitive substring match across repo, PR #, title, head/base SHA, summary, error, runner, model
	SinceUnix  int64
	Offset     int
	Limit      int
}

type metaRecord struct {
	ID                     string `json:"id"`
	SkipExistingBefore     string `json:"skip_existing_before"`
	SkipExistingBeforeUnix int64  `json:"skip_existing_before_unix"`
	CreatedAt              int64  `json:"created_at"`
	CreatedAtISO           string `json:"created_at_iso"`
}

type mgrLockEntry struct {
	mu   sync.RWMutex
	refs int
}

var (
	mgrLocksMu sync.Mutex
	mgrLocks   = make(map[*collections.CollectionManager]*mgrLockEntry)
)

func acquireMgrLock(mgr *collections.CollectionManager) *sync.RWMutex {
	if mgr == nil {
		return &sync.RWMutex{}
	}
	mgrLocksMu.Lock()
	defer mgrLocksMu.Unlock()
	entry, ok := mgrLocks[mgr]
	if !ok {
		entry = &mgrLockEntry{}
		mgrLocks[mgr] = entry
	}
	entry.refs++
	return &entry.mu
}

func releaseMgrLock(mgr *collections.CollectionManager) {
	if mgr == nil {
		return
	}
	mgrLocksMu.Lock()
	defer mgrLocksMu.Unlock()
	entry, ok := mgrLocks[mgr]
	if !ok {
		return
	}
	entry.refs--
	if entry.refs <= 0 {
		delete(mgrLocks, mgr)
	}
}

// Store persists durable idempotent auto-review queue records and the initial
// skip_existing_before watermark natively inside TreeDB (typically attached to
// ControlStore's shared control.db CollectionManager + writeMu fence).
type Store struct {
	manager     *collections.CollectionManager
	syncDurable func() error
	writeFence  *sync.RWMutex
	mgrMu       *sync.RWMutex // shared per CollectionManager to serialize RMW across handles
	ownsDB      bool
	backend     *backenddb.DB
	closeDB     func() error

	reviewsCol *collections.Collection
	metaCol    *collections.Collection
	queueCol   *collections.Collection

	closeMu            sync.RWMutex // RLock for active ops/flushes; Lock ONLY for Close()
	flushMu            sync.Mutex   // serializes durable flushes OUTSIDE mu, mgrMu & writeFence
	mu                 sync.RWMutex // guards per-handle closed/metaSynced/queueSeqReconciled/nowFn state
	closed             bool
	metaSynced         bool
	queueSeqReconciled bool
	nowFn              func() time.Time
}

// ReviewRecordID builds the deterministic primary key for one (repo, PR, head SHA)
// review record: <canonical_repo_lower>#<pr_number>@<head_sha_lower>.
func ReviewRecordID(repo string, prNumber int, headSHA string) string {
	normRepo := NormalizeRepoPattern(repo)
	sha := strings.ToLower(strings.TrimSpace(headSHA))
	return fmt.Sprintf("%s#%d@%s", normRepo, prNumber, sha)
}

// OpenOnManager attaches the auto_reviews and auto_review_meta collections to an
// existing TreeDB CollectionManager (such as telemetry.ControlStore's manager)
// with an optional external writer-only RWMutex fence (ControlStore.WriteMutex).
// syncDurable is required so claims, results, and the initial watermark only
// report success after a real durability boundary (flush + checkpoint).
func OpenOnManager(mgr *collections.CollectionManager, syncDurable func() error, writeMu *sync.RWMutex) (*Store, error) {
	if mgr == nil {
		return nil, errors.New("autoreview: collection manager is required")
	}
	if syncDurable == nil {
		return nil, errors.New("autoreview: syncDurable callback is required")
	}
	s := &Store{
		manager:     mgr,
		syncDurable: syncDurable,
		writeFence:  writeMu,
		mgrMu:       acquireMgrLock(mgr),
		ownsDB:      false,
		nowFn:       func() time.Time { return time.Now().UTC() },
	}
	if err := s.ensureCollections(); err != nil {
		releaseMgrLock(mgr)
		return nil, err
	}
	return s, nil
}

// Open opens a standalone TreeDB-backed Store at dir (primarily for isolated tests).
// Production multi-repo daemons MUST attach to ControlStore via OpenOnManager.
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("autoreview: store dir is required")
	}
	dbDir := filepath.Join(dir, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return nil, fmt.Errorf("autoreview: create dir: %w", err)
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
		return nil, fmt.Errorf("autoreview: open treedb %q: %w", dbDir, err)
	}
	mgr := collections.NewCollectionManager(backend)
	s := &Store{
		manager: mgr,
		mgrMu:   acquireMgrLock(mgr),
		ownsDB:  true,
		backend: backend,
		closeDB: closeFn,
		nowFn:   func() time.Time { return time.Now().UTC() },
	}
	s.syncDurable = s.syncStandaloneDurable
	if err := s.ensureCollections(); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) syncStandaloneDurable() error {
	if s == nil || s.manager == nil {
		return nil
	}
	if err := s.flushManagerAllWithRetry(); err != nil {
		return err
	}
	if s.backend != nil {
		var err error
		for attempt := 0; attempt < 16; attempt++ {
			err = s.backend.Checkpoint()
			if err == nil || !isRetriableRootPublishErr(err) {
				return err
			}
			time.Sleep(retryWriteBackoff(attempt))
		}
		return err
	}
	return nil
}

func (s *Store) ensureCollections() error {
	metas := []*collections.CollectionMeta{
		{
			Name: ColAutoReviews,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "status", Field: "status", ValueType: collections.IndexValueString},
				{Name: "created_at", Field: "created_at", ValueType: collections.IndexValueInt64},
			},
		},
		{
			Name: ColAutoReviewMeta,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
		},
		{
			Name: ColAutoReviewQueue,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatTemplateV1,
				DataRootStoragePolicy:   collections.RootStorageDefault,
				IndexStateStoragePolicy: collections.RootStorageDefault,
			},
			Indexes: []collections.IndexDefinition{
				{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
				{Name: "priority", Field: "priority", ValueType: collections.IndexValueString},
				{Name: "enqueued_at", Field: "enqueued_at", ValueType: collections.IndexValueInt64},
			},
		},
	}

	unlockFence := s.lockWriteFence()
	defer unlockFence()

	opened := make(map[string]*collections.Collection, len(metas))
	for _, meta := range metas {
		col, err := s.manager.OpenCollection(meta.Name)
		if errors.Is(err, collections.ErrCollectionNotFound) {
			if _, err := s.manager.CreateCollection(meta); err != nil {
				return fmt.Errorf("autoreview: create collection %q: %w", meta.Name, err)
			}
			col, err = s.manager.OpenCollection(meta.Name)
		}
		if err != nil {
			return fmt.Errorf("autoreview: open collection %q: %w", meta.Name, err)
		}
		if err := ensureAutoReviewIndexes(col, meta.Indexes); err != nil {
			return fmt.Errorf("autoreview: reconcile indexes for %q: %w", meta.Name, err)
		}
		opened[meta.Name] = col
	}
	s.reviewsCol = opened[ColAutoReviews]
	s.metaCol = opened[ColAutoReviewMeta]
	s.queueCol = opened[ColAutoReviewQueue]
	return nil
}

func ensureAutoReviewIndexes(col *collections.Collection, want []collections.IndexDefinition) error {
	if col == nil || len(want) == 0 {
		return nil
	}
	meta := col.Meta()
	have := make(map[string]bool, len(meta.Indexes))
	for _, idx := range meta.Indexes {
		have[idx.Name] = true
	}
	for _, def := range want {
		if have[def.Name] {
			continue
		}
		if _, err := col.CreateIndex(def); err != nil {
			return err
		}
	}
	return nil
}

// Close marks the store closed and, if opened standalone via Open(dir),
// flushes, checkpoints, and closes the underlying TreeDB database. When opened
// via OpenOnManager, Close leaves the shared ControlStore manager open.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	defer releaseMgrLock(s.manager)

	if !s.ownsDB {
		return nil
	}

	var errs []error
	if s.manager != nil {
		s.flushMu.Lock()
		if err := s.syncStandaloneDurable(); err != nil {
			errs = append(errs, err)
		}
		s.flushMu.Unlock()
		if err := s.manager.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.closeDB != nil {
		if err := s.closeDB(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// lockWriteHoldingClose acquires writeFence.RLock -> mgrMu.Lock -> mu.Lock
// while the caller already holds s.closeMu.RLock(). Serializing on mgrMu ensures
// multi-handle RMW transitions (such as stale reclamation vs MarkResult across
// attached Store handles sharing one CollectionManager) never interleave.
// Callers release this lock BEFORE calling flushHoldingCloseRLock() so
// ControlStore.syncDurable can safely escalate to writeMu.Lock while
// closeMu.RLock remains held across both mutation and sync.
func (s *Store) lockWriteHoldingClose() func() {
	if s.writeFence != nil {
		s.writeFence.RLock()
	}
	if s.mgrMu != nil {
		s.mgrMu.Lock()
	}
	s.mu.Lock()
	return func() {
		s.mu.Unlock()
		if s.mgrMu != nil {
			s.mgrMu.Unlock()
		}
		if s.writeFence != nil {
			s.writeFence.RUnlock()
		}
	}
}

func (s *Store) lockWriteFence() func() {
	if s == nil || s.writeFence == nil {
		return func() {}
	}
	s.writeFence.RLock()
	return s.writeFence.RUnlock
}

func (s *Store) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

// flushHoldingCloseRLock runs the required durability boundary while the caller
// holds s.closeMu.RLock() and has already released s.mu and s.writeFence.
func (s *Store) flushHoldingCloseRLock() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	if s.syncDurable == nil {
		return errors.New("autoreview: syncDurable callback is required")
	}
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		err = s.syncDurable()
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(retryWriteBackoff(attempt))
	}
	return err
}

func (s *Store) flushManagerAllWithRetry() error {
	if s.manager == nil {
		return nil
	}
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		err = s.manager.FlushAll()
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(retryWriteBackoff(attempt))
	}
	return err
}

func insertJSONIfAbsentWithRetry(col *collections.Collection, id, payload []byte) (bool, error) {
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		_, err = doccodec.InsertJSON(col, id, payload)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, collections.ErrDocumentExists) {
			return false, nil
		}
		if !isRetriableRootPublishErr(err) {
			return false, err
		}
		time.Sleep(retryWriteBackoff(attempt))
	}
	return false, err
}

func upsertJSONWithRetry(col *collections.Collection, id, payload []byte) error {
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		_, err = doccodec.UpsertJSON(col, id, payload)
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(retryWriteBackoff(attempt))
	}
	return err
}

func deleteDocumentWithRetry(col *collections.Collection, id []byte) error {
	var err error
	for attempt := 0; attempt < 16; attempt++ {
		_, err = col.DeleteDocument(id)
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(retryWriteBackoff(attempt))
	}
	return err
}

func staleThreshold(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		timeout = config.DefaultAutoReviewTimeout
	}
	if timeout > math.MaxInt64/2 {
		return math.MaxInt64
	}
	return 2 * timeout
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

// TryClaim atomically attempts to claim (repo, prNumber, headSHA) for review.
// Under concurrent polls or restarts, at most one caller wins Claimed=true.
// If an existing "running" record is older than 2 * timeout, TryClaim transitions
// it to "failed" with stale_reclaimed=true and returns Claimed=false,
// StaleReclaimed=true so callers do not blindly re-run without checking the
// GitHub marker.
func (s *Store) TryClaim(repo string, prNumber int, headSHA string, opts ClaimOptions) (ClaimOutcome, error) {
	if s == nil {
		return ClaimOutcome{}, ErrStoreClosed
	}
	normRepo := NormalizeRepoPattern(repo)
	if normRepo == "" {
		return ClaimOutcome{}, errors.New("autoreview: repo is required")
	}
	if prNumber <= 0 {
		return ClaimOutcome{}, fmt.Errorf("autoreview: pr_number must be > 0, got %d", prNumber)
	}
	sha := strings.ToLower(strings.TrimSpace(headSHA))
	if sha == "" {
		return ClaimOutcome{}, errors.New("autoreview: head_sha is required")
	}
	staleAfter := staleThreshold(opts.Timeout)
	now := opts.Now.UTC()
	if opts.Now.IsZero() {
		now = s.now()
	}
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339Nano)
	id := ReviewRecordID(normRepo, prNumber, sha)

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		outcome            ClaimOutcome
		needFlush          bool
		claimedNew         bool
		claimedRec         ReviewRecord
		reclaimedStale     bool
		reclaimedRetry     bool
		reclaimedRec       ReviewRecord
		prevRunningPayload []byte
		err                error
	)

	handleExisting := func(raw []byte) error {
		var existing ReviewRecord
		if dErr := decodeReviewRecordJSON(raw, &existing); dErr != nil {
			return fmt.Errorf("autoreview: decode record %q: %w", id, dErr)
		}
		if existing.Status == StatusRunning {
			refTime := recordReferenceTime(existing)
			if !refTime.IsZero() && now.Sub(refTime) > staleAfter {
				prevRunningPayload = append([]byte(nil), raw...)
				existing.Status = StatusFailed
				existing.ClaimToken = newClaimToken(now)
				existing.StaleReclaimed = true
				existing.Error = fmt.Sprintf("stale running review reclaimed after %s (threshold %s)", now.Sub(refTime).Truncate(time.Millisecond), staleAfter)
				existing.UpdatedAt = nowUnix
				existing.UpdatedAtISO = nowISO
				existing.CompletedAt = nowUnix
				existing.CompletedAtISO = nowISO
				payload, mErr := jsoncodec.Marshal(existing)
				if mErr != nil {
					return fmt.Errorf("autoreview: encode reclaimed record %q: %w", id, mErr)
				}
				if uErr := upsertJSONWithRetry(s.reviewsCol, []byte(id), payload); uErr != nil {
					return fmt.Errorf("autoreview: persist reclaimed record %q: %w", id, uErr)
				}
				needFlush = true
				reclaimedStale = true
				reclaimedRec = existing
				outcome = ClaimOutcome{
					Claimed:        false,
					StaleReclaimed: true,
					Record:         existing,
				}
				return nil
			}
		}
		effectiveForceRetryFailed := opts.ForceRetryFailed &&
			!(opts.ConsumedForceEnqueueSeq > 0 && existing.ConsumedForceEnqueueSeq >= opts.ConsumedForceEnqueueSeq)
		canResumePaused := existing.Status == StatusFailed && opts.AllowResumePausedFailed &&
			(IsReopenablePausedFailedRecord(existing) || IsCredentialBlockedFailedRecord(existing)) &&
			(opts.ExpectedUpdatedAtISO == "" || existing.UpdatedAtISO == opts.ExpectedUpdatedAtISO) &&
			(opts.ExpectedClaimToken == "" || existing.ClaimToken == opts.ExpectedClaimToken)
		canRetryFailed := existing.Status == StatusFailed && (effectiveForceRetryFailed || canResumePaused || (!opts.AllowResumePausedFailed && !existing.StaleReclaimed && opts.AllowRetryFailed && IsRetryableFailedRecord(existing, now)))
		canRetrySkipped := existing.Status == StatusSkipped && effectiveForceRetryFailed
		if canRetryFailed || canRetrySkipped {
			prevCopy := existing
			prevRunningPayload = append([]byte(nil), raw...)
			existing.Status = StatusRunning
			existing.ClaimToken = newClaimToken(now)
			if effectiveForceRetryFailed && opts.ConsumedForceEnqueueSeq > existing.ConsumedForceEnqueueSeq {
				existing.ConsumedForceEnqueueSeq = opts.ConsumedForceEnqueueSeq
			}
			prevBaseSHA := strings.ToLower(strings.TrimSpace(prevCopy.BaseSHA))
			newBaseSHA := strings.ToLower(strings.TrimSpace(opts.BaseSHA))
			existing.BaseSHA = newBaseSHA
			if br := strings.TrimSpace(opts.BaseRef); br != "" {
				existing.BaseRef = br
			} else if prevBaseSHA == "" || newBaseSHA == "" || prevBaseSHA != newBaseSHA {
				existing.BaseRef = ""
			}
			if m := strings.ToLower(strings.TrimSpace(opts.Mode)); m != "" {
				existing.Mode = m
			}
			if r := strings.ToLower(strings.TrimSpace(opts.Runner)); r != "" {
				existing.Runner = r
			}
			existing.Provider = strings.TrimSpace(opts.Provider)
			if mdl := strings.TrimSpace(opts.Model); mdl != "" {
				existing.Model = mdl
			}
			existing.Effort = strings.ToLower(strings.TrimSpace(opts.Effort))
			existing.TraceID = strings.ToLower(strings.TrimSpace(opts.TraceID))
			existing.FollowupRounds = 0
			existing.Turns = 0
			existing.ToolCalls = 0
			existing.FindingsCount = 0
			existing.InlineCount = 0
			existing.RemovedCount = 0
			existing.Findings = nil
			existing.Summary = ""
			existing.ReportMarkdown = ""
			existing.PostedURL = ""
			existing.GitHubReviewID = 0
			existing.GitHubCommentID = 0
			existing.InputTokens = 0
			existing.OutputTokens = 0
			existing.CacheReadTokens = 0
			existing.ReasoningTokens = 0
			existing.DurationMs = 0
			existing.Error = ""
			existing.RetryAfter = 0
			existing.MetadataFailureStreak = 0
			existing.StaleReclaimed = false
			existing.CreatedAt = nowUnix
			existing.CreatedAtISO = nowISO
			existing.UpdatedAt = nowUnix
			existing.UpdatedAtISO = nowISO
			existing.CompletedAt = 0
			existing.CompletedAtISO = ""
			payload, mErr := jsoncodec.Marshal(existing)
			if mErr != nil {
				return fmt.Errorf("autoreview: encode retried record %q: %w", id, mErr)
			}
			if uErr := upsertJSONWithRetry(s.reviewsCol, []byte(id), payload); uErr != nil {
				return fmt.Errorf("autoreview: persist retried record %q: %w", id, uErr)
			}
			needFlush = true
			reclaimedRetry = true
			reclaimedRec = existing
			outcome = ClaimOutcome{
				Claimed:        true,
				Record:         existing,
				PreviousFailed: &prevCopy,
			}
			return nil
		}
		outcome = ClaimOutcome{
			Claimed:        false,
			StaleReclaimed: false,
			Record:         existing,
		}
		return nil
	}

	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		if opts.RequireQueueItemSeq {
			if vErr := s.verifyQueueItemSeqLocked(id, opts.ExpectedQueueItemSeq); vErr != nil {
				err = vErr
				return
			}
		} else if opts.RequireQueueItemAbsent {
			if vErr := s.verifyQueueItemAbsentLocked(id); vErr != nil {
				err = vErr
				return
			}
		}

		for attempt := 0; attempt < 4; attempt++ {
			raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(id))
			if gErr != nil {
				err = fmt.Errorf("autoreview: read record %q: %w", id, gErr)
				return
			}
			if len(raw) > 0 {
				err = handleExisting(raw)
				return
			}
			if (opts.AllowResumePausedFailed && !opts.ForceRetryFailed) || opts.OnlyReclaimStaleRunning {
				outcome = ClaimOutcome{Claimed: false}
				return
			}

			var freshConsumedForceSeq uint64
			if opts.ForceRetryFailed {
				freshConsumedForceSeq = opts.ConsumedForceEnqueueSeq
			}
			rec := ReviewRecord{
				ID:                      id,
				Repo:                    normRepo,
				PRNumber:                prNumber,
				HeadSHA:                 sha,
				BaseSHA:                 strings.ToLower(strings.TrimSpace(opts.BaseSHA)),
				BaseRef:                 strings.TrimSpace(opts.BaseRef),
				PRTitle:                 strings.TrimSpace(opts.PRTitle),
				PRAuthor:                strings.TrimSpace(opts.PRAuthor),
				PRURL:                   strings.TrimSpace(opts.PRURL),
				Mode:                    strings.ToLower(strings.TrimSpace(opts.Mode)),
				Status:                  StatusRunning,
				ClaimToken:              newClaimToken(now),
				Runner:                  strings.ToLower(strings.TrimSpace(opts.Runner)),
				Provider:                strings.TrimSpace(opts.Provider),
				Model:                   strings.TrimSpace(opts.Model),
				Effort:                  strings.ToLower(strings.TrimSpace(opts.Effort)),
				TraceID:                 strings.ToLower(strings.TrimSpace(opts.TraceID)),
				ConsumedForceEnqueueSeq: freshConsumedForceSeq,
				CreatedAt:               nowUnix,
				CreatedAtISO:            nowISO,
				UpdatedAt:               nowUnix,
				UpdatedAtISO:            nowISO,
			}
			payload, mErr := jsoncodec.Marshal(rec)
			if mErr != nil {
				err = fmt.Errorf("autoreview: encode record %q: %w", id, mErr)
				return
			}
			inserted, iErr := insertJSONIfAbsentWithRetry(s.reviewsCol, []byte(id), payload)
			if iErr != nil {
				err = fmt.Errorf("autoreview: persist claim %q: %w", id, iErr)
				return
			}
			if inserted {
				needFlush = true
				claimedNew = true
				claimedRec = rec
				outcome = ClaimOutcome{
					Claimed: true,
					Record:  rec,
				}
				return
			}
			// Another store handle attached to the same CollectionManager inserted
			// this key concurrently; re-read and follow the existing-record path.
		}
		err = fmt.Errorf("autoreview: concurrent claim contention for %q", id)
	}()
	if err != nil {
		return ClaimOutcome{}, err
	}
	if needFlush {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			if claimedNew {
				// Roll back the unconfirmed claim if it is still our exact running
				// record so a subsequent retry can acquire the claim cleanly.
				unlock := s.lockWriteHoldingClose()
				if !s.closed {
					if raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(id)); gErr == nil && len(raw) > 0 {
						var cur ReviewRecord
						if decodeReviewRecordJSON(raw, &cur) == nil &&
							cur.Status == StatusRunning &&
							cur.ClaimToken == claimedRec.ClaimToken &&
							cur.CreatedAtISO == claimedRec.CreatedAtISO &&
							cur.UpdatedAtISO == claimedRec.UpdatedAtISO {
							_ = deleteDocumentWithRetry(s.reviewsCol, []byte(id))
						}
					}
				}
				unlock()
			} else if reclaimedRetry && len(prevRunningPayload) > 0 {
				unlock := s.lockWriteHoldingClose()
				if !s.closed {
					if raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(id)); gErr == nil && len(raw) > 0 {
						var cur ReviewRecord
						if decodeReviewRecordJSON(raw, &cur) == nil &&
							cur.Status == StatusRunning &&
							cur.ClaimToken == reclaimedRec.ClaimToken &&
							cur.UpdatedAtISO == reclaimedRec.UpdatedAtISO {
							_ = upsertJSONWithRetry(s.reviewsCol, []byte(id), prevRunningPayload)
						}
					}
				}
				unlock()
			} else if reclaimedStale && len(prevRunningPayload) > 0 {
				// Roll back the unconfirmed stale reclamation if it is still our
				// exact failed record so the next poll retries durability and
				// preserves the StaleReclaimed signal.
				unlock := s.lockWriteHoldingClose()
				if !s.closed {
					if raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(id)); gErr == nil && len(raw) > 0 {
						var cur ReviewRecord
						if decodeReviewRecordJSON(raw, &cur) == nil &&
							cur.Status == StatusFailed &&
							cur.StaleReclaimed &&
							cur.ClaimToken == reclaimedRec.ClaimToken &&
							cur.UpdatedAtISO == reclaimedRec.UpdatedAtISO {
							_ = upsertJSONWithRetry(s.reviewsCol, []byte(id), prevRunningPayload)
						}
					}
				}
				unlock()
			}
			return ClaimOutcome{}, fmt.Errorf("autoreview: flush claim %q: %w", id, fErr)
		}
	}
	return outcome, nil
}

// RecordCanceledIfAbsent directly inserts a terminal StatusSkipped cancellation
// tombstone with OperatorCanceledError when no review record exists yet for
// (repo, prNumber, headSHA), without writing an intermediate StatusRunning row.
// If a record already exists, it returns (existing, false, nil) without flushing.
func (s *Store) RecordCanceledIfAbsent(repo string, prNumber int, headSHA string, opts ClaimOptions) (ReviewRecord, bool, error) {
	if s == nil {
		return ReviewRecord{}, false, ErrStoreClosed
	}
	normRepo := NormalizeRepoPattern(repo)
	if normRepo == "" {
		return ReviewRecord{}, false, errors.New("autoreview: repo is required")
	}
	if prNumber <= 0 {
		return ReviewRecord{}, false, fmt.Errorf("autoreview: pr_number must be > 0, got %d", prNumber)
	}
	sha := strings.ToLower(strings.TrimSpace(headSHA))
	if sha == "" {
		return ReviewRecord{}, false, errors.New("autoreview: head_sha is required")
	}
	now := opts.Now.UTC()
	if opts.Now.IsZero() {
		now = s.now()
	}
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339Nano)
	id := ReviewRecordID(normRepo, prNumber, sha)

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		outRec      ReviewRecord
		insertedNew bool
		err         error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		if opts.RequireQueueItemSeq {
			if vErr := s.verifyQueueItemSeqLocked(id, opts.ExpectedQueueItemSeq); vErr != nil {
				err = vErr
				return
			}
		} else if opts.RequireQueueItemAbsent {
			if vErr := s.verifyQueueItemAbsentLocked(id); vErr != nil {
				err = vErr
				return
			}
		}
		for attempt := 0; attempt < 4; attempt++ {
			raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(id))
			if gErr != nil {
				err = fmt.Errorf("autoreview: read record %q: %w", id, gErr)
				return
			}
			if len(raw) > 0 {
				var existing ReviewRecord
				if dErr := decodeReviewRecordJSON(raw, &existing); dErr != nil {
					err = fmt.Errorf("autoreview: decode record %q: %w", id, dErr)
					return
				}
				outRec = existing
				return
			}
			rec := ReviewRecord{
				ID:                      id,
				Repo:                    normRepo,
				PRNumber:                prNumber,
				HeadSHA:                 sha,
				BaseSHA:                 strings.ToLower(strings.TrimSpace(opts.BaseSHA)),
				BaseRef:                 strings.TrimSpace(opts.BaseRef),
				PRTitle:                 strings.TrimSpace(opts.PRTitle),
				PRAuthor:                strings.TrimSpace(opts.PRAuthor),
				PRURL:                   strings.TrimSpace(opts.PRURL),
				Mode:                    strings.ToLower(strings.TrimSpace(opts.Mode)),
				Status:                  StatusSkipped,
				Error:                   OperatorCanceledError,
				ConsumedForceEnqueueSeq: opts.ConsumedForceEnqueueSeq,
				CreatedAt:               nowUnix,
				CreatedAtISO:            nowISO,
				UpdatedAt:               nowUnix,
				UpdatedAtISO:            nowISO,
				CompletedAt:             nowUnix,
				CompletedAtISO:          nowISO,
			}
			payload, mErr := jsoncodec.Marshal(rec)
			if mErr != nil {
				err = fmt.Errorf("autoreview: encode canceled record %q: %w", id, mErr)
				return
			}
			inserted, iErr := insertJSONIfAbsentWithRetry(s.reviewsCol, []byte(id), payload)
			if iErr != nil {
				err = fmt.Errorf("autoreview: persist canceled record %q: %w", id, iErr)
				return
			}
			if inserted {
				outRec = rec
				insertedNew = true
				return
			}
		}
		err = fmt.Errorf("autoreview: concurrent cancel contention for %q", id)
	}()
	if err != nil {
		return ReviewRecord{}, false, err
	}
	if insertedNew || (outRec.Status == StatusSkipped && outRec.Error == OperatorCanceledError) {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			return ReviewRecord{}, false, fmt.Errorf("autoreview: flush canceled record %q: %w", id, fErr)
		}
	}
	return outRec, insertedNew, nil
}

// RecordFailedIfAbsent directly inserts a terminal StatusFailed review record
// (RetryAfter=0) when no record exists yet for (repo, prNumber, headSHA),
// without writing an intermediate StatusRunning claim. If an identical terminal
// failed record already exists (e.g., retry after a prior failed flush), it
// confirms durability via flushHoldingCloseRLock before returning.
func (s *Store) RecordFailedIfAbsent(repo string, prNumber int, headSHA string, opts ClaimOptions, errMsg string, retryCount int) (ReviewRecord, bool, error) {
	if s == nil {
		return ReviewRecord{}, false, ErrStoreClosed
	}
	normRepo := NormalizeRepoPattern(repo)
	if normRepo == "" {
		return ReviewRecord{}, false, errors.New("autoreview: repo is required")
	}
	if prNumber <= 0 {
		return ReviewRecord{}, false, fmt.Errorf("autoreview: pr_number must be > 0, got %d", prNumber)
	}
	sha := strings.ToLower(strings.TrimSpace(headSHA))
	if sha == "" {
		return ReviewRecord{}, false, errors.New("autoreview: head_sha is required")
	}
	now := opts.Now.UTC()
	if opts.Now.IsZero() {
		now = s.now()
	}
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339Nano)
	id := ReviewRecordID(normRepo, prNumber, sha)

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		outRec      ReviewRecord
		insertedNew bool
		err         error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		if opts.RequireQueueItemSeq {
			if vErr := s.verifyQueueItemSeqLocked(id, opts.ExpectedQueueItemSeq); vErr != nil {
				err = vErr
				return
			}
		} else if opts.RequireQueueItemAbsent {
			if vErr := s.verifyQueueItemAbsentLocked(id); vErr != nil {
				err = vErr
				return
			}
		}
		for attempt := 0; attempt < 4; attempt++ {
			raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(id))
			if gErr != nil {
				err = fmt.Errorf("autoreview: read record %q: %w", id, gErr)
				return
			}
			if len(raw) > 0 {
				var existing ReviewRecord
				if dErr := decodeReviewRecordJSON(raw, &existing); dErr != nil {
					err = fmt.Errorf("autoreview: decode record %q: %w", id, dErr)
					return
				}
				outRec = existing
				return
			}
			var consumedForceSeq uint64
			if opts.ForceRetryFailed {
				consumedForceSeq = opts.ConsumedForceEnqueueSeq
			}
			rec := ReviewRecord{
				ID:                      id,
				Repo:                    normRepo,
				PRNumber:                prNumber,
				HeadSHA:                 sha,
				BaseSHA:                 strings.ToLower(strings.TrimSpace(opts.BaseSHA)),
				BaseRef:                 strings.TrimSpace(opts.BaseRef),
				PRTitle:                 strings.TrimSpace(opts.PRTitle),
				PRAuthor:                strings.TrimSpace(opts.PRAuthor),
				PRURL:                   strings.TrimSpace(opts.PRURL),
				Mode:                    strings.ToLower(strings.TrimSpace(opts.Mode)),
				Status:                  StatusFailed,
				Runner:                  strings.ToLower(strings.TrimSpace(opts.Runner)),
				Provider:                strings.TrimSpace(opts.Provider),
				Model:                   strings.TrimSpace(opts.Model),
				Effort:                  strings.ToLower(strings.TrimSpace(opts.Effort)),
				Error:                   errMsg,
				RetryCount:              retryCount,
				RetryAfter:              0,
				ConsumedForceEnqueueSeq: consumedForceSeq,
				CreatedAt:               nowUnix,
				CreatedAtISO:            nowISO,
				UpdatedAt:               nowUnix,
				UpdatedAtISO:            nowISO,
				CompletedAt:             nowUnix,
				CompletedAtISO:          nowISO,
			}
			payload, mErr := jsoncodec.Marshal(rec)
			if mErr != nil {
				err = fmt.Errorf("autoreview: encode failed record %q: %w", id, mErr)
				return
			}
			inserted, iErr := insertJSONIfAbsentWithRetry(s.reviewsCol, []byte(id), payload)
			if iErr != nil {
				err = fmt.Errorf("autoreview: persist failed record %q: %w", id, iErr)
				return
			}
			if inserted {
				outRec = rec
				insertedNew = true
				return
			}
		}
		err = fmt.Errorf("autoreview: concurrent failed-record contention for %q", id)
	}()
	if err != nil {
		return ReviewRecord{}, false, err
	}
	if insertedNew || (outRec.Status == StatusFailed && outRec.RetryAfter == 0 && outRec.Error == errMsg) {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			return ReviewRecord{}, false, fmt.Errorf("autoreview: flush failed record %q: %w", id, fErr)
		}
	}
	return outRec, insertedNew, nil
}

// SyncDurable runs the store's durability boundary so callers retrying after an
// indeterminate write/flush failure can confirm prior mutations are on disk
// before proceeding with subsequent cleanup or eviction.
func (s *Store) SyncDurable() error {
	if s == nil {
		return ErrStoreClosed
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return ErrStoreClosed
	}
	return s.flushHoldingCloseRLock()
}

func isValidReviewStatus(status string) bool {
	switch status {
	case StatusRunning, StatusCompleted, StatusShadow, StatusDryRun, StatusSkippedAlreadyPosted, StatusSkipped, StatusFailed:
		return true
	default:
		return false
	}
}

// MarkResult persists execution results and status transitions on an existing
// ReviewRecord identified by id.
func (s *Store) MarkResult(id string, update ResultUpdate) (ReviewRecord, error) {
	if s == nil {
		return ReviewRecord{}, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ReviewRecord{}, errors.New("autoreview: record id is required")
	}
	status := strings.ToLower(strings.TrimSpace(update.Status))
	if !isValidReviewStatus(status) {
		return ReviewRecord{}, fmt.Errorf("autoreview: invalid status %q", update.Status)
	}
	now := update.Now.UTC()
	if update.Now.IsZero() {
		now = s.now()
	}
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339Nano)

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		rec ReviewRecord
		err error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		if update.RequireQueueItemSeq {
			if vErr := s.verifyQueueItemSeqLocked(id, update.ExpectedQueueItemSeq); vErr != nil {
				err = vErr
				return
			}
		} else if update.RequireQueueItemAbsent {
			if vErr := s.verifyQueueItemAbsentLocked(id); vErr != nil {
				err = vErr
				return
			}
		}
		raw, gErr := doccodec.GetJSON(s.reviewsCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read record %q: %w", id, gErr)
			return
		}
		if len(raw) == 0 {
			err = ErrReviewNotFound
			return
		}
		if dErr := decodeReviewRecordJSON(raw, &rec); dErr != nil {
			err = fmt.Errorf("autoreview: decode record %q: %w", id, dErr)
			return
		}
		if wantToken := strings.TrimSpace(update.ExpectedClaimToken); wantToken != "" && rec.ClaimToken != wantToken {
			err = fmt.Errorf("%w: id=%s got=%q want=%q", ErrClaimSuperseded, id, rec.ClaimToken, wantToken)
			return
		}
		rec.Status = status
		if m := strings.ToLower(strings.TrimSpace(update.Mode)); m != "" {
			rec.Mode = m
		}
		if r := strings.ToLower(strings.TrimSpace(update.Runner)); r != "" {
			rec.Runner = r
		}
		if p := strings.TrimSpace(update.Provider); p != "" {
			rec.Provider = p
		}
		if m := strings.TrimSpace(update.Model); m != "" {
			rec.Model = m
		}
		if eff := strings.ToLower(strings.TrimSpace(update.Effort)); eff != "" {
			rec.Effort = eff
		}
		if status != StatusRunning {
			rec.TraceID = strings.ToLower(strings.TrimSpace(update.TraceID))
		} else if tid := strings.ToLower(strings.TrimSpace(update.TraceID)); tid != "" {
			rec.TraceID = tid
		}
		rec.FollowupRounds = update.FollowupRounds
		rec.Turns = update.Turns
		rec.ToolCalls = update.ToolCalls
		rec.RemovedCount = update.RemovedCount
		rec.Findings = append([]ReviewFinding(nil), update.Findings...)
		rec.FindingsCount = update.FindingsCount
		if rec.FindingsCount == 0 && len(rec.Findings) > 0 {
			rec.FindingsCount = len(rec.Findings)
		}
		rec.InlineCount = update.InlineCount
		rec.Summary = update.Summary
		rec.ReportMarkdown = update.ReportMarkdown
		rec.PostedURL = update.PostedURL
		rec.GitHubReviewID = update.GitHubReviewID
		rec.GitHubCommentID = update.GitHubCommentID
		rec.InputTokens = update.InputTokens
		rec.OutputTokens = update.OutputTokens
		rec.CacheReadTokens = update.CacheReadTokens
		rec.ReasoningTokens = update.ReasoningTokens
		rec.DurationMs = update.DurationMs
		rec.Error = update.Error
		rec.StaleReclaimed = update.StaleReclaimed
		rec.RetryCount = update.RetryCount
		rec.RetryAfter = update.RetryAfter
		rec.MetadataFailureStreak = update.MetadataFailureStreak
		if update.ConsumedForceEnqueueSeq > rec.ConsumedForceEnqueueSeq {
			rec.ConsumedForceEnqueueSeq = update.ConsumedForceEnqueueSeq
		}
		rec.UpdatedAt = nowUnix
		rec.UpdatedAtISO = nowISO
		if status == StatusRunning {
			rec.CompletedAt = 0
			rec.CompletedAtISO = ""
		} else {
			rec.CompletedAt = nowUnix
			rec.CompletedAtISO = nowISO
		}

		payload, mErr := jsoncodec.Marshal(rec)
		if mErr != nil {
			err = fmt.Errorf("autoreview: encode record %q: %w", id, mErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.reviewsCol, []byte(id), payload); uErr != nil {
			err = fmt.Errorf("autoreview: persist result %q: %w", id, uErr)
			return
		}
	}()
	if err != nil {
		return ReviewRecord{}, err
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		return rec, fmt.Errorf("autoreview: flush result %q: %w", id, fErr)
	}
	return rec, nil
}

// VerifyActiveClaim returns nil only if review record id exists, is currently
// StatusRunning, and still holds claimToken. Otherwise it returns
// ErrReviewNotFound or ErrClaimSuperseded (or ErrStoreClosed / read error).
func (s *Store) VerifyActiveClaim(id, claimToken string) error {
	if s == nil {
		return ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("autoreview: record id is required")
	}
	wantToken := strings.TrimSpace(claimToken)
	if wantToken == "" {
		return fmt.Errorf("%w: id=%s empty expected claim token", ErrClaimSuperseded, id)
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.mgrMu != nil {
		s.mgrMu.RLock()
		defer s.mgrMu.RUnlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}
	raw, err := doccodec.GetJSON(s.reviewsCol, []byte(id))
	if err != nil {
		return fmt.Errorf("autoreview: verify claim %q: %w", id, err)
	}
	if len(raw) == 0 {
		return ErrReviewNotFound
	}
	var rec ReviewRecord
	if err := decodeReviewRecordJSON(raw, &rec); err != nil {
		return fmt.Errorf("autoreview: decode %q: %w", id, err)
	}
	if rec.Status != StatusRunning || rec.ClaimToken != wantToken {
		return fmt.Errorf("%w: id=%s status=%q got=%q want=%q", ErrClaimSuperseded, id, rec.Status, rec.ClaimToken, wantToken)
	}
	return nil
}

// Get retrieves a single ReviewRecord by its deterministic ID.
func (s *Store) Get(id string) (ReviewRecord, bool, error) {
	if s == nil {
		return ReviewRecord{}, false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ReviewRecord{}, false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.mgrMu != nil {
		s.mgrMu.RLock()
		defer s.mgrMu.RUnlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ReviewRecord{}, false, ErrStoreClosed
	}
	raw, err := doccodec.GetJSON(s.reviewsCol, []byte(id))
	if err != nil {
		return ReviewRecord{}, false, fmt.Errorf("autoreview: get %q: %w", id, err)
	}
	if len(raw) == 0 {
		return ReviewRecord{}, false, nil
	}
	var rec ReviewRecord
	if err := decodeReviewRecordJSON(raw, &rec); err != nil {
		return ReviewRecord{}, false, fmt.Errorf("autoreview: decode %q: %w", id, err)
	}
	return rec, true, nil
}

// List returns persisted ReviewRecords matching filter, sorted newest first.
// It delegates directly to ListPage.
func (s *Store) List(filter ListFilter) ([]ReviewRecord, error) {
	items, _, err := s.ListPage(filter)
	return items, err
}

type compiledListFilter struct {
	wantRepo   string
	wantStatus string
	wantSHA    string
	wantRunner string
	wantModel  string
	emptyModel bool
	wantQuery  string
	prNumber   int
	sinceUnix  int64
}

func compileListFilter(filter ListFilter) (compiledListFilter, error) {
	wantRepoRaw := strings.TrimSpace(filter.Repo)
	wantRepo := NormalizeRepoPattern(wantRepoRaw)
	if wantRepoRaw != "" && wantRepo == "" {
		return compiledListFilter{}, fmt.Errorf("%w: invalid repo filter %q", ErrInvalidFilter, filter.Repo)
	}
	wantModel := strings.ToLower(strings.TrimSpace(filter.Model))
	if wantModel != "" && filter.EmptyModel {
		return compiledListFilter{}, fmt.Errorf("%w: invalid model filter: cannot combine model with empty_model", ErrInvalidFilter)
	}
	return compiledListFilter{
		wantRepo:   wantRepo,
		wantStatus: strings.ToLower(strings.TrimSpace(filter.Status)),
		wantSHA:    strings.ToLower(strings.TrimSpace(filter.HeadSHA)),
		wantRunner: strings.ToLower(strings.TrimSpace(filter.Runner)),
		wantModel:  wantModel,
		emptyModel: filter.EmptyModel,
		wantQuery:  strings.ToLower(strings.TrimSpace(filter.Query)),
		prNumber:   filter.PRNumber,
		sinceUnix:  filter.SinceUnix,
	}, nil
}

func (f compiledListFilter) matches(rec ReviewRecord) bool {
	if f.wantRepo != "" && NormalizeRepoPattern(rec.Repo) != f.wantRepo {
		return false
	}
	if f.prNumber > 0 && rec.PRNumber != f.prNumber {
		return false
	}
	if f.wantSHA != "" {
		recSHA := strings.ToLower(strings.TrimSpace(rec.HeadSHA))
		if len(f.wantSHA) < 40 {
			if !strings.HasPrefix(recSHA, f.wantSHA) {
				return false
			}
		} else if recSHA != f.wantSHA {
			return false
		}
	}
	if f.wantStatus != "" && strings.ToLower(strings.TrimSpace(rec.Status)) != f.wantStatus {
		return false
	}
	if f.wantRunner != "" && strings.ToLower(strings.TrimSpace(rec.Runner)) != f.wantRunner {
		return false
	}
	if f.emptyModel {
		if strings.TrimSpace(rec.Model) != "" {
			return false
		}
	} else if f.wantModel != "" && strings.ToLower(strings.TrimSpace(rec.Model)) != f.wantModel {
		return false
	}
	if f.sinceUnix > 0 && rec.CreatedAt < f.sinceUnix {
		return false
	}
	if f.wantQuery != "" {
		q := f.wantQuery
		prStr := strconv.Itoa(rec.PRNumber)
		matched := strings.Contains(strings.ToLower(rec.Repo), q) ||
			strings.Contains(prStr, q) ||
			strings.Contains("#"+prStr, q) ||
			strings.Contains(strings.ToLower(rec.PRTitle), q) ||
			strings.Contains(strings.ToLower(rec.HeadSHA), q) ||
			strings.Contains(strings.ToLower(rec.BaseSHA), q) ||
			strings.Contains(strings.ToLower(rec.Mode), q) ||
			strings.Contains(strings.ToLower(rec.Status), q) ||
			strings.Contains(strings.ToLower(rec.Summary), q) ||
			strings.Contains(strings.ToLower(rec.Error), q) ||
			strings.Contains(strings.ToLower(rec.Runner), q) ||
			strings.Contains(strings.ToLower(rec.Provider), q) ||
			strings.Contains(strings.ToLower(rec.Model), q) ||
			strings.Contains(strings.ToLower(rec.Effort), q) ||
			strings.Contains(strings.ToLower(rec.TraceID), q)
		if !matched {
			return false
		}
	}
	return true
}

func (s *Store) forEachMatchingLocked(cf compiledListFilter, fn func(ReviewRecord)) error {
	var idSets [][][]byte
	if cf.wantRepo != "" {
		if ids, err := s.reviewsCol.FindByIndexValue("repo", cf.wantRepo); err == nil {
			idSets = append(idSets, ids)
		}
	}
	if cf.wantStatus != "" {
		if ids, err := s.reviewsCol.FindByIndexValue("status", cf.wantStatus); err == nil {
			idSets = append(idSets, ids)
		}
	}
	if cf.sinceUnix > 0 {
		if ids, _, err := s.reviewsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: cf.sinceUnix, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			idSets = append(idSets, ids)
		}
	}

	if len(idSets) > 0 {
		candidateIDs := intersectIDs(idSets)
		if len(candidateIDs) == 0 {
			return nil
		}
		reader, err := doccodec.NewReader(s.reviewsCol)
		if err != nil {
			return fmt.Errorf("autoreview: open reader: %w", err)
		}
		defer func() { _ = reader.Close() }()
		var buf []byte
		for _, id := range candidateIDs {
			raw, nextBuf, found, gErr := reader.GetIntoJSON(id, buf)
			buf = nextBuf
			if gErr != nil {
				if errors.Is(gErr, collections.ErrNotFound) {
					continue
				}
				return fmt.Errorf("autoreview: read record %q: %w", string(id), gErr)
			}
			if !found || len(raw) == 0 {
				continue
			}
			var rec ReviewRecord
			if dErr := decodeReviewRecordJSON(raw, &rec); dErr != nil {
				return fmt.Errorf("autoreview: decode record %q: %w", string(id), dErr)
			}
			if cf.matches(rec) {
				fn(rec)
			}
		}
		return nil
	}

	if err := doccodec.ForEachJSON(s.reviewsCol, 4096, func(id, raw []byte) error {
		var rec ReviewRecord
		if dErr := decodeReviewRecordJSON(raw, &rec); dErr != nil {
			return fmt.Errorf("autoreview: decode record %q: %w", string(id), dErr)
		}
		if cf.matches(rec) {
			fn(rec)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("autoreview: scan records: %w", err)
	}
	return nil
}

// ListPage returns a paginated slice of persisted ReviewRecords matching filter,
// sorted newest first, along with the total count of matching records before
// offset and limit are applied.
// Uses TreeDB secondary indexes on repo, status, and created_at when provided.
type sortableReviewRecord struct {
	rec       ReviewRecord
	createdAt time.Time
}

func reviewRecordBetter(a, b sortableReviewRecord) bool {
	if !a.createdAt.Equal(b.createdAt) {
		return a.createdAt.After(b.createdAt)
	}
	if a.rec.CreatedAt != b.rec.CreatedAt {
		return a.rec.CreatedAt > b.rec.CreatedAt
	}
	return a.rec.ID > b.rec.ID
}

func (s *Store) ListPage(filter ListFilter) ([]ReviewRecord, int, error) {
	if s == nil {
		return nil, 0, ErrStoreClosed
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.mgrMu != nil {
		s.mgrMu.RLock()
		defer s.mgrMu.RUnlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, 0, ErrStoreClosed
	}

	cf, err := compileListFilter(filter)
	if err != nil {
		return nil, 0, err
	}

	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	var items []sortableReviewRecord
	if err := s.forEachMatchingLocked(cf, func(rec ReviewRecord) {
		items = append(items, sortableReviewRecord{rec: rec, createdAt: recordCreatedTime(rec)})
	}); err != nil {
		return nil, 0, err
	}

	total := len(items)
	if offset >= total {
		return nil, total, nil
	}
	if len(items) > 1 {
		sort.Slice(items, func(i, j int) bool {
			return reviewRecordBetter(items[i], items[j])
		})
	}
	items = items[offset:]
	if filter.Limit > 0 && len(items) > filter.Limit {
		items = items[:filter.Limit]
	}
	if len(items) == 0 {
		return nil, total, nil
	}
	out := make([]ReviewRecord, len(items))
	for i := range items {
		out[i] = items[i].rec
	}
	return out, total, nil
}

// ReviewCounts aggregates status counts across matching auto-review records.
type ReviewCounts struct {
	Total         int `json:"total"`
	Running       int `json:"running"`
	Shadow        int `json:"shadow"`
	DryRun        int `json:"dry_run"`
	Completed     int `json:"completed"`
	Skipped       int `json:"skipped"`
	Failed        int `json:"failed"`
	TotalFindings int `json:"total_findings"`
}

// RunnerModelRollup aggregates reliability, finding yield, and token usage
// for one (runner, provider, model, effort) combination.
type RunnerModelRollup struct {
	Runner               string  `json:"runner"`
	Provider             string  `json:"provider,omitempty"`
	Model                string  `json:"model,omitempty"`
	Effort               string  `json:"effort,omitempty"`
	Total                int     `json:"total"`
	Running              int     `json:"running"`
	Completed            int     `json:"completed"`
	Shadow               int     `json:"shadow"`
	DryRun               int     `json:"dry_run"`
	Skipped              int     `json:"skipped"`
	Failed               int     `json:"failed"`
	Succeeded            int     `json:"succeeded"`
	SuccessRate          float64 `json:"success_rate"`
	UniquePRs            int     `json:"unique_prs"`
	TotalFindings        int     `json:"total_findings"`
	FindingsPerPR        float64 `json:"findings_per_pr"`
	TotalRemoved         int     `json:"total_removed"`
	TotalTurns           int     `json:"total_turns"`
	TotalToolCalls       int     `json:"total_tool_calls"`
	TotalFollowupRounds  int     `json:"total_followup_rounds"`
	TotalInputTokens     int64   `json:"total_input_tokens"`
	TotalOutputTokens    int64   `json:"total_output_tokens"`
	TotalCacheReadTokens int64   `json:"total_cache_read_tokens"`
	TotalReasoningTokens int64   `json:"total_reasoning_tokens"`
	AvgDurationMs        int64   `json:"avg_duration_ms"`
}

// ReviewSummary holds uncapped global counts and per-(runner,provider,model,effort)
// rollups computed over all records matching a ListFilter.
type ReviewSummary struct {
	Counts        ReviewCounts        `json:"counts"`
	ByRunnerModel []RunnerModelRollup `json:"by_runner_model"`
}

// Summarize computes uncapped counts and per-runner/per-model rollups across
// all matching ReviewRecords (ignoring filter.Limit and filter.Offset).
func (s *Store) Summarize(filter ListFilter) (ReviewSummary, error) {
	if s == nil {
		return ReviewSummary{}, ErrStoreClosed
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.mgrMu != nil {
		s.mgrMu.RLock()
		defer s.mgrMu.RUnlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ReviewSummary{}, ErrStoreClosed
	}

	cf, err := compileListFilter(filter)
	if err != nil {
		return ReviewSummary{}, err
	}

	type rollupKey struct {
		runner, provider, model, effort string
	}
	type prKey struct {
		repo string
		pr   int
	}
	type rollupAcc struct {
		rollup   RunnerModelRollup
		prs      map[prKey]struct{}
		durSum   int64
		durCount int64
	}

	var counts ReviewCounts
	groups := make(map[rollupKey]*rollupAcc)

	if err := s.forEachMatchingLocked(cf, func(rec ReviewRecord) {
		counts.Total++
		counts.TotalFindings += rec.FindingsCount
		switch rec.Status {
		case StatusRunning:
			counts.Running++
		case StatusShadow:
			counts.Shadow++
		case StatusDryRun:
			counts.DryRun++
		case StatusCompleted:
			counts.Completed++
		case StatusSkipped, StatusSkippedAlreadyPosted:
			counts.Skipped++
		case StatusFailed:
			counts.Failed++
		}

		rk := rollupKey{
			runner:   strings.ToLower(strings.TrimSpace(rec.Runner)),
			provider: strings.TrimSpace(rec.Provider),
			model:    strings.TrimSpace(rec.Model),
			effort:   strings.ToLower(strings.TrimSpace(rec.Effort)),
		}
		acc, ok := groups[rk]
		if !ok {
			acc = &rollupAcc{
				rollup: RunnerModelRollup{
					Runner:   rk.runner,
					Provider: rk.provider,
					Model:    rk.model,
					Effort:   rk.effort,
				},
				prs: make(map[prKey]struct{}),
			}
			groups[rk] = acc
		}
		r := &acc.rollup
		r.Total++
		r.TotalFindings += rec.FindingsCount
		r.TotalRemoved += rec.RemovedCount
		r.TotalTurns += rec.Turns
		r.TotalToolCalls += rec.ToolCalls
		r.TotalFollowupRounds += rec.FollowupRounds
		r.TotalInputTokens += rec.InputTokens
		r.TotalOutputTokens += rec.OutputTokens
		r.TotalCacheReadTokens += rec.CacheReadTokens
		r.TotalReasoningTokens += rec.ReasoningTokens
		if rec.PRNumber > 0 {
			acc.prs[prKey{repo: NormalizeRepoPattern(rec.Repo), pr: rec.PRNumber}] = struct{}{}
		}
		if rec.DurationMs > 0 {
			acc.durSum += rec.DurationMs
			acc.durCount++
		}
		switch rec.Status {
		case StatusRunning:
			r.Running++
		case StatusCompleted:
			r.Completed++
			r.Succeeded++
		case StatusShadow:
			r.Shadow++
			r.Succeeded++
		case StatusDryRun:
			r.DryRun++
			r.Succeeded++
		case StatusSkipped, StatusSkippedAlreadyPosted:
			r.Skipped++
		case StatusFailed:
			r.Failed++
		}
	}); err != nil {
		return ReviewSummary{}, err
	}

	rollups := make([]RunnerModelRollup, 0, len(groups))
	for _, acc := range groups {
		r := acc.rollup
		r.UniquePRs = len(acc.prs)
		if denom := r.Succeeded + r.Failed; denom > 0 {
			r.SuccessRate = float64(r.Succeeded) / float64(denom)
		}
		if r.UniquePRs > 0 {
			r.FindingsPerPR = float64(r.TotalFindings) / float64(r.UniquePRs)
		}
		if acc.durCount > 0 {
			r.AvgDurationMs = acc.durSum / acc.durCount
		}
		rollups = append(rollups, r)
	}
	sort.Slice(rollups, func(i, j int) bool {
		if rollups[i].Total != rollups[j].Total {
			return rollups[i].Total > rollups[j].Total
		}
		if rollups[i].Runner != rollups[j].Runner {
			return rollups[i].Runner < rollups[j].Runner
		}
		if rollups[i].Provider != rollups[j].Provider {
			return rollups[i].Provider < rollups[j].Provider
		}
		if rollups[i].Model != rollups[j].Model {
			return rollups[i].Model < rollups[j].Model
		}
		return rollups[i].Effort < rollups[j].Effort
	})
	return ReviewSummary{
		Counts:        counts,
		ByRunnerModel: rollups,
	}, nil
}

// EnsureSkipBefore persists a single auto_review_meta watermark record on first
// boot when skip_existing_before is unset, and returns the persisted watermark
// on all subsequent calls and restarts so pre-existing open PRs are never
// flooded on initial activation.
func (s *Store) EnsureSkipBefore(now time.Time) (time.Time, error) {
	if s == nil {
		return time.Time{}, ErrStoreClosed
	}
	if now.IsZero() {
		now = s.now()
	}
	now = now.UTC()

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		watermark time.Time
		needFlush bool
		err       error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		readExisting := func() (time.Time, bool, error) {
			raw, gErr := doccodec.GetJSON(s.metaCol, []byte(autoReviewMetaDocID))
			if gErr != nil {
				return time.Time{}, false, fmt.Errorf("autoreview: read meta watermark: %w", gErr)
			}
			if len(raw) == 0 {
				return time.Time{}, false, nil
			}
			var meta metaRecord
			if dErr := decodeMetaRecordJSON(raw, &meta); dErr != nil {
				return time.Time{}, false, fmt.Errorf("autoreview: decode meta watermark: %w", dErr)
			}
			parsed, pErr := parseMetaTimestamp(meta)
			if pErr != nil || parsed.IsZero() {
				return time.Time{}, false, fmt.Errorf("autoreview: parse meta watermark: %w", pErr)
			}
			return parsed.UTC(), true, nil
		}

		existing, found, rErr := readExisting()
		if rErr != nil {
			err = rErr
			return
		}
		if found {
			watermark = existing
			needFlush = !s.metaSynced
			return
		}

		meta := metaRecord{
			ID:                     autoReviewMetaDocID,
			SkipExistingBefore:     now.Format(time.RFC3339Nano),
			SkipExistingBeforeUnix: now.Unix(),
			CreatedAt:              now.Unix(),
			CreatedAtISO:           now.Format(time.RFC3339Nano),
		}
		payload, mErr := jsoncodec.Marshal(meta)
		if mErr != nil {
			err = fmt.Errorf("autoreview: encode meta watermark: %w", mErr)
			return
		}
		inserted, iErr := insertJSONIfAbsentWithRetry(s.metaCol, []byte(autoReviewMetaDocID), payload)
		if iErr != nil {
			err = fmt.Errorf("autoreview: persist meta watermark: %w", iErr)
			return
		}
		if inserted {
			watermark = now
			s.metaSynced = false
			needFlush = true
			return
		}
		// Another store handle won the insert; read and return its watermark.
		winner, ok, wErr := readExisting()
		if wErr != nil {
			err = wErr
			return
		}
		if !ok {
			err = errors.New("autoreview: meta watermark missing after concurrent insert")
			return
		}
		watermark = winner
		needFlush = true
	}()
	if err != nil {
		return time.Time{}, err
	}
	if needFlush {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			return time.Time{}, fmt.Errorf("autoreview: flush meta watermark: %w", fErr)
		}
		s.mu.Lock()
		s.metaSynced = true
		s.mu.Unlock()
	}
	return watermark, nil
}

func recordCreatedTime(rec ReviewRecord) time.Time {
	raw := strings.TrimSpace(rec.CreatedAtISO)
	if raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC()
		}
	}
	if rec.CreatedAt > 0 {
		return time.Unix(rec.CreatedAt, 0).UTC()
	}
	return time.Time{}
}

func recordReferenceTime(rec ReviewRecord) time.Time {
	for _, raw := range []string{rec.UpdatedAtISO, rec.CreatedAtISO} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC()
		}
	}
	if rec.UpdatedAt > 0 {
		return time.Unix(rec.UpdatedAt, 0).UTC()
	}
	if rec.CreatedAt > 0 {
		return time.Unix(rec.CreatedAt, 0).UTC()
	}
	return time.Time{}
}

func parseMetaTimestamp(meta metaRecord) (time.Time, error) {
	raw := strings.TrimSpace(meta.SkipExistingBefore)
	if raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UTC(), nil
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t.UTC(), nil
		}
	}
	if meta.SkipExistingBeforeUnix > 0 {
		return time.Unix(meta.SkipExistingBeforeUnix, 0).UTC(), nil
	}
	return time.Time{}, errors.New("empty watermark timestamp")
}

func intersectIDs(sets [][][]byte) [][]byte {
	if len(sets) == 0 {
		return nil
	}
	if len(sets) == 1 {
		return sets[0]
	}
	// Start from the smallest set for minimal map allocation.
	smallest := 0
	for i := 1; i < len(sets); i++ {
		if len(sets[i]) < len(sets[smallest]) {
			smallest = i
		}
	}
	if len(sets[smallest]) == 0 {
		return nil
	}
	counts := make(map[string]int, len(sets[smallest]))
	for _, id := range sets[smallest] {
		counts[string(id)] = 1
	}
	for i, set := range sets {
		if i == smallest {
			continue
		}
		seenInSet := make(map[string]struct{}, len(set))
		for _, id := range set {
			k := string(id)
			if _, ok := counts[k]; !ok {
				continue
			}
			if _, dup := seenInSet[k]; dup {
				continue
			}
			seenInSet[k] = struct{}{}
			counts[k]++
		}
	}
	want := len(sets)
	out := make([][]byte, 0, len(sets[smallest]))
	seenOut := make(map[string]struct{}, len(sets[smallest]))
	for _, id := range sets[smallest] {
		k := string(id)
		if counts[k] != want {
			continue
		}
		if _, dup := seenOut[k]; dup {
			continue
		}
		seenOut[k] = struct{}{}
		out = append(out, bytes.Clone(id))
	}
	return out
}

func decodeReviewFindingJSON(data []byte, out *ReviewFinding) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "line":
			out.Line, err = jsoncodec.Int(val, dt)
		case "end_line":
			out.EndLine, err = jsoncodec.Int(val, dt)
		case "severity":
			out.Severity, err = jsoncodec.String(val, dt, &scratch)
		case "category":
			out.Category, err = jsoncodec.String(val, dt, &scratch)
		case "title":
			out.Title, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			out.Body, err = jsoncodec.String(val, dt, &scratch)
		case "suggestion":
			out.Suggestion, err = jsoncodec.String(val, dt, &scratch)
		case "in_diff_hunk":
			out.InDiffHunk, err = jsoncodec.Bool(val, dt)
		case "finding_kind":
			out.FindingKind, err = jsoncodec.String(val, dt, &scratch)
		case "epistemic":
			out.Epistemic, err = jsoncodec.String(val, dt, &scratch)
		case "blast_radius":
			out.BlastRadius, err = jsoncodec.String(val, dt, &scratch)
		case "evidence":
			if dt == jsonparser.Null {
				out.Evidence = nil
			} else if dt == jsonparser.Array {
				var refs []EvidenceRef
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected evidence object, got %s", elemType)
					}
					var ref EvidenceRef
					if rErr := decodeEvidenceRefJSON(elem, &ref); rErr != nil {
						return rErr
					}
					refs = append(refs, ref)
					return nil
				})
				if err == nil {
					out.Evidence = refs
				}
			} else {
				err = fmt.Errorf("expected evidence array, got %s", dt)
			}
		case "test_spec":
			if dt == jsonparser.Null {
				out.TestSpec = nil
			} else if dt == jsonparser.Object {
				var spec MissingTestSpec
				err = decodeMissingTestSpecJSON(val, &spec)
				if err == nil {
					out.TestSpec = normalizeMissingTestSpec(&spec)
				}
			} else {
				err = fmt.Errorf("expected test_spec object, got %s", dt)
			}
		}
		return err
	})
}

func decodeReviewRecordJSON(data []byte, out *ReviewRecord) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "pr_number":
			out.PRNumber, err = jsoncodec.Int(val, dt)
		case "head_sha":
			out.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
		case "base_sha":
			out.BaseSHA, err = jsoncodec.String(val, dt, &scratch)
		case "base_ref":
			out.BaseRef, err = jsoncodec.String(val, dt, &scratch)
		case "pr_title":
			out.PRTitle, err = jsoncodec.String(val, dt, &scratch)
		case "pr_author":
			out.PRAuthor, err = jsoncodec.String(val, dt, &scratch)
		case "pr_url":
			out.PRURL, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "claim_token":
			out.ClaimToken, err = jsoncodec.String(val, dt, &scratch)
		case "runner":
			out.Runner, err = jsoncodec.String(val, dt, &scratch)
		case "provider":
			out.Provider, err = jsoncodec.String(val, dt, &scratch)
		case "model":
			out.Model, err = jsoncodec.String(val, dt, &scratch)
		case "effort":
			out.Effort, err = jsoncodec.String(val, dt, &scratch)
		case "followup_rounds":
			out.FollowupRounds, err = jsoncodec.Int(val, dt)
		case "turns":
			out.Turns, err = jsoncodec.Int(val, dt)
		case "tool_calls":
			out.ToolCalls, err = jsoncodec.Int(val, dt)
		case "findings_count":
			out.FindingsCount, err = jsoncodec.Int(val, dt)
		case "inline_count":
			out.InlineCount, err = jsoncodec.Int(val, dt)
		case "removed_count":
			out.RemovedCount, err = jsoncodec.Int(val, dt)
		case "findings":
			if dt == jsonparser.Null {
				out.Findings = nil
			} else if dt == jsonparser.Array {
				var findings []ReviewFinding
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected finding object, got %s", elemType)
					}
					var f ReviewFinding
					if fErr := decodeReviewFindingJSON(elem, &f); fErr != nil {
						return fErr
					}
					findings = append(findings, f)
					return nil
				})
				if err == nil {
					out.Findings = findings
				}
			} else {
				err = fmt.Errorf("expected findings array, got %s", dt)
			}
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "report_markdown":
			out.ReportMarkdown, err = jsoncodec.String(val, dt, &scratch)
		case "posted_url":
			out.PostedURL, err = jsoncodec.String(val, dt, &scratch)
		case "github_review_id":
			out.GitHubReviewID, err = jsoncodec.Int64(val, dt)
		case "github_comment_id":
			out.GitHubCommentID, err = jsoncodec.Int64(val, dt)
		case "input_tokens":
			out.InputTokens, err = jsoncodec.Int64(val, dt)
		case "output_tokens":
			out.OutputTokens, err = jsoncodec.Int64(val, dt)
		case "cache_read_tokens":
			out.CacheReadTokens, err = jsoncodec.Int64(val, dt)
		case "reasoning_tokens":
			out.ReasoningTokens, err = jsoncodec.Int64(val, dt)
		case "duration_ms":
			out.DurationMs, err = jsoncodec.Int64(val, dt)
		case "trace_id":
			out.TraceID, err = jsoncodec.String(val, dt, &scratch)
		case "error":
			out.Error, err = jsoncodec.String(val, dt, &scratch)
		case "stale_reclaimed":
			out.StaleReclaimed, err = jsoncodec.Bool(val, dt)
		case "retry_count":
			out.RetryCount, err = jsoncodec.Int(val, dt)
		case "retry_after":
			out.RetryAfter, err = jsoncodec.Int64(val, dt)
		case "metadata_failure_streak":
			out.MetadataFailureStreak, err = jsoncodec.Int(val, dt)
		case "consumed_force_enqueue_seq":
			out.ConsumedForceEnqueueSeq, err = jsoncodec.Uint64(val, dt)
		case "created_at":
			out.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "created_at_iso":
			out.CreatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "updated_at":
			out.UpdatedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at_iso":
			out.UpdatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "completed_at":
			out.CompletedAt, err = jsoncodec.Int64(val, dt)
		case "completed_at_iso":
			out.CompletedAtISO, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func decodeMetaRecordJSON(data []byte, out *metaRecord) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, &scratch)
		case "skip_existing_before":
			out.SkipExistingBefore, err = jsoncodec.String(val, dt, &scratch)
		case "skip_existing_before_unix":
			out.SkipExistingBeforeUnix, err = jsoncodec.Int64(val, dt)
		case "created_at":
			out.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "created_at_iso":
			out.CreatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}
