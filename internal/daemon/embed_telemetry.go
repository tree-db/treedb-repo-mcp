package daemon

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

const (
	embedTelemetryMaxSamples = 60
	embedTelemetryMaxRecent  = 20
)

// EmbedThroughputSample captures one point-in-time GPU embedding backfill
// throughput observation stored in a fixed-size ring buffer.
type EmbedThroughputSample struct {
	TSUnix       int64   `json:"ts_unix"`
	Repo         string  `json:"repo"`
	Stage        string  `json:"stage"`
	ChunksDone   int     `json:"chunks_done"`
	ChunksTotal  int     `json:"chunks_total"`
	ChunksPerSec float64 `json:"chunks_per_sec"`
	QueueDepth   int     `json:"queue_depth"`
	VRAMUsedMB   int     `json:"vram_used_mb,omitempty"`
	VRAMTotalMB  int     `json:"vram_total_mb,omitempty"`
}

// EmbedBackfillProgress tracks one currently active GPU embedding backfill.
type EmbedBackfillProgress struct {
	Repo         string  `json:"repo"`
	Stage        string  `json:"stage"`
	ChunksDone   int     `json:"chunks_done"`
	ChunksTotal  int     `json:"chunks_total"`
	ChunksPerSec float64 `json:"chunks_per_sec"`
	StartedAtISO string  `json:"started_at_iso"`
	ElapsedMs    int64   `json:"elapsed_ms"`
}

// EmbedBackfillRun records one completed (or failed) GPU embedding backfill run.
type EmbedBackfillRun struct {
	Repo            string  `json:"repo"`
	Stage           string  `json:"stage"`
	Chunks          int     `json:"chunks"`
	DurationMs      int64   `json:"duration_ms"`
	AvgChunksPerSec float64 `json:"avg_chunks_per_sec"`
	CompletedAtISO  string  `json:"completed_at_iso"`
	Error           string  `json:"error,omitempty"`
}

// EmbedTelemetrySnapshot is the JSON-serializable GPU embedding telemetry payload
// exposed on /api/dashboard.
type EmbedTelemetrySnapshot struct {
	Active  []EmbedBackfillProgress `json:"active"`
	Samples []EmbedThroughputSample `json:"samples"`
	Recent  []EmbedBackfillRun      `json:"recent"`
}

// EmptyEmbedTelemetrySnapshot returns an initialized empty snapshot with non-nil slices.
func EmptyEmbedTelemetrySnapshot() EmbedTelemetrySnapshot {
	return EmbedTelemetrySnapshot{
		Active:  []EmbedBackfillProgress{},
		Samples: []EmbedThroughputSample{},
		Recent:  []EmbedBackfillRun{},
	}
}

type activeEmbedState struct {
	repo         string
	stage        string
	startedAt    time.Time
	lastSampleAt time.Time
	lastDone     int
	chunksDone   int
	chunksTotal  int
	chunksPerSec float64
}

type embedTelemetryTracker struct {
	hasData atomic.Bool

	mu          sync.Mutex
	active      map[string]*activeEmbedState
	samples     [embedTelemetryMaxSamples]EmbedThroughputSample
	sampleHead  int
	sampleCount int
	recent      [embedTelemetryMaxRecent]EmbedBackfillRun
	recentHead  int
	recentCount int
}

func newEmbedTelemetryTracker() *embedTelemetryTracker {
	return &embedTelemetryTracker{
		active: make(map[string]*activeEmbedState),
	}
}

func normalizeEmbedStage(stage string) string {
	s := strings.ToLower(strings.TrimSpace(stage))
	if s == "" {
		return "code"
	}
	return s
}

func (t *embedTelemetryTracker) Start(repo, stage string, now time.Time) {
	if t == nil {
		return
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	stage = normalizeEmbedStage(stage)

	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[string]*activeEmbedState)
	}
	t.active[repo] = &activeEmbedState{
		repo:         repo,
		stage:        stage,
		startedAt:    now,
		lastSampleAt: now,
	}
	t.hasData.Store(true)
	t.mu.Unlock()
}

func (t *embedTelemetryTracker) Progress(repo, stage string, done, total, queueDepth, vramUsedMB, vramTotalMB int, now time.Time) {
	if t == nil {
		return
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	stage = normalizeEmbedStage(stage)
	if done < 0 {
		done = 0
	}
	if total < 0 {
		total = 0
	}
	if queueDepth < 0 {
		queueDepth = 0
	}

	t.mu.Lock()
	if t.active == nil {
		t.active = make(map[string]*activeEmbedState)
	}
	st, ok := t.active[repo]
	if !ok {
		st = &activeEmbedState{
			repo:         repo,
			stage:        stage,
			startedAt:    now,
			lastSampleAt: now,
		}
		t.active[repo] = st
	}
	st.stage = stage

	var rate float64
	dt := now.Sub(st.lastSampleAt).Seconds()
	delta := done - st.lastDone
	if dt > 0 && delta > 0 {
		rate = float64(delta) / dt
	} else if elapsed := now.Sub(st.startedAt).Seconds(); elapsed > 0 && done > 0 {
		rate = float64(done) / elapsed
	} else {
		rate = st.chunksPerSec
	}

	st.chunksDone = done
	st.chunksTotal = total
	st.chunksPerSec = rate
	st.lastDone = done
	st.lastSampleAt = now

	sample := EmbedThroughputSample{
		TSUnix:       now.Unix(),
		Repo:         repo,
		Stage:        stage,
		ChunksDone:   done,
		ChunksTotal:  total,
		ChunksPerSec: rate,
		QueueDepth:   queueDepth,
		VRAMUsedMB:   vramUsedMB,
		VRAMTotalMB:  vramTotalMB,
	}
	t.samples[t.sampleHead] = sample
	t.sampleHead = (t.sampleHead + 1) % embedTelemetryMaxSamples
	if t.sampleCount < embedTelemetryMaxSamples {
		t.sampleCount++
	}
	t.hasData.Store(true)
	t.mu.Unlock()
}

func (t *embedTelemetryTracker) Complete(repo, stage string, chunks int, err error, now time.Time) (int64, int, float64) {
	if t == nil {
		return 0, 0, 0
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return 0, 0, 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	stage = normalizeEmbedStage(stage)
	if chunks < 0 {
		chunks = 0
	}

	t.mu.Lock()
	var durationMs int64
	if st, ok := t.active[repo]; ok {
		if st.stage != "" && stage == "code" {
			stage = st.stage
		}
		if chunks == 0 && st.chunksDone > 0 {
			chunks = st.chunksDone
		}
		if d := now.Sub(st.startedAt).Milliseconds(); d > 0 {
			durationMs = d
		}
		delete(t.active, repo)
	}
	var avgRate float64
	if durationMs > 0 && chunks > 0 {
		avgRate = float64(chunks) / (float64(durationMs) / 1000.0)
	}
	errMsg := ""
	if err != nil {
		errMsg = err.Error()
	}
	run := EmbedBackfillRun{
		Repo:            repo,
		Stage:           stage,
		Chunks:          chunks,
		DurationMs:      durationMs,
		AvgChunksPerSec: avgRate,
		CompletedAtISO:  now.Format(time.RFC3339),
		Error:           errMsg,
	}
	t.recent[t.recentHead] = run
	t.recentHead = (t.recentHead + 1) % embedTelemetryMaxRecent
	if t.recentCount < embedTelemetryMaxRecent {
		t.recentCount++
	}
	t.hasData.Store(true)
	t.mu.Unlock()
	return durationMs, chunks, avgRate
}

func (t *embedTelemetryTracker) Snapshot(now time.Time) EmbedTelemetrySnapshot {
	if t == nil || !t.hasData.Load() {
		return EmptyEmbedTelemetrySnapshot()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	active := make([]EmbedBackfillProgress, 0, len(t.active))
	for _, st := range t.active {
		elapsedMs := now.Sub(st.startedAt).Milliseconds()
		if elapsedMs < 0 {
			elapsedMs = 0
		}
		active = append(active, EmbedBackfillProgress{
			Repo:         st.repo,
			Stage:        st.stage,
			ChunksDone:   st.chunksDone,
			ChunksTotal:  st.chunksTotal,
			ChunksPerSec: st.chunksPerSec,
			StartedAtISO: st.startedAt.Format(time.RFC3339),
			ElapsedMs:    elapsedMs,
		})
	}
	sort.Slice(active, func(i, j int) bool {
		return active[i].Repo < active[j].Repo
	})

	samples := make([]EmbedThroughputSample, 0, t.sampleCount)
	if t.sampleCount > 0 {
		start := (t.sampleHead - t.sampleCount + embedTelemetryMaxSamples) % embedTelemetryMaxSamples
		for i := 0; i < t.sampleCount; i++ {
			samples = append(samples, t.samples[(start+i)%embedTelemetryMaxSamples])
		}
	}

	// Recent runs returned newest-first for dashboard display.
	recent := make([]EmbedBackfillRun, 0, t.recentCount)
	for i := 0; i < t.recentCount; i++ {
		idx := (t.recentHead - 1 - i + embedTelemetryMaxRecent) % embedTelemetryMaxRecent
		recent = append(recent, t.recent[idx])
	}

	return EmbedTelemetrySnapshot{
		Active:  active,
		Samples: samples,
		Recent:  recent,
	}
}

func (m *MultiDaemon) embedTracker() *embedTelemetryTracker {
	if m == nil {
		return nil
	}
	if t := m.embedTelemetry.Load(); t != nil {
		return t
	}
	t := newEmbedTelemetryTracker()
	if m.embedTelemetry.CompareAndSwap(nil, t) {
		return t
	}
	return m.embedTelemetry.Load()
}

// EmbeddingTelemetrySnapshot returns a thread-safe snapshot of active GPU
// embedding backfills, recent throughput samples, and completed runs.
// When no backfill has run, it returns empty slices without acquiring any lock.
func (m *MultiDaemon) EmbeddingTelemetrySnapshot() EmbedTelemetrySnapshot {
	if m == nil {
		return EmptyEmbedTelemetrySnapshot()
	}
	if t := m.embedTelemetry.Load(); t != nil {
		return t.Snapshot(time.Now().UTC())
	}
	return EmptyEmbedTelemetrySnapshot()
}

// RecordEmbedBackfillStart marks the start of a GPU embedding backfill for repo
// and logs an embed_backfill_start milestone to ControlStore when configured.
func (m *MultiDaemon) RecordEmbedBackfillStart(repo, stage string) {
	if m == nil {
		return
	}
	now := time.Now().UTC()
	m.embedTracker().Start(repo, stage, now)
	m.recordEmbedActivity("embed_backfill_start", repo, stage, 0, 0, nil)
}

// RecordEmbedBackfillProgress records an in-flight GPU embedding progress sample.
func (m *MultiDaemon) RecordEmbedBackfillProgress(repo, stage string, done, total int) {
	m.RecordEmbedBackfillProgressWithVRAM(repo, stage, done, total, 0, 0)
}

// RecordEmbedBackfillProgressWithVRAM records an in-flight GPU embedding progress
// sample along with optional GPU VRAM usage measurements.
func (m *MultiDaemon) RecordEmbedBackfillProgressWithVRAM(repo, stage string, done, total, vramUsedMB, vramTotalMB int) {
	if m == nil {
		return
	}
	queueDepth := len(m.BackfillQueueSnapshot())
	m.embedTracker().Progress(repo, stage, done, total, queueDepth, vramUsedMB, vramTotalMB, time.Now().UTC())
}

// RecordEmbedBackfillComplete marks completion (or failure) of a GPU embedding
// backfill run and logs an embed_backfill_complete milestone to ControlStore.
func (m *MultiDaemon) RecordEmbedBackfillComplete(repo, stage string, chunks int, err error) {
	if m == nil {
		return
	}
	durationMs, resolvedChunks, _ := m.embedTracker().Complete(repo, stage, chunks, err, time.Now().UTC())
	m.recordEmbedActivity("embed_backfill_complete", repo, stage, resolvedChunks, durationMs, err)
}

func (m *MultiDaemon) recordEmbedActivity(tool, repo, stage string, chunks int, durationMs int64, err error) {
	if m == nil || m.control == nil {
		return
	}
	stage = normalizeEmbedStage(stage)
	var summary string
	var errMsg string
	if tool == "embed_backfill_start" {
		summary = fmt.Sprintf("Started GPU embedding backfill (%s)", stage)
	} else if err != nil {
		errMsg = err.Error()
		summary = fmt.Sprintf("GPU embedding backfill failed (%s, %d chunks, %dms): %s", stage, chunks, durationMs, errMsg)
	} else {
		summary = fmt.Sprintf("Completed GPU embedding backfill (%s, %d chunks in %dms)", stage, chunks, durationMs)
	}
	_ = m.control.RecordEvent(telemetry.EventInput{
		Tool:         tool,
		Repo:         repo,
		AgentID:      "gpu-backfill",
		Mode:         stage,
		QueryPreview: summary,
		LatencyMs:    durationMs,
		Hits:         chunks,
		IsError:      err != nil,
		ErrorMsg:     errMsg,
	})
}
