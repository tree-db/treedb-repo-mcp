package traces

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	pruneDeleteChunk                = 128
	pruneStripScanChunk             = 512
	pruneStripUpdateChunk           = 128
	pruneStripRLSUpdateChunk        = 128
	pruneStripRLSScanChunk          = 512
	pruneStripBackgroundScanChunk   = 128
	pruneStripBackgroundUpdateChunk = 32
	pruneStripSlowHoldLog           = 2 * time.Second
	pruneStripScanWindow            = 1 * time.Hour
	pruneWriterYieldWait            = 5 * time.Millisecond
	pruneStripWatermarkFile         = ".prune_strip_watermark_v1"
)

// ErrPruneSync wraps durable sync failures during Prune finalization so
// callers can distinguish a clean background deadline pause from a sync error.
var ErrPruneSync = errors.New("traces: prune sync")

type pruneBackgroundChunkDelayKey struct{}

// WithPruneBackgroundPacing attaches a cooperative inter-chunk delay to ctx so
// background Prune sweeps make steady progress without pegging a CPU core or
// starving concurrent storage maintenance and value-log GC.
func WithPruneBackgroundPacing(ctx context.Context, delay time.Duration) context.Context {
	if delay <= 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, pruneBackgroundChunkDelayKey{}, delay)
}

func pruneBackgroundChunkDelay(ctx context.Context) time.Duration {
	if ctx == nil {
		return 0
	}
	if d, ok := ctx.Value(pruneBackgroundChunkDelayKey{}).(time.Duration); ok && d > 0 {
		return d
	}
	return 0
}

type persistedPruneStripWatermark struct {
	CoveredFromNs   int64 `json:"covered_from_ns"`
	StrippedUntilNs int64 `json:"stripped_until_ns"`
}

type pruneStripWindowCursor struct {
	valid       bool
	hasBounds   bool
	winStartNs  int64
	winEndNs    int64
	gen         uint64
	rls         bool
	lastStartNs int64
	lastDocID   []byte
}

func (s *TraceStore) pruneStripWatermarkPath() string {
	if s == nil || strings.TrimSpace(s.dir) == "" {
		return ""
	}
	return filepath.Join(s.dir, pruneStripWatermarkFile)
}

func (s *TraceStore) loadPruneStripWatermarkLocked() error {
	if s == nil || s.pruneWatermarkLoaded {
		return nil
	}
	path := s.pruneStripWatermarkPath()
	if path == "" {
		s.pruneWatermarkLoaded = true
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.pruneWatermarkLoaded = true
			return nil
		}
		// Keep pruneWatermarkLoaded=false so transient read errors stay retryable
		// and never allow backfills to bypass an unreadable on-disk watermark.
		return err
	}
	s.pruneWatermarkLoaded = true
	if len(raw) == 0 {
		return nil
	}
	var wm persistedPruneStripWatermark
	var gotCovered, gotStripped bool
	if err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "covered_from_ns":
			v, err := jsoncodec.Int64(val, dt)
			if err != nil {
				return err
			}
			wm.CoveredFromNs = v
			gotCovered = true
		case "stripped_until_ns":
			v, err := jsoncodec.Int64(val, dt)
			if err != nil {
				return err
			}
			wm.StrippedUntilNs = v
			gotStripped = true
		}
		return nil
	}); err != nil || !gotCovered || !gotStripped {
		return nil
	}
	if wm.StrippedUntilNs <= wm.CoveredFromNs {
		return nil
	}
	s.hasPersistedPruneStripWatermark = true
	s.persistedPruneStripCoveredFromNs = wm.CoveredFromNs
	s.persistedPruneStrippedUntilNs = wm.StrippedUntilNs
	if !s.hasPruneStripWatermark {
		s.hasPruneStripWatermark = true
		s.pruneStripCoveredFromNs = wm.CoveredFromNs
		s.pruneStrippedUntilNs = wm.StrippedUntilNs
	}
	return nil
}

func syncParentDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func writePruneStripWatermarkFile(path string, wm persistedPruneStripWatermark, has bool) (renamed bool, err error) {
	if path == "" {
		return false, nil
	}
	if !has || wm.StrippedUntilNs <= wm.CoveredFromNs {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		return true, syncParentDir(path)
	}
	raw, err := jsoncodec.Marshal(wm)
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".prune_strip_watermark_v1.*.tmp")
	if err != nil {
		return false, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return false, err
	}
	cleanup = false
	return true, syncParentDir(path)
}

func (s *TraceStore) isPruneMutationsDurable() bool {
	if s == nil {
		return false
	}
	return s.pruneStripGen.Load() == s.pruneStripSyncedGen.Load() &&
		s.pruneMutationGen.Load() == s.pruneSyncedGen.Load()
}

func (s *TraceStore) persistPruneStripWatermarkIfDurable(expectedGen uint64) error {
	if s == nil {
		return nil
	}
	path := s.pruneStripWatermarkPath()
	if path == "" {
		return nil
	}
	s.pruneWatermarkPersistMu.Lock()
	defer s.pruneWatermarkPersistMu.Unlock()

	if !s.isPruneMutationsDurable() {
		return nil
	}
	s.pruneWatermarkMu.Lock()
	if s.pruneWatermarkGen != expectedGen || s.pruneWatermarkPendingRewind || s.pruneStrippableInFlight > 0 {
		s.pruneWatermarkMu.Unlock()
		return nil
	}
	has := s.hasPruneStripWatermark
	wm := persistedPruneStripWatermark{
		CoveredFromNs:   s.pruneStripCoveredFromNs,
		StrippedUntilNs: s.pruneStrippedUntilNs,
	}
	s.pruneWatermarkMu.Unlock()
	if !s.isPruneMutationsDurable() {
		return nil
	}
	renamed, err := writePruneStripWatermarkFile(path, wm, has)
	if err != nil {
		if renamed {
			// Rename/remove succeeded on disk but directory sync failed: either
			// the old or new file may survive a crash. Conservatively widen
			// tracked persisted bounds to the union of old and new versions so
			// any future backfill overlapping either version must durably
			// rewind and fsync the parent directory before inserting.
			s.pruneWatermarkMu.Lock()
			if has && wm.StrippedUntilNs > wm.CoveredFromNs {
				if !s.hasPersistedPruneStripWatermark {
					s.hasPersistedPruneStripWatermark = true
					s.persistedPruneStripCoveredFromNs = wm.CoveredFromNs
					s.persistedPruneStrippedUntilNs = wm.StrippedUntilNs
				} else {
					if wm.CoveredFromNs < s.persistedPruneStripCoveredFromNs {
						s.persistedPruneStripCoveredFromNs = wm.CoveredFromNs
					}
					if wm.StrippedUntilNs > s.persistedPruneStrippedUntilNs {
						s.persistedPruneStrippedUntilNs = wm.StrippedUntilNs
					}
				}
			}
			s.pruneWatermarkMu.Unlock()
		}
		return err
	}
	s.pruneWatermarkMu.Lock()
	// pruneWatermarkPersistMu serializes all disk writes, so whatever
	// writePruneStripWatermarkFile just persisted IS the exact on-disk file
	// even if a non-overlapping write bumped pruneWatermarkGen during I/O.
	if has && wm.StrippedUntilNs > wm.CoveredFromNs {
		s.hasPersistedPruneStripWatermark = true
		s.persistedPruneStripCoveredFromNs = wm.CoveredFromNs
		s.persistedPruneStrippedUntilNs = wm.StrippedUntilNs
	} else {
		s.hasPersistedPruneStripWatermark = false
		s.persistedPruneStripCoveredFromNs = 0
		s.persistedPruneStrippedUntilNs = 0
	}
	if s.pruneWatermarkGen == expectedGen && !s.pruneWatermarkPendingRewind {
		s.pruneWatermarkDirty = false
	}
	s.pruneWatermarkMu.Unlock()
	return nil
}

func (s *TraceStore) hasUnpublishedPruneStripWatermark() (bool, uint64) {
	if s == nil {
		return false, 0
	}
	s.pruneWatermarkMu.Lock()
	defer s.pruneWatermarkMu.Unlock()
	if !s.pruneWatermarkDirty || s.pruneWatermarkPendingRewind || s.pruneStrippableInFlight > 0 {
		return false, 0
	}
	return true, s.pruneWatermarkGen
}

// batchNeedsWatermarkRewind reports whether any strippable span in spans falls
// within the live or persisted Tier-1 prune strip watermark (zero disk I/O).
func (s *TraceStore) batchNeedsWatermarkRewind(spans []SpanRecord) bool {
	if s == nil || len(spans) == 0 {
		return false
	}
	s.pruneWatermarkMu.Lock()
	defer s.pruneWatermarkMu.Unlock()
	if !s.pruneWatermarkLoaded {
		if err := s.loadPruneStripWatermarkLocked(); err != nil {
			// Unreadable on-disk watermark: let noteStrippableWritesBeforeInsert handle it.
			return false
		}
	}
	if !s.hasPruneStripWatermark && !s.hasPersistedPruneStripWatermark {
		return false
	}
	for i := range spans {
		if !hasStrippablePayload(&spans[i]) {
			continue
		}
		ts := spans[i].StartNs
		if s.hasPruneStripWatermark && ts >= s.pruneStripCoveredFromNs && ts < s.pruneStrippedUntilNs {
			return true
		}
		if s.hasPersistedPruneStripWatermark && ts >= s.persistedPruneStripCoveredFromNs && ts < s.persistedPruneStrippedUntilNs {
			return true
		}
	}
	return false
}

var pruneStripPrepBudget = 250 * time.Millisecond

type pruneStripSpanRange struct {
	startNs  int64
	endNs    int64
	backward bool // true when extending pruneStripCoveredFromNs downward so each window stays contiguous
}

// noteStrippableWritesBeforeInsert durably shrinks/removes the persisted Tier-1
// watermark before a backfill span is inserted and marks the strippable batch
// as in-flight until the returned release callback runs (after insert + post-insert
// invalidation). This prevents both crash-time watermark over-coverage and
// concurrent empty Prune scans from publishing coverage during an in-flight insert.
func (s *TraceStore) noteStrippableWritesBeforeInsert(spans []SpanRecord) (func(), error) {
	noop := func() {}
	if s == nil || len(spans) == 0 {
		return noop, nil
	}
	// Skip watermark reading/rewinding completely for payload-free batches:
	// metadata-only spans cannot invalidate Tier-1 strip coverage, so an
	// unreadable on-disk watermark must never block payload-free ingestion.
	hasAny := false
	var minAll int64
	for i := range spans {
		if !hasStrippablePayload(&spans[i]) {
			continue
		}
		ts := spans[i].StartNs
		if !hasAny || ts < minAll {
			hasAny = true
			minAll = ts
		}
	}
	if !hasAny {
		return noop, nil
	}
	// Fast path (99.99% of fresh span batches): check under pruneWatermarkMu
	// without acquiring pruneWatermarkPersistMu so unrelated fresh writes
	// holding writeSem never wait behind a background watermark fsync. Any span
	// overlapping either persisted or live coverage falls through to the
	// pruneWatermarkPersistMu slow path so it serializes with an in-flight publish.
	s.pruneWatermarkMu.Lock()
	if s.pruneWatermarkLoaded && !s.pruneWatermarkPendingRewind {
		overlapsCoverage := false
		for i := range spans {
			if !hasStrippablePayload(&spans[i]) {
				continue
			}
			ts := spans[i].StartNs
			if (s.hasPersistedPruneStripWatermark && ts >= s.persistedPruneStripCoveredFromNs && ts < s.persistedPruneStrippedUntilNs) ||
				(s.hasPruneStripWatermark && ts >= s.pruneStripCoveredFromNs && ts < s.pruneStrippedUntilNs) {
				overlapsCoverage = true
				break
			}
		}
		if !overlapsCoverage {
			if (s.pruneStripActivePasses > 0 && minAll < s.pruneStripActiveMaxCutoff) ||
				(s.pruneStripCursor.valid && (!s.pruneStripCursor.hasBounds || minAll < s.pruneStripCursor.winEndNs)) {
				s.pruneWatermarkGen++
				s.pruneStripCursor = pruneStripWindowCursor{}
			}
			s.pruneStrippableInFlight++
			s.pruneWatermarkMu.Unlock()
			var released atomic.Bool
			return func() {
				if released.CompareAndSwap(false, true) {
					s.pruneWatermarkMu.Lock()
					s.pruneStrippableInFlight--
					if s.pruneStrippableInFlight < 0 {
						s.pruneStrippableInFlight = 0
					}
					s.pruneWatermarkMu.Unlock()
				}
			}, nil
		}
	}
	s.pruneWatermarkMu.Unlock()

	var (
		hasLiveRewind bool
		minLiveRewind int64
		hasDiskRewind bool
		minDiskRewind int64
		needDiskWrite bool
		targetDiskHas bool
		targetDiskWM  persistedPruneStripWatermark
		persistPath   string
	)
	s.pruneWatermarkPersistMu.Lock()
	defer s.pruneWatermarkPersistMu.Unlock()

	s.pruneWatermarkMu.Lock()
	if err := s.loadPruneStripWatermarkLocked(); err != nil {
		s.pruneWatermarkMu.Unlock()
		return noop, err
	}
	for i := range spans {
		if !hasStrippablePayload(&spans[i]) {
			continue
		}
		ts := spans[i].StartNs
		if s.hasPruneStripWatermark && ts >= s.pruneStripCoveredFromNs && ts < s.pruneStrippedUntilNs {
			if !hasLiveRewind || ts < minLiveRewind {
				hasLiveRewind = true
				minLiveRewind = ts
			}
		}
		if s.hasPersistedPruneStripWatermark && ts >= s.persistedPruneStripCoveredFromNs && ts < s.persistedPruneStrippedUntilNs {
			if !hasDiskRewind || ts < minDiskRewind {
				hasDiskRewind = true
				minDiskRewind = ts
			}
		}
	}
	if hasLiveRewind {
		if minLiveRewind <= s.pruneStripCoveredFromNs {
			s.hasPruneStripWatermark = false
			s.pruneStripCoveredFromNs = 0
			s.pruneStrippedUntilNs = 0
		} else {
			s.pruneStrippedUntilNs = minLiveRewind
		}
		s.pruneWatermarkGen++
		s.pruneStripCursor = pruneStripWindowCursor{}
	} else if hasAny && ((s.pruneStripActivePasses > 0 && minAll < s.pruneStripActiveMaxCutoff) ||
		(s.pruneStripCursor.valid && (!s.pruneStripCursor.hasBounds || minAll < s.pruneStripCursor.winEndNs))) {
		s.pruneWatermarkGen++
		s.pruneStripCursor = pruneStripWindowCursor{}
	}

	if hasDiskRewind {
		if minDiskRewind <= s.persistedPruneStripCoveredFromNs {
			s.hasPersistedPruneStripWatermark = false
			s.persistedPruneStripCoveredFromNs = 0
			s.persistedPruneStrippedUntilNs = 0
		} else {
			s.persistedPruneStrippedUntilNs = minDiskRewind
		}
		s.pruneWatermarkPendingRewind = true
	}
	if s.pruneWatermarkPendingRewind {
		needDiskWrite = true
		targetDiskHas = s.hasPersistedPruneStripWatermark
		targetDiskWM = persistedPruneStripWatermark{
			CoveredFromNs:   s.persistedPruneStripCoveredFromNs,
			StrippedUntilNs: s.persistedPruneStrippedUntilNs,
		}
		persistPath = s.pruneStripWatermarkPath()
	}
	if hasAny {
		s.pruneStrippableInFlight++
	}
	s.pruneWatermarkMu.Unlock()

	var released atomic.Bool
	release := noop
	if hasAny {
		release = func() {
			if released.CompareAndSwap(false, true) {
				s.pruneWatermarkMu.Lock()
				s.pruneStrippableInFlight--
				if s.pruneStrippableInFlight < 0 {
					s.pruneStrippableInFlight = 0
				}
				s.pruneWatermarkMu.Unlock()
			}
		}
	}

	if needDiskWrite && persistPath != "" {
		if _, err := writePruneStripWatermarkFile(persistPath, targetDiskWM, targetDiskHas); err != nil {
			// Keep pruneWatermarkPendingRewind=true so retries must complete
			// the durable rewind before inserting; release in-flight marker.
			release()
			return noop, err
		}
		s.pruneWatermarkMu.Lock()
		// Clear pending flag only if no newer rewind shrank persisted bounds
		// further while writing (serialized by pruneWatermarkPersistMu).
		s.pruneWatermarkPendingRewind = false
		s.pruneWatermarkMu.Unlock()
	}
	return release, nil
}

// noteStrippableWritesAfterInsert bumps pruneWatermarkGen after insertBatchEncoded
// completes under writeSem so any concurrent Prune pass that registered between
// BeforeInsert and insertBatchEncoded cannot certify a range covering the newly
// inserted spans.
func (s *TraceStore) noteStrippableWritesAfterInsert(spans []SpanRecord) {
	if s == nil || len(spans) == 0 {
		return
	}
	s.pruneWatermarkMu.Lock()
	for i := range spans {
		if !hasStrippablePayload(&spans[i]) {
			continue
		}
		ts := spans[i].StartNs
		if s.hasPruneStripWatermark && ts >= s.pruneStripCoveredFromNs && ts < s.pruneStrippedUntilNs {
			if ts <= s.pruneStripCoveredFromNs {
				s.hasPruneStripWatermark = false
				s.pruneStripCoveredFromNs = 0
				s.pruneStrippedUntilNs = 0
			} else {
				s.pruneStrippedUntilNs = ts
			}
			s.pruneWatermarkGen++
			s.pruneStripCursor = pruneStripWindowCursor{}
		} else if (s.pruneStripActivePasses > 0 && ts < s.pruneStripActiveMaxCutoff) ||
			(s.pruneStripCursor.valid && (!s.pruneStripCursor.hasBounds || ts < s.pruneStripCursor.winEndNs)) {
			s.pruneWatermarkGen++
			s.pruneStripCursor = pruneStripWindowCursor{}
		}
	}
	s.pruneWatermarkMu.Unlock()
}

func (s *TraceStore) noteStrippableWrite(startNs int64) {
	spans := []SpanRecord{{StartNs: startNs, InputText: "x"}}
	release, _ := s.noteStrippableWritesBeforeInsert(spans)
	s.noteStrippableWritesAfterInsert(spans)
	release()
}

func (s *TraceStore) beginPruneStripPass(metaCutoff, payloadCutoff int64) (ranges []pruneStripSpanRange, genBefore uint64, finish func()) {
	s.pruneWatermarkMu.Lock()
	_ = s.loadPruneStripWatermarkLocked()
	s.pruneStripActivePasses++
	if s.pruneStripActivePasses == 1 || payloadCutoff > s.pruneStripActiveMaxCutoff {
		s.pruneStripActiveMaxCutoff = payloadCutoff
	}
	switch {
	case !s.hasPruneStripWatermark || metaCutoff >= s.pruneStrippedUntilNs || payloadCutoff <= s.pruneStripCoveredFromNs:
		ranges = []pruneStripSpanRange{{startNs: metaCutoff, endNs: payloadCutoff}}
	default:
		if metaCutoff < s.pruneStripCoveredFromNs {
			hi := s.pruneStripCoveredFromNs
			if payloadCutoff < hi {
				hi = payloadCutoff
			}
			if metaCutoff < hi {
				ranges = append(ranges, pruneStripSpanRange{startNs: metaCutoff, endNs: hi, backward: true})
			}
		}
		if s.pruneStrippedUntilNs < payloadCutoff {
			lo := s.pruneStrippedUntilNs
			if metaCutoff > lo {
				lo = metaCutoff
			}
			if lo < payloadCutoff {
				ranges = append(ranges, pruneStripSpanRange{startNs: lo, endNs: payloadCutoff})
			}
		}
	}
	genBefore = s.pruneWatermarkGen
	s.pruneWatermarkMu.Unlock()
	return ranges, genBefore, func() {
		s.pruneWatermarkMu.Lock()
		s.pruneStripActivePasses--
		if s.pruneStripActivePasses <= 0 {
			s.pruneStripActivePasses = 0
			s.pruneStripActiveMaxCutoff = 0
		}
		s.pruneWatermarkMu.Unlock()
	}
}

func (s *TraceStore) advancePruneStripWatermark(winStart, winEnd int64, genBefore uint64) bool {
	if s == nil || winEnd <= winStart {
		return false
	}
	s.pruneWatermarkMu.Lock()
	defer s.pruneWatermarkMu.Unlock()
	if s.pruneWatermarkGen != genBefore || s.pruneStrippableInFlight > 0 {
		return false
	}
	if !s.hasPruneStripWatermark {
		s.hasPruneStripWatermark = true
		s.pruneStripCoveredFromNs = winStart
		s.pruneStrippedUntilNs = winEnd
		s.pruneWatermarkDirty = true
		return true
	}
	if winStart > s.pruneStrippedUntilNs || winEnd < s.pruneStripCoveredFromNs {
		// Disjoint newer retention window (e.g. metaCutoff advanced past prior watermark).
		if winStart > s.pruneStrippedUntilNs {
			s.pruneStripCoveredFromNs = winStart
			s.pruneStrippedUntilNs = winEnd
			s.pruneWatermarkDirty = true
		}
		return true
	}
	if winStart < s.pruneStripCoveredFromNs {
		s.pruneStripCoveredFromNs = winStart
		s.pruneWatermarkDirty = true
	}
	if winEnd > s.pruneStrippedUntilNs {
		s.pruneStrippedUntilNs = winEnd
		s.pruneWatermarkDirty = true
	}
	return true
}

func (s *TraceStore) pruneStripWatermark() (int64, bool) {
	if s == nil {
		return 0, false
	}
	s.pruneWatermarkMu.Lock()
	defer s.pruneWatermarkMu.Unlock()
	_ = s.loadPruneStripWatermarkLocked()
	return s.pruneStrippedUntilNs, s.hasPruneStripWatermark
}

func (s *TraceStore) peekPruneStripWindowCursor(gen uint64, rls bool) pruneStripWindowCursor {
	if s == nil {
		return pruneStripWindowCursor{}
	}
	s.pruneWatermarkMu.Lock()
	defer s.pruneWatermarkMu.Unlock()
	c := s.pruneStripCursor
	if !c.valid || c.gen != gen || c.rls != rls {
		return pruneStripWindowCursor{}
	}
	return pruneStripWindowCursor{
		valid:       true,
		hasBounds:   c.hasBounds,
		winStartNs:  c.winStartNs,
		winEndNs:    c.winEndNs,
		gen:         c.gen,
		rls:         c.rls,
		lastStartNs: c.lastStartNs,
		lastDocID:   append([]byte(nil), c.lastDocID...),
	}
}

func (s *TraceStore) loadPruneStripWindowCursor(hasBounds bool, winStartNs, winEndNs int64, gen uint64, rls bool) pruneStripWindowCursor {
	if s == nil {
		return pruneStripWindowCursor{}
	}
	s.pruneWatermarkMu.Lock()
	defer s.pruneWatermarkMu.Unlock()
	c := s.pruneStripCursor
	if !c.valid || c.gen != gen || c.rls != rls || c.hasBounds != hasBounds {
		return pruneStripWindowCursor{}
	}
	// Accept sub-slices of the saved window [c.winStartNs, c.winEndNs) as the
	// retention clock advances, but never apply the cursor to a newly eligible
	// range extending past c.winEndNs or below c.winStartNs.
	if hasBounds && (winStartNs < c.winStartNs || winEndNs > c.winEndNs) {
		return pruneStripWindowCursor{}
	}
	return pruneStripWindowCursor{
		valid:       true,
		hasBounds:   c.hasBounds,
		winStartNs:  c.winStartNs,
		winEndNs:    c.winEndNs,
		gen:         c.gen,
		rls:         c.rls,
		lastStartNs: c.lastStartNs,
		lastDocID:   append([]byte(nil), c.lastDocID...),
	}
}

func (s *TraceStore) savePruneStripWindowCursor(hasBounds bool, winStartNs, winEndNs int64, gen uint64, rls bool, lastStartNs int64, lastDocID []byte) {
	if s == nil || len(lastDocID) == 0 {
		return
	}
	s.pruneWatermarkMu.Lock()
	defer s.pruneWatermarkMu.Unlock()
	if s.pruneWatermarkGen != gen || s.pruneStrippableInFlight > 0 {
		return
	}
	s.pruneStripCursor = pruneStripWindowCursor{
		valid:       true,
		hasBounds:   hasBounds,
		winStartNs:  winStartNs,
		winEndNs:    winEndNs,
		gen:         gen,
		rls:         rls,
		lastStartNs: lastStartNs,
		lastDocID:   append([]byte(nil), lastDocID...),
	}
}

func (s *TraceStore) clearPruneStripWindowCursor(gen uint64) {
	if s == nil {
		return
	}
	s.pruneWatermarkMu.Lock()
	if s.pruneStripCursor.valid && s.pruneStripCursor.gen == gen {
		s.pruneStripCursor = pruneStripWindowCursor{}
	}
	s.pruneWatermarkMu.Unlock()
}

func yieldPruneBetweenChunks(ctx context.Context, waiters *atomic.Int64, mutated bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.Gosched()
	var wait time.Duration
	if mutated {
		wait = pruneBackgroundChunkDelay(ctx)
	}
	if waiters != nil && waiters.Load() > 0 && pruneWriterYieldWait > wait {
		wait = pruneWriterYieldWait
	}
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func (s *TraceStore) findIDsByStartNsRangeWithLimit(ctx context.Context, bypassCtx context.Context, lower, upper collections.IndexRangeBound, limit int) ([][]byte, error) {
	var ids [][]byte
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		if cErr := ctx.Err(); cErr != nil {
			return nil, cErr
		}
		col := s.spansCollection()
		if col == nil {
			return nil, nil
		}
		if s.opts.EnableEngineRLS {
			idSet, evalErr := col.EvaluateIndexPredicate(bypassCtx, collections.IndexedScalarPredicate{
				IndexName: "start_ns",
				Op:        collections.IndexedPredicateRange,
				Lower:     lower,
				Upper:     upper,
			})
			ids = idSet.IDs
			if limit > 0 && len(ids) > limit {
				ids = ids[:limit]
			}
			err = evalErr
		} else {
			ids, _, err = col.FindByIndexRange("start_ns", collections.IndexRangeOptions{
				Lower: lower,
				Upper: upper,
				Limit: limit,
			})
		}
		if err == nil || !isRetriableReadSpanErr(err) || attempt == 5 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(writeSpanRetryBackoff(attempt)):
		}
	}
	return ids, err
}

func (s *TraceStore) findIDsByStartNsRange(ctx context.Context, bypassCtx context.Context, lower, upper collections.IndexRangeBound) ([][]byte, error) {
	return s.findIDsByStartNsRangeWithLimit(ctx, bypassCtx, lower, upper, 0)
}

// Prune runs two-tier sliding-window TTL maintenance on traces-db:
//   - Tier 1 (RawPayloadTTL, default 14d): strips heavy payload fields
//     (input_text, output_text, tool_args_json, tool_result_text, error_message,
//     attributes_json) on spans older than RawPayloadTTL while preserving typed
//     metadata/error_type/token/cost fields for long-term rollups. A plain error
//     message leaves its group fingerprint behind in error_group.
//   - Tier 2 (MetadataTTL, default 90d): deletes expired SpanRecord documents
//     older than MetadataTTL, and prunes expired user-override records in
//     trace_issues whose group has no remaining live spans past MetadataTTL.
//
// Index scans and the final syncDurable run outside the write lock, and each
// delete/strip batch acquires writeSem only for a small bounded chunk before
// closing its snapshot reader, releasing writeSem, and yielding to any waiting
// foreground writers.
func (s *TraceStore) Prune(ctx context.Context, now time.Time) (PruneResult, error) {
	var res PruneResult
	if s == nil {
		return res, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.spansCollection() == nil {
		return res, nil
	}

	finishPrune := func(retErr error) (PruneResult, error) {
		dirtyWM, dirtyGen := s.hasUnpublishedPruneStripWatermark()
		needSync := res.StrippedPayloads > 0 || res.DeletedSpans > 0 || !s.isPruneMutationsDurable()
		_, hasDeadline := ctx.Deadline()
		if retErr == nil && !hasDeadline {
			if needSync {
				if syncErr := s.syncDurable(); syncErr != nil {
					return res, fmt.Errorf("%w: %w", ErrPruneSync, syncErr)
				}
			}
			if dirtyWM {
				_ = s.persistPruneStripWatermarkIfDurable(dirtyGen)
			}
			return res, nil
		}
		if retErr == nil || errors.Is(retErr, context.DeadlineExceeded) {
			// For any deadline-bound call (whether scan completed, returned
			// Incomplete, or hit DeadlineExceeded), run durable sync + watermark
			// publication in a lifecycle-managed worker (drained by Close before
			// DB teardown) under ONE shared 5s wall-clock cap so Prune never
			// holds s.mu.RUnlock() past the finalization budget.
			if needSync || dirtyWM {
				s.pruneFinalSyncMu.Lock()
				closing := s.pruneFinalSyncClosing.Load()
				if !closing {
					s.pruneFinalSyncWG.Add(1)
				}
				s.pruneFinalSyncMu.Unlock()
				if closing {
					res.Incomplete = true
					return res, retErr
				}
				done := make(chan error, 1)
				saveWM := dirtyWM
				saveGen := dirtyGen
				go func() {
					defer s.pruneFinalSyncWG.Done()
					var syncErr error
					if needSync {
						syncErr = s.syncDurable()
					}
					if syncErr == nil && saveWM {
						_ = s.persistPruneStripWatermarkIfDurable(saveGen)
					}
					done <- syncErr
				}()
				timer := time.NewTimer(5 * time.Second)
				select {
				case syncErr := <-done:
					timer.Stop()
					if syncErr != nil {
						wrapped := fmt.Errorf("%w: %w", ErrPruneSync, syncErr)
						if retErr != nil {
							return res, errors.Join(retErr, wrapped)
						}
						return res, wrapped
					}
				case <-timer.C:
					// Finalization continues in the managed worker; mark
					// Incomplete so callers do not treat mutations as durable yet.
					res.Incomplete = true
				}
			}
		}
		return res, retErr
	}

	bypassCtx := s.rlsBypassContext(ctx)
	metaCutoff := int64(0)
	if s.opts.MetadataTTL > 0 {
		metaCutoff = now.Add(-s.opts.MetadataTTL).UnixNano()
		// When Tier-1 payload stripping is also enabled under a bounded tick
		// deadline, cap Tier-2 metadata deletion to half the remaining budget
		// so sustained metadata churn can never starve Tier-1 stripping.
		tier2Ctx := ctx
		var cancelTier2 context.CancelFunc
		if s.opts.RawPayloadTTL > 0 {
			if dl, ok := ctx.Deadline(); ok {
				if rem := time.Until(dl); rem > 400*time.Millisecond {
					tier2Ctx, cancelTier2 = context.WithTimeout(ctx, rem/2)
					defer cancelTier2()
				}
			}
		}
		tier2BypassCtx := s.rlsBypassContext(tier2Ctx)
		const tier2PageLimit = pruneDeleteChunk * 8
		var delRawBuf []byte
		delIDs := make([][]byte, 0, pruneDeleteChunk)
		deleteCursor := 0
		for {
			if err := tier2Ctx.Err(); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					res.Incomplete = true
					break
				}
				return finishPrune(err)
			}
			pageLimit := tier2PageLimit
			if s.opts.EnableEngineRLS {
				pageLimit = 0
			}
			expiredIDs, err := s.findIDsByStartNsRangeWithLimit(
				tier2Ctx,
				tier2BypassCtx,
				collections.IndexRangeBound{Unbounded: true},
				collections.IndexRangeBound{Value: metaCutoff, Inclusive: false},
				pageLimit,
			)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					res.Incomplete = true
					break
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					return finishPrune(err)
				}
				return res, fmt.Errorf("traces: prune tier-2 scan: %w", err)
			}
			if len(expiredIDs) == 0 {
				break
			}
			pageDeleted := 0
			tier2SubBudgetHit := false
			for off := 0; off < len(expiredIDs); off += pruneDeleteChunk {
				if err := tier2Ctx.Err(); err != nil {
					if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
						res.Incomplete = true
						tier2SubBudgetHit = true
						break
					}
					return finishPrune(err)
				}
				end := min(off+pruneDeleteChunk, len(expiredIDs))
				if err := s.lockWriteOp(tier2Ctx, fmt.Sprintf("Prune(delete=%d)", end-off)); err != nil {
					if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
						res.Incomplete = true
						tier2SubBudgetHit = true
						break
					}
					return finishPrune(err)
				}
				col := s.spansCollection()
				if col == nil {
					s.unlockWrite()
					return finishPrune(nil)
				}
				// Re-verify StartNs < metaCutoff under writeSem before deleting so
				// a span deleted by an overlapping prune and reinserted with a fresh
				// timestamp since the unlocked scan is never deleted.
				reader, rErr := doccodec.NewReader(col)
				if rErr != nil {
					s.unlockWrite()
					return res, rErr
				}
				delIDs = delIDs[:0]
				var chunkErr error
				for _, id := range expiredIDs[off:end] {
					if cErr := tier2Ctx.Err(); cErr != nil {
						chunkErr = cErr
						break
					}
					var doc []byte
					var found bool
					doc, delRawBuf, found, chunkErr = reader.GetIntoJSONContext(tier2BypassCtx, id, delRawBuf)
					if chunkErr != nil {
						break
					}
					if !found || len(doc) == 0 {
						continue
					}
					startNs, sErr := spanStartNsFromJSON(doc)
					if sErr != nil {
						chunkErr = sErr
						break
					}
					if startNs >= metaCutoff {
						continue
					}
					delIDs = append(delIDs, id)
				}
				_ = reader.Close()
				var n int
				if chunkErr == nil && len(delIDs) > 0 {
					if s.opts.EnableEngineRLS {
						n, chunkErr = col.DeleteBatchContext(tier2BypassCtx, delIDs)
					} else {
						n, chunkErr = col.DeleteBatch(delIDs)
					}
					if chunkErr == nil && n > 0 {
						s.pruneMutationGen.Add(1)
					}
				}
				s.unlockWrite()
				if chunkErr != nil {
					if errors.Is(chunkErr, context.DeadlineExceeded) && ctx.Err() == nil {
						res.Incomplete = true
						tier2SubBudgetHit = true
						break
					}
					if errors.Is(chunkErr, context.Canceled) || errors.Is(chunkErr, context.DeadlineExceeded) {
						return finishPrune(chunkErr)
					}
					return res, fmt.Errorf("traces: prune tier-2 delete: %w", chunkErr)
				}
				res.DeletedSpans += n
				pageDeleted += n
				deleteCursor += end - off
				if s.pruneAfterChunkHook != nil {
					s.pruneAfterChunkHook("delete", deleteCursor)
				}
				if end < len(expiredIDs) {
					if err := yieldPruneBetweenChunks(tier2Ctx, &s.writeWaiters, n > 0); err != nil {
						if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
							res.Incomplete = true
							tier2SubBudgetHit = true
							break
						}
						return finishPrune(err)
					}
				}
			}
			if tier2SubBudgetHit {
				break
			}
			if pageLimit == 0 || len(expiredIDs) < pageLimit || pageDeleted == 0 {
				break
			}
			if err := yieldPruneBetweenChunks(tier2Ctx, &s.writeWaiters, pageDeleted > 0); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					res.Incomplete = true
					break
				}
				return finishPrune(err)
			}
		}
		issuesIncomplete, err := s.pruneIssues(ctx, metaCutoff)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return finishPrune(err)
			}
			return res, err
		}
		if issuesIncomplete {
			res.Incomplete = true
		}
	}

	if s.opts.RawPayloadTTL > 0 {
		payloadCutoff := now.Add(-s.opts.RawPayloadTTL).UnixNano()
		if s.opts.MetadataTTL <= 0 || payloadCutoff > metaCutoff {
			type stripWindow struct {
				lower     collections.IndexRangeBound
				upper     collections.IndexRangeBound
				startNs   int64
				endNs     int64
				hasBounds bool // true when eligible to advance [coveredFrom, strippedUntil)
				backward  bool
			}
			var windows []stripWindow
			var passGenBefore uint64
			if s.opts.MetadataTTL <= 0 {
				_, genBefore, finishStripPass := s.beginPruneStripPass(0, payloadCutoff)
				defer finishStripPass()
				passGenBefore = genBefore
				windows = []stripWindow{{
					lower: collections.IndexRangeBound{Unbounded: true},
					upper: collections.IndexRangeBound{Value: payloadCutoff, Inclusive: false},
				}}
			} else {
				uncoveredRanges, genBefore, finishStripPass := s.beginPruneStripPass(metaCutoff, payloadCutoff)
				defer finishStripPass()
				passGenBefore = genBefore
				stepNs := int64(pruneStripScanWindow)
				planCol := s.spansCollection()
				savedCur := pruneStripWindowCursor{}
				if planCol != nil {
					savedCur = s.peekPruneStripWindowCursor(passGenBefore, planCol.RLSEnabled())
				}
				appendBoundedWindow := func(winStart, winEnd int64, backward bool) {
					if winEnd <= winStart {
						return
					}
					windows = append(windows, stripWindow{
						lower:     collections.IndexRangeBound{Value: winStart, Inclusive: true},
						upper:     collections.IndexRangeBound{Value: winEnd, Inclusive: false},
						startNs:   winStart,
						endNs:     winEnd,
						hasBounds: true,
						backward:  backward,
					})
				}
				for _, r := range uncoveredRanges {
					if r.backward {
						winEnd := r.endNs
						// If a saved mid-window cursor overlaps the trailing end of
						// this backward range, finish its still-eligible sub-window
						// first so clock advances do not discard saved progress.
						if savedCur.valid && savedCur.hasBounds && winEnd > savedCur.winStartNs && r.startNs < savedCur.winEndNs && winEnd <= savedCur.winEndNs {
							subStart := savedCur.winStartNs
							if r.startNs > subStart {
								subStart = r.startNs
							}
							appendBoundedWindow(subStart, winEnd, true)
							winEnd = subStart
						}
						for winEnd > r.startNs {
							winStart := winEnd - stepNs
							if winStart < r.startNs || winStart >= winEnd {
								winStart = r.startNs
							}
							appendBoundedWindow(winStart, winEnd, true)
							winEnd = winStart
						}
						continue
					}
					winStart := r.startNs
					// If a saved mid-window cursor overlaps the leading start of
					// this forward range, align the first window to finish the
					// still-eligible portion of the saved window before planning
					// new windows (never extending past savedCur.winEndNs).
					if savedCur.valid && savedCur.hasBounds && winStart >= savedCur.winStartNs && winStart < savedCur.winEndNs {
						subEnd := savedCur.winEndNs
						if r.endNs < subEnd {
							subEnd = r.endNs
						}
						appendBoundedWindow(winStart, subEnd, false)
						winStart = subEnd
					}
					for winStart < r.endNs {
						winEnd := winStart + stepNs
						if winEnd > r.endNs || winEnd <= winStart {
							winEnd = r.endNs
						}
						appendBoundedWindow(winStart, winEnd, false)
						winStart = winEnd
					}
				}
			}

			initUpdateCap := pruneStripUpdateChunk
			if pruneBackgroundChunkDelay(ctx) > 0 {
				initUpdateCap = pruneStripBackgroundUpdateChunk
			}
			toStripIDs := make([][]byte, 0, initUpdateCap)
			updIDs := make([][]byte, 0, initUpdateCap)
			updDocs := make([][]byte, 0, initUpdateCap)
			var rawBuf, scratch, opScratch []byte
			stripCursorBase := 0

			for _, win := range windows {
				if err := ctx.Err(); err != nil {
					return finishPrune(err)
				}
				winCol := s.spansCollection()
				if winCol == nil {
					return res, nil
				}
				winRLS := winCol.RLSEnabled()
				cur := s.loadPruneStripWindowCursor(win.hasBounds, win.startNs, win.endNs, passGenBefore, winRLS)
				scanLower := win.lower
				if cur.valid && !winRLS && (!win.hasBounds || cur.lastStartNs > win.startNs) {
					scanLower = collections.IndexRangeBound{Value: cur.lastStartNs, Inclusive: true}
				}
				candidateIDs, err := s.findIDsByStartNsRange(ctx, bypassCtx, scanLower, win.upper)
				if err != nil {
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						return finishPrune(err)
					}
					return res, fmt.Errorf("traces: prune tier-1 scan: %w", err)
				}
				idx := 0
				if cur.valid && winRLS && len(cur.lastDocID) > 0 {
					idx = sort.Search(len(candidateIDs), func(i int) bool {
						return bytes.Compare(candidateIDs[i], cur.lastDocID) > 0
					})
				}
				var chunkLastStartNs int64
				var chunkLastID []byte
				hasChunkLast := false
				for idx < len(candidateIDs) {
					if err := ctx.Err(); err != nil {
						return finishPrune(err)
					}
					col := s.spansCollection()
					if col == nil {
						return res, nil
					}
					// UpdateBatchJSONContext executes all replacements in a single
					// atomic Collection.UpdateBatchContext commit (matching non-RLS
					// UpdateBatch). Background-paced daemon sweeps use smaller
					// chunks (128 scan / 32 update) so each commit stays brief and
					// yields smoothly to foreground writers; direct unpaced calls
					// keep the larger 512 / 128 chunk sizes.
					rlsEnabled := col.RLSEnabled()
					scanLimit := pruneStripScanChunk
					updateLimit := pruneStripUpdateChunk
					if rlsEnabled {
						scanLimit = pruneStripRLSScanChunk
						updateLimit = pruneStripRLSUpdateChunk
					}
					if pruneBackgroundChunkDelay(ctx) > 0 {
						scanLimit = pruneStripBackgroundScanChunk
						updateLimit = pruneStripBackgroundUpdateChunk
					}

					// Phase 1 (unlocked): scan and filter candidates outside writeSem so
					// already-stripped spans and slow TreeDB snapshot/read stalls never
					// block foreground WriteSpans. Phase 2 re-reads only toStripIDs under
					// writeSem for exact TOCTOU safety before updating.
					prepStart := time.Now()
					var newReaderDur, getDur, decodeDur, closeDur time.Duration
					tNewReader := time.Now()
					reader, rErr := doccodec.NewReader(col)
					newReaderDur = time.Since(tNewReader)
					if rErr != nil {
						return res, rErr
					}
					var prepErr error
					var scanned int
					toStripIDs = toStripIDs[:0]
					hasChunkLast = false
					prepDeadline := prepStart.Add(pruneStripPrepBudget)
					for ; idx < len(candidateIDs) && scanned < scanLimit && len(toStripIDs) < updateLimit; idx, scanned = idx+1, scanned+1 {
						if scanned > 0 && time.Now().After(prepDeadline) {
							break
						}
						if err := ctx.Err(); err != nil {
							prepErr = err
							break
						}
						id := candidateIDs[idx]
						tGet := time.Now()
						var doc []byte
						var found bool
						doc, rawBuf, found, prepErr = reader.GetIntoJSONContext(bypassCtx, id, rawBuf)
						getDur += time.Since(tGet)
						if prepErr != nil {
							break
						}
						if !found || len(doc) == 0 {
							continue
						}
						tDec := time.Now()
						var rec SpanRecord
						prepErr = decodeSpanRecordWithScratch(doc, &rec, &scratch)
						decodeDur += time.Since(tDec)
						if prepErr != nil {
							break
						}
						chunkLastStartNs = rec.StartNs
						chunkLastID = append(chunkLastID[:0], id...)
						hasChunkLast = true
						if cur.valid && !rlsEnabled && len(cur.lastDocID) > 0 &&
							(rec.StartNs < cur.lastStartNs || (rec.StartNs == cur.lastStartNs && bytes.Compare(id, cur.lastDocID) <= 0)) {
							continue
						}
						if rec.StartNs >= payloadCutoff || !hasStrippablePayload(&rec) {
							continue
						}
						idCopy := make([]byte, len(id))
						copy(idCopy, id)
						toStripIDs = append(toStripIDs, idCopy)
					}
					tClose := time.Now()
					_ = reader.Close()
					closeDur = time.Since(tClose)
					prepDur := time.Since(prepStart)
					if prepErr != nil {
						if prepDur >= pruneStripSlowHoldLog {
							log.Printf("traces: slow Prune(strip) prep=%s rls=%v scanned=%d matched=%d new_reader=%s get=%s decode=%s close=%s err=%v",
								prepDur, rlsEnabled, scanned, len(toStripIDs), newReaderDur, getDur, decodeDur, closeDur, prepErr)
						}
						return finishPrune(prepErr)
					}
					if len(toStripIDs) == 0 {
						if hasChunkLast && idx < len(candidateIDs) {
							s.savePruneStripWindowCursor(win.hasBounds, win.startNs, win.endNs, passGenBefore, rlsEnabled, chunkLastStartNs, chunkLastID)
						}
						if prepDur >= pruneStripSlowHoldLog {
							log.Printf("traces: slow Prune(strip) prep=%s rls=%v scanned=%d matched=0 new_reader=%s get=%s decode=%s close=%s err=<nil>",
								prepDur, rlsEnabled, scanned, newReaderDur, getDur, decodeDur, closeDur)
						}
						if s.pruneAfterChunkHook != nil {
							s.pruneAfterChunkHook("strip", stripCursorBase+idx)
						}
						if idx < len(candidateIDs) {
							if err := yieldPruneBetweenChunks(ctx, &s.writeWaiters, false); err != nil {
								return finishPrune(err)
							}
						}
						continue
					}

					// Phase 2 (locked): re-read only the matched IDs for TOCTOU safety,
					// preserve error-group fingerprints, and commit stripped replacements.
					if err := s.lockWriteOp(ctx, "Prune(strip)"); err != nil {
						return finishPrune(err)
					}
					holdStart := time.Now()
					col = s.spansCollection()
					if col == nil {
						s.unlockWrite()
						return res, nil
					}
					tLockNR := time.Now()
					lockReader, lrErr := doccodec.NewReader(col)
					lockNewReaderDur := time.Since(tLockNR)
					if lrErr != nil {
						s.unlockWrite()
						return res, lrErr
					}
					errorGroupChanged := false
					opNameRewritten := false
					var chunkErr error
					var lockGetDur, lockDecodeDur time.Duration
					for _, id := range toStripIDs {
						if err := ctx.Err(); err != nil {
							chunkErr = err
							break
						}
						tGet := time.Now()
						doc, nextRaw, found, gErr := lockReader.GetIntoJSONContext(bypassCtx, id, rawBuf)
						rawBuf = nextRaw
						lockGetDur += time.Since(tGet)
						if gErr != nil {
							chunkErr = gErr
							break
						}
						if !found || len(doc) == 0 {
							continue
						}
						tDec := time.Now()
						var rec SpanRecord
						dErr := decodeSpanRecordWithScratch(doc, &rec, &scratch)
						lockDecodeDur += time.Since(tDec)
						if dErr != nil {
							chunkErr = dErr
							break
						}
						// TOCTOU guard: a concurrent WriteSpans may have refreshed this
						// span to a newer timestamp (or another prune stripped it) since
						// the unlocked prep pass.
						if rec.StartNs >= payloadCutoff || !hasStrippablePayload(&rec) {
							continue
						}
						// decodeSpanRecordWithScratch renames legacy log_event prompt
						// rows to user_input; bump pruneMutationGen when stripping
						// persists such a rewrite.
						if !opNameRewritten && rec.OpName == "user_input" {
							storedOp, opErr := spanOpNameFromJSON(doc, &opScratch)
							if opErr != nil {
								chunkErr = opErr
								break
							}
							if storedOp != rec.OpName {
								opNameRewritten = true
							}
						}
						group := rec.errorGroup()
						if rec.PayloadEncAlg == "" && rec.ErrorMessage != "" && isErrorSpan(&rec) {
							rec.ErrorGroup = fingerprint(group)
						}
						rec.InputText = ""
						rec.OutputText = ""
						rec.ToolArgsJSON = ""
						rec.ToolResultText = ""
						rec.ErrorMessage = ""
						rec.AttributesJSON = ""
						rec.PayloadEncAlg = ""
						rec.PayloadKeyID = ""
						rec.PayloadStripped = true
						rec.StartNsDesc = startNsDesc(rec.StartNs)
						if isErrorSpan(&rec) && rec.errorGroup() != group {
							errorGroupChanged = true
						}
						raw, mErr := marshalSpanForStorage(&rec)
						if mErr != nil {
							chunkErr = mErr
							break
						}
						updIDs = append(updIDs, id)
						updDocs = append(updDocs, raw)
					}
					tLockClose := time.Now()
					_ = lockReader.Close()
					lockCloseDur := time.Since(tLockClose)
					scanDur := time.Since(holdStart)
					var updateDur time.Duration
					updatedCount := 0
					if chunkErr == nil && len(updIDs) > 0 {
						t0 := time.Now()
						if uErr := doccodec.UpdateBatchJSONContext(bypassCtx, col, updIDs, updDocs); uErr != nil {
							chunkErr = fmt.Errorf("traces: prune tier-1 update: %w", uErr)
						} else {
							updatedCount = len(updIDs)
							res.StrippedPayloads += updatedCount
							s.pruneStripGen.Add(1)
							// Only bump pruneMutationGen when summary metadata
							// actually changed (error group or normalized op_name changed);
							// ordinary payload strips leave span metadata fields untouched.
							if errorGroupChanged || opNameRewritten {
								s.pruneMutationGen.Add(1)
							}
						}
						updateDur = time.Since(t0)
					}
					updIDs = updIDs[:0]
					updDocs = updDocs[:0]
					holdDur := time.Since(holdStart)
					s.unlockWrite()
					if holdDur >= pruneStripSlowHoldLog || prepDur >= pruneStripSlowHoldLog {
						log.Printf("traces: slow Prune(strip) hold=%s prep=%s rls=%v scanned=%d matched=%d updated=%d err_group_changed=%v prep_new_reader=%s prep_get=%s prep_decode=%s prep_close=%s scan=%s new_reader=%s get=%s decode=%s close=%s update=%s err=%v",
							holdDur, prepDur, rlsEnabled, scanned, len(toStripIDs), updatedCount, errorGroupChanged,
							newReaderDur, getDur, decodeDur, closeDur,
							scanDur, lockNewReaderDur, lockGetDur, lockDecodeDur, lockCloseDur,
							updateDur, chunkErr)
					}
					if chunkErr != nil {
						return finishPrune(chunkErr)
					}
					if hasChunkLast && idx < len(candidateIDs) {
						s.savePruneStripWindowCursor(win.hasBounds, win.startNs, win.endNs, passGenBefore, rlsEnabled, chunkLastStartNs, chunkLastID)
					}
					if s.pruneAfterChunkHook != nil {
						s.pruneAfterChunkHook("strip", stripCursorBase+idx)
					}
					if idx < len(candidateIDs) {
						if err := yieldPruneBetweenChunks(ctx, &s.writeWaiters, updatedCount > 0); err != nil {
							return finishPrune(err)
						}
					}
				}
				s.clearPruneStripWindowCursor(passGenBefore)
				stripCursorBase += len(candidateIDs)
				candidateIDs = nil
				if win.hasBounds {
					s.advancePruneStripWatermark(win.startNs, win.endNs, passGenBefore)
				}
			}
		}
	}

	return finishPrune(nil)
}

func spanStartNsFromJSON(raw []byte) (int64, error) {
	var startNs int64
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "start_ns" {
			v, err := jsoncodec.Int64(val, dt)
			if err != nil {
				return err
			}
			startNs = v
		}
		return nil
	})
	return startNs, err
}

func spanOpNameFromJSON(raw []byte, scratch *[]byte) (string, error) {
	var opName string
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "op_name" {
			v, err := jsoncodec.String(val, dt, scratch)
			if err != nil {
				return err
			}
			opName = v
		}
		return nil
	})
	return opName, err
}

func hasStrippablePayload(rec *SpanRecord) bool {
	return rec.InputText != "" ||
		rec.OutputText != "" ||
		rec.ToolArgsJSON != "" ||
		rec.ToolResultText != "" ||
		rec.ErrorMessage != "" ||
		rec.AttributesJSON != ""
}

func hasTypedStorageCompactDebt(typed map[string]collections.TypedStorageCompactionStats) bool {
	for _, ts := range typed {
		if ts.RemainingPartCompactionDebt {
			return true
		}
	}
	return false
}

func hasActionableCompactDebt(d backenddb.CompactStorageDebt, ignoreLeafPack bool) bool {
	if d.ValueLogRewriteSegments > 0 || d.ValueLogRewriteBytes > 0 ||
		d.ValueLogGCSegments > 0 || d.ValueLogGCBytes > 0 ||
		d.LeafGCGenerations > 0 || d.LeafGCBytes > 0 ||
		d.ZeroByteValueLogFiles > 0 || d.IndexVacuumRequired {
		return true
	}
	if !ignoreLeafPack && (d.LeafPackGenerations > 0 || d.LeafPackBytes > 0) {
		return true
	}
	return false
}

func compactStorageHasUnsupportedLeafPack(phases []backenddb.CompactStoragePhaseStats) bool {
	for _, p := range phases {
		if strings.Contains(p.Name, "leaf-generation-pack") &&
			p.Status == backenddb.CompactStoragePhaseStatusUnsupported {
			return true
		}
	}
	return false
}

func compactStorageHasDeferredPhase(phases []backenddb.CompactStoragePhaseStats) bool {
	for _, p := range phases {
		if p.Status == backenddb.CompactStoragePhaseStatusDeferred {
			return true
		}
	}
	return false
}

func isTransientCompactConflict(err error) bool {
	if err == nil ||
		backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isRetriableRootPublishErr(err) ||
		errors.Is(err, collections.ErrConcurrentMutation) ||
		errors.Is(err, backenddb.ErrCompactStorageAuditStale) ||
		errors.Is(err, backenddb.ErrRecoverableRootSetStale) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "buffered root base mismatch") ||
		strings.Contains(msg, "concurrent mutation") ||
		strings.Contains(msg, "concurrent schema modification detected")
}

// CompactColumnParts merges small insert-only typed_column_part generations
// into bounded-memory merged parts to minimize part-header overhead during
// columnar rollups. It is a no-op when columnar sidecars are disabled.
func (s *TraceStore) CompactColumnParts(ctx context.Context) (collections.ColumnStoreCompactStats, error) {
	var stats collections.ColumnStoreCompactStats
	if s == nil {
		return stats, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || !s.columnarEnabled || s.spansCollection() == nil {
		return stats, nil
	}

	rlsCtx := s.rlsBypassContext(ctx)
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := s.lockWriteOp(ctx, "CompactColumnParts"); err != nil {
			return stats, err
		}
		col := s.spansCollection()
		if col == nil {
			s.unlockWrite()
			return stats, nil
		}
		err := s.checkpointDurableContext(ctx)
		if err == nil {
			stats, err = col.ColumnStoreCompact(rlsCtx, collections.ColumnStoreCompactOptions{
				MergeInsertOnlyParts: true,
				TargetMergedPartRows: 16384,
			})
		}
		s.unlockWrite()
		if err == nil {
			return stats, nil
		}
		if !isTransientCompactConflict(err) || attempt+1 == maxAttempts {
			return stats, fmt.Errorf("traces: compact column parts: %w", err)
		}
		backoff := time.Duration(1<<min(attempt, 3)) * time.Millisecond
		select {
		case <-ctx.Done():
			return stats, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return stats, nil
}

// MaintainTextIndexes runs debt-gated TreeDB text_v2 logical maintenance on
// traces-db (sealing posting blocks for Block-Max WAND pruning and purging
// tombstones after payload stripping or span pruning) without duplicating
// engine-managed storage compaction. It is a no-op when BM25 is disabled.
func (s *TraceStore) MaintainTextIndexes(ctx context.Context) (collections.TextIndexMaintenanceManagerStats, error) {
	var stats collections.TextIndexMaintenanceManagerStats
	if s == nil {
		return stats, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || !s.bm25Enabled || s.manager == nil {
		return stats, nil
	}

	rlsCtx := s.rlsBypassContext(ctx)
	opts := collections.TextIndexMaintenanceOptions{
		Force:                             false,
		RunStorageCompaction:              false,
		RunStorageCompactionOnStorageDebt: false,
	}
	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := s.lockWriteOp(ctx, "MaintainTextIndexes"); err != nil {
			return stats, err
		}
		err := s.checkpointDurableContext(ctx)
		if err == nil {
			stats, err = s.manager.MaintainTextIndexes(rlsCtx, opts)
		}
		s.unlockWrite()
		if err == nil {
			return stats, nil
		}
		if !isTransientCompactConflict(err) || attempt+1 == maxAttempts {
			return stats, fmt.Errorf("traces: maintain text indexes: %w", err)
		}
		backoff := time.Duration(1<<min(attempt, 3)) * time.Millisecond
		select {
		case <-ctx.Done():
			return stats, ctx.Err()
		case <-time.After(backoff):
		}
	}
	return stats, nil
}

// traceStoreCompactStorageOptions returns the default CompactStorageFull
// options for traces-db. It intentionally leaves
// ValueLogRewriteMinSegmentStaleRatio, ValueLogRewriteMinSegmentStaleBytes, and
// ValueLogRewriteMaxSegmentBytes unset (0) so TreeDB's default small-lane
// coalescing and 4 MiB lane-0 consolidation remain enabled.
func traceStoreCompactStorageOptions() collections.CompactStorageOptions {
	return collections.CompactStorageOptions{
		Mode:                               backenddb.CompactStorageFull,
		AllowStaleAuditSnapshot:            true,
		LeafPackForce:                      false,
		LeafPackMinExpectedReclaimBytes:    256 << 10,
		LeafPackMinExpectedReclaimRatioPPM: 250_000,
	}
}

// CompactIfNeeded inspects traces-db compaction debt and runs full TreeDB
// storage compaction (including ValueLogGC / ValueLogRewrite / IndexVacuum /
// LeafGenerationGC) when policy debt is non-empty. It relies on TreeDB's
// online COW/MVCC compaction concurrency and never holds writeSem or syncMu
// across CompactStoragePlan or CompactStorage so live span ingestion stays
// unblocked.
func (s *TraceStore) CompactIfNeeded(ctx context.Context) (CompactStats, error) {
	var stats CompactStats
	if s == nil {
		return stats, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	start := time.Now()

	// Lock order: compactMu -> mu.RLock -> (brief syncMu inside syncDurable).
	// Never acquires writeSem so concurrent WriteSpans / Prune calls are never
	// stalled behind storage compaction.
	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.manager == nil || s.backend == nil {
		return stats, nil
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	dbDir := filepath.Join(s.dir, "db")
	beforeUsage, walkErr := store.ScanDBDirStorageUsageContext(ctx, dbDir)
	if walkErr != nil {
		return stats, walkErr
	}
	stats.BeforeBytes = beforeUsage.TotalBytes
	stats.AfterBytes = stats.BeforeBytes

	opts := traceStoreCompactStorageOptions()

	const maxAttempts = 8
	var leafGCErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		syncErr := s.checkpointDurableContext(ctx)
		var plan collections.CompactStorageStats
		var planErr error
		if syncErr == nil {
			plan, planErr = s.manager.CompactStoragePlan(ctx, opts)
		} else {
			planErr = syncErr
		}
		if planErr != nil {
			if !isTransientCompactConflict(planErr) {
				return stats, fmt.Errorf("traces: compact storage plan: %w", planErr)
			}
			if attempt+1 == maxAttempts {
				stats.Deferred = true
				stats.DurationMs = time.Since(start).Milliseconds()
				return stats, nil
			}
			backoff := time.Duration(1<<min(attempt, 4)) * time.Millisecond
			select {
			case <-ctx.Done():
				return stats, ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}

		stats.BeforeDebt = plan.Storage.RemainingDebt
		stats.RemainingDebt = plan.Storage.RemainingDebt
		ignoreLeafPack := s.leafPackUnsupported.Load()
		stats.LeafPackUnsupported = ignoreLeafPack
		if !hasActionableCompactDebt(plan.Storage.RemainingDebt, ignoreLeafPack) && !hasTypedStorageCompactDebt(plan.TypedStorage) {
			stats.DurationMs = time.Since(start).Milliseconds()
			return stats, nil
		}
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		compactRes, compactErr := s.manager.CompactStorage(ctx, opts)
		recheckPlan := false
		leafGCErr = nil
		if compactErr == nil && ctx.Err() == nil {
			recheckPlan, leafGCErr = s.settleRetiringLeafGenerations(ctx, &compactRes.Storage)
			if reopened, rErr := s.manager.OpenCollection(ColSpans); rErr == nil && reopened != nil {
				s.applyEngineRLSPolicy(reopened)
				s.setSpansCollection(reopened)
			}
		}
		if recheckPlan && ctx.Err() == nil {
			if postPlan, postErr := s.manager.CompactStoragePlan(ctx, opts); postErr == nil {
				compactRes.Storage.RemainingDebt = postPlan.Storage.RemainingDebt
			}
		}

		if compactErr != nil {
			if !isTransientCompactConflict(compactErr) {
				return stats, fmt.Errorf("traces: compact storage: %w", compactErr)
			}
			if attempt+1 == maxAttempts {
				stats.Deferred = true
				if afterUsage, uErr := store.ScanDBDirStorageUsageContext(ctx, dbDir); uErr == nil {
					stats.AfterBytes = afterUsage.TotalBytes
				}
				if stats.BeforeBytes > stats.AfterBytes {
					stats.ReclaimedBytes = stats.BeforeBytes - stats.AfterBytes
				}
				stats.DurationMs = time.Since(start).Milliseconds()
				return stats, nil
			}
			backoff := time.Duration(1<<min(attempt, 4)) * time.Millisecond
			select {
			case <-ctx.Done():
				return stats, ctx.Err()
			case <-time.After(backoff):
			}
			continue
		}

		if compactStorageHasUnsupportedLeafPack(compactRes.Storage.Phases) {
			s.leafPackUnsupported.Store(true)
			stats.LeafPackUnsupported = true
		}
		stats.Compacted = true
		stats.RemainingDebt = compactRes.Storage.RemainingDebt
		if compactStorageHasDeferredPhase(compactRes.Storage.Phases) &&
			hasActionableCompactDebt(compactRes.Storage.RemainingDebt, stats.LeafPackUnsupported) {
			stats.Deferred = true
		}
		break
	}

	if afterUsage, uErr := store.ScanDBDirStorageUsageContext(ctx, dbDir); uErr == nil {
		stats.AfterBytes = afterUsage.TotalBytes
	}
	if stats.BeforeBytes > stats.AfterBytes {
		stats.ReclaimedBytes = stats.BeforeBytes - stats.AfterBytes
	}
	stats.DurationMs = time.Since(start).Milliseconds()
	return stats, leafGCErr
}

func (s *TraceStore) settleRetiringLeafGenerations(ctx context.Context, storage *backenddb.CompactStorageStats) (bool, error) {
	if s == nil || s.backend == nil || storage == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if storage.RemainingDebt.LeafGCGenerations == 0 &&
		storage.RemainingDebt.LeafGCBytes == 0 &&
		storage.LeafGenerationGC.GenerationsRetiring == 0 {
		return false, nil
	}
	const maxAttempts = 4
	var (
		gcStats backenddb.LeafGenerationGCStats
		err     error
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		gcStats, err = s.backend.LeafGenerationGC(ctx, backenddb.LeafGenerationGCOptions{
			ConvergeFallback:           true,
			DetachSealedCurrentWriters: true,
		})
		if err == nil {
			break
		}
		if !isTransientCompactConflict(err) {
			return false, fmt.Errorf("traces: leaf generation gc: %w", err)
		}
		if attempt+1 == maxAttempts {
			// Concurrent writers kept advancing the recoverable root set;
			// defer retiring leaf-generation reclamation without failing
			// CompactIfNeeded.
			return false, nil
		}
		backoff := time.Duration(1<<min(attempt, 3)) * time.Millisecond
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(backoff):
		}
	}
	storage.LeafGenerationGC.GenerationsRetiring = gcStats.GenerationsRetiring
	storage.LeafGenerationGC.GenerationsDeleted += gcStats.GenerationsDeleted
	storage.LeafGenerationGC.FilesDeleted += gcStats.FilesDeleted
	storage.LeafGenerationGC.BytesDeleted += gcStats.BytesDeleted
	return true, nil
}
