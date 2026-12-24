package traces

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// ColIssues holds one small record for each error group, without any error
	// text: when it was first and last seen, and when somebody resolved it. Prune
	// deletes a record together with the last span of its group.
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

// issueTimes is the state of the trace_issues collection. Records are written
// only under the write lock.
type issueTimes struct {
	col    atomic.Pointer[collections.Collection]
	filled atomic.Bool // the builder has been through every stored hour
}

// issueRecord is stored under the fingerprint of its group. first and last only
// ever move apart.
type issueRecord struct {
	V        int64 `json:"v"`
	First    int64 `json:"first_seen"`  // ns, 0 when not known
	Last     int64 `json:"last_seen"`   // ns
	Resolved int64 `json:"resolved_at"` // ns, 0 when not resolved
}

// widen reports whether it changed the record.
func (r *issueRecord) widen(first, last int64) bool {
	before := *r
	if r.First == 0 || first < r.First {
		r.First = first
	}
	r.Last = max(r.Last, last)
	return *r != before
}

// readIssueRecord decodes a stored record. An error means that it is damaged.
func readIssueRecord(reader *doccodec.Reader, stored []byte) (rec issueRecord, err error) {
	raw, err := reader.JSON(stored)
	if err != nil {
		return rec, err
	}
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
		}
		return err
	})
	if err == nil && (rec.V != issueRecordVersion || rec.First > rec.Last || rec.Resolved < 0) {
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

// retryCollection calls fn, and calls it again with a new handle after an error
// that compaction or another write can cause.
func retryCollection(ctx context.Context, col *atomic.Pointer[collections.Collection], reopen func() error, fn func(*collections.Collection) error) error {
	for attempt := 0; ; attempt++ {
		cur := col.Load()
		err := fn(cur)
		// Another goroutine may have replaced the collection, see resetTotals.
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

// flushIssues stores the buffered changes of trace_issues, for the reason given at
// flushTotals. A record can outlive its spans, so this collection is never replaced.
// The caller holds the write lock.
func (s *TraceStore) flushIssues(ctx context.Context) error {
	return s.withIssues(ctx, func(col *collections.Collection) error { return col.Flush() })
}

// issueRecords reads the records of some groups. The caller holds the read lock
// or is the builder. damaged lists the groups whose record cannot be read.
func (s *TraceStore) issueRecords(ctx context.Context, groups []uint64) (recs map[uint64]issueRecord, damaged map[uint64]error, err error) {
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

// putIssues stores new and changed records. The caller holds the write lock.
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

// widenIssues adds the times of the errors in b to the records of their groups. It
// stops when a counted span was changed or deleted: Prune may be through with the
// records, and must not get one back whose spans are gone. The caller must not hold
// the write lock, which is taken for a few records at a time.
func (s *TraceStore) widenIssues(ctx context.Context, build *totalsBuild, b *totalsBuilder) error {
	b.limitGroups() // so that one bad hour cannot add more than that many records
	seen := make(map[uint64]issueRecord)
	for key, n := range b.errs {
		if key.group != 0 {
			rec := seen[key.group]
			rec.widen(n.oldestNs, n.newestNs)
			seen[key.group] = rec
		}
	}
	groups := make([]uint64, 0, len(seen))
	for g := range seen {
		groups = append(groups, g)
	}
	slices.Sort(groups)
	for chunk := range slices.Chunk(groups, issueWriteChunk) {
		if err := s.lockWrite(ctx); err != nil {
			return err
		}
		if build.changed {
			s.unlockWrite()
			return nil
		}
		damaged, err := s.widenIssueChunk(ctx, chunk, seen)
		s.unlockWrite()
		if err != nil {
			return err
		}
		if s.opts.NotifyError != nil {
			for g, err := range damaged {
				s.opts.NotifyError(fmt.Errorf("traces: issue %s cannot be read: %w", fingerprint(g), err))
			}
		}
	}
	return nil
}

// widenIssueChunk leaves damaged records alone: a new one would forget that the
// error was seen before.
func (s *TraceStore) widenIssueChunk(ctx context.Context, groups []uint64, seen map[uint64]issueRecord) (damaged map[uint64]error, err error) {
	recs, damaged, err := s.issueRecords(ctx, groups)
	if err != nil {
		return nil, err
	}
	added, changed := make(map[uint64]issueRecord), make(map[uint64]issueRecord)
	for _, g := range groups {
		if damaged[g] != nil {
			continue
		}
		rec, found := recs[g]
		rec.V = issueRecordVersion
		if !rec.widen(seen[g].First, seen[g].Last) {
			continue
		}
		if found {
			changed[g] = rec
		} else {
			added[g] = rec
		}
	}
	return damaged, s.putIssues(ctx, added, changed)
}

const issuePruneScanPage = 2048

// pruneIssues deletes the records of the errors last seen before cutoffNs. The
// caller has deleted the spans that start before it, and holds the read lock but not
// the write lock. Scans in bounded pages with a persistent continuation cursor
// and bounded budget share so issue pruning can never starve Tier-1 payload stripping.
// Returns incomplete=true when its sub-budget expired before reaching the end of
// the issues collection so the daemon retries on the next tick while still letting
// Tier-1 run in the current tick.
func (s *TraceStore) pruneIssues(ctx context.Context, cutoffNs int64) (bool, error) {
	// A damaged record has no time. It goes too, so that none stays for good.
	expired := func(rec issueRecord, err error) bool { return err != nil || rec.Last < cutoffNs }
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

	deletePendingIssues := func(candidates []uint64) (remaining []uint64, timedOut bool, err error) {
		for off := 0; off < len(candidates); off += issueWriteChunk {
			end := min(off+issueWriteChunk, len(candidates))
			chunk := candidates[off:end]
			if err := s.lockWrite(issueCtx); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					return append([]uint64(nil), candidates[off:]...), true, nil
				}
				return nil, false, err
			}
			// The error may have been seen again since the list was made.
			recs, damaged, err := s.issueRecords(issueCtx, chunk)
			var ids [][]byte
			for _, g := range chunk {
				if rec, found := recs[g]; damaged[g] != nil || (found && expired(rec, nil)) {
					ids = append(ids, []byte(fingerprint(g)))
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
					return append([]uint64(nil), candidates[off:]...), true, nil
				}
				return nil, false, fmt.Errorf("traces: delete issues: %w", err)
			}
			if err := yieldPruneBetweenChunks(issueCtx, &s.writeWaiters, len(ids) > 0); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					return append([]uint64(nil), candidates[end:]...), true, nil
				}
				return nil, false, err
			}
		}
		return nil, false, nil
	}

	// First drain any expired issue candidates carried over from a previous
	// mid-page timeout before scanning further, committing the cursor past them
	// only after all pending candidates have been handled.
	s.issuePruneMu.Lock()
	carried := append([]uint64(nil), s.issuePrunePending...)
	carriedEnd := append([]byte(nil), s.issuePrunePendingEnd...)
	s.issuePruneMu.Unlock()
	if len(carried) > 0 {
		rem, timedOut, err := deletePendingIssues(carried)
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
			old         []uint64
			scanned     int
			lastID      []byte
			lastCleanID []byte
			sawExpired  bool
			stopped     bool
		)
		if err := s.withIssues(issueCtx, func(col *collections.Collection) error {
			old = nil
			scanned = 0
			lastID = nil
			lastCleanID = nil
			sawExpired = false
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
				if group, ok := ParseFingerprint(string(doc.ID)); ok && expired(readIssueRecord(reader, doc.Document)) {
					old = append(old, group)
					sawExpired = true
				} else if !sawExpired {
					// Only advance the safe clean prefix before the first expired
					// issue so a mid-page timeout never skips undeleted issues.
					lastCleanID = append(lastCleanID[:0], doc.ID...)
				}
				return true, nil
			})
			return err
		}); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				s.issuePruneMu.Lock()
				if len(old) > 0 {
					// Carry collected expired fingerprints and scan position
					// into the next tick so repeated timeouts still make progress.
					s.issuePrunePending = append([]uint64(nil), old...)
					s.issuePrunePendingEnd = append([]byte(nil), lastID...)
				}
				if len(lastCleanID) > 0 {
					s.issuePruneCursor = append(s.issuePruneCursor[:0], lastCleanID...)
				}
				s.issuePruneMu.Unlock()
				return true, nil
			}
			return false, fmt.Errorf("traces: list issues: %w", err)
		}
		if len(old) > 0 {
			rem, timedOut, err := deletePendingIssues(old)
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
		// Only advance cursor past this page once every expired candidate on
		// the page has been deleted/revalidated.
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

// SetIssueResolved resolves or reopens the issue of a group for everybody. An
// issue without a record must have an error in the period of q.
func (s *TraceStore) SetIssueResolved(ctx context.Context, q RollupQuery, group uint64, resolved bool) error {
	if s == nil {
		return errors.New("traces: nil TraceStore")
	}
	if !s.canResolveIssues(ctx, q.Scope) {
		return ErrIssueForbidden
	}
	_, found, err := s.readIssue(ctx, group)
	if err != nil {
		return err
	}
	var seen issueRecord
	if !found {
		// The builder has not seen it yet.
		issue, err := s.GetIssue(ctx, IssueQuery{RollupQuery: q}, group)
		if err != nil {
			return err
		}
		seen = issue.Issue.times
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
	if !found {
		if seen.Last < time.Now().Add(-s.opts.MetadataTTL).UnixNano() {
			return ErrIssueNotFound // Prune may have deleted its spans meanwhile
		}
		rec.widen(seen.First, seen.Last)
	}
	rec.Resolved = 0
	if resolved {
		// Also when it is resolved already: the record may not know the newest error.
		rec.Resolved = max(time.Now().UnixNano(), rec.Last)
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

// readIssue returns the record of one group. A damaged record counts as found.
func (s *TraceStore) readIssue(ctx context.Context, group uint64) (rec issueRecord, found bool, err error) {
	recs, damaged, err := s.readIssues(ctx, []uint64{group})
	rec, found = recs[group]
	return rec, found || damaged[group] != nil, err
}

// readIssues is issueRecords for callers without a lock.
func (s *TraceStore) readIssues(ctx context.Context, groups []uint64) (map[uint64]issueRecord, map[uint64]error, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, nil, errors.New("traces: store is closed")
	}
	return s.issueRecords(ctx, groups)
}
