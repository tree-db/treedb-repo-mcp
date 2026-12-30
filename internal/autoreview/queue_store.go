package autoreview

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// ErrQueueItemNotFound is returned when a queue control mutation targets an
// item ID that does not exist in auto_review_queue.
var ErrQueueItemNotFound = errors.New("autoreview: queue item not found")

// ErrQueueSeqExhausted is returned when a queue sequence counter reaches
// math.MaxUint64 and cannot be incremented without wrapping.
var ErrQueueSeqExhausted = errors.New("autoreview: queue sequence exhausted")

// ErrQueueSyncIndeterminate indicates a queue mutation was applied to the store
// buffer before SyncDurable failed, so a subsequent flush may commit it (atomic
// CollectionManager rollback on flush failure is tracked upstream in #1093).
var ErrQueueSyncIndeterminate = errors.New("autoreview: queue durability sync indeterminate")

// ErrQueueOwnershipMismatch indicates a conditional queue store mutation failed
// because the persisted row's presence or EnqueueSeq no longer matches the
// caller's observed ownership under the shared store write lock.
var ErrQueueOwnershipMismatch = errors.New("autoreview: queue item ownership mismatch")

func checkedNextSeq(cur uint64, name string) (uint64, error) {
	if cur == math.MaxUint64 {
		return 0, fmt.Errorf("%w (%s)", ErrQueueSeqExhausted, name)
	}
	return cur + 1, nil
}

// QueueItem persists one queued PR auto-review candidate natively inside
// TreeDB's auto_review_queue collection. PRBody is intentionally omitted so
// queue documents stay compact and is refetched/hydrated on claim if empty.
type QueueItem struct {
	ID                    string         `json:"id"`
	Repo                  string         `json:"repo"`
	PRNumber              int            `json:"pr_number"`
	HeadSHA               string         `json:"head_sha"`
	BaseSHA               string         `json:"base_sha,omitempty"`
	BaseRef               string         `json:"base_ref,omitempty"`
	PRTitle               string         `json:"pr_title,omitempty"`
	PRAuthor              string         `json:"pr_author,omitempty"`
	PRURL                 string         `json:"pr_url,omitempty"`
	IsDraft               bool           `json:"is_draft,omitempty"`
	IsBot                 bool           `json:"is_bot,omitempty"`
	PRCreatedAt           int64          `json:"pr_created_at,omitempty"`
	PRUpdatedAt           int64          `json:"pr_updated_at,omitempty"`
	Mode                  string         `json:"mode,omitempty"`
	Force                 bool           `json:"force,omitempty"`
	ForceRetryFailed      bool           `json:"force_retry_failed,omitempty"`
	PreClaimRetries       int            `json:"pre_claim_retries,omitempty"`
	MetadataFailureStreak int            `json:"metadata_failure_streak,omitempty"`
	IsPersistedRetry      bool           `json:"is_persisted_retry,omitempty"`
	Priority              ReviewPriority `json:"priority"`
	PriorityOverride      bool           `json:"priority_override,omitempty"`
	PinnedTop             bool           `json:"pinned_top,omitempty"`
	PinSeq                uint64         `json:"pin_seq,omitempty"`
	EnqueueSeq            uint64         `json:"enqueue_seq"`
	Source                string         `json:"source,omitempty"`
	EnqueuedAt            int64          `json:"enqueued_at"`
	UpdatedAt             int64          `json:"updated_at"`
	DeferredUntil         int64          `json:"deferred_until,omitempty"`
}

// QueueMeta persists durable auto-review queue control state and monotonic
// sequence high-water marks under autoReviewQueueMetaDocID inside
// ColAutoReviewMeta (never under autoReviewMetaDocID).
type QueueMeta struct {
	ID         string `json:"id"`
	Paused     bool   `json:"paused,omitempty"`
	EnqueueSeq uint64 `json:"enqueue_seq,omitempty"`
	PinSeq     uint64 `json:"pin_seq,omitempty"`
	UpdatedAt  int64  `json:"updated_at,omitempty"`
}

func normalizeReviewPriority(p ReviewPriority) (ReviewPriority, error) {
	norm := ReviewPriority(strings.ToLower(strings.TrimSpace(string(p))))
	switch norm {
	case ReviewPriorityHigh, ReviewPriorityNormal, ReviewPriorityLow:
		return norm, nil
	default:
		return "", fmt.Errorf("autoreview: invalid priority %q", p)
	}
}

func queuePriorityRank(p ReviewPriority) int {
	switch ReviewPriority(strings.ToLower(strings.TrimSpace(string(p)))) {
	case ReviewPriorityHigh:
		return 0
	case ReviewPriorityNormal:
		return 1
	case ReviewPriorityLow:
		return 2
	default:
		return 1
	}
}

// SortQueueItems sorts items in deterministic dispatch order:
//  1. PinnedTop (true before false); if both pinned, PinSeq DESC (LIFO so latest boost is #1)
//  2. Priority tier: high (0) < normal (1) < low (2)
//  3. EnqueueSeq ASC (FIFO within tier), tie-break ID ASC
func SortQueueItems(items []QueueItem) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.PinnedTop != b.PinnedTop {
			return a.PinnedTop
		}
		if a.PinnedTop && a.PinSeq != b.PinSeq {
			return a.PinSeq > b.PinSeq
		}
		ra, rb := queuePriorityRank(a.Priority), queuePriorityRank(b.Priority)
		if ra != rb {
			return ra < rb
		}
		if a.EnqueueSeq != b.EnqueueSeq {
			return a.EnqueueSeq < b.EnqueueSeq
		}
		return a.ID < b.ID
	})
}

func validateAndNormalizeQueueItem(item QueueItem, nowUnix int64) (QueueItem, error) {
	item.ID = strings.TrimSpace(item.ID)
	if item.ID == "" {
		return QueueItem{}, errors.New("autoreview: queue item id is required")
	}
	normRepo := NormalizeRepoPattern(item.Repo)
	if normRepo == "" {
		return QueueItem{}, errors.New("autoreview: repo is required")
	}
	if _, err := config.ValidateGitHubRepoSlug(normRepo); err != nil {
		return QueueItem{}, fmt.Errorf("autoreview: invalid repo %q: %w", item.Repo, err)
	}
	item.Repo = normRepo
	if item.PRNumber <= 0 {
		return QueueItem{}, fmt.Errorf("autoreview: pr_number must be > 0, got %d", item.PRNumber)
	}
	headSHA, err := normalizeCommitSHA("head_sha", item.HeadSHA)
	if err != nil {
		return QueueItem{}, err
	}
	item.HeadSHA = headSHA
	if trimmedBase := strings.TrimSpace(item.BaseSHA); trimmedBase != "" {
		baseSHA, bErr := normalizeCommitSHA("base_sha", trimmedBase)
		if bErr != nil {
			return QueueItem{}, bErr
		}
		item.BaseSHA = baseSHA
	} else {
		item.BaseSHA = ""
	}
	expectedID := ReviewRecordID(item.Repo, item.PRNumber, item.HeadSHA)
	if item.ID != expectedID {
		return QueueItem{}, fmt.Errorf("autoreview: queue item id %q does not match expected %q", item.ID, expectedID)
	}
	prio, err := normalizeReviewPriority(item.Priority)
	if err != nil {
		return QueueItem{}, err
	}
	item.Priority = prio
	item.BaseRef = strings.TrimSpace(item.BaseRef)
	item.PRTitle = strings.TrimSpace(item.PRTitle)
	item.PRAuthor = strings.TrimSpace(item.PRAuthor)
	item.PRURL = strings.TrimSpace(item.PRURL)
	item.Mode = strings.ToLower(strings.TrimSpace(item.Mode))
	item.Source = strings.ToLower(strings.TrimSpace(item.Source))
	if item.PreClaimRetries < 0 {
		return QueueItem{}, fmt.Errorf("autoreview: pre_claim_retries must be >= 0, got %d", item.PreClaimRetries)
	}
	if item.MetadataFailureStreak < 0 {
		return QueueItem{}, fmt.Errorf("autoreview: metadata_failure_streak must be >= 0, got %d", item.MetadataFailureStreak)
	}
	if item.EnqueuedAt < 0 {
		return QueueItem{}, fmt.Errorf("autoreview: enqueued_at must be >= 0, got %d", item.EnqueuedAt)
	}
	if item.EnqueuedAt == 0 {
		item.EnqueuedAt = nowUnix
	}
	if item.UpdatedAt < 0 {
		return QueueItem{}, fmt.Errorf("autoreview: updated_at must be >= 0, got %d", item.UpdatedAt)
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = nowUnix
	}
	if item.DeferredUntil < 0 {
		return QueueItem{}, fmt.Errorf("autoreview: deferred_until must be >= 0, got %d", item.DeferredUntil)
	}
	return item, nil
}

func (s *Store) readQueueMetaLocked() (QueueMeta, bool, error) {
	raw, err := doccodec.GetJSON(s.metaCol, []byte(autoReviewQueueMetaDocID))
	if err != nil {
		return QueueMeta{}, false, fmt.Errorf("autoreview: read queue meta: %w", err)
	}
	if len(raw) == 0 {
		return QueueMeta{ID: autoReviewQueueMetaDocID}, false, nil
	}
	var meta QueueMeta
	if dErr := decodeQueueMetaJSON(raw, &meta); dErr != nil {
		return QueueMeta{}, false, fmt.Errorf("autoreview: decode queue meta: %w", dErr)
	}
	meta.ID = autoReviewQueueMetaDocID
	return meta, true, nil
}

func (s *Store) writeQueueMetaLocked(meta QueueMeta) error {
	meta.ID = autoReviewQueueMetaDocID
	payload, err := jsoncodec.Marshal(meta)
	if err != nil {
		return fmt.Errorf("autoreview: encode queue meta: %w", err)
	}
	if err := upsertJSONWithRetry(s.metaCol, []byte(autoReviewQueueMetaDocID), payload); err != nil {
		return fmt.Errorf("autoreview: persist queue meta: %w", err)
	}
	return nil
}

func (s *Store) bumpQueueMetaSeqsLocked(enqSeq, pinSeq uint64, nowUnix int64) error {
	if enqSeq == 0 && pinSeq == 0 {
		return nil
	}
	meta, _, err := s.readQueueMetaLocked()
	if err != nil {
		return err
	}
	bump := false
	if enqSeq > meta.EnqueueSeq {
		meta.EnqueueSeq = enqSeq
		bump = true
	}
	if pinSeq > meta.PinSeq {
		meta.PinSeq = pinSeq
		bump = true
	}
	if !bump {
		return nil
	}
	meta.UpdatedAt = nowUnix
	if wErr := s.writeQueueMetaLocked(meta); wErr != nil {
		s.queueSeqReconciled = false
		return wErr
	}
	return nil
}

func extractRawQueueSeqs(raw []byte) (uint64, uint64) {
	var enq, pin uint64
	if val, dt, _, err := jsonparser.Get(raw, "enqueue_seq"); err == nil && dt == jsonparser.Number {
		if u, pErr := strconv.ParseUint(strings.TrimSpace(string(val)), 10, 64); pErr == nil {
			enq = u
		}
	}
	if val, dt, _, err := jsonparser.Get(raw, "pin_seq"); err == nil && dt == jsonparser.Number {
		if u, pErr := strconv.ParseUint(strings.TrimSpace(string(val)), 10, 64); pErr == nil {
			pin = u
		}
	}
	return enq, pin
}

// reconcileQueueMetaLocked ensures meta.EnqueueSeq and meta.PinSeq are at least
// as large as any existing item persisted in auto_review_queue. Callers must
// hold lockWriteHoldingClose().
func (s *Store) reconcileQueueMetaLocked() (QueueMeta, bool, error) {
	meta, found, err := s.readQueueMetaLocked()
	if err != nil {
		return QueueMeta{}, false, err
	}
	if s.queueSeqReconciled {
		return meta, found, nil
	}
	var maxEnq, maxPin uint64
	scanErr := doccodec.ForEachJSON(s.queueCol, 4096, func(_, raw []byte) error {
		var it QueueItem
		if dErr := decodeQueueItemJSON(raw, &it); dErr != nil {
			// Isolate undecodable queue rows so one corrupt document never blocks
			// sequence allocation for healthy items; still extract uint64 seq
			// high-water marks best-effort when present.
			enq, pin := extractRawQueueSeqs(raw)
			if enq > maxEnq {
				maxEnq = enq
			}
			if pin > maxPin {
				maxPin = pin
			}
			return nil
		}
		if it.EnqueueSeq > maxEnq {
			maxEnq = it.EnqueueSeq
		}
		if it.PinSeq > maxPin {
			maxPin = it.PinSeq
		}
		return nil
	})
	if scanErr != nil {
		return QueueMeta{}, false, scanErr
	}
	raised := false
	if maxEnq > meta.EnqueueSeq {
		meta.EnqueueSeq = maxEnq
		raised = true
	}
	if maxPin > meta.PinSeq {
		meta.PinSeq = maxPin
		raised = true
	}
	if !raised {
		s.queueSeqReconciled = true
	}
	return meta, found, nil
}

func (s *Store) resetQueueSeqReconciled() {
	s.mu.Lock()
	s.queueSeqReconciled = false
	s.mu.Unlock()
}

// QueueUpsertOptions controls optional sequence allocation and optimistic
// sequence ownership verification during UpsertQueueItemWithOptions.
type QueueUpsertOptions struct {
	// AllocateEnqueueSeq allocates a fresh monotonic EnqueueSeq under the
	// store write lock and persists queue metadata + queue item in one flush.
	AllocateEnqueueSeq bool
	// AllocatePinSeq allocates a fresh monotonic PinSeq under the store write
	// lock, sets PinnedTop=true, and persists queue metadata + queue item in one flush.
	AllocatePinSeq bool
	// OnlyIfSeqNotNewer skips overwriting (returning written=false, err=nil)
	// when an existing row has EnqueueSeq > item.EnqueueSeq (for item.EnqueueSeq > 0).
	OnlyIfSeqNotNewer bool
	// RequireAbsent requires that no row currently exists for item.ID under
	// the shared store write lock; otherwise returns ErrQueueOwnershipMismatch.
	RequireAbsent bool
	// RequireExpectedSeq requires that a row currently exists for item.ID with
	// EnqueueSeq == ExpectedSeq under the shared store write lock; otherwise
	// returns ErrQueueOwnershipMismatch.
	RequireExpectedSeq bool
	ExpectedSeq        uint64
	// RequireUnchanged, when non-nil, requires that a row currently exists for
	// item.ID and matches *RequireUnchanged field-for-field under the shared
	// store write lock (catching concurrent pin/priority/flag updates that do
	// not advance EnqueueSeq); otherwise returns ErrQueueOwnershipMismatch.
	RequireUnchanged *QueueItem
}

// UpsertQueueItem validates, normalizes, and durably persists item inside
// auto_review_queue. If item carries EnqueueSeq or PinSeq higher than the
// persisted high-water marks in auto_review_queue_meta, those marks are
// advanced before writing the item so sequence allocation never regresses.
func (s *Store) UpsertQueueItem(item QueueItem) (QueueItem, error) {
	persisted, _, err := s.UpsertQueueItemWithOptions(item, QueueUpsertOptions{})
	return persisted, err
}

// UpsertQueueItemWithOptions validates, normalizes, and durably persists item
// inside auto_review_queue with optional single-flush EnqueueSeq allocation and
// optimistic sequence ownership checking under the store write lock.
func (s *Store) UpsertQueueItemWithOptions(item QueueItem, opts QueueUpsertOptions) (QueueItem, bool, error) {
	if s == nil {
		return QueueItem{}, false, ErrStoreClosed
	}
	if opts.RequireAbsent && (opts.RequireExpectedSeq || opts.RequireUnchanged != nil) {
		return QueueItem{}, false, errors.New("autoreview: RequireAbsent is mutually exclusive with RequireExpectedSeq/RequireUnchanged")
	}
	nowUnix := s.now().Unix()
	norm, err := validateAndNormalizeQueueItem(item, nowUnix)
	if err != nil {
		return QueueItem{}, false, err
	}
	var payload []byte
	if !opts.AllocateEnqueueSeq && !opts.AllocatePinSeq {
		payload, err = jsoncodec.Marshal(norm)
		if err != nil {
			return QueueItem{}, false, fmt.Errorf("autoreview: encode queue item %q: %w", norm.ID, err)
		}
	}

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		needFlush bool
		written   bool
		result    QueueItem
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		maxEnq, maxPin := norm.EnqueueSeq, norm.PinSeq
		existingRaw, gErr := doccodec.GetJSON(s.queueCol, []byte(norm.ID))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read existing queue item %q: %w", norm.ID, gErr)
			return
		}
		if len(existingRaw) > 0 {
			if opts.RequireAbsent {
				err = fmt.Errorf("%w: id=%s already exists", ErrQueueOwnershipMismatch, norm.ID)
				return
			}
			var prev QueueItem
			if dErr := decodeQueueItemJSON(existingRaw, &prev); dErr != nil {
				err = fmt.Errorf("autoreview: decode existing queue item %q: %w", norm.ID, dErr)
				return
			}
			if opts.RequireExpectedSeq && prev.EnqueueSeq != opts.ExpectedSeq {
				err = fmt.Errorf("%w: id=%s got_seq=%d want_seq=%d", ErrQueueOwnershipMismatch, norm.ID, prev.EnqueueSeq, opts.ExpectedSeq)
				return
			}
			if opts.RequireUnchanged != nil && prev != *opts.RequireUnchanged {
				err = fmt.Errorf("%w: id=%s row modified concurrently", ErrQueueOwnershipMismatch, norm.ID)
				return
			}
			if opts.OnlyIfSeqNotNewer && norm.EnqueueSeq > 0 && prev.EnqueueSeq > norm.EnqueueSeq {
				result = prev
				return
			}
			if prev.EnqueueSeq > maxEnq {
				maxEnq = prev.EnqueueSeq
			}
			if prev.PinSeq > maxPin {
				maxPin = prev.PinSeq
			}
		} else if opts.RequireExpectedSeq || opts.RequireUnchanged != nil {
			err = fmt.Errorf("%w: id=%s missing row want_seq=%d", ErrQueueOwnershipMismatch, norm.ID, opts.ExpectedSeq)
			return
		}
		if opts.AllocateEnqueueSeq || opts.AllocatePinSeq {
			meta, _, rErr := s.reconcileQueueMetaLocked()
			if rErr != nil {
				err = rErr
				return
			}
			if maxEnq > meta.EnqueueSeq {
				meta.EnqueueSeq = maxEnq
			}
			if maxPin > meta.PinSeq {
				meta.PinSeq = maxPin
			}
			if opts.AllocateEnqueueSeq {
				nextSeq, seqErr := checkedNextSeq(meta.EnqueueSeq, "enqueue_seq")
				if seqErr != nil {
					err = seqErr
					return
				}
				norm.EnqueueSeq = nextSeq
				meta.EnqueueSeq = nextSeq
			}
			if opts.AllocatePinSeq {
				nextPin, pinErr := checkedNextSeq(meta.PinSeq, "pin_seq")
				if pinErr != nil {
					err = pinErr
					return
				}
				norm.PinnedTop = true
				norm.PinSeq = nextPin
				meta.PinSeq = nextPin
			}
			meta.UpdatedAt = nowUnix
			p, mErr := jsoncodec.Marshal(norm)
			if mErr != nil {
				err = fmt.Errorf("autoreview: encode queue item %q: %w", norm.ID, mErr)
				return
			}
			payload = p
			if wErr := s.writeQueueMetaLocked(meta); wErr != nil {
				s.queueSeqReconciled = false
				err = wErr
				return
			}
			s.queueSeqReconciled = true
		} else if bErr := s.bumpQueueMetaSeqsLocked(maxEnq, maxPin, nowUnix); bErr != nil {
			err = bErr
			return
		}
		if uErr := upsertJSONWithRetry(s.queueCol, []byte(norm.ID), payload); uErr != nil {
			err = fmt.Errorf("autoreview: persist queue item %q: %w", norm.ID, uErr)
			return
		}
		result = norm
		written = true
		needFlush = true
	}()
	if err != nil {
		return QueueItem{}, false, err
	}
	if needFlush {
		if fErr := s.flushHoldingCloseRLock(); fErr != nil {
			s.resetQueueSeqReconciled()
			// Consumer-side compensating rollback on SyncDurable failure is
			// intentionally omitted per AGENTS.md; atomic CollectionManager
			// mutate/sync/rollback belongs upstream in tree-db/treedb (#1093).
			return QueueItem{}, false, fmt.Errorf("%w: flush queue item %q: %w", ErrQueueSyncIndeterminate, norm.ID, fErr)
		}
	}
	return result, written, nil
}

// GetQueueItem retrieves one persisted QueueItem by ID.
func (s *Store) GetQueueItem(id string) (QueueItem, bool, error) {
	if s == nil {
		return QueueItem{}, false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return QueueItem{}, false, nil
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
		return QueueItem{}, false, ErrStoreClosed
	}
	raw, err := doccodec.GetJSON(s.queueCol, []byte(id))
	if err != nil {
		return QueueItem{}, false, fmt.Errorf("autoreview: get queue item %q: %w", id, err)
	}
	if len(raw) == 0 {
		return QueueItem{}, false, nil
	}
	var item QueueItem
	if err := decodeQueueItemJSON(raw, &item); err != nil {
		return QueueItem{}, false, fmt.Errorf("autoreview: decode queue item %q: %w", id, err)
	}
	return item, true, nil
}

// DeleteQueueItem removes id from auto_review_queue if present.
// Returns (false, nil) when id is empty or absent.
func (s *Store) DeleteQueueItem(id string) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		deleted bool
		err     error
	)
	nowUnix := s.now().Unix()
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		existing, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read queue item %q before delete: %w", id, gErr)
			return
		}
		if len(existing) == 0 {
			return
		}
		var prev QueueItem
		if dErr := decodeQueueItemJSON(existing, &prev); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q before delete: %w", id, dErr)
			return
		}
		if bErr := s.bumpQueueMetaSeqsLocked(prev.EnqueueSeq, prev.PinSeq, nowUnix); bErr != nil {
			err = bErr
			return
		}
		if dErr := deleteDocumentWithRetry(s.queueCol, []byte(id)); dErr != nil {
			err = fmt.Errorf("autoreview: delete queue item %q: %w", id, dErr)
			return
		}
		deleted = true
	}()
	if err != nil {
		return false, err
	}
	// Always establish durability even when already absent in memory so retries
	// across the same, concurrent, or reattached Store handles cannot report
	// durable absence after a failed prior flush.
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return false, fmt.Errorf("autoreview: flush delete queue item %q: %w", id, fErr)
	}
	return deleted, nil
}

// DeletePersistedRetryQueueItemIfMatch atomically deletes a persisted retry
// queue row only when IsPersistedRetry is true and (if expectedSeq > 0)
// EnqueueSeq matches expectedSeq under the store write lock.
func (s *Store) DeletePersistedRetryQueueItemIfMatch(id string, expectedSeq uint64) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		deleted bool
		err     error
	)
	nowUnix := s.now().Unix()
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		existing, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read queue item %q before conditional retry delete: %w", id, gErr)
			return
		}
		if len(existing) == 0 {
			return
		}
		var prev QueueItem
		if dErr := decodeQueueItemJSON(existing, &prev); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q before conditional retry delete: %w", id, dErr)
			return
		}
		if !prev.IsPersistedRetry || (expectedSeq > 0 && prev.EnqueueSeq != expectedSeq) {
			return
		}
		if bErr := s.bumpQueueMetaSeqsLocked(prev.EnqueueSeq, prev.PinSeq, nowUnix); bErr != nil {
			err = bErr
			return
		}
		if dErr := deleteDocumentWithRetry(s.queueCol, []byte(id)); dErr != nil {
			err = fmt.Errorf("autoreview: conditional delete retry queue item %q: %w", id, dErr)
			return
		}
		deleted = true
	}()
	if err != nil {
		return false, err
	}
	if !deleted {
		return false, nil
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return false, fmt.Errorf("autoreview: flush conditional delete retry queue item %q: %w", id, fErr)
	}
	return true, nil
}

// DeleteQueueItemIfSeqMatch atomically deletes a queue row only when
// (expectedSeq == 0 || EnqueueSeq == expectedSeq) under the shared store write
// lock, preventing stale workers from removing a newer enqueue persisted via
// another Store handle attached to the same CollectionManager.
func (s *Store) DeleteQueueItemIfSeqMatch(id string, expectedSeq uint64) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		deleted bool
		err     error
	)
	nowUnix := s.now().Unix()
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		existing, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read queue item %q before conditional delete: %w", id, gErr)
			return
		}
		if len(existing) == 0 {
			return
		}
		var prev QueueItem
		if dErr := decodeQueueItemJSON(existing, &prev); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q before conditional delete: %w", id, dErr)
			return
		}
		if expectedSeq > 0 && prev.EnqueueSeq != expectedSeq {
			return
		}
		if bErr := s.bumpQueueMetaSeqsLocked(prev.EnqueueSeq, prev.PinSeq, nowUnix); bErr != nil {
			err = bErr
			return
		}
		if dErr := deleteDocumentWithRetry(s.queueCol, []byte(id)); dErr != nil {
			err = fmt.Errorf("autoreview: conditional delete queue item %q: %w", id, dErr)
			return
		}
		deleted = true
	}()
	if err != nil {
		return false, err
	}
	if !deleted {
		return false, nil
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return false, fmt.Errorf("autoreview: flush conditional delete queue item %q: %w", id, fErr)
	}
	return true, nil
}

// DeleteQueueItemIfSeqExact atomically deletes a queue row only when
// prev.EnqueueSeq == expectedSeq (including expectedSeq == 0) under the shared
// store write lock. If the row exists with a different EnqueueSeq, it leaves
// the row untouched and returns (false, ErrQueueOwnershipMismatch). If the row
// is already absent, it flushes durability and returns (false, nil).
func (s *Store) DeleteQueueItemIfSeqExact(id string, expectedSeq uint64) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		deleted bool
		err     error
	)
	nowUnix := s.now().Unix()
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		existing, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read queue item %q before exact delete: %w", id, gErr)
			return
		}
		if len(existing) == 0 {
			return
		}
		var prev QueueItem
		if dErr := decodeQueueItemJSON(existing, &prev); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q before exact delete: %w", id, dErr)
			return
		}
		if prev.EnqueueSeq != expectedSeq {
			err = fmt.Errorf("%w: id=%s got_seq=%d want_seq=%d", ErrQueueOwnershipMismatch, id, prev.EnqueueSeq, expectedSeq)
			return
		}
		if bErr := s.bumpQueueMetaSeqsLocked(prev.EnqueueSeq, prev.PinSeq, nowUnix); bErr != nil {
			err = bErr
			return
		}
		if dErr := deleteDocumentWithRetry(s.queueCol, []byte(id)); dErr != nil {
			err = fmt.Errorf("autoreview: exact delete queue item %q: %w", id, dErr)
			return
		}
		deleted = true
	}()
	if err != nil {
		return false, err
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return false, fmt.Errorf("autoreview: flush exact delete queue item %q: %w", id, fErr)
	}
	return deleted, nil
}

// DeleteQueueItemIfInvalid atomically re-reads id under the shared store write
// lock and deletes it only if the stored JSON cannot be decoded or
// isInvalid(current) returns true. If the row is absent or has been replaced
// with a valid QueueItem by another Store handle, it leaves the row untouched
// and returns (false, nil).
func (s *Store) DeleteQueueItemIfInvalid(id string, isInvalid func(QueueItem) bool) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		deleted bool
		err     error
	)
	nowUnix := s.now().Unix()
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		existing, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read queue item %q before invalid delete: %w", id, gErr)
			return
		}
		if len(existing) == 0 {
			return
		}
		var prev QueueItem
		if dErr := decodeQueueItemJSON(existing, &prev); dErr == nil {
			if isInvalid == nil || !isInvalid(prev) {
				return
			}
			if bErr := s.bumpQueueMetaSeqsLocked(prev.EnqueueSeq, prev.PinSeq, nowUnix); bErr != nil {
				err = bErr
				return
			}
		} else {
			enq, pin := extractRawQueueSeqs(existing)
			if bErr := s.bumpQueueMetaSeqsLocked(enq, pin, nowUnix); bErr != nil {
				err = bErr
				return
			}
		}
		if dErr := deleteDocumentWithRetry(s.queueCol, []byte(id)); dErr != nil {
			err = fmt.Errorf("autoreview: delete invalid queue item %q: %w", id, dErr)
			return
		}
		deleted = true
	}()
	if err != nil {
		return false, err
	}
	if !deleted {
		return false, nil
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return false, fmt.Errorf("autoreview: flush invalid queue item delete %q: %w", id, fErr)
	}
	return true, nil
}

// verifyQueueItemSeqLocked requires id to currently exist in auto_review_queue
// with EnqueueSeq == expectedSeq. Callers must hold lockWriteHoldingClose() (or
// both mgrMu/mu read locks).
func (s *Store) verifyQueueItemSeqLocked(id string, expectedSeq uint64) error {
	raw, err := doccodec.GetJSON(s.queueCol, []byte(id))
	if err != nil {
		return fmt.Errorf("autoreview: read queue item %q for ownership check: %w", id, err)
	}
	if len(raw) == 0 {
		return fmt.Errorf("%w: id=%s missing row want_seq=%d", ErrQueueOwnershipMismatch, id, expectedSeq)
	}
	var cur QueueItem
	if dErr := decodeQueueItemJSON(raw, &cur); dErr != nil {
		return fmt.Errorf("autoreview: decode queue item %q for ownership check: %w", id, dErr)
	}
	if cur.EnqueueSeq != expectedSeq {
		return fmt.Errorf("%w: id=%s got_seq=%d want_seq=%d", ErrQueueOwnershipMismatch, id, cur.EnqueueSeq, expectedSeq)
	}
	return nil
}

// verifyQueueItemAbsentLocked requires no row to currently exist for id in
// auto_review_queue. Callers must hold lockWriteHoldingClose() (or mgrMu/mu read locks).
func (s *Store) verifyQueueItemAbsentLocked(id string) error {
	raw, err := doccodec.GetJSON(s.queueCol, []byte(id))
	if err != nil {
		return fmt.Errorf("autoreview: read queue item %q for absence check: %w", id, err)
	}
	if len(raw) > 0 {
		return fmt.Errorf("%w: id=%s unexpected existing queue row", ErrQueueOwnershipMismatch, id)
	}
	return nil
}

// VerifyQueueItemAbsent checks under the shared store read lock that no row
// currently exists for id in auto_review_queue.
func (s *Store) VerifyQueueItemAbsent(id string) error {
	if s == nil {
		return ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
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
	return s.verifyQueueItemAbsentLocked(id)
}

// VerifyQueueItemSeq checks under the shared store read lock that id currently
// exists in auto_review_queue with EnqueueSeq == expectedSeq.
func (s *Store) VerifyQueueItemSeq(id string, expectedSeq uint64) error {
	if s == nil {
		return ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: empty queue id", ErrQueueOwnershipMismatch)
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
	return s.verifyQueueItemSeqLocked(id, expectedSeq)
}

// DisarmQueueItemForceRetryOwned atomically verifies under the shared store
// write lock that id exists with EnqueueSeq == expectedSeq (returning
// ErrQueueOwnershipMismatch otherwise) and clears ForceRetryFailed if set.
func (s *Store) DisarmQueueItemForceRetryOwned(id string, expectedSeq uint64) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("%w: empty queue id", ErrQueueOwnershipMismatch)
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		updated bool
		err     error
	)
	nowUnix := s.now().Unix()
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		existing, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read queue item %q before owned disarm force_retry_failed: %w", id, gErr)
			return
		}
		if len(existing) == 0 {
			err = fmt.Errorf("%w: id=%s missing row want_seq=%d", ErrQueueOwnershipMismatch, id, expectedSeq)
			return
		}
		var prev QueueItem
		if dErr := decodeQueueItemJSON(existing, &prev); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q before owned disarm force_retry_failed: %w", id, dErr)
			return
		}
		if prev.EnqueueSeq != expectedSeq {
			err = fmt.Errorf("%w: id=%s got_seq=%d want_seq=%d", ErrQueueOwnershipMismatch, id, prev.EnqueueSeq, expectedSeq)
			return
		}
		if !prev.ForceRetryFailed {
			return
		}
		prev.ForceRetryFailed = false
		prev.UpdatedAt = nowUnix
		payload, mErr := jsoncodec.Marshal(prev)
		if mErr != nil {
			err = fmt.Errorf("autoreview: encode queue item %q after owned disarm force_retry_failed: %w", id, mErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.queueCol, []byte(id), payload); uErr != nil {
			err = fmt.Errorf("autoreview: persist owned disarmed queue item %q: %w", id, uErr)
			return
		}
		updated = true
	}()
	if err != nil {
		return false, err
	}
	if !updated {
		return false, nil
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return false, fmt.Errorf("%w: flush owned disarmed queue item %q: %w", ErrQueueSyncIndeterminate, id, fErr)
	}
	return true, nil
}

// DisarmQueueItemForceRetryIfMatch atomically clears ForceRetryFailed and
// updates UpdatedAt on a queue row only when ForceRetryFailed is true and
// (expectedSeq == 0 || EnqueueSeq == expectedSeq) under the shared store write lock.
func (s *Store) DisarmQueueItemForceRetryIfMatch(id string, expectedSeq uint64) (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		updated bool
		err     error
	)
	nowUnix := s.now().Unix()
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		existing, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: read queue item %q before disarm force_retry_failed: %w", id, gErr)
			return
		}
		if len(existing) == 0 {
			return
		}
		var prev QueueItem
		if dErr := decodeQueueItemJSON(existing, &prev); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q before disarm force_retry_failed: %w", id, dErr)
			return
		}
		if !prev.ForceRetryFailed || (expectedSeq > 0 && prev.EnqueueSeq != expectedSeq) {
			return
		}
		prev.ForceRetryFailed = false
		prev.UpdatedAt = nowUnix
		payload, mErr := jsoncodec.Marshal(prev)
		if mErr != nil {
			err = fmt.Errorf("autoreview: encode queue item %q after disarm force_retry_failed: %w", id, mErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.queueCol, []byte(id), payload); uErr != nil {
			err = fmt.Errorf("autoreview: persist disarmed queue item %q: %w", id, uErr)
			return
		}
		updated = true
	}()
	if err != nil {
		return false, err
	}
	if !updated {
		return false, nil
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return false, fmt.Errorf("%w: flush disarmed queue item %q: %w", ErrQueueSyncIndeterminate, id, fErr)
	}
	return true, nil
}

// ListQueueItems returns all persisted queue items sorted via SortQueueItems.
func (s *Store) ListQueueItems() ([]QueueItem, error) {
	if s == nil {
		return nil, ErrStoreClosed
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
		return nil, ErrStoreClosed
	}
	var items []QueueItem
	err := doccodec.ForEachJSON(s.queueCol, 4096, func(id, raw []byte) error {
		var item QueueItem
		if dErr := decodeQueueItemJSON(raw, &item); dErr != nil {
			return fmt.Errorf("autoreview: decode queue item %q: %w", string(id), dErr)
		}
		items = append(items, item)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("autoreview: list queue items: %w", err)
	}
	SortQueueItems(items)
	return items, nil
}

// ListQueueItemsTolerant returns all decodable persisted queue items sorted via
// SortQueueItems alongside the sorted storage keys of any undecodable rows so
// callers can hydrate/refill healthy items and isolate/clean corrupt rows
// without failing the entire scan. Underlying storage scan errors are still
// returned as errors.
func (s *Store) ListQueueItemsTolerant() ([]QueueItem, []string, error) {
	if s == nil {
		return nil, nil, ErrStoreClosed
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
		return nil, nil, ErrStoreClosed
	}
	var (
		items      []QueueItem
		corruptIDs []string
	)
	err := doccodec.ForEachJSON(s.queueCol, 4096, func(id, raw []byte) error {
		var item QueueItem
		if dErr := decodeQueueItemJSON(raw, &item); dErr != nil {
			corruptIDs = append(corruptIDs, string(id))
			return nil
		}
		items = append(items, item)
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("autoreview: list queue items: %w", err)
	}
	SortQueueItems(items)
	sort.Strings(corruptIDs)
	return items, corruptIDs, nil
}

// PromoteQueueItemTop pins id to the top of the queue with the next monotonic
// PinSeq from auto_review_queue_meta, updating both meta and item atomically
// under the write lock before flushing durably.
func (s *Store) PromoteQueueItemTop(id string) (QueueItem, error) {
	return s.promoteQueueItemTop(id, 0, false)
}

// PromoteQueueItemTopIfSeq pins id to the top of the queue with the next
// monotonic PinSeq only when the current row's EnqueueSeq equals expectedSeq
// (including expectedSeq == 0) under the shared store write lock.
func (s *Store) PromoteQueueItemTopIfSeq(id string, expectedSeq uint64) (QueueItem, error) {
	return s.promoteQueueItemTop(id, expectedSeq, true)
}

func (s *Store) promoteQueueItemTop(id string, expectedSeq uint64, requireSeq bool) (QueueItem, error) {
	if s == nil {
		return QueueItem{}, ErrStoreClosed
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return QueueItem{}, ErrQueueItemNotFound
	}
	nowUnix := s.now().Unix()

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		updated QueueItem
		err     error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		raw, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: get queue item %q: %w", id, gErr)
			return
		}
		if len(raw) == 0 {
			err = ErrQueueItemNotFound
			return
		}
		var item QueueItem
		if dErr := decodeQueueItemJSON(raw, &item); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q: %w", id, dErr)
			return
		}
		if requireSeq && item.EnqueueSeq != expectedSeq {
			err = fmt.Errorf("%w: id=%s got_seq=%d want_seq=%d", ErrQueueOwnershipMismatch, id, item.EnqueueSeq, expectedSeq)
			return
		}
		meta, _, mErr := s.reconcileQueueMetaLocked()
		if mErr != nil {
			err = mErr
			return
		}
		nextPin, sErr := checkedNextSeq(meta.PinSeq, "pin_seq")
		if sErr != nil {
			err = sErr
			return
		}
		meta.PinSeq = nextPin
		meta.UpdatedAt = nowUnix
		if wErr := s.writeQueueMetaLocked(meta); wErr != nil {
			s.queueSeqReconciled = false
			err = wErr
			return
		}
		s.queueSeqReconciled = true
		item.PinnedTop = true
		item.PinSeq = meta.PinSeq
		item.UpdatedAt = nowUnix
		payload, eErr := jsoncodec.Marshal(item)
		if eErr != nil {
			err = fmt.Errorf("autoreview: encode queue item %q: %w", id, eErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.queueCol, []byte(id), payload); uErr != nil {
			err = fmt.Errorf("autoreview: persist promoted queue item %q: %w", id, uErr)
			return
		}
		updated = item
	}()
	if err != nil {
		return QueueItem{}, err
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return QueueItem{}, fmt.Errorf("autoreview: flush promoted queue item %q: %w: %w", id, ErrQueueSyncIndeterminate, fErr)
	}
	return updated, nil
}

// UpdateQueueItemPriority updates an existing queue item's Priority and
// PriorityOverride fields durably. Returns ErrQueueItemNotFound if missing.
func (s *Store) UpdateQueueItemPriority(id string, p ReviewPriority, override bool) (QueueItem, error) {
	return s.updateQueueItemPriority(id, p, override, 0, false)
}

// UpdateQueueItemPriorityIfSeq updates an existing queue item's Priority and
// PriorityOverride fields durably only when the current row's EnqueueSeq equals
// expectedSeq (including expectedSeq == 0) under the shared store write lock.
func (s *Store) UpdateQueueItemPriorityIfSeq(id string, p ReviewPriority, override bool, expectedSeq uint64) (QueueItem, error) {
	return s.updateQueueItemPriority(id, p, override, expectedSeq, true)
}

func (s *Store) updateQueueItemPriority(id string, p ReviewPriority, override bool, expectedSeq uint64, requireSeq bool) (QueueItem, error) {
	if s == nil {
		return QueueItem{}, ErrStoreClosed
	}
	normPrio, err := normalizeReviewPriority(p)
	if err != nil {
		return QueueItem{}, err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return QueueItem{}, ErrQueueItemNotFound
	}
	nowUnix := s.now().Unix()

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var updated QueueItem
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		raw, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: get queue item %q: %w", id, gErr)
			return
		}
		if len(raw) == 0 {
			err = ErrQueueItemNotFound
			return
		}
		var item QueueItem
		if dErr := decodeQueueItemJSON(raw, &item); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q: %w", id, dErr)
			return
		}
		if requireSeq && item.EnqueueSeq != expectedSeq {
			err = fmt.Errorf("%w: id=%s got_seq=%d want_seq=%d", ErrQueueOwnershipMismatch, id, item.EnqueueSeq, expectedSeq)
			return
		}
		item.Priority = normPrio
		item.PriorityOverride = override
		item.UpdatedAt = nowUnix
		payload, eErr := jsoncodec.Marshal(item)
		if eErr != nil {
			err = fmt.Errorf("autoreview: encode queue item %q: %w", id, eErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.queueCol, []byte(id), payload); uErr != nil {
			err = fmt.Errorf("autoreview: persist queue item priority %q: %w", id, uErr)
			return
		}
		updated = item
	}()
	if err != nil {
		return QueueItem{}, err
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		return QueueItem{}, fmt.Errorf("autoreview: flush queue item priority %q: %w: %w", id, ErrQueueSyncIndeterminate, fErr)
	}
	return updated, nil
}

// UpdateQueueItemDeferredUntil updates an existing queue item's DeferredUntil
// unix timestamp (0 clears deferral). Returns ErrQueueItemNotFound if missing.
func (s *Store) UpdateQueueItemDeferredUntil(id string, deferredUntil int64) (QueueItem, error) {
	if s == nil {
		return QueueItem{}, ErrStoreClosed
	}
	if deferredUntil < 0 {
		return QueueItem{}, fmt.Errorf("autoreview: deferred_until must be >= 0, got %d", deferredUntil)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return QueueItem{}, ErrQueueItemNotFound
	}
	nowUnix := s.now().Unix()

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		updated QueueItem
		err     error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		raw, gErr := doccodec.GetJSON(s.queueCol, []byte(id))
		if gErr != nil {
			err = fmt.Errorf("autoreview: get queue item %q: %w", id, gErr)
			return
		}
		if len(raw) == 0 {
			err = ErrQueueItemNotFound
			return
		}
		var item QueueItem
		if dErr := decodeQueueItemJSON(raw, &item); dErr != nil {
			err = fmt.Errorf("autoreview: decode queue item %q: %w", id, dErr)
			return
		}
		item.DeferredUntil = deferredUntil
		item.UpdatedAt = nowUnix
		payload, eErr := jsoncodec.Marshal(item)
		if eErr != nil {
			err = fmt.Errorf("autoreview: encode queue item %q: %w", id, eErr)
			return
		}
		if uErr := upsertJSONWithRetry(s.queueCol, []byte(id), payload); uErr != nil {
			err = fmt.Errorf("autoreview: persist queue item deferred_until %q: %w", id, uErr)
			return
		}
		updated = item
	}()
	if err != nil {
		return QueueItem{}, err
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		return QueueItem{}, fmt.Errorf("autoreview: flush queue item deferred_until %q: %w", id, fErr)
	}
	return updated, nil
}

// NextEnqueueSeq allocates and durably persists the next monotonic EnqueueSeq
// in auto_review_queue_meta, reconciling once against existing queue items if
// meta is behind.
func (s *Store) NextEnqueueSeq() (uint64, error) {
	return s.nextQueueSeq(true)
}

// NextPinSeq allocates and durably persists the next monotonic PinSeq in
// auto_review_queue_meta, reconciling once against existing queue items if
// meta is behind.
func (s *Store) NextPinSeq() (uint64, error) {
	return s.nextQueueSeq(false)
}

func (s *Store) nextQueueSeq(isEnqueue bool) (uint64, error) {
	if s == nil {
		return 0, ErrStoreClosed
	}
	nowUnix := s.now().Unix()

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var (
		next uint64
		err  error
	)
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		meta, _, mErr := s.reconcileQueueMetaLocked()
		if mErr != nil {
			err = mErr
			return
		}
		if isEnqueue {
			nextSeq, sErr := checkedNextSeq(meta.EnqueueSeq, "enqueue_seq")
			if sErr != nil {
				err = sErr
				return
			}
			meta.EnqueueSeq = nextSeq
			next = nextSeq
		} else {
			nextSeq, sErr := checkedNextSeq(meta.PinSeq, "pin_seq")
			if sErr != nil {
				err = sErr
				return
			}
			meta.PinSeq = nextSeq
			next = nextSeq
		}
		meta.UpdatedAt = nowUnix
		if wErr := s.writeQueueMetaLocked(meta); wErr != nil {
			s.queueSeqReconciled = false
			err = wErr
			return
		}
		s.queueSeqReconciled = true
	}()
	if err != nil {
		return 0, err
	}
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		s.resetQueueSeqReconciled()
		return 0, fmt.Errorf("autoreview: flush queue seq: %w", fErr)
	}
	return next, nil
}

// SetQueuePaused durably updates the operator queue-paused flag in
// auto_review_queue_meta.
func (s *Store) SetQueuePaused(paused bool) error {
	if s == nil {
		return ErrStoreClosed
	}
	nowUnix := s.now().Unix()

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()

	var err error
	func() {
		unlock := s.lockWriteHoldingClose()
		defer unlock()
		if s.closed {
			err = ErrStoreClosed
			return
		}
		meta, found, mErr := s.readQueueMetaLocked()
		if mErr != nil {
			err = mErr
			return
		}
		if found && meta.Paused == paused {
			return
		}
		meta.Paused = paused
		meta.UpdatedAt = nowUnix
		if wErr := s.writeQueueMetaLocked(meta); wErr != nil {
			err = wErr
			return
		}
	}()
	if err != nil {
		return err
	}
	// Always establish durability even when paused already matches in memory so
	// retries across concurrent or reattached Store handles cannot skip a failed
	// prior flush. Atomic CollectionManager flush-abort belongs upstream in
	// tree-db/treedb (#1093); wrap with ErrQueueSyncIndeterminate so callers know
	// the buffered pause mutation may persist on a later shared ControlStore sync.
	if fErr := s.flushHoldingCloseRLock(); fErr != nil {
		return fmt.Errorf("autoreview: flush queue paused: %w: %w", ErrQueueSyncIndeterminate, fErr)
	}
	return nil
}

// QueuePaused returns the persisted operator queue-paused flag from
// auto_review_queue_meta (false when unset).
func (s *Store) QueuePaused() (bool, error) {
	if s == nil {
		return false, ErrStoreClosed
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
		return false, ErrStoreClosed
	}
	meta, found, err := s.readQueueMetaLocked()
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	return meta.Paused, nil
}

func decodeQueueItemJSON(data []byte, out *QueueItem) error {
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
		case "is_draft":
			out.IsDraft, err = jsoncodec.Bool(val, dt)
		case "is_bot":
			out.IsBot, err = jsoncodec.Bool(val, dt)
		case "pr_created_at":
			out.PRCreatedAt, err = jsoncodec.Int64(val, dt)
		case "pr_updated_at":
			out.PRUpdatedAt, err = jsoncodec.Int64(val, dt)
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "force":
			out.Force, err = jsoncodec.Bool(val, dt)
		case "force_retry_failed":
			out.ForceRetryFailed, err = jsoncodec.Bool(val, dt)
		case "pre_claim_retries":
			out.PreClaimRetries, err = jsoncodec.Int(val, dt)
		case "metadata_failure_streak":
			out.MetadataFailureStreak, err = jsoncodec.Int(val, dt)
		case "is_persisted_retry":
			out.IsPersistedRetry, err = jsoncodec.Bool(val, dt)
		case "priority":
			var s string
			s, err = jsoncodec.String(val, dt, &scratch)
			if err == nil {
				out.Priority = ReviewPriority(s)
			}
		case "priority_override":
			out.PriorityOverride, err = jsoncodec.Bool(val, dt)
		case "pinned_top":
			out.PinnedTop, err = jsoncodec.Bool(val, dt)
		case "pin_seq":
			out.PinSeq, err = jsoncodec.Uint64(val, dt)
		case "enqueue_seq":
			out.EnqueueSeq, err = jsoncodec.Uint64(val, dt)
		case "source":
			out.Source, err = jsoncodec.String(val, dt, &scratch)
		case "enqueued_at":
			out.EnqueuedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at":
			out.UpdatedAt, err = jsoncodec.Int64(val, dt)
		case "deferred_until":
			out.DeferredUntil, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

func decodeQueueMetaJSON(data []byte, out *QueueMeta) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, &scratch)
		case "paused":
			out.Paused, err = jsoncodec.Bool(val, dt)
		case "enqueue_seq":
			out.EnqueueSeq, err = jsoncodec.Uint64(val, dt)
		case "pin_seq":
			out.PinSeq, err = jsoncodec.Uint64(val, dt)
		case "updated_at":
			out.UpdatedAt, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}
