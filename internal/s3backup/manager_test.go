package s3backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/s3mon"
	treedb "treedb.dev"
	"treedb.dev/objstore"
)

type uploadTracker struct {
	mu       sync.Mutex
	putKeys  []string
	failOnce atomic.Bool
	failErr  error
}

func (u *uploadTracker) reset() {
	u.mu.Lock()
	u.putKeys = nil
	u.mu.Unlock()
}

func (u *uploadTracker) record(key string) {
	u.mu.Lock()
	u.putKeys = append(u.putKeys, key)
	u.mu.Unlock()
}

func (u *uploadTracker) segmentUploads() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []string
	for _, k := range u.putKeys {
		if strings.Contains(k, "/objects/") || strings.HasPrefix(k, "objects/") {
			out = append(out, k)
		}
	}
	return out
}

func (u *uploadTracker) maybeFail() error {
	if u.failOnce.CompareAndSwap(true, false) {
		return u.failErr
	}
	return nil
}

// trackingFullBackend wraps an objstore.FSBackend (which implements all 6
// optional interfaces) to record uploaded object keys and optionally inject a
// single error.
type trackingFullBackend struct {
	inner   *objstore.FSBackend
	tracker *uploadTracker
}

var (
	_ objstore.Backend              = (*trackingFullBackend)(nil)
	_ objstore.VerifiedRangeBackend = (*trackingFullBackend)(nil)
	_ objstore.GetWithETagBackend   = (*trackingFullBackend)(nil)
	_ objstore.ListBackend          = (*trackingFullBackend)(nil)
	_ objstore.DeleteBackend        = (*trackingFullBackend)(nil)
	_ objstore.ConditionalBackend   = (*trackingFullBackend)(nil)
	_ objstore.StreamingPutBackend  = (*trackingFullBackend)(nil)
)

func (b *trackingFullBackend) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if err := b.tracker.maybeFail(); err != nil {
		return err
	}
	b.tracker.record(key)
	return b.inner.Put(ctx, key, data, contentType)
}

func (b *trackingFullBackend) Get(ctx context.Context, key string) ([]byte, error) {
	return b.inner.Get(ctx, key)
}

func (b *trackingFullBackend) GetRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	return b.inner.GetRange(ctx, key, offset, length)
}

func (b *trackingFullBackend) Stat(ctx context.Context, key string) (objstore.ObjectMeta, error) {
	return b.inner.Stat(ctx, key)
}

func (b *trackingFullBackend) GetRangeVerified(ctx context.Context, key string, offset, length, expectedSize int64, expectedETag string) (objstore.RangeResponse, error) {
	return b.inner.GetRangeVerified(ctx, key, offset, length, expectedSize, expectedETag)
}

func (b *trackingFullBackend) GetWithETag(ctx context.Context, key string) ([]byte, string, error) {
	return b.inner.GetWithETag(ctx, key)
}

func (b *trackingFullBackend) List(ctx context.Context, prefix, cursor string, maxKeys int) (objstore.ListPage, error) {
	return b.inner.List(ctx, prefix, cursor, maxKeys)
}

func (b *trackingFullBackend) Delete(ctx context.Context, key string) error {
	return b.inner.Delete(ctx, key)
}

func (b *trackingFullBackend) PutIfAbsent(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	if err := b.tracker.maybeFail(); err != nil {
		return "", err
	}
	etag, err := b.inner.PutIfAbsent(ctx, key, data, contentType)
	if err == nil {
		b.tracker.record(key)
	}
	return etag, err
}

func (b *trackingFullBackend) PutIfMatch(ctx context.Context, key string, data []byte, contentType, expectedETag string) (string, error) {
	if err := b.tracker.maybeFail(); err != nil {
		return "", err
	}
	etag, err := b.inner.PutIfMatch(ctx, key, data, contentType, expectedETag)
	if err == nil {
		b.tracker.record(key)
	}
	return etag, err
}

func (b *trackingFullBackend) PutReader(ctx context.Context, key string, r io.Reader, size int64, contentType string) (string, error) {
	if err := b.tracker.maybeFail(); err != nil {
		return "", err
	}
	etag, err := b.inner.PutReader(ctx, key, r, size, contentType)
	if err == nil {
		b.tracker.record(key)
	}
	return etag, err
}

// noCondBackend implements ListBackend, DeleteBackend, and GetWithETagBackend,
// intentionally omitting ConditionalBackend.
type noCondBackend struct {
	inner *objstore.FSBackend
}

var (
	_ objstore.Backend            = (*noCondBackend)(nil)
	_ objstore.ListBackend        = (*noCondBackend)(nil)
	_ objstore.DeleteBackend      = (*noCondBackend)(nil)
	_ objstore.GetWithETagBackend = (*noCondBackend)(nil)
)

func (b *noCondBackend) Put(ctx context.Context, key string, data []byte, contentType string) error {
	return b.inner.Put(ctx, key, data, contentType)
}
func (b *noCondBackend) Get(ctx context.Context, key string) ([]byte, error) {
	return b.inner.Get(ctx, key)
}
func (b *noCondBackend) GetRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	return b.inner.GetRange(ctx, key, offset, length)
}
func (b *noCondBackend) Stat(ctx context.Context, key string) (objstore.ObjectMeta, error) {
	return b.inner.Stat(ctx, key)
}
func (b *noCondBackend) List(ctx context.Context, prefix, cursor string, maxKeys int) (objstore.ListPage, error) {
	return b.inner.List(ctx, prefix, cursor, maxKeys)
}
func (b *noCondBackend) Delete(ctx context.Context, key string) error {
	return b.inner.Delete(ctx, key)
}
func (b *noCondBackend) GetWithETag(ctx context.Context, key string) ([]byte, string, error) {
	return b.inner.GetWithETag(ctx, key)
}

func openTestDB(t *testing.T) (*treedb.DB, string) {
	t.Helper()
	dbDir := t.TempDir()
	opts := treedb.OptionsForSemantic(treedb.ProfileCommandWALDurable, dbDir)
	db, err := treedb.Open(opts)
	if err != nil {
		t.Fatalf("treedb.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, dbDir
}

func writeWaveAndCheckpoint(t *testing.T, db *treedb.DB, wave string, count int) {
	t.Helper()
	batch := db.NewBatch()
	defer func() { _ = batch.Close() }()
	val := bytes.Repeat([]byte(wave+"-"), 128) // ~768+ bytes per entry to force segment growth
	for i := 0; i < count; i++ {
		key := fmt.Sprintf("k/%s/%05d", wave, i)
		if err := batch.Set([]byte(key), val); err != nil {
			t.Fatalf("batch.Set: %v", err)
		}
	}
	if err := batch.WriteSync(); err != nil {
		t.Fatalf("batch.WriteSync: %v", err)
	}
	if err := db.Checkpoint(); err != nil {
		t.Fatalf("db.Checkpoint: %v", err)
	}
}

func newMeteredFS(t *testing.T) (objstore.Backend, *s3mon.MeteredBackend, *uploadTracker, *objstore.FSBackend) {
	t.Helper()
	fs, err := objstore.NewFSBackend(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSBackend: %v", err)
	}
	tracker := &uploadTracker{}
	wrapped, meter := s3mon.WrapBackend(&trackingFullBackend{inner: fs, tracker: tracker}, s3mon.Meta{
		Provider: "fs",
		Bucket:   "test-bucket",
		Prefix:   "backups",
	})
	return wrapped, meter, tracker, fs
}

func TestNewManagerValidation(t *testing.T) {
	fs, err := objstore.NewFSBackend(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSBackend: %v", err)
	}

	cases := []struct {
		name string
		opts Options
	}{
		{name: "nil backend", opts: Options{}},
		{name: "dotdot prefix", opts: Options{Backend: fs, BasePrefix: "a/../b"}},
		{name: "leading slash prefix", opts: Options{Backend: fs, BasePrefix: "/abs/path"}},
		{name: "backslash prefix", opts: Options{Backend: fs, BasePrefix: `a\b`}},
		{name: "negative keep recent", opts: Options{Backend: fs, KeepRecentSnapshots: -1}},
		{name: "negative min object age", opts: Options{Backend: fs, MinObjectAge: -time.Second}},
		{name: "negative max targets", opts: Options{Backend: fs, MaxTargetsPerRun: -1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewManager(tc.opts); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestIncrementalReuseDeltaAndGC(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "w1", 200)

	backend, meter, tracker, _ := newMeteredFS(t)
	mgr, err := NewManager(Options{
		Backend:             backend,
		Meter:               meter,
		BasePrefix:          "backups/prod/",
		KeepRecentSnapshots: 1,
		MinObjectAge:        0,
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "repo-a",
				Prefix:   "repo-a",
				LocalDir: dbDir,
				Checkpoint: func(ctx context.Context) error {
					return db.Checkpoint()
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Run 1: full snapshot uploads >= 1 segment object.
	wallStart1 := time.Now().UTC()
	sum1, err := mgr.RunOnce(ctx, "")
	wallElapsed1 := time.Since(wallStart1)
	if err != nil {
		t.Fatalf("RunOnce 1: %v", err)
	}
	if sum1.TargetsRun != 1 || sum1.TargetsOK != 1 || sum1.TargetsFailed != 0 {
		t.Fatalf("unexpected sum1: %+v", sum1)
	}
	if sum1.CompletedAt.IsZero() || sum1.CompletedAt.Before(sum1.StartedAt) {
		t.Fatalf("expected populated CompletedAt >= StartedAt, got started=%v completed=%v", sum1.StartedAt, sum1.CompletedAt)
	}
	if sum1.DurationMs < 0 || sum1.DurationMs > wallElapsed1.Milliseconds()+50 {
		t.Fatalf("unexpected DurationMs=%d (wallElapsed=%v)", sum1.DurationMs, wallElapsed1)
	}
	firstSegUploads := tracker.segmentUploads()
	if len(firstSegUploads) == 0 {
		t.Fatalf("expected segment uploads on first run, got 0 (all puts=%v)", tracker.putKeys)
	}
	r1 := sum1.Results[0]
	if r1.LastTotalBytes <= 0 || r1.LastMetaBytes <= 0 || r1.LastSnapshotID == "" {
		t.Fatalf("expected populated sizes and snapshot id, got %+v", r1)
	}
	if r1.Prefix != "backups/prod/repo-a" {
		t.Fatalf("unexpected resolved prefix %q", r1.Prefix)
	}

	// Run 2 with NO changes: must reuse prevManifest and upload zero segments.
	tracker.reset()
	sum2, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 2: %v", err)
	}
	if sum2.TargetsOK != 1 || sum2.TargetsFailed != 0 {
		t.Fatalf("unexpected sum2: %+v", sum2)
	}
	if got := tracker.segmentUploads(); len(got) != 0 {
		t.Fatalf("expected 0 segment re-uploads on unchanged DB, got %d: %v", len(got), got)
	}

	// Run 3 with new data + checkpoint: must upload only the new delta segment(s),
	// fewer than total segments in the manifest (or strictly after wave 2 forces new segment).
	writeWaveAndCheckpoint(t, db, "w2", 200)
	tracker.reset()
	sum3, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 3: %v", err)
	}
	if sum3.TargetsOK != 1 || sum3.TargetsFailed != 0 {
		t.Fatalf("unexpected sum3: %+v", sum3)
	}
	r3 := sum3.Results[0]
	if r3.LastSnapshotID == r1.LastSnapshotID {
		t.Fatalf("expected new snapshot ID after wave 2, still %q", r3.LastSnapshotID)
	}
	deltaSegUploads := tracker.segmentUploads()
	if len(deltaSegUploads) == 0 {
		t.Fatalf("expected delta segment upload after wave 2, got 0")
	}
	if r3.LastSegments > len(firstSegUploads) && len(deltaSegUploads) >= r3.LastSegments {
		t.Fatalf("expected delta uploads (%d) < total segments (%d) when new segment(s) added (first=%d)", len(deltaSegUploads), r3.LastSegments, len(firstSegUploads))
	}
	t.Logf("run1 seg uploads=%d (segs=%d); run3 delta seg uploads=%d (segs=%d)", len(firstSegUploads), r1.LastSegments, len(deltaSegUploads), r3.LastSegments)

	// Push two more distinct waves so we exceed live + KeepRecentSnapshots (1)
	// and verify GarbageCollectRemote deletes expired snapshots.
	writeWaveAndCheckpoint(t, db, "w3", 200)
	sum4, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 4: %v", err)
	}
	writeWaveAndCheckpoint(t, db, "w4", 200)
	sum5, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 5: %v", err)
	}
	totalGCDeleted := sum4.GCDeleted + sum5.GCDeleted
	if totalGCDeleted == 0 {
		t.Fatalf("expected GC to delete expired snapshots across runs 4-5 (sum4=%+v sum5=%+v)", sum4, sum5)
	}
	t.Logf("gc deleted run4=%d run5=%d total=%d", sum4.GCDeleted, sum5.GCDeleted, totalGCDeleted)

	// Verify Status deep copy and telemetry fields.
	st := mgr.Status()
	if !st.Enabled || st.Running {
		t.Fatalf("unexpected enabled/running flags: %+v", st)
	}
	if st.TotalStoredBytes != sum5.Results[0].LastTotalBytes {
		t.Fatalf("TotalStoredBytes mismatch: got %d want %d", st.TotalStoredBytes, sum5.Results[0].LastTotalBytes)
	}
	if st.S3 == nil || st.EstimatedCost == nil {
		t.Fatalf("expected S3 snapshot and EstimatedCost when Meter is set")
	}
	if st.S3.TotalCalls == 0 {
		t.Fatalf("expected metered S3 calls > 0")
	}
	// Mutating returned Status must not affect Manager internal state.
	st.Targets[0].Name = "mutated"
	st.S3.Ops["mutated"] = s3mon.OpStats{Calls: 999}
	st2 := mgr.Status()
	if st2.Targets[0].Name != "repo-a" {
		t.Fatalf("Status.Targets was not deep-copied: got %q", st2.Targets[0].Name)
	}
	if _, leaked := st2.S3.Ops["mutated"]; leaked {
		t.Fatalf("Status.S3.Ops was not deep-copied")
	}
}

func TestSkipsGCWhenBackendLacksConditional(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "nc1", 50)

	fs, err := objstore.NewFSBackend(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSBackend: %v", err)
	}
	wrapped, meter := s3mon.WrapBackend(&noCondBackend{inner: fs}, s3mon.Meta{Provider: "test"})
	if _, ok := wrapped.(objstore.ConditionalBackend); ok {
		t.Fatalf("expected wrapped backend to omit ConditionalBackend")
	}

	var logged []string
	var logMu sync.Mutex
	mgr, err := NewManager(Options{
		Backend:             wrapped,
		Meter:               meter,
		KeepRecentSnapshots: 1,
		MinObjectAge:        0,
		TargetsFn: func() []Target {
			return []Target{{Name: "t1", Prefix: "t1", LocalDir: dbDir}}
		},
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logged = append(logged, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	sum, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sum.TargetsOK != 1 || sum.TargetsFailed != 0 || sum.GCErrors != 0 || sum.GCDeleted != 0 {
		t.Fatalf("expected clean backup with skipped GC, got %+v", sum)
	}
	if sum.Results[0].LastError != "" || sum.Results[0].LastGCError != "" {
		t.Fatalf("expected empty errors, got %+v", sum.Results[0])
	}
	logMu.Lock()
	logCount := len(logged)
	logMu.Unlock()
	if logCount != 1 {
		t.Fatalf("expected single GC-skip log message, got %d: %v", logCount, logged)
	}
}

func TestErrorIsolationAndOnlyTarget(t *testing.T) {
	ctx := context.Background()
	dbA, dirA := openTestDB(t)
	dbB, dirB := openTestDB(t)
	writeWaveAndCheckpoint(t, dbA, "iso-a", 40)
	writeWaveAndCheckpoint(t, dbB, "iso-b", 40)

	backend, meter, _, _ := newMeteredFS(t)
	var calledA, calledB atomic.Int32
	mgr, err := NewManager(Options{
		Backend: backend,
		Meter:   meter,
		TargetsFn: func() []Target {
			return []Target{
				{
					Name:     "bad",
					Prefix:   "bad",
					LocalDir: dirA,
					Checkpoint: func(ctx context.Context) error {
						calledA.Add(1)
						return errors.New("checkpoint boom")
					},
				},
				{
					Name:     "good",
					Prefix:   "good",
					LocalDir: dirB,
					Checkpoint: func(ctx context.Context) error {
						calledB.Add(1)
						return dbB.Checkpoint()
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Error isolation: failing checkpoint on "bad" does not prevent "good" from succeeding.
	sum, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sum.TargetsRun != 2 || sum.TargetsOK != 1 || sum.TargetsFailed != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Results[0].Name != "bad" || !strings.Contains(sum.Results[0].LastError, "checkpoint boom") || sum.Results[0].RunsFailed != 1 {
		t.Fatalf("expected bad target failure, got %+v", sum.Results[0])
	}
	if sum.Results[1].Name != "good" || sum.Results[1].LastError != "" || sum.Results[1].RunsOK != 1 {
		t.Fatalf("expected good target success, got %+v", sum.Results[1])
	}

	// onlyTarget runs only the named target.
	calledA.Store(0)
	calledB.Store(0)
	sumOnly, err := mgr.RunOnce(ctx, "good")
	if err != nil {
		t.Fatalf("RunOnce onlyTarget: %v", err)
	}
	if sumOnly.TargetsRun != 1 || sumOnly.TargetsOK != 1 || sumOnly.Results[0].Name != "good" {
		t.Fatalf("unexpected onlyTarget summary: %+v", sumOnly)
	}
	if calledA.Load() != 0 || calledB.Load() != 1 {
		t.Fatalf("expected only good to run (bad=%d, good=%d)", calledA.Load(), calledB.Load())
	}
}

func TestRunOnceOverlapReturnsErrRunInProgress(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "ov", 20)

	backend, _, _, _ := newMeteredFS(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	mgr, err := NewManager(Options{
		Backend: backend,
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "slow",
				Prefix:   "slow",
				LocalDir: dbDir,
				Checkpoint: func(ctx context.Context) error {
					close(entered)
					<-release
					return nil
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, runErr := mgr.RunOnce(ctx, "")
		done <- runErr
	}()

	<-entered
	if !mgr.Status().Running {
		t.Fatalf("expected Status().Running == true during active run")
	}
	if _, err := mgr.RunOnce(ctx, ""); !errors.Is(err, ErrRunInProgress) {
		t.Fatalf("expected ErrRunInProgress, got %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first RunOnce failed: %v", err)
	}
}

func TestPublishErrNotFoundClearsPrevManifest(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "nf", 40)

	backend, _, tracker, _ := newMeteredFS(t)
	mgr, err := NewManager(Options{
		Backend: backend,
		TargetsFn: func() []Target {
			return []Target{{Name: "t", Prefix: "t", LocalDir: dbDir}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	if _, err := mgr.RunOnce(ctx, ""); err != nil {
		t.Fatalf("RunOnce 1: %v", err)
	}
	mgr.mu.Lock()
	if mgr.targets["t"].prevManifest == nil {
		mgr.mu.Unlock()
		t.Fatalf("expected prevManifest to be populated after run 1")
	}
	mgr.mu.Unlock()

	tracker.failErr = objstore.ErrNotFound
	tracker.failOnce.Store(true)
	sum2, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 2: %v", err)
	}
	if sum2.TargetsFailed != 1 {
		t.Fatalf("expected failure on injected ErrNotFound, got %+v", sum2)
	}
	mgr.mu.Lock()
	prevAfter := mgr.targets["t"].prevManifest
	mgr.mu.Unlock()
	if prevAfter != nil {
		t.Fatalf("expected prevManifest cleared after ErrNotFound, got %+v", prevAfter)
	}
}

func TestStartStopCleanShutdown(t *testing.T) {
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "sched", 20)

	before := runtime.NumGoroutine()
	backend, _, _, _ := newMeteredFS(t)
	var runs atomic.Int32
	mgr, err := NewManager(Options{
		Backend:  backend,
		Interval: 20 * time.Millisecond,
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "sched",
				Prefix:   "sched",
				LocalDir: dbDir,
				Checkpoint: func(ctx context.Context) error {
					runs.Add(1)
					return nil
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	// Idempotent second Start must not spawn a duplicate goroutine.
	mgr.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for runs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if runs.Load() == 0 {
		t.Fatalf("expected scheduler to run at least once before Stop")
	}

	mgr.Stop()
	// Calling Stop twice is safe.
	mgr.Stop()

	afterDeadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before+1 && time.Now().Before(afterDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before+1 {
		t.Fatalf("possible goroutine leak: before=%d after=%d", before, got)
	}
	if !mgr.Status().NextRunAt.IsZero() {
		t.Fatalf("expected NextRunAt cleared after Stop, got %v", mgr.Status().NextRunAt)
	}
}

func TestMaxTargetsPerRunRotatesAcrossCycles(t *testing.T) {
	ctx := context.Background()
	dbA, dirA := openTestDB(t)
	dbB, dirB := openTestDB(t)
	writeWaveAndCheckpoint(t, dbA, "rot-a", 20)
	writeWaveAndCheckpoint(t, dbB, "rot-b", 20)

	backend, _, _, _ := newMeteredFS(t)
	mgr, err := NewManager(Options{
		Backend:          backend,
		MaxTargetsPerRun: 1,
		TargetsFn: func() []Target {
			return []Target{
				{Name: "A", Prefix: "a", LocalDir: dirA},
				{Name: "B", Prefix: "b", LocalDir: dirB},
			}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	wall1 := time.Now()
	sum1, err := mgr.RunOnce(ctx, "")
	elapsed1 := time.Since(wall1)
	if err != nil {
		t.Fatalf("RunOnce 1: %v", err)
	}
	if sum1.TargetsRun != 1 || sum1.TargetsOK != 1 || sum1.Results[0].Name != "A" {
		t.Fatalf("expected cycle 1 to run only A, got %+v", sum1)
	}
	if sum1.CompletedAt.IsZero() || sum1.CompletedAt.Before(sum1.StartedAt) || sum1.DurationMs < 0 || sum1.DurationMs > elapsed1.Milliseconds()+50 {
		t.Fatalf("invalid cycle 1 timing: started=%v completed=%v duration_ms=%d elapsed=%v", sum1.StartedAt, sum1.CompletedAt, sum1.DurationMs, elapsed1)
	}

	wall2 := time.Now()
	sum2, err := mgr.RunOnce(ctx, "")
	elapsed2 := time.Since(wall2)
	if err != nil {
		t.Fatalf("RunOnce 2: %v", err)
	}
	if sum2.TargetsRun != 1 || sum2.TargetsOK != 1 || sum2.Results[0].Name != "B" {
		t.Fatalf("expected cycle 2 to rotate to B, got %+v", sum2)
	}
	if sum2.CompletedAt.IsZero() || sum2.CompletedAt.Before(sum2.StartedAt) || sum2.DurationMs < 0 || sum2.DurationMs > elapsed2.Milliseconds()+50 {
		t.Fatalf("invalid cycle 2 timing: started=%v completed=%v duration_ms=%d elapsed=%v", sum2.StartedAt, sum2.CompletedAt, sum2.DurationMs, elapsed2)
	}

	// Cycle 3 wraps back to A.
	sum3, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 3: %v", err)
	}
	if sum3.TargetsRun != 1 || sum3.TargetsOK != 1 || sum3.Results[0].Name != "A" {
		t.Fatalf("expected cycle 3 to rotate back to A, got %+v", sum3)
	}

	// Confirm both targets have recorded successful backups.
	st := mgr.Status()
	if len(st.Targets) != 2 || st.Targets[0].RunsOK != 2 || st.Targets[1].RunsOK != 1 {
		t.Fatalf("expected A=2 OK and B=1 OK, got %+v", st.Targets)
	}
}

func TestStopWaitsForInFlightManualRunAndRestart(t *testing.T) {
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "stop-manual", 20)

	backend, _, _, _ := newMeteredFS(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	canceledObserved := make(chan bool, 1)

	mgr, err := NewManager(Options{
		Backend:  backend,
		Interval: 0, // manual-only manager
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "manual",
				Prefix:   "manual",
				LocalDir: dbDir,
				Checkpoint: func(ctx context.Context) error {
					close(entered)
					<-release
					canceledObserved <- ctx.Err() != nil
					return ctx.Err()
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	runErrCh := make(chan error, 1)
	go func() {
		_, runErr := mgr.RunOnce(context.Background(), "")
		runErrCh <- runErr
	}()

	<-entered
	stopDone := make(chan struct{})
	go func() {
		mgr.Stop()
		close(stopDone)
	}()

	// Stop must NOT return while manual RunOnce is still executing.
	select {
	case <-stopDone:
		t.Fatalf("Stop returned before in-flight manual RunOnce completed")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("Stop timed out waiting for manual RunOnce")
	}

	if got := <-canceledObserved; !got {
		t.Fatalf("expected Stop to cancel in-flight manual RunOnce context")
	}
	if err := <-runErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from stopped RunOnce, got %v", err)
	}

	// Verify per-generation Stop/Start restart works cleanly.
	mgr2, err := NewManager(Options{
		Backend:  backend,
		Interval: 50 * time.Millisecond,
		TargetsFn: func() []Target {
			return []Target{{Name: "r", Prefix: "r", LocalDir: dbDir}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager restart: %v", err)
	}
	ctx := context.Background()
	mgr2.Start(ctx)
	mgr2.Stop()
	mgr2.Start(ctx)
	mgr2.Stop()
}

func TestPanicRecoveryPreservesHistoryAndPostPublishGC(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "panic-rec", 40)

	fs, err := objstore.NewFSBackend(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSBackend: %v", err)
	}
	var panicList atomic.Bool
	panicking := &panicListBackend{trackingFullBackend: &trackingFullBackend{inner: fs, tracker: &uploadTracker{}}, panicOnList: &panicList}
	wrapped, _ := s3mon.WrapBackend(panicking, s3mon.Meta{Provider: "test"})

	var panicCheckpoint atomic.Bool
	mgr, err := NewManager(Options{
		Backend:             wrapped,
		KeepRecentSnapshots: 1,
		MinObjectAge:        0,
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "t",
				Prefix:   "t",
				LocalDir: dbDir,
				Checkpoint: func(ctx context.Context) error {
					if panicCheckpoint.Load() {
						panic("checkpoint explosion")
					}
					return nil
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Run 1: establish successful history.
	sum1, err := mgr.RunOnce(ctx, "")
	if err != nil || sum1.TargetsOK != 1 {
		t.Fatalf("RunOnce 1 failed: sum=%+v err=%v", sum1, err)
	}
	r1 := sum1.Results[0]

	// Run 2: pre-publish panic in Checkpoint preserves RunsOK and last snapshot metadata.
	panicCheckpoint.Store(true)
	sum2, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 2 returned run error: %v", err)
	}
	r2 := sum2.Results[0]
	if sum2.TargetsFailed != 1 || r2.RunsOK != 1 || r2.RunsFailed != 1 {
		t.Fatalf("expected RunsOK=1 RunsFailed=1 after checkpoint panic, got %+v", r2)
	}
	if r2.LastSnapshotID != r1.LastSnapshotID || r2.LastTotalBytes != r1.LastTotalBytes || r2.LastSuccessAt.IsZero() {
		t.Fatalf("expected preserved snapshot history, got r1=%+v r2=%+v", r1, r2)
	}
	if !strings.Contains(r2.LastError, "checkpoint explosion") {
		t.Fatalf("expected checkpoint panic in LastError, got %+v", r2)
	}

	// Run 3: post-publish panic inside GC (List) keeps backup success and records LastGCError.
	panicCheckpoint.Store(false)
	writeWaveAndCheckpoint(t, db, "panic-rec-w2", 40)
	panicList.Store(true)
	sum3, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("RunOnce 3 returned run error: %v", err)
	}
	r3 := sum3.Results[0]
	if sum3.TargetsOK != 1 || sum3.TargetsFailed != 0 || sum3.GCErrors != 1 {
		t.Fatalf("expected backup OK with GC error, got sum=%+v", sum3)
	}
	if r3.RunsOK != 2 || r3.RunsFailed != 1 || r3.LastError != "" {
		t.Fatalf("expected RunsOK=2 RunsFailed=1 empty LastError, got %+v", r3)
	}
	if r3.LastSnapshotID == r1.LastSnapshotID || r3.LastSnapshotID == "" {
		t.Fatalf("expected new published snapshot ID preserved after GC panic, got %+v", r3)
	}
	if !strings.Contains(r3.LastGCError, "list explosion") {
		t.Fatalf("expected GC panic in LastGCError, got %+v", r3)
	}
}

type panicListBackend struct {
	*trackingFullBackend
	panicOnList *atomic.Bool
}

func (b *panicListBackend) List(ctx context.Context, prefix, cursor string, maxKeys int) (objstore.ListPage, error) {
	if b.panicOnList.Load() {
		panic("list explosion")
	}
	return b.trackingFullBackend.List(ctx, prefix, cursor, maxKeys)
}

func TestValidateTargetInventoryRejectsCollisions(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "inv", 10)
	backend, _, _, _ := newMeteredFS(t)

	cases := []struct {
		name    string
		targets []Target
		only    string
		maxRun  int
		wantSub string
	}{
		{
			name: "duplicate trimmed names different prefixes",
			targets: []Target{
				{Name: "repo", Prefix: "a", LocalDir: dbDir},
				{Name: " repo ", Prefix: "b", LocalDir: dbDir},
			},
			only:    "repo",
			maxRun:  1,
			wantSub: "duplicate target name",
		},
		{
			name: "duplicate canonical prefix",
			targets: []Target{
				{Name: "t1", Prefix: "repo /.", LocalDir: dbDir},
				{Name: "t2", Prefix: "repo", LocalDir: dbDir},
			},
			only:    "t1",
			maxRun:  1,
			wantSub: "duplicate resolved prefix",
		},
		{
			name: "prefix inside parent snapshots namespace",
			targets: []Target{
				{Name: "parent", Prefix: "repo", LocalDir: dbDir},
				{Name: "child", Prefix: "repo/snapshots/child", LocalDir: dbDir},
			},
			only:    "parent",
			maxRun:  1,
			wantSub: "snapshots namespace",
		},
		{
			name: "prefix equals parent snapshots dir",
			targets: []Target{
				{Name: "parent", Prefix: "repo", LocalDir: dbDir},
				{Name: "child", Prefix: "repo/snapshots", LocalDir: dbDir},
			},
			wantSub: "snapshots namespace",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ran atomic.Bool
			targets := make([]Target, len(tc.targets))
			copy(targets, tc.targets)
			for i := range targets {
				targets[i].Checkpoint = func(ctx context.Context) error {
					ran.Store(true)
					return nil
				}
			}
			mgr, err := NewManager(Options{
				Backend:          backend,
				MaxTargetsPerRun: tc.maxRun,
				TargetsFn:        func() []Target { return targets },
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			_, err = mgr.RunOnce(ctx, tc.only)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
			}
			if ran.Load() {
				t.Fatalf("expected zero targets to run when inventory validation fails")
			}
		})
	}
}

func TestRunOncePropagatesCancellationOnFinalTarget(t *testing.T) {
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "cancel-final", 10)
	backend, _, _, _ := newMeteredFS(t)

	ctx, cancel := context.WithCancel(context.Background())
	mgr, err := NewManager(Options{
		Backend: backend,
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "only",
				Prefix:   "only",
				LocalDir: dbDir,
				Checkpoint: func(c context.Context) error {
					cancel()
					return c.Err()
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	sum, err := mgr.RunOnce(ctx, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from RunOnce, got %v", err)
	}
	if sum.TargetsRun != 1 || sum.TargetsFailed != 1 || sum.CompletedAt.IsZero() {
		t.Fatalf("expected accumulated summary preserved, got %+v", sum)
	}
}

func TestRunOnceAfterStopAndRestart(t *testing.T) {
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "stop-restart", 10)
	backend, _, _, _ := newMeteredFS(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	mgr, err := NewManager(Options{
		Backend:  backend,
		Interval: time.Hour,
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "t",
				Prefix:   "t",
				LocalDir: dbDir,
				Checkpoint: func(ctx context.Context) error {
					select {
					case <-entered:
					default:
						close(entered)
					}
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					return nil
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Start a run, call Stop() concurrently, and verify Stop() cancels/waits cleanly
	// and subsequent retained-pointer RunOnce calls fail closed with ErrManagerStopped.
	ctx := context.Background()
	runErrCh := make(chan error, 1)
	go func() {
		_, err := mgr.RunOnce(ctx, "")
		runErrCh <- err
	}()
	<-entered

	mgr.Stop()
	close(release)
	if err := <-runErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected in-flight RunOnce canceled by Stop, got %v", err)
	}

	if _, err := mgr.RunOnce(ctx, ""); !errors.Is(err, ErrManagerStopped) {
		t.Fatalf("expected ErrManagerStopped after Stop, got %v", err)
	}

	// Start clears stopped flag cleanly so restarts work.
	mgr.Start(ctx)
	defer mgr.Stop()
	sum, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("expected RunOnce after restart to succeed, got %v", err)
	}
	if sum.TargetsOK != 1 {
		t.Fatalf("expected 1 target OK after restart, got %+v", sum)
	}
}

func TestRunOnceTargetNotFound(t *testing.T) {
	_, dbDir := openTestDB(t)
	backend, _, _, _ := newMeteredFS(t)

	mgr, err := NewManager(Options{
		Backend: backend,
		TargetsFn: func() []Target {
			return []Target{{Name: "alpha", Prefix: "alpha", LocalDir: dbDir}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if _, err := mgr.RunOnce(context.Background(), "missing"); !errors.Is(err, ErrTargetNotFound) {
		t.Fatalf("expected ErrTargetNotFound for unmatched non-empty filter, got %v", err)
	}

	// Empty filter on empty inventory retains nil-error no-op behavior.
	emptyMgr, err := NewManager(Options{
		Backend:   backend,
		TargetsFn: func() []Target { return nil },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	sum, err := emptyMgr.RunOnce(context.Background(), "")
	if err != nil {
		t.Fatalf("expected nil error for empty target filter on empty inventory, got %v", err)
	}
	if sum.TargetsRun != 0 {
		t.Fatalf("expected 0 targets run, got %+v", sum)
	}
	if _, err := emptyMgr.RunOnce(context.Background(), "missing"); !errors.Is(err, ErrTargetNotFound) {
		t.Fatalf("expected ErrTargetNotFound for unmatched filter on empty inventory, got %v", err)
	}
}

func TestStageDirIsolatesSegmentRolloverAndRestores(t *testing.T) {
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "wave1", 25)
	backend, _, _, _ := newMeteredFS(t)

	var cleanupCalled atomic.Bool
	mgr, err := NewManager(Options{
		Backend:    backend,
		BasePrefix: "stage-test",
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "db1",
				Prefix:   "db1",
				LocalDir: dbDir,
				StageDir: func(ctx context.Context) (string, func(), error) {
					if err := db.Checkpoint(); err != nil {
						return "", nil, err
					}
					stageDir := t.TempDir()
					if err := copyDirRecursive(dbDir, stageDir); err != nil {
						return "", nil, err
					}
					// Force a segment rollover + new checkpoint on the live DB right
					// after staging returns, simulating rollover before upload walks.
					writeWaveAndCheckpoint(t, db, "wave2", 30)
					return stageDir, func() { cleanupCalled.Store(true) }, nil
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	sum, err := mgr.RunOnce(context.Background(), "")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if sum.TargetsOK != 1 || sum.TargetsFailed != 0 {
		t.Fatalf("expected 1 target OK, got %+v", sum)
	}
	if !cleanupCalled.Load() {
		t.Fatal("expected StageDir cleanup callback to be invoked")
	}

	// Restore snapshot into a fresh directory and verify wave1 is intact and
	// wave2 (committed after StageDir cut) is NOT partially referenced.
	restoreDir := filepath.Join(t.TempDir(), "restored")
	if _, _, err := objstore.RestoreSnapshot(context.Background(), backend, "stage-test/db1", restoreDir); err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	rDB, err := treedb.Open(treedb.OptionsForSemantic(treedb.ProfileCommandWALDurable, restoreDir))
	if err != nil {
		t.Fatalf("open restored DB: %v", err)
	}
	defer rDB.Close()

	val, err := rDB.Get([]byte("k/wave1/00000"))
	if err != nil || len(val) == 0 {
		t.Fatalf("expected k/wave1/00000 in restored DB, got val=%q err=%v", val, err)
	}
	if val2, err2 := rDB.Get([]byte("k/wave2/00000")); err2 == nil && len(val2) > 0 {
		t.Fatalf("expected k/wave2/00000 absent from staged wave1 snapshot, got %q", val2)
	}
}

func copyDirRecursive(srcDir, dstDir string) error {
	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if info.IsDir() {
			if relSlash == "wal" || strings.HasPrefix(relSlash, "wal/") {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dstDir, rel), 0o700)
		}
		base := filepath.Base(path)
		if base == "LOCK" || base == "INIT.LOCK" || strings.HasSuffix(base, ".tmp") || strings.HasSuffix(base, ".lock") {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600)
	})
}

type casOrderBackend struct {
	*trackingFullBackend
	pointerKey string
	eventsMu   *sync.Mutex
	events     *[]string
	getETagN   atomic.Int32
}

func (b *casOrderBackend) recordEvent(ev string) {
	b.eventsMu.Lock()
	*b.events = append(*b.events, ev)
	b.eventsMu.Unlock()
}

func (b *casOrderBackend) GetWithETag(ctx context.Context, key string) ([]byte, string, error) {
	if key == b.pointerKey {
		b.getETagN.Add(1)
		b.recordEvent("get-etag")
	}
	return b.trackingFullBackend.GetWithETag(ctx, key)
}

func (b *casOrderBackend) PutIfMatch(ctx context.Context, key string, data []byte, contentType, expectedETag string) (string, error) {
	etag, err := b.trackingFullBackend.PutIfMatch(ctx, key, data, contentType, expectedETag)
	if key == b.pointerKey {
		if errors.Is(err, objstore.ErrPreconditionFailed) {
			b.recordEvent("put-pointer-conflict")
		} else if err == nil {
			b.recordEvent("put-pointer-ok")
		}
	}
	return etag, err
}

func (b *casOrderBackend) PutIfAbsent(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	etag, err := b.trackingFullBackend.PutIfAbsent(ctx, key, data, contentType)
	if key == b.pointerKey {
		if errors.Is(err, objstore.ErrPreconditionFailed) {
			b.recordEvent("put-pointer-conflict")
		} else if err == nil {
			b.recordEvent("put-pointer-ok")
		}
	}
	return etag, err
}

func TestPublishPreCaptureETagCASRetry(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "cas-w1", 20)

	fs, err := objstore.NewFSBackend(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSBackend: %v", err)
	}
	var eventsMu sync.Mutex
	var events []string
	pointerKey := "cas-test/db1/" + objstore.DefaultManifestFileName
	casB := &casOrderBackend{
		trackingFullBackend: &trackingFullBackend{inner: fs, tracker: &uploadTracker{}},
		pointerKey:          pointerKey,
		eventsMu:            &eventsMu,
		events:              &events,
	}

	var stageCalls, cleanupCalls atomic.Int32
	var bumpOnStage atomic.Int32 // bump pointer on first N stage calls
	bumpPointer := func() {
		raw, etag, err := fs.GetWithETag(ctx, pointerKey)
		if err != nil {
			t.Errorf("bumpPointer GetWithETag: %v", err)
			return
		}
		// FSBackend derives ETags from content SHA-256, so append whitespace
		// (still valid JSON) to ensure the pointer ETag actually changes.
		updated := append(append([]byte(nil), raw...), ' ')
		newETag, err := fs.PutIfMatch(ctx, pointerKey, updated, "application/json", etag)
		if err != nil {
			t.Errorf("bumpPointer PutIfMatch: %v", err)
			return
		}
		if newETag == etag {
			t.Errorf("bumpPointer did not change ETag (%s)", etag)
		}
	}

	mgr, err := NewManager(Options{
		Backend:    casB,
		BasePrefix: "cas-test",
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "db1",
				Prefix:   "db1",
				LocalDir: dbDir,
				StageDir: func(ctx context.Context) (string, func(), error) {
					attempt := stageCalls.Add(1)
					casB.recordEvent("stage-dir")
					stageDir := t.TempDir()
					if err := copyDirRecursive(dbDir, stageDir); err != nil {
						return "", nil, err
					}
					if attempt <= bumpOnStage.Load() {
						bumpPointer()
					}
					return stageDir, func() {
						cleanupCalls.Add(1)
						casB.recordEvent("cleanup")
					}, nil
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Baseline run establishes pointer ETag E1.
	sum0, err := mgr.RunOnce(ctx, "")
	if err != nil || sum0.TargetsOK != 1 {
		t.Fatalf("baseline RunOnce: sum=%+v err=%v", sum0, err)
	}

	// Retry succeeds on 2nd attempt when pointer changes during 1st capture.
	writeWaveAndCheckpoint(t, db, "cas-w2", 20)
	eventsMu.Lock()
	events = nil
	eventsMu.Unlock()
	casB.getETagN.Store(0)
	stageCalls.Store(0)
	cleanupCalls.Store(0)
	bumpOnStage.Store(1)

	sum1, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("retry RunOnce err: %v", err)
	}
	if sum1.TargetsOK != 1 || sum1.TargetsFailed != 0 {
		t.Fatalf("expected retry to succeed on 2nd attempt, got %+v", sum1)
	}
	if stageCalls.Load() != 2 || cleanupCalls.Load() != 2 {
		t.Fatalf("expected 2 attempts (stage=%d getETag=%d cleanup=%d)", stageCalls.Load(), casB.getETagN.Load(), cleanupCalls.Load())
	}
	// Each attempt issues one pre-capture GetWithETag before StageDir, plus
	// PublishManifestConditional's internal GC-lease GetWithETag check.
	if casB.getETagN.Load() != 4 {
		t.Fatalf("expected 4 GetWithETag calls across 2 attempts, got %d", casB.getETagN.Load())
	}
	// Attempt 2 acquires the fenced publish lease via PutIfMatch and commits
	// the new pointer manifest via a second PutIfMatch.
	wantEvents := []string{
		"get-etag", "stage-dir", "get-etag", "cleanup",
		"get-etag", "stage-dir", "get-etag", "put-pointer-ok", "put-pointer-ok", "cleanup",
	}
	eventsMu.Lock()
	gotEvents := append([]string(nil), events...)
	eventsMu.Unlock()
	if strings.Join(gotEvents, ",") != strings.Join(wantEvents, ",") {
		t.Fatalf("event order mismatch:\n got: %v\nwant: %v", gotEvents, wantEvents)
	}

	// Bounded failure after max attempts (3) when pointer changes every time.
	writeWaveAndCheckpoint(t, db, "cas-w3", 20)
	eventsMu.Lock()
	events = nil
	eventsMu.Unlock()
	casB.getETagN.Store(0)
	stageCalls.Store(0)
	cleanupCalls.Store(0)
	bumpOnStage.Store(10)

	sum2, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("bounded-fail RunOnce returned run error: %v", err)
	}
	if sum2.TargetsOK != 0 || sum2.TargetsFailed != 1 {
		t.Fatalf("expected bounded failure after 3 attempts, got %+v", sum2)
	}
	if stageCalls.Load() != 3 || cleanupCalls.Load() != 3 {
		t.Fatalf("expected exactly 3 attempts (stage=%d getETag=%d cleanup=%d)", stageCalls.Load(), casB.getETagN.Load(), cleanupCalls.Load())
	}
	if casB.getETagN.Load() != 6 {
		t.Fatalf("expected 6 GetWithETag calls across 3 attempts, got %d", casB.getETagN.Load())
	}
	if !strings.Contains(strings.ToLower(sum2.Results[0].LastError), "precondition") && !strings.Contains(strings.ToLower(sum2.Results[0].LastError), "conflict") {
		t.Fatalf("expected precondition/conflict error, got %q", sum2.Results[0].LastError)
	}
	wantFailEvents := []string{
		"get-etag", "stage-dir", "get-etag", "cleanup",
		"get-etag", "stage-dir", "get-etag", "cleanup",
		"get-etag", "stage-dir", "get-etag", "cleanup",
	}
	eventsMu.Lock()
	gotFailEvents := append([]string(nil), events...)
	eventsMu.Unlock()
	if strings.Join(gotFailEvents, ",") != strings.Join(wantFailEvents, ",") {
		t.Fatalf("fail event order mismatch:\n got: %v\nwant: %v", gotFailEvents, wantFailEvents)
	}
}

func TestPublishActiveGCLeaseSkipsStaging(t *testing.T) {
	ctx := context.Background()
	db, dbDir := openTestDB(t)
	writeWaveAndCheckpoint(t, db, "lease-w1", 20)

	fs, err := objstore.NewFSBackend(t.TempDir())
	if err != nil {
		t.Fatalf("NewFSBackend: %v", err)
	}
	var stageCalls atomic.Int32
	mgr, err := NewManager(Options{
		Backend:    &trackingFullBackend{inner: fs, tracker: &uploadTracker{}},
		BasePrefix: "lease-test",
		TargetsFn: func() []Target {
			return []Target{{
				Name:     "db1",
				Prefix:   "db1",
				LocalDir: dbDir,
				StageDir: func(ctx context.Context) (string, func(), error) {
					stageCalls.Add(1)
					stageDir := t.TempDir()
					if err := copyDirRecursive(dbDir, stageDir); err != nil {
						return "", nil, err
					}
					return stageDir, func() {}, nil
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Baseline snapshot creates manifest.json.
	if sum, err := mgr.RunOnce(ctx, ""); err != nil || sum.TargetsOK != 1 {
		t.Fatalf("baseline RunOnce: sum=%+v err=%v", sum, err)
	}

	pointerKey := "lease-test/db1/" + objstore.DefaultManifestFileName
	setLease := func(id, exp string) {
		raw, etag, err := fs.GetWithETag(ctx, pointerKey)
		if err != nil {
			t.Fatalf("GetWithETag: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if id == "" {
			delete(doc, "gc_lease_id")
		} else {
			doc["gc_lease_id"] = id
		}
		if exp == "" {
			delete(doc, "gc_lease_expires_at_utc")
		} else {
			doc["gc_lease_expires_at_utc"] = exp
		}
		updated, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if _, err := fs.PutIfMatch(ctx, pointerKey, updated, "application/json", etag); err != nil {
			t.Fatalf("PutIfMatch: %v", err)
		}
	}

	// Active future lease: must fail immediately with 0 StageDir captures.
	setLease("gc-lease-active", time.Now().UTC().Add(5*time.Minute).Format(time.RFC3339Nano))
	stageCalls.Store(0)
	sumActive, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("active lease RunOnce run err: %v", err)
	}
	if sumActive.TargetsFailed != 1 || stageCalls.Load() != 0 {
		t.Fatalf("expected failure with 0 StageDir calls for active lease, got sum=%+v stageCalls=%d", sumActive, stageCalls.Load())
	}
	if !strings.Contains(strings.ToLower(sumActive.Results[0].LastError), "lease") {
		t.Fatalf("expected lease error, got %q", sumActive.Results[0].LastError)
	}

	// Missing expiry with non-empty lease ID: fail closed with 0 StageDir captures.
	setLease("gc-lease-no-exp", "")
	stageCalls.Store(0)
	sumNoExp, err := mgr.RunOnce(ctx, "")
	if err != nil {
		t.Fatalf("missing expiry RunOnce run err: %v", err)
	}
	if sumNoExp.TargetsFailed != 1 || stageCalls.Load() != 0 {
		t.Fatalf("expected failure with 0 StageDir calls for missing expiry lease, got sum=%+v stageCalls=%d", sumNoExp, stageCalls.Load())
	}

	// Expired lease: must proceed and succeed with 1 StageDir capture.
	writeWaveAndCheckpoint(t, db, "lease-w2", 20)
	setLease("gc-lease-expired", time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano))
	stageCalls.Store(0)
	sumExp, err := mgr.RunOnce(ctx, "")
	if err != nil || sumExp.TargetsOK != 1 || stageCalls.Load() != 1 {
		t.Fatalf("expected success with 1 StageDir call for expired lease, got sum=%+v stageCalls=%d err=%v", sumExp, stageCalls.Load(), err)
	}
}
