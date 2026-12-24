package traces

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// ColIssues persists explicit user override records (resolved / reopened)
	// keyed by error-group fingerprint, without any error message text. Normal
	// span ingestion performs zero writes to ColIssues. Prune deletes an
	// override record once no retained error span of its group remains past
	// MetadataTTL.
	ColIssues = "trace_issues"

	issueRecordVersion = 1
	issueWriteChunk    = 128 // records written under one write lock
)

// Errors of SetIssueResolved.
var (
	ErrIssueForbidden = errors.New("traces: this caller cannot resolve or reopen errors")
	ErrIssueNotFound  = errors.New("traces: no such error in this period")
)

var errIssueRecord = errors.New("malformed issue record")

// issueTimes is the state of the trace_issues override collection. Records are
// written only under the write lock.
type issueTimes struct {
	col atomic.Pointer[collections.Collection]
}

// issueRecord persists user-mutated override state under the fingerprint of an
// error group. It holds no error message text.
type issueRecord struct {
	V        int64  `json:"v"`
	First    int64  `json:"first_seen,omitempty"`  // legacy/optional ns
	Last     int64  `json:"last_seen,omitempty"`   // newest known error ns when override was recorded
	Resolved int64  `json:"resolved_at,omitempty"` // ns, 0 when not resolved
	Reopened int64  `json:"reopened_at,omitempty"` // ns, set when explicitly reopened
	Note     string `json:"note,omitempty"`
	Actor    string `json:"actor,omitempty"`
}

// widen updates first and last bounds on an in-memory accumulator record and
// reports whether either changed.
func (r *issueRecord) widen(first, last int64) bool {
	before := *r
	if first > 0 && (r.First == 0 || first < r.First) {
		r.First = first
	}
	if last > r.Last {
		r.Last = last
	}
	return *r != before
}

// readIssueRecord decodes a stored override record. An error means it is damaged.
func readIssueRecord(reader *doccodec.Reader, stored []byte) (rec issueRecord, err error) {
	raw, err := reader.JSON(stored)
	if err != nil {
		return rec, err
	}
	var scratch []byte
	err = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "v":
			rec.V, err = jsoncodec.Int64(val, dt)
		case "first_seen":
			rec.First, err = jsoncodec.Int64(val, dt)
		case "last_seen":
			rec.Last, err = jsoncodec.Int64(val, dt)
		case "resolved_at":
			rec.Resolved, err = jsoncodec.Int64(val, dt)
		case "reopened_at":
			rec.Reopened, err = jsoncodec.Int64(val, dt)
		case "note":
			rec.Note, err = jsoncodec.String(val, dt, &scratch)
		case "actor":
			rec.Actor, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
	if err == nil && (rec.V != issueRecordVersion ||
		rec.First < 0 || rec.Last < 0 || rec.Resolved < 0 || rec.Reopened < 0 ||
		(rec.First > 0 && rec.Last > 0 && rec.First > rec.Last)) {
		err = errIssueRecord
	}
	return rec, err
}

// openPlainCollection opens or creates a collection without indexes.
func (s *TraceStore) openPlainCollection(name string) (*collections.Collection, error) {
	col, err := s.manager.OpenCollection(name)
	if errors.Is(err, collections.ErrCollectionNotFound) {
		if _, err := s.manager.CreateCollection(&collections.CollectionMeta{
			Name:    name,
			Options: collections.CollectionOptions{DocumentFormat: collections.DocumentFormatTemplateV1},
		}); err != nil {
			return nil, fmt.Errorf("traces: create collection %q: %w", name, err)
		}
		col, err = s.manager.OpenCollection(name)
	}
	if err != nil {
		return nil, fmt.Errorf("traces: open collection %q: %w", name, err)
	}
	return col, nil
}

// retryCollection calls fn, and retries with a refreshed handle after transient
// errors caused by compaction or concurrent writes.
func retryCollection(ctx context.Context, col *atomic.Pointer[collections.Collection], reopen func() error, fn func(*collections.Collection) error) error {
	for attempt := 0; ; attempt++ {
		cur := col.Load()
		err := fn(cur)
		// Another goroutine may have replaced the collection handle.
		if err == nil || attempt == 15 || (!isRetriableWriteSpanErr(err) && col.Load() == cur) {
			return err
		}
		_ = reopen()
		if err := sleepContext(ctx, writeSpanRetryBackoff(attempt)); err != nil {
			return err
		}
	}
}

func (s *TraceStore) openIssues() error {
	col, err := s.openPlainCollection(ColIssues)
	if err == nil {
		s.issues.col.Store(col)
	}
	return err
}

func (s *TraceStore) withIssues(ctx context.Context, fn func(*collections.Collection) error) error {
	return retryCollection(ctx, &s.issues.col, s.openIssues, fn)
}

// flushIssues flushes buffered changes of trace_issues immediately so storage
// maintenance never rejects a checkpoint on buffered derived-collection writes.
// Override records survive reopen across both WAL and no_wal_fast profiles.
// The caller holds the write lock.
func (s *TraceStore) flushIssues(ctx context.Context) error {
	return s.withIssues(ctx, func(col *collections.Collection) error { return col.Flush() })
}

// issueRecords reads the override records of the given groups. The caller holds
// the read lock (or write lock). damaged lists groups whose record cannot be read.
func (s *TraceStore) issueRecords(ctx context.Context, groups []uint64) (recs map[uint64]issueRecord, damaged map[uint64]error, err error) {
	if len(groups) == 0 {
		return map[uint64]issueRecord{}, map[uint64]error{}, nil
	}
	err = s.withIssues(ctx, func(col *collections.Collection) error {
		reader, err := doccodec.NewReader(col)
		if err != nil {
			return err
		}
		defer reader.Close()
		recs, damaged = make(map[uint64]issueRecord, len(groups)), make(map[uint64]error)
		for _, g := range groups {
			if err := ctx.Err(); err != nil {
				return err
			}
			stored, err := col.Get([]byte(fingerprint(g)))
			if err != nil {
				return err
			}
			if stored == nil {
				continue
			}
			if rec, err := readIssueRecord(reader, stored); err != nil {
				damaged[g] = err
			} else {
				recs[g] = rec
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("traces: read issues: %w", err)
	}
	return recs, damaged, nil
}

// putIssues stores new and changed override records. The caller holds the write lock.
func (s *TraceStore) putIssues(ctx context.Context, added, changed map[uint64]issueRecord) error {
	for i, recs := range []map[uint64]issueRecord{added, changed} {
		if len(recs) == 0 {
			continue
		}
		ids, docs := make([][]byte, 0, len(recs)), make([][]byte, 0, len(recs))
		for g, rec := range recs {
			doc, err := jsoncodec.Marshal(&rec)
			if err != nil {
				return err
			}
			ids, docs = append(ids, []byte(fingerprint(g))), append(docs, doc)
		}
		if err := s.withIssues(ctx, func(col *collections.Collection) error {
			var err error
			if i == 0 {
				_, err = doccodec.InsertBatchJSON(col, ids, docs)
			} else {
				_, err = doccodec.UpdateBatchJSON(col, ids, docs)
			}
			return err
		}); err != nil {
			return fmt.Errorf("traces: store issues: %w", err)
		}
	}
	if err := s.flushIssues(ctx); err != nil {
		return fmt.Errorf("traces: flush issues: %w", err)
	}
	return nil
}

const issuePruneScanPage = 2048

// pruneIssues deletes expired or damaged user-override records from trace_issues.
// An override record is expired when its recorded last_seen is older than
// cutoffNs and no live error span of that group remains at or after cutoffNs.
// Because trace_issues holds only user-mutated override records, normal stores
// scan at most a handful of rows. Bounded paging, sub-budgeting, and cursor
// resumption are preserved so issue pruning can never starve Tier-1 stripping.
func (s *TraceStore) pruneIssues(ctx context.Context, cutoffNs int64) (bool, error) {
	issueCtx := ctx
	var cancelIssue context.CancelFunc
	if s.opts.RawPayloadTTL > 0 {
		if dl, ok := ctx.Deadline(); ok {
			rem := time.Until(dl)
			if rem > 200*time.Millisecond {
				share := rem / 3
				if share > 5*time.Second {
					share = 5 * time.Second
				}
				if share < 100*time.Millisecond {
					share = 100 * time.Millisecond
				}
				issueCtx, cancelIssue = context.WithTimeout(ctx, share)
				defer cancelIssue()
			}
		}
	}

	deletePendingIssues := func(candidates []uint64, damagedOnly bool, requireGen uint64, hasRequireGen bool) (remaining []uint64, timedOut bool, needReverify bool, err error) {
		for off := 0; off < len(candidates); off += issueWriteChunk {
			end := min(off+issueWriteChunk, len(candidates))
			chunk := candidates[off:end]
			if err := s.lockWrite(issueCtx); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					return append([]uint64(nil), candidates[off:]...), true, false, nil
				}
				return nil, false, false, err
			}
			// Guard against within-run TOCTOU: if a concurrent WriteSpans wrote
			// any error span since liveIssueGroupsSince ran, do not delete
			// non-damaged overrides without re-verifying live spans first.
			if hasRequireGen && !damagedOnly && s.errorSpanWriteGen.Load() != requireGen {
				s.unlockWrite()
				return append([]uint64(nil), candidates[off:]...), false, true, nil
			}
			// Revalidate under write lock in case an override was refreshed meanwhile.
			recs, damaged, err := s.issueRecords(issueCtx, chunk)
			var ids [][]byte
			for _, g := range chunk {
				if damaged[g] != nil {
					ids = append(ids, []byte(fingerprint(g)))
				} else if !damagedOnly {
					if rec, found := recs[g]; found && rec.Last < cutoffNs {
						ids = append(ids, []byte(fingerprint(g)))
					}
				}
			}
			if err == nil && len(ids) > 0 {
				err = s.withIssues(issueCtx, func(col *collections.Collection) error {
					_, err := col.DeleteBatch(ids)
					return err
				})
				if err == nil {
					err = s.flushIssues(issueCtx)
				}
				s.pruneMutationGen.Add(1)
			}
			s.unlockWrite()
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					return append([]uint64(nil), candidates[off:]...), true, false, nil
				}
				return nil, false, false, fmt.Errorf("traces: delete issues: %w", err)
			}
			if err := yieldPruneBetweenChunks(issueCtx, &s.writeWaiters, len(ids) > 0); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					return append([]uint64(nil), candidates[end:]...), true, false, nil
				}
				return nil, false, false, err
			}
		}
		return nil, false, false, nil
	}

	// deleteVerifiedMaybe deletes expired non-damaged override candidates after
	// verifying via liveIssueGroupsSince that none still have a live error span
	// at or after cutoffNs, re-verifying if a concurrent error-span write races
	// between liveIssueGroupsSince and lockWrite.
	deleteVerifiedMaybe := func(maybe []uint64) (remaining []uint64, timedOut bool, err error) {
		pending := maybe
		for attempt := 0; len(pending) > 0; attempt++ {
			genBefore := s.errorSpanWriteGen.Load()
			live, lErr := s.liveIssueGroupsSince(issueCtx, pending, cutoffNs)
			if lErr != nil {
				if errors.Is(lErr, context.DeadlineExceeded) && ctx.Err() == nil {
					return append([]uint64(nil), pending...), true, nil
				}
				return nil, false, lErr
			}
			var expired []uint64
			for _, g := range pending {
				if !live[g] {
					expired = append(expired, g)
				}
			}
			if len(expired) == 0 {
				return nil, false, nil
			}
			if s.issuePruneBeforeDeleteHook != nil {
				s.issuePruneBeforeDeleteHook()
			}
			rem, to, needReverify, dErr := deletePendingIssues(expired, false, genBefore, true)
			if dErr != nil {
				return nil, false, dErr
			}
			if to {
				return rem, true, nil
			}
			if !needReverify {
				return nil, false, nil
			}
			pending = rem
			if attempt >= 2 {
				// Persistent concurrent error writes: defer remaining candidates
				// to the next Prune tick instead of looping indefinitely.
				return append([]uint64(nil), pending...), true, nil
			}
		}
		return nil, false, nil
	}

	// Drain any override candidates carried over from a previous mid-page
	// timeout before scanning further. Always re-classify and re-verify
	// non-damaged carried items against live spans before deleting.
	s.issuePruneMu.Lock()
	carried := append([]uint64(nil), s.issuePrunePending...)
	carriedEnd := append([]byte(nil), s.issuePrunePendingEnd...)
	s.issuePruneMu.Unlock()
	if len(carried) > 0 {
		recs, damaged, rErr := s.issueRecords(issueCtx, carried)
		if rErr != nil {
			if errors.Is(rErr, context.DeadlineExceeded) && ctx.Err() == nil {
				return true, nil
			}
			return false, rErr
		}
		var carriedDamaged, carriedMaybe []uint64
		for _, g := range carried {
			if damaged[g] != nil {
				carriedDamaged = append(carriedDamaged, g)
			} else if rec, found := recs[g]; found && rec.Last < cutoffNs {
				carriedMaybe = append(carriedMaybe, g)
			}
		}
		if len(carriedDamaged) > 0 {
			rem, timedOut, _, err := deletePendingIssues(carriedDamaged, true, 0, false)
			if err != nil {
				return false, err
			}
			if timedOut {
				s.issuePruneMu.Lock()
				s.issuePrunePending = append(rem, carriedMaybe...)
				s.issuePruneMu.Unlock()
				return true, nil
			}
		}
		if len(carriedMaybe) > 0 {
			rem, timedOut, err := deleteVerifiedMaybe(carriedMaybe)
			if err != nil {
				return false, err
			}
			if timedOut {
				s.issuePruneMu.Lock()
				s.issuePrunePending = rem
				if len(rem) == 0 && len(carriedEnd) > 0 {
					s.issuePruneCursor = append(s.issuePruneCursor[:0], carriedEnd...)
					s.issuePrunePendingEnd = nil
				}
				s.issuePruneMu.Unlock()
				return true, nil
			}
		}
		s.issuePruneMu.Lock()
		s.issuePrunePending = nil
		if len(carriedEnd) > 0 {
			s.issuePruneCursor = append(s.issuePruneCursor[:0], carriedEnd...)
		}
		s.issuePrunePendingEnd = nil
		s.issuePruneMu.Unlock()
	}

	for {
		if err := issueCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				return true, nil
			}
			return false, err
		}
		s.issuePruneMu.Lock()
		startAfter := append([]byte(nil), s.issuePruneCursor...)
		s.issuePruneMu.Unlock()

		var (
			damagedOld   []uint64
			maybeOld     []uint64
			scanned      int
			lastID       []byte
			lastCleanID  []byte
			sawCandidate bool
			stopped      bool
		)
		if err := s.withIssues(issueCtx, func(col *collections.Collection) error {
			damagedOld = nil
			maybeOld = nil
			scanned = 0
			lastID = nil
			lastCleanID = nil
			sawCandidate = false
			stopped = false
			reader, err := doccodec.NewReader(col)
			if err != nil {
				return err
			}
			defer reader.Close()
			scanOpts := collections.PrimaryKeyRangeScanOptions{}
			if len(startAfter) > 0 {
				scanOpts.Start = startAfter
				scanOpts.HasStart = true
				scanOpts.StartInclusive = false
			}
			_, err = col.ScanBorrowedDocumentsRangeFunc(scanOpts, issuePruneScanPage, func(doc collections.BorrowedDocumentRecord) (bool, error) {
				if cErr := issueCtx.Err(); cErr != nil {
					stopped = true
					return false, cErr
				}
				scanned++
				lastID = append(lastID[:0], doc.ID...)
				group, ok := ParseFingerprint(string(doc.ID))
				if !ok {
					if !sawCandidate {
						lastCleanID = append(lastCleanID[:0], doc.ID...)
					}
					return true, nil
				}
				rec, rErr := readIssueRecord(reader, doc.Document)
				if rErr != nil {
					damagedOld = append(damagedOld, group)
					sawCandidate = true
				} else if rec.Last < cutoffNs {
					maybeOld = append(maybeOld, group)
					sawCandidate = true
				} else if !sawCandidate {
					lastCleanID = append(lastCleanID[:0], doc.ID...)
				}
				return true, nil
			})
			return err
		}); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				s.issuePruneMu.Lock()
				if len(damagedOld) > 0 || len(maybeOld) > 0 {
					pending := make([]uint64, 0, len(damagedOld)+len(maybeOld))
					pending = append(pending, damagedOld...)
					pending = append(pending, maybeOld...)
					s.issuePrunePending = pending
					if len(lastID) > 0 {
						s.issuePrunePendingEnd = append([]byte(nil), lastID...)
					}
				}
				if len(lastCleanID) > 0 {
					s.issuePruneCursor = append(s.issuePruneCursor[:0], lastCleanID...)
				}
				s.issuePruneMu.Unlock()
				return true, nil
			}
			return false, fmt.Errorf("traces: list issues: %w", err)
		}

		if len(damagedOld) > 0 {
			rem, timedOut, _, err := deletePendingIssues(damagedOld, true, 0, false)
			if err != nil {
				return false, err
			}
			if timedOut {
				s.issuePruneMu.Lock()
				s.issuePrunePending = append(rem, maybeOld...)
				if len(lastID) > 0 {
					s.issuePrunePendingEnd = append([]byte(nil), lastID...)
				}
				s.issuePruneMu.Unlock()
				return true, nil
			}
		}
		if len(maybeOld) > 0 {
			rem, timedOut, err := deleteVerifiedMaybe(maybeOld)
			if err != nil {
				return false, err
			}
			if timedOut {
				s.issuePruneMu.Lock()
				if len(rem) > 0 {
					s.issuePrunePending = rem
					s.issuePrunePendingEnd = append([]byte(nil), lastID...)
				} else if len(lastID) > 0 {
					s.issuePruneCursor = append(s.issuePruneCursor[:0], lastID...)
				}
				s.issuePruneMu.Unlock()
				return true, nil
			}
		}
		if !stopped && scanned < issuePruneScanPage {
			s.issuePruneMu.Lock()
			s.issuePruneCursor = nil
			s.issuePruneMu.Unlock()
			return false, nil
		}
		if len(lastID) > 0 {
			s.issuePruneMu.Lock()
			s.issuePruneCursor = append(s.issuePruneCursor[:0], lastID...)
			s.issuePruneMu.Unlock()
		}
	}
}

// ParseFingerprint reads the fingerprint of an error group.
func ParseFingerprint(s string) (group uint64, ok bool) {
	group, err := strconv.ParseUint(s, 16, 64)
	return group, err == nil && group != 0 && fingerprint(group) == s
}

// canResolveIssues reports whether the caller sees every span with its text. Only
// then does an issue mean the same for the caller as for everybody else.
func (s *TraceStore) canResolveIssues(ctx context.Context, scope *SecurityContext) bool {
	return s.seesEverySpan(ctx, scope) && (scope == nil || !scope.RedactPayloads)
}

func (s *TraceStore) seesEverySpan(ctx context.Context, scope *SecurityContext) bool {
	limited := scope != nil && (scope.TenantID != "" || len(scope.AllowedRepos) > 0 || len(scope.ACLGroups) > 0)
	return !limited && !s.engineScoped(ctx, compileScope(scope))
}

// SetIssueResolved resolves or reopens the issue of a group for everybody.
// Only explicit user overrides are written to trace_issues. An issue without an
// existing override record must have a matching error span.
func (s *TraceStore) SetIssueResolved(ctx context.Context, q RollupQuery, group uint64, resolved bool) error {
	if s == nil {
		return errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.canResolveIssues(ctx, q.Scope) {
		return ErrIssueForbidden
	}
	if group == 0 {
		return ErrIssueNotFound
	}
	existing, found, damagedErr, err := s.readIssueDetailed(ctx, group)
	if err != nil {
		return err
	}
	if damagedErr != nil {
		return fmt.Errorf("traces: issue %s cannot be read: %w", fingerprint(group), damagedErr)
	}
	seenLast := existing.Last
	if !found || resolved {
		// Query live bounds via computeIssues directly instead of GetIssue so
		// resolving an override never performs unnecessary sample reads or fails
		// on a sample decrypt error.
		_, issues, _, err := s.computeIssues(ctx, &IssueQuery{RollupQuery: q}, group)
		if err != nil {
			return err
		}
		if len(issues) == 0 {
			if !found {
				return ErrIssueNotFound
			}
		} else if issues[0].times.Last > seenLast {
			seenLast = issues[0].times.Last
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errors.New("traces: store is closed")
	}
	if err := s.lockWrite(ctx); err != nil {
		return err
	}
	defer s.unlockWrite()
	recs, damaged, err := s.issueRecords(ctx, []uint64{group})
	if err != nil {
		return err
	}
	if err := damaged[group]; err != nil {
		return fmt.Errorf("traces: issue %s cannot be read: %w", fingerprint(group), err)
	}
	rec, found := recs[group]
	before := rec
	rec.V = issueRecordVersion
	if seenLast > rec.Last {
		rec.Last = seenLast
	}
	if !found && s.opts.MetadataTTL > 0 && rec.Last < time.Now().Add(-s.opts.MetadataTTL).UnixNano() {
		return ErrIssueNotFound // Prune may have deleted its spans meanwhile
	}
	nowNs := time.Now().UnixNano()
	if resolved {
		// Also when already resolved: ensure resolved_at covers the newest error span.
		rec.Resolved = max(nowNs, rec.Last)
		rec.Reopened = 0
	} else {
		rec.Resolved = 0
		rec.Reopened = nowNs
	}
	if rec == before {
		return nil
	}
	recs = map[uint64]issueRecord{group: rec}
	if found {
		return s.putIssues(ctx, nil, recs)
	}
	return s.putIssues(ctx, recs, nil)
}

// readIssue returns the override record of one group. A damaged record counts as found.
func (s *TraceStore) readIssue(ctx context.Context, group uint64) (rec issueRecord, found bool, err error) {
	rec, found, damagedErr, err := s.readIssueDetailed(ctx, group)
	return rec, found || damagedErr != nil, err
}

func (s *TraceStore) readIssueDetailed(ctx context.Context, group uint64) (rec issueRecord, found bool, damagedErr error, err error) {
	recs, damaged, err := s.readIssues(ctx, []uint64{group})
	if err != nil {
		return issueRecord{}, false, nil, err
	}
	if dErr := damaged[group]; dErr != nil {
		return issueRecord{}, true, dErr, nil
	}
	rec, found = recs[group]
	return rec, found, nil, nil
}

// readIssues is issueRecords for callers without a lock.
func (s *TraceStore) readIssues(ctx context.Context, groups []uint64) (map[uint64]issueRecord, map[uint64]error, error) {
	if len(groups) == 0 {
		return map[uint64]issueRecord{}, map[uint64]error{}, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, nil, errors.New("traces: store is closed")
	}
	return s.issueRecords(ctx, groups)
}
