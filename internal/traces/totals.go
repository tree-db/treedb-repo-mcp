package traces

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// ColTotals holds one totals block and one small marker for each hour.
	ColTotals = "trace_totals"

	// ExecutionPathHourlyTotals is reported when totals come from hourly blocks.
	ExecutionPathHourlyTotals = "hourly_totals"

	// keepErrorGroup makes Prune keep the fingerprint of a plain error message
	// that it clears. When false, such spans move to the group of their error type.
	keepErrorGroup = true

	// alignPresetWindows lets RollupQuery.AlignHour take effect. When false, the
	// part of the first hour is read from the spans.
	alignPresetWindows = true

	totalsSettleTime        = 2 * time.Minute // a span may arrive this late without removing a block
	totalsOpenStep          = 5 * time.Minute // how often the block of the current hour grows
	totalsIdleWait          = 30 * time.Second
	totalsRemovedWait       = time.Second
	totalsReadPage          = 2000
	maxTotalsRefillsPerPass = 3 // bound rebuild restarts per pass when conflicts recur
)

var errTotalsRefillLimit = errors.New("traces: totals rebuild deferred after repeated refills")

// hourlyTotals is the state of the trace_totals collection of a store.
//
// A block exists only if no span that it counted was changed since. So the block
// is removed first, and the spans are changed second, both under the write lock.
type hourlyTotals struct {
	col   atomic.Pointer[collections.Collection] // nil when the store keeps no totals
	inUse atomic.Bool                            // the builder was started, so queries use blocks

	// Guarded by the write lock.
	building *totalsBuild       // there is only one builder
	removed  map[int64]struct{} // hours to build again soon

	refill atomic.Bool // the collection was replaced, so every hour is missing

	// unreadable holds the hours whose marker or block could not be read. They
	// count as missing until they are built again.
	unreadable sync.Map

	wake      chan struct{}
	afterRead func(hour int64) // optional test hook, called unlocked between the read and the first write
	failWrite func() error     // optional test hook, called before each removal and flush

	mu      sync.Mutex // guards the fields below
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// totalsBuild is the hour that the builder is reading.
type totalsBuild struct {
	hour, untilNs int64
	changed       bool // a counted span changed meanwhile
}

// totalsChange maps an hour to the oldest start time of its changed spans.
type totalsChange map[int64]int64

func (c totalsChange) note(startNs int64) {
	if startNs < 0 {
		return // no block covers it
	}
	hour := startNs / hourNs
	if oldest, ok := c[hour]; !ok || startNs < oldest {
		c[hour] = startNs
	}
}

func totalsBlockKey(hour int64) []byte  { return fmt.Appendf(nil, "h:%010d", hour) }
func totalsMarkerKey(hour int64) []byte { return fmt.Appendf(nil, "m:%010d", hour) }

type totalsMarkerDoc struct {
	V     int64 `json:"v"`
	Hour  int64 `json:"hour"`
	Until int64 `json:"until"` // exclusive end of the counted start times, in ns
}

type totalsBlockDoc struct {
	V     int64  `json:"v"`
	Hour  int64  `json:"hour"`
	Until int64  `json:"until"`
	Spans int64  `json:"spans"`
	Data  string `json:"data"` // base64, see totalsBuilder.encode
}

// readTotalsDoc reads the stored marker or block of an hour. An error means that
// the document is damaged. Apart from the version, the fields of a document with
// another version mean nothing.
func readTotalsDoc(reader *doccodec.Reader, hour int64, stored []byte) (m totalsMarkerDoc, data []byte, err error) {
	doc, err := reader.JSON(stored)
	if err != nil {
		return m, nil, err
	}
	if m, data, err = decodeTotalsDoc(doc); err != nil {
		return m, nil, err
	}
	if m.V < 1 || (m.V == totalsBlockVersion && (m.Hour != hour || m.Until <= hour*hourNs || m.Until > (hour+1)*hourNs)) {
		return m, nil, errTotalsBlock
	}
	return m, data, nil
}

// decodeTotalsDoc reads the fields of a marker or a block. data shares raw.
func decodeTotalsDoc(raw []byte) (m totalsMarkerDoc, data []byte, err error) {
	err = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "v":
			m.V, err = jsoncodec.Int64(val, dt)
		case "hour":
			m.Hour, err = jsoncodec.Int64(val, dt)
		case "until":
			m.Until, err = jsoncodec.Int64(val, dt)
		case "data":
			data = val
		}
		return err
	})
	return m, data, err
}

func (s *TraceStore) openTotals() error {
	col, err := s.openPlainCollection(ColTotals)
	if err != nil {
		return err
	}
	if s.totals.wake == nil {
		s.totals.wake = make(chan struct{}, 1)
		s.totals.removed = make(map[int64]struct{})
	}
	s.totals.col.Store(col)
	return nil
}

// withTotals calls fn, and calls it again with a new handle after an error that
// compaction or another write can cause.
func (s *TraceStore) withTotals(ctx context.Context, fn func(*collections.Collection) error) error {
	return retryCollection(ctx, &s.totals.col, s.openTotals, fn)
}

// flushTotals stores the buffered changes of trace_totals. Storage maintenance
// can move the stored collection while changes are buffered. Storage then refuses
// every later flush, and with it the checkpoints of the whole store. So changes
// do not stay buffered, and a collection that is stuck is replaced. The caller
// holds the write lock.
func (s *TraceStore) flushTotals(ctx context.Context) error {
	err := s.withTotals(ctx, func(col *collections.Collection) error {
		if s.totals.failWrite != nil {
			if err := s.totals.failWrite(); err != nil {
				return err
			}
		}
		return col.Flush()
	})
	if err == nil || ctx.Err() != nil {
		return err
	}
	return s.resetTotals(err)
}

// resetTotals replaces trace_totals with an empty collection when cause says that
// storage keeps refusing its buffered changes. The builder fills it again. Any
// other cause is returned. The caller holds the write lock.
//
// A store with a durable log keeps the collection, because there storage flushes
// before it drops, which fails for the same reason.
func (s *TraceStore) resetTotals(cause error) error {
	if s.durableLog || !isRetriableReadSpanErr(cause) {
		return cause
	}
	if _, err := s.manager.DropCollection(ColTotals); err != nil {
		return errors.Join(cause, fmt.Errorf("traces: drop collection %q: %w", ColTotals, err))
	}
	if err := s.openTotals(); err != nil {
		return errors.Join(cause, err)
	}
	if b := s.totals.building; b != nil {
		b.changed = true
	}
	s.totals.unreadable.Clear()
	if s.opts.NotifyError != nil {
		s.opts.NotifyError(fmt.Errorf("traces: hourly totals are built again, because storage failed: %w", cause))
	}
	s.totals.refill.Store(true)
	s.wakeTotals()
	return nil
}

// isTotalsFlushConflict reports whether a durability flush failed because of a
// retryable conflict in trace_totals.
func isTotalsFlushConflict(err error) bool {
	return isRetriableReadSpanErr(err) && strings.Contains(err.Error(), ColTotals)
}

// recoverTotalsFlushConflict repairs a stuck trace_totals collection after a
// durability flush reports a retryable conflict in it. The caller must not hold
// writeSem or syncSem so lock ordering stays writeSem -> syncSem.
func (s *TraceStore) recoverTotalsFlushConflict(ctx context.Context, cause error) bool {
	if s.durableLog || s.totals.col.Load() == nil || !isTotalsFlushConflict(cause) {
		return false
	}
	if err := s.lockWriteOp(ctx, "totals:recover_flush_conflict"); err != nil {
		return false
	}
	defer s.unlockWrite()
	if s.totals.col.Load() == nil {
		return false
	}
	return s.flushTotals(ctx) == nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// totalsUnreadable makes the builder replace the marker and block of an hour. It
// reports the hour once, until it is built again. It takes no lock, but callers
// may hold the write lock, so NotifyError must not use the store.
func (s *TraceStore) totalsUnreadable(hour int64, err error) {
	if _, known := s.totals.unreadable.LoadOrStore(hour, true); known {
		return
	}
	if s.opts.NotifyError != nil && !errors.Is(err, errTotalsVersion) {
		s.opts.NotifyError(fmt.Errorf("traces: totals of hour %d cannot be read: %w", hour, err))
	}
	s.wakeTotals()
}

// totalsTrusted reports whether every stored block still counts its spans. That a
// block could not be removed is only known in memory.
func (s *TraceStore) totalsTrusted() bool {
	trusted := s.totals.col.Load() != nil
	s.totals.unreadable.Range(func(_, _ any) bool {
		trusted = false
		return false
	})
	return trusted
}

func (s *TraceStore) wakeTotals() {
	select {
	case s.totals.wake <- struct{}{}:
	default:
	}
}

// removeTotals removes every block that counts one of the changed spans. The
// caller holds the write lock and changes the spans afterwards.
//
// Totals can be counted again and spans cannot, so failing storage of the totals
// does not stop the caller. The blocks are then ignored until they are replaced.
// A store with a durable log keeps its blocks after a restart, so there it is an
// error.
func (s *TraceStore) removeTotals(ctx context.Context, changed totalsChange) error {
	if s.totals.col.Load() == nil || len(changed) == 0 {
		return nil
	}
	err := s.removeTotalsBlocks(ctx, changed)
	if err == nil || ctx.Err() != nil {
		return err
	}
	if b := s.totals.building; b != nil {
		b.changed = true
	}
	if err = s.resetTotals(err); err == nil || s.durableLog {
		return err
	}
	for hour := range changed {
		s.totalsUnreadable(hour, err)
	}
	return nil
}

func (s *TraceStore) removeTotalsBlocks(ctx context.Context, changed totalsChange) error {
	var ids [][]byte
	again := make([]int64, 0, len(changed))
	for hour, oldest := range changed {
		if b := s.totals.building; b != nil && b.hour == hour && oldest < b.untilNs {
			b.changed = true
			again = append(again, hour)
		}
		marker, found, err := s.readTotalsMarker(ctx, hour)
		if err != nil {
			return err
		}
		if found && (marker.V != totalsBlockVersion || oldest < marker.Until) {
			ids = append(ids, totalsMarkerKey(hour), totalsBlockKey(hour))
			again = append(again, hour)
		}
	}
	if len(ids) > 0 {
		if err := s.withTotals(ctx, func(col *collections.Collection) error {
			if s.totals.failWrite != nil {
				if err := s.totals.failWrite(); err != nil {
					return err
				}
			}
			_, err := col.DeleteBatch(ids)
			return err
		}); err != nil {
			return fmt.Errorf("traces: remove totals: %w", err)
		}
		if err := s.flushTotals(ctx); err != nil {
			return fmt.Errorf("traces: remove totals: %w", err)
		}
	}
	if len(again) > 0 && s.totals.inUse.Load() {
		for _, hour := range again {
			s.totals.removed[hour] = struct{}{}
		}
		s.wakeTotals()
	}
	return nil
}

// readTotalsMarker returns version 0 for a marker that cannot be read, so that it
// is treated like one of another version. An error means that storage failed.
func (s *TraceStore) readTotalsMarker(ctx context.Context, hour int64) (m totalsMarkerDoc, found bool, err error) {
	err = s.withTotals(ctx, func(col *collections.Collection) error {
		raw, err := col.Get(totalsMarkerKey(hour))
		if err != nil || raw == nil {
			return err
		}
		reader, err := doccodec.NewReader(col)
		if err != nil {
			return err
		}
		defer reader.Close()
		found = true
		if m, _, err = readTotalsDoc(reader, hour, raw); err != nil {
			m = totalsMarkerDoc{}
			s.totalsUnreadable(hour, err)
		}
		return nil
	})
	if err != nil {
		return m, false, fmt.Errorf("traces: read totals marker: %w", err)
	}
	return m, found, nil
}

// StartTotals starts the builder of the hourly blocks. From then on, totals are
// answered from the blocks. It does nothing for a store that keeps no totals.
func (s *TraceStore) StartTotals() {
	if s == nil || s.totals.col.Load() == nil {
		return
	}
	t := &s.totals
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.done != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel, t.done = cancel, make(chan struct{})
	t.inUse.Store(true)
	go func() {
		defer close(t.done)
		s.runTotals(ctx)
	}()
}

func (s *TraceStore) stopTotals() {
	t := &s.totals
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	if t.done != nil {
		t.cancel()
		<-t.done
	}
}

func (s *TraceStore) runTotals(ctx context.Context) {
	for {
		if err := s.buildDueTotals(ctx, time.Now, true); err != nil && ctx.Err() == nil && s.opts.NotifyError != nil {
			s.opts.NotifyError(err)
		}
		idle := time.NewTimer(totalsIdleWait)
		select {
		case <-ctx.Done():
		case <-idle.C:
		case <-s.totals.wake:
			_ = sleepContext(ctx, totalsRemovedWait)
		}
		idle.Stop()
		if ctx.Err() != nil {
			return
		}
	}
}

// buildDueTotals builds every block that is due. Removed hours and the newest
// hours go first, also between two older hours. With pause set, it rests after
// each older hour for as long as that took.
func (s *TraceStore) buildDueTotals(ctx context.Context, now func() time.Time, pause bool) error {
	flush := func() error {
		if err := s.lockWrite(ctx); err != nil {
			return err
		}
		defer s.unlockWrite()
		if err := s.flushTotals(ctx); err != nil {
			return fmt.Errorf("traces: flush totals: %w", err)
		}
		return nil
	}
	if err := flush(); err != nil {
		return err
	}
	s.totals.refill.Store(false)
	older, oldest, err := s.missingTotals(ctx, now())
	if err != nil {
		return err
	}
	var errs []error
	build := func(hour int64) {
		if hour >= oldest && ctx.Err() == nil {
			if err := s.buildTotals(ctx, hour, now()); err != nil && len(errs) < 10 {
				errs = append(errs, fmt.Errorf("traces: build totals of hour %d: %w", hour, err))
			}
		}
	}
	refills := 0
	for {
		if err := flush(); err != nil {
			return err
		}
		if s.totals.refill.Load() {
			if refills >= maxTotalsRefillsPerPass {
				s.wakeTotals()
				return errors.Join(append(errs, errTotalsRefillLimit)...)
			}
			if s.totals.refill.Swap(false) {
				refills++
				if older, oldest, err = s.missingTotals(ctx, now()); err != nil {
					return err
				}
			}
		}
		if err := s.lockWrite(ctx); err != nil {
			return err
		}
		first := make([]int64, 0, len(s.totals.removed)+2)
		for hour := range s.totals.removed {
			first = append(first, hour)
		}
		clear(s.totals.removed)
		s.unlockWrite()
		slices.Sort(first)
		slices.Reverse(first)
		current := settledTotals(now()) / hourNs
		for _, hour := range append(first, current, current-1) {
			build(hour)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(older) == 0 {
			if len(errs) == 0 {
				s.issues.filled.Store(true)
			}
			return errors.Join(errs...)
		}
		start := time.Now()
		build(older[0])
		older = older[1:]
		if pause {
			if err := sleepContext(ctx, time.Since(start)); err != nil {
				return err
			}
		}
	}
}

// settledTotals is the time up to which the current hour can be counted.
func settledTotals(now time.Time) int64 {
	settled := now.Add(-totalsSettleTime).UnixNano()
	return settled - settled%int64(totalsOpenStep)
}

// missingTotals lists the hours without a finished block, newest first, back to
// the oldest span that Prune would keep, which starts in the hour oldest.
func (s *TraceStore) missingTotals(ctx context.Context, now time.Time) (missing []int64, oldest int64, err error) {
	first, err := s.oldestSpan(ctx, max(1, now.Add(-s.opts.MetadataTTL).UnixNano()))
	if err != nil {
		return nil, 0, fmt.Errorf("traces: find oldest span: %w", err)
	}
	current := settledTotals(now) / hourNs
	oldest = first / hourNs
	if oldest > current {
		return nil, oldest, nil
	}
	finished := make(map[int64]bool)
	if err := s.withTotals(ctx, func(col *collections.Collection) error {
		reader, err := doccodec.NewReader(col)
		if err != nil {
			return err
		}
		defer reader.Close()
		_, err = col.ScanBorrowedDocumentsRangeFunc(collections.PrimaryKeyRangeScanOptions{
			Start: totalsMarkerKey(oldest), HasStart: true, StartInclusive: true,
			End: totalsMarkerKey(current), HasEnd: true,
		}, int(current-oldest)+1, func(rec collections.BorrowedDocumentRecord) (bool, error) {
			hour, err := strconv.ParseInt(string(rec.ID[2:]), 10, 64)
			if err != nil {
				return false, err
			}
			m, _, err := readTotalsDoc(reader, hour, rec.Document)
			if err != nil {
				s.totalsUnreadable(hour, err)
			}
			_, unreadable := s.totals.unreadable.Load(hour)
			finished[hour] = !unreadable && m.V == totalsBlockVersion && m.Until == (hour+1)*hourNs
			return true, nil
		})
		return err
	}); err != nil {
		return nil, 0, fmt.Errorf("traces: list totals: %w", err)
	}
	for hour := current - 1; hour >= oldest; hour-- {
		if !finished[hour] {
			missing = append(missing, hour)
		}
	}
	return missing, oldest, nil
}

// oldestSpan returns the first start time at or after sinceNs, or math.MaxInt64.
func (s *TraceStore) oldestSpan(ctx context.Context, sinceNs int64) (int64, error) {
	col := s.spansCollection()
	view, err := col.OpenCollectionReadViewContext(s.rlsBypassContext(ctx))
	if err != nil {
		return 0, err
	}
	defer view.Close()
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	oldest := int64(math.MaxInt64)
	_, err = view.VisitIndexRangeIDs("start_ns", collections.IndexRangeOptions{
		Lower: collections.IndexRangeBound{Value: sinceNs, Inclusive: true},
		Upper: collections.IndexRangeBound{Unbounded: true},
		Limit: 1,
	}, func(id []byte) (bool, error) {
		raw, _, found, err := view.GetIntoWithFormat(id, nil)
		if err != nil || !found {
			return false, err
		}
		doc, err := reader.JSON(raw)
		if err != nil {
			return false, err
		}
		oldest, err = spanStartNsFromJSON(doc)
		return false, err
	})
	return oldest, err
}

// buildTotals counts the stored spans of one hour, updates the issues, and then
// stores the block, so that every counted error is in the issues. When a
// counted span changes meanwhile, it stores nothing and the hour is built again.
func (s *TraceStore) buildTotals(ctx context.Context, hour int64, now time.Time) error {
	startNs, untilNs := hour*hourNs, (hour+1)*hourNs
	if now.Add(-totalsSettleTime).UnixNano() < untilNs {
		untilNs = settledTotals(now)
	}
	if untilNs <= startNs {
		return nil
	}
	if err := s.lockWrite(ctx); err != nil {
		return err
	}
	marker, found, err := s.readTotalsMarker(ctx, hour)
	_, unreadable := s.totals.unreadable.Load(hour)
	if err != nil || (found && !unreadable && marker.V == totalsBlockVersion && marker.Until >= untilNs) {
		s.unlockWrite()
		return err
	}
	build := &totalsBuild{hour: hour, untilNs: untilNs}
	s.totals.building = build
	s.unlockWrite()

	b, readErr := s.countSpans(ctx, startNs, untilNs)
	if s.totals.afterRead != nil {
		s.totals.afterRead(hour)
	}
	if readErr == nil {
		readErr = s.widenIssues(ctx, build, b)
	}
	if err := s.lockWrite(ctx); err != nil {
		return err // the store is closing; the next build replaces s.totals.building
	}
	defer s.unlockWrite()
	s.totals.building = nil
	if readErr != nil || build.changed {
		return readErr
	}

	var spans int64
	for _, row := range b.rows {
		spans += row.spans
	}
	markerDoc, err := jsoncodec.Marshal(&totalsMarkerDoc{V: totalsBlockVersion, Hour: hour, Until: untilNs})
	if err != nil {
		return err
	}
	blockDoc, err := jsoncodec.Marshal(&totalsBlockDoc{
		V: totalsBlockVersion, Hour: hour, Until: untilNs, Spans: spans,
		Data: base64.StdEncoding.EncodeToString(b.encode()),
	})
	if err != nil {
		return err
	}
	ids := [][]byte{totalsMarkerKey(hour), totalsBlockKey(hour)}
	if found || unreadable {
		if err := s.withTotals(ctx, func(col *collections.Collection) error {
			_, err := col.DeleteBatch(ids)
			return err
		}); err != nil {
			return err
		}
	}
	if err := s.withTotals(ctx, func(col *collections.Collection) error {
		_, err := doccodec.InsertBatchJSON(col, ids, [][]byte{markerDoc, blockDoc})
		return err
	}); err != nil {
		return err
	}
	s.totals.unreadable.Delete(hour)
	return s.flushTotals(ctx)
}

// countSpans counts the stored spans that start in [startNs, untilNs). It reads
// them in pages so that no snapshot stays open for long.
func (s *TraceStore) countSpans(ctx context.Context, startNs, untilNs int64) (*totalsBuilder, error) {
	bypassCtx := s.rlsBypassContext(ctx)
	ids, err := s.findIDsByStartNsRange(ctx, bypassCtx,
		collections.IndexRangeBound{Value: startNs, Inclusive: true},
		collections.IndexRangeBound{Value: untilNs, Inclusive: false})
	if err != nil {
		return nil, err
	}
	b := newTotalsBuilder()
	var rawBuf, scratch []byte
	var rec SpanRecord
	for page := range slices.Chunk(ids, totalsReadPage) {
		reader, err := doccodec.NewReader(s.spansCollection())
		if err != nil {
			return nil, err
		}
		for _, id := range page {
			var doc []byte
			var found bool
			if err = ctx.Err(); err != nil {
				break
			}
			if doc, rawBuf, found, err = reader.GetIntoJSONContext(bypassCtx, id, rawBuf); err != nil {
				break
			}
			if !found {
				continue
			}
			if err = decodeSpanMetadataWithScratch(doc, &rec, &scratch); err != nil {
				break
			}
			b.add(&rec)
		}
		_ = reader.Close()
		if err != nil {
			return nil, err
		}
	}
	return b, nil
}

// storedTotals returns the blocks that lie completely in [sinceNs, untilNs),
// oldest first. It leaves out blocks that cannot be read.
func (s *TraceStore) storedTotals(ctx context.Context, sinceNs, untilNs int64) ([]*totalsBlock, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, errors.New("traces: store is closed")
	}
	firstHour := (sinceNs-1)/hourNs + 1 // the first full hour
	var blocks []*totalsBlock
	err := s.withTotals(ctx, func(col *collections.Collection) error {
		type storedBlock struct {
			hour int64
			doc  []byte
		}
		var docs []storedBlock
		if _, err := col.ScanBorrowedDocumentsRangeFunc(collections.PrimaryKeyRangeScanOptions{
			Start: totalsBlockKey(firstHour), HasStart: true, StartInclusive: true,
			End: totalsBlockKey(untilNs / hourNs), HasEnd: true, EndInclusive: true,
		}, 1<<30, func(rec collections.BorrowedDocumentRecord) (bool, error) {
			hour, err := strconv.ParseInt(string(rec.ID[2:]), 10, 64)
			if err != nil {
				return false, err
			}
			if _, unreadable := s.totals.unreadable.Load(hour); !unreadable {
				docs = append(docs, storedBlock{hour, bytes.Clone(rec.Document)})
			}
			return true, ctx.Err()
		}); err != nil {
			return err
		}

		blocks = make([]*totalsBlock, len(docs))
		errs := make([]error, min(8, runtime.GOMAXPROCS(0), len(docs)))
		var next atomic.Int64
		var wg sync.WaitGroup
		for w := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				reader, err := doccodec.NewReader(col)
				if err != nil {
					errs[w] = err
					return
				}
				defer reader.Close()
				for i := next.Add(1) - 1; i < int64(len(docs)); i = next.Add(1) - 1 {
					var err error
					if blocks[i], err = readTotalsBlock(reader, docs[i].hour, docs[i].doc, untilNs); err != nil {
						s.totalsUnreadable(docs[i].hour, err)
					}
				}
			}()
		}
		wg.Wait()
		return errors.Join(errs...)
	})
	if err != nil {
		return nil, fmt.Errorf("traces: read totals: %w", err)
	}
	return slices.DeleteFunc(blocks, func(b *totalsBlock) bool { return b == nil }), nil
}

// readTotalsBlock returns nil for a block that also counts spans at or after
// untilNs. An error means that the block has to be built again.
func readTotalsBlock(reader *doccodec.Reader, hour int64, stored []byte, untilNs int64) (*totalsBlock, error) {
	m, data, err := readTotalsDoc(reader, hour, stored)
	if err != nil {
		return nil, err
	}
	if m.V != totalsBlockVersion {
		return nil, errTotalsVersion
	}
	if m.Until > untilNs {
		return nil, nil
	}
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(data)))
	n, err := base64.StdEncoding.Decode(raw, data)
	if err != nil {
		return nil, err
	}
	return decodeTotalsBlock(raw[:n], hour*hourNs, m.Until)
}

// totalsRead is the answer to a window: stored blocks, and live ones made from
// the spans that no stored block counts.
type totalsRead struct {
	blocks      []*totalsBlock
	coveredFrom int64 // nothing before it was counted
	truncated   bool  // there are spans before coveredFrom
	docReads    int
}

// readTotals collects the totals from f.sinceNs, which must be set, to f.untilNs.
// The caller still has to check scope and filters on each row.
//
// It reads at most f.maxScanSpans spans, newest first. When there are more, it
// leaves out the hour where it stopped and everything older.
func (s *TraceStore) readTotals(ctx context.Context, f spanScanFilter, useBlocks bool) (totalsRead, error) {
	endNs := int64(math.MaxInt64)
	if f.untilNs > 0 && f.untilNs < math.MaxInt64 {
		endNs = f.untilNs + 1
	}
	out := totalsRead{coveredFrom: f.sinceNs}
	// The scan applies filters only when no block is used, because then the
	// engine may have to enforce the scope.
	live := f
	if useBlocks {
		live = spanScanFilter{}
		var err error
		if out.blocks, err = s.storedTotals(ctx, f.sinceNs, endNs); err != nil {
			return out, err
		}
	}
	stored := out.blocks
	budget := f.maxScanSpans
	for gapEnd, i := endNs, len(stored)-1; i >= -1; i-- {
		gapStart := f.sinceNs
		if i >= 0 {
			gapStart = stored[i].untilNs
		}
		if gapStart < gapEnd {
			live.sinceNs, live.untilNs, live.maxScanSpans = gapStart, gapEnd-1, budget
			hours := make(map[int64]*totalsBuilder)
			oldest := int64(math.MaxInt64)
			seen, reads, truncated, err := s.scanFilteredSpansWithStats(ctx, live, func(rec *SpanRecord) {
				hour := rec.StartNs / hourNs
				oldest = min(oldest, hour)
				if hours[hour] == nil {
					hours[hour] = newTotalsBuilder()
				}
				hours[hour].add(rec)
			})
			out.docReads += reads
			budget -= seen
			if err != nil {
				return out, err
			}
			if truncated {
				out.truncated, out.coveredFrom = true, gapEnd
				if len(hours) > 0 {
					out.coveredFrom = (oldest + 1) * hourNs
					delete(hours, oldest)
				}
			}
			for hour, b := range hours {
				block, err := decodeTotalsBlock(b.encode(), hour*hourNs, (hour+1)*hourNs)
				if err != nil {
					return out, err
				}
				out.blocks = append(out.blocks, block)
			}
			if truncated {
				break
			}
		}
		if i >= 0 {
			gapEnd = stored[i].startNs
		}
	}
	if out.truncated {
		out.blocks = slices.DeleteFunc(out.blocks, func(b *totalsBlock) bool { return b.startNs < out.coveredFrom })
	}
	return out, nil
}
