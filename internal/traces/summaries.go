package traces

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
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
	// ColTraceSummaries is the TreeDB-native collection storing one scalar
	// metadata summary document per trace (no heavy payloads).
	ColTraceSummaries = "trace_summaries"

	// ExecutionPathTraceSummaries is reported on ListTracesResult when a query
	// is answered directly from the trace_summaries collection.
	ExecutionPathTraceSummaries = "trace_summaries"

	traceSummaryVersion    int64 = 3
	maxSummaryTools              = 64
	maxSummaryScanLimit          = 2000
	summaryBackfillPage          = 32
	summaryDirtyRepairPage       = 256
	summaryIdleWait              = 30 * time.Second
	summaryRemovedWait           = 250 * time.Millisecond
	summarySmallRecompute        = 128
)

var (
	summaryKeyPrefix = []byte("s:")
	summaryStateKey  = []byte("m:state")
)

func traceSummaryKey(traceID string) []byte {
	b := make([]byte, 0, len(summaryKeyPrefix)+len(traceID))
	b = append(b, summaryKeyPrefix...)
	b = append(b, traceID...)
	return b
}

type activeRebuild struct {
	refs  int
	dirty bool
}

type traceSummaries struct {
	col            atomic.Pointer[collections.Collection] // nil when unavailable
	inUse          atomic.Bool                            // StartSummaries() was called
	ready          atomic.Bool                            // backfill finished and no fatal error
	hasReadyState  atomic.Bool                            // m:state on disk had v==traceSummaryVersion && ready==true
	keptClean      atomic.Bool                            // no_wal_fast reopen matched .summaries_clean_v1
	backfilling    atomic.Bool                            // full backfill currently scanning spans
	droppedPending atomic.Bool                            // shutdown abandoned pending/active summary cleanup without writeSem

	reconciledPruneGen atomic.Uint64
	buildGen           atomic.Uint64 // bumped at start and end of every backfillAllSummaries

	// Guarded by write lock (s.writeSem).
	pendingRebuild map[string]struct{}
	rebuildHook    func(traceID string) error // optional test hook for rebuild failure injection
	activeRebuilds map[string]*activeRebuild  // only populated while a single-trace rebuild is scanning unlocked

	refill          atomic.Bool   // the collection was replaced, so all summaries must be rebuilt
	resetGen        atomic.Uint64 // bumped every time resetSummaries replaces trace_summaries
	unreadable      sync.Map      // trace IDs whose dirty mark or update could not be persisted
	unreadableCount atomic.Int64  // count of entries in unreadable

	wake               chan struct{}
	failWrite          func() error // optional test hook, called before each summary mutation and flush
	afterBackfillReady func()       // optional test hook, called after markSummariesReady(true) before return

	mu       sync.Mutex
	stopped  bool
	cancel   context.CancelFunc
	done     chan struct{}
	stopCh   chan struct{}
	stopOnce sync.Once

	readyMu sync.Mutex
	readyCh chan struct{}
}

type traceSummariesStateDoc struct {
	V         int64  `json:"v"`
	Ready     bool   `json:"ready"`
	RebuiltAt int64  `json:"rebuilt_at_ns,omitempty"`
	PruneGen  uint64 `json:"prune_gen,omitempty"`
}

// traceSummaryDoc is the persisted per-trace summary record in ColTraceSummaries.
// It contains zero payload text and zero ciphertext.
type traceSummaryDoc struct {
	V       int64  `json:"v"`
	TraceID string `json:"trace_id"`
	// Representative span precedence keys so incremental merges and full
	// primary-key backfills always choose the same metadata independent of order.
	RootSpanID     string   `json:"root_span_id,omitempty"`
	RootOpName     string   `json:"root_op_name,omitempty"`
	RootStartNs    int64    `json:"root_start_ns,omitempty"`
	HasRoot        bool     `json:"has_root,omitempty"`
	OpStartNs      int64    `json:"op_start_ns,omitempty"`
	OpSpanID       string   `json:"op_span_id,omitempty"`
	SessionID      string   `json:"session_id,omitempty"`
	SessionKey     string   `json:"session_key,omitempty"`
	AgentID        string   `json:"agent_id,omitempty"`
	AgentKey       string   `json:"agent_key,omitempty"`
	Client         string   `json:"client,omitempty"`
	ClientKey      string   `json:"client_key,omitempty"`
	Host           string   `json:"host,omitempty"`
	HostKey        string   `json:"host_key,omitempty"`
	Repo           string   `json:"repo,omitempty"`
	RepoKey        string   `json:"repo_key,omitempty"`
	Provider       string   `json:"provider,omitempty"`
	ProviderKey    string   `json:"provider_key,omitempty"`
	Model          string   `json:"model,omitempty"`
	ModelKey       string   `json:"model_key,omitempty"`
	Status         string   `json:"status"`
	ErrorType      string   `json:"error_type,omitempty"`
	ErrTypeKey     string   `json:"err_type_key,omitempty"`
	ErrorCount     int      `json:"error_count,omitempty"`
	SpanCount      int      `json:"span_count"`
	StartNs        int64    `json:"start_ns"`
	LatestStartNs  int64    `json:"latest_start_ns"`
	LastSpanNsDesc int64    `json:"last_span_ns_desc"`
	EndNs          int64    `json:"end_ns"`
	InputTokens    int64    `json:"input_tokens,omitempty"`
	OutputTokens   int64    `json:"output_tokens,omitempty"`
	ReasoningToks  int64    `json:"reasoning_tokens,omitempty"`
	CacheReadToks  int64    `json:"cache_read_tokens,omitempty"`
	CacheCreateTok int64    `json:"cache_create_tokens,omitempty"`
	CostUSD        float64  `json:"cost_usd,omitempty"`
	CostEstimated  bool     `json:"cost_estimated,omitempty"`
	Tools          []string `json:"tools,omitempty"`
	ToolsCapped    bool     `json:"tools_capped,omitempty"`
	ShowsWork      bool     `json:"shows_work,omitempty"`
	HasWorkStart   bool     `json:"has_work_start,omitempty"`
	LatestWorkNs   int64    `json:"latest_work_ns,omitempty"`

	// RLS / scope metadata (no payloads).
	TenantID     string   `json:"tenant_id,omitempty"`
	ACLGroups    []string `json:"acl_groups,omitempty"`
	MixedTenant  bool     `json:"mixed_tenant,omitempty"`
	MixedRepo    bool     `json:"mixed_repo,omitempty"`
	SawEmptyRepo bool     `json:"saw_empty_repo,omitempty"`
	MixedACL     bool     `json:"mixed_acl,omitempty"`

	// Crash-safety mark: DirtyFlag == 1 (omitempty) is indexed in "dirty" so
	// recovery finds in-flight/interrupted traces in O(dirty).
	Dirty     bool  `json:"dirty,omitempty"`
	DirtyFlag int64 `json:"dirty_flag,omitempty"`
}

func (d *traceSummaryDoc) toTraceSummary() TraceSummary {
	durMs := (d.EndNs - d.StartNs) / int64(time.Millisecond)
	if durMs < 0 {
		durMs = 0
	}
	status := d.Status
	if status == "" {
		status = "ok"
	}
	var tools []string
	if len(d.Tools) > 0 {
		tools = append([]string(nil), d.Tools...)
	}
	return TraceSummary{
		TraceID:           d.TraceID,
		RootSpanID:        d.RootSpanID,
		RootOpName:        d.RootOpName,
		SessionID:         d.SessionID,
		AgentID:           d.AgentID,
		Client:            d.Client,
		Host:              d.Host,
		Repo:              d.Repo,
		Provider:          d.Provider,
		Model:             d.Model,
		Status:            status,
		ErrorType:         d.ErrorType,
		ErrorCount:        d.ErrorCount,
		SpanCount:         d.SpanCount,
		StartNs:           d.StartNs,
		LatestStartNs:     d.LatestStartNs,
		DurationMs:        durMs,
		InputTokens:       d.InputTokens,
		OutputTokens:      d.OutputTokens,
		ReasoningTokens:   d.ReasoningToks,
		CacheReadTokens:   d.CacheReadToks,
		CacheCreateTokens: d.CacheCreateTok,
		CostUSD:           d.CostUSD,
		CostEstimated:     d.CostEstimated,
		Tools:             tools,
		Internal:          !d.ShowsWork,
	}
}

func (d *traceSummaryDoc) setDirty(dirty bool) {
	d.Dirty = dirty
	if dirty {
		d.DirtyFlag = 1
	} else {
		d.DirtyFlag = 0
	}
}

func newSummaryDoc(traceID string, rec *SpanRecord) traceSummaryDoc {
	d := traceSummaryDoc{
		V:              traceSummaryVersion,
		TraceID:        traceID,
		Status:         "ok",
		StartNs:        rec.StartNs,
		LatestStartNs:  rec.StartNs,
		LastSpanNsDesc: startNsDesc(rec.StartNs),
		EndNs:          rec.StartNs + rec.DurationMs*int64(time.Millisecond),
		TenantID:       rec.TenantID,
		ACLGroups:      normalizeACLGroups(rec.ACLGroups),
	}
	d.mergeSpan(rec, true)
	return d
}

func normalizeACLGroups(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, g := range in {
		if low := strings.ToLower(strings.TrimSpace(g)); low != "" {
			out = append(out, low)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func spanOrderKey(startNs int64, spanID string) string {
	return fmt.Sprintf("%020d:%s", uint64(startNs)^uint64(1<<63), spanID)
}

func pickEarlierField(curVal, curKey *string, newVal, newKey string) {
	if newVal == "" {
		return
	}
	if *curVal == "" || newKey < *curKey {
		*curVal = newVal
		*curKey = newKey
	}
}

func (d *traceSummaryDoc) mergeSpan(rec *SpanRecord, first bool) {
	if d.V == 0 {
		d.V = traceSummaryVersion
	}
	if d.TraceID == "" {
		d.TraceID = rec.TraceID
	}
	if d.Status == "" {
		d.Status = "ok"
	}
	key := spanOrderKey(rec.StartNs, rec.SpanID)
	d.SpanCount++
	showsWork := spanShowsWork(rec)
	d.ShowsWork = d.ShowsWork || showsWork
	if showsWork && (!d.HasWorkStart || rec.StartNs > d.LatestWorkNs) {
		d.HasWorkStart = true
		d.LatestWorkNs = rec.StartNs
	}
	if first || rec.StartNs < d.StartNs {
		d.StartNs = rec.StartNs
	}
	if first || rec.StartNs >= d.LatestStartNs {
		d.LatestStartNs = rec.StartNs
		d.LastSpanNsDesc = startNsDesc(d.LatestStartNs)
	}
	spanEnd := rec.StartNs + rec.DurationMs*int64(time.Millisecond)
	if first || spanEnd > d.EndNs {
		d.EndNs = spanEnd
	}
	if rec.ParentSpanID == "" {
		if !d.HasRoot || rec.StartNs < d.RootStartNs || (rec.StartNs == d.RootStartNs && rec.SpanID < d.RootSpanID) {
			d.HasRoot = true
			d.RootSpanID = rec.SpanID
			d.RootOpName = rec.OpName
			d.RootStartNs = rec.StartNs
		}
	} else if !d.HasRoot && rec.OpName != "" {
		if d.RootOpName == "" || rec.StartNs < d.OpStartNs || (rec.StartNs == d.OpStartNs && rec.SpanID < d.OpSpanID) {
			d.RootOpName = rec.OpName
			d.OpStartNs = rec.StartNs
			d.OpSpanID = rec.SpanID
		}
	}
	pickEarlierField(&d.SessionID, &d.SessionKey, rec.SessionID, key)
	pickEarlierField(&d.AgentID, &d.AgentKey, rec.AgentID, key)
	pickEarlierField(&d.Client, &d.ClientKey, rec.Client, key)
	pickEarlierField(&d.Host, &d.HostKey, rec.Host, key)
	if rec.Repo == "" {
		d.SawEmptyRepo = true
		if d.Repo != "" {
			d.MixedRepo = true
		}
	} else {
		if d.SawEmptyRepo {
			d.MixedRepo = true
		}
		if d.Repo == "" {
			d.Repo = rec.Repo
			d.RepoKey = key
		} else {
			if rec.Repo != d.Repo {
				d.MixedRepo = true
			}
			if key < d.RepoKey {
				d.Repo = rec.Repo
				d.RepoKey = key
			}
		}
	}
	pickEarlierField(&d.Provider, &d.ProviderKey, rec.Provider, key)
	pickEarlierField(&d.Model, &d.ModelKey, rec.Model, key)
	if strings.EqualFold(rec.Status, "error") || rec.ErrorType != "" {
		d.Status = "error"
		d.ErrorCount++
		pickEarlierField(&d.ErrorType, &d.ErrTypeKey, rec.ErrorType, key)
	}
	d.InputTokens += rec.InputTokens
	d.OutputTokens += rec.OutputTokens
	d.ReasoningToks += rec.ReasoningTokens
	d.CacheReadToks += rec.CacheReadTokens
	d.CacheCreateTok += rec.CacheCreateTokens
	d.CostUSD += rec.CostUSD
	d.CostEstimated = d.CostEstimated || rec.CostSource == costEstimated

	if !first {
		if rec.TenantID != d.TenantID {
			d.MixedTenant = true
		}
		normACL := normalizeACLGroups(rec.ACLGroups)
		if !slices.Equal(normACL, d.ACLGroups) {
			d.MixedACL = true
		}
	}

	if rec.ToolName != "" && !d.ToolsCapped {
		if !slices.Contains(d.Tools, rec.ToolName) {
			if len(d.Tools) >= maxSummaryTools {
				d.ToolsCapped = true
			} else {
				d.Tools = append(d.Tools, rec.ToolName)
				if len(d.Tools) > 1 {
					sort.Strings(d.Tools)
				}
			}
		}
	}
}

func decodeTraceSummaryDoc(raw []byte) (traceSummaryDoc, error) {
	var d traceSummaryDoc
	var scratch []byte
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "v":
			d.V, err = jsoncodec.Int64(val, dt)
		case "trace_id":
			d.TraceID, err = jsoncodec.String(val, dt, &scratch)
		case "root_span_id":
			d.RootSpanID, err = jsoncodec.String(val, dt, &scratch)
		case "root_op_name":
			d.RootOpName, err = jsoncodec.String(val, dt, &scratch)
		case "root_start_ns":
			d.RootStartNs, err = jsoncodec.Int64(val, dt)
		case "has_root":
			d.HasRoot, err = jsoncodec.Bool(val, dt)
		case "op_start_ns":
			d.OpStartNs, err = jsoncodec.Int64(val, dt)
		case "op_span_id":
			d.OpSpanID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			d.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "session_key":
			d.SessionKey, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			d.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "agent_key":
			d.AgentKey, err = jsoncodec.String(val, dt, &scratch)
		case "client":
			d.Client, err = jsoncodec.String(val, dt, &scratch)
		case "client_key":
			d.ClientKey, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			d.Host, err = jsoncodec.String(val, dt, &scratch)
		case "host_key":
			d.HostKey, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			d.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repo_key":
			d.RepoKey, err = jsoncodec.String(val, dt, &scratch)
		case "provider":
			d.Provider, err = jsoncodec.String(val, dt, &scratch)
		case "provider_key":
			d.ProviderKey, err = jsoncodec.String(val, dt, &scratch)
		case "model":
			d.Model, err = jsoncodec.String(val, dt, &scratch)
		case "model_key":
			d.ModelKey, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			d.Status, err = jsoncodec.String(val, dt, &scratch)
		case "error_type":
			d.ErrorType, err = jsoncodec.String(val, dt, &scratch)
		case "err_type_key":
			d.ErrTypeKey, err = jsoncodec.String(val, dt, &scratch)
		case "error_count":
			var n int64
			n, err = jsoncodec.Int64(val, dt)
			d.ErrorCount = int(n)
		case "span_count":
			var n int64
			n, err = jsoncodec.Int64(val, dt)
			d.SpanCount = int(n)
		case "start_ns":
			d.StartNs, err = jsoncodec.Int64(val, dt)
		case "latest_start_ns":
			d.LatestStartNs, err = jsoncodec.Int64(val, dt)
		case "last_span_ns_desc":
			d.LastSpanNsDesc, err = jsoncodec.Int64(val, dt)
		case "end_ns":
			d.EndNs, err = jsoncodec.Int64(val, dt)
		case "input_tokens":
			d.InputTokens, err = jsoncodec.Int64(val, dt)
		case "output_tokens":
			d.OutputTokens, err = jsoncodec.Int64(val, dt)
		case "reasoning_tokens":
			d.ReasoningToks, err = jsoncodec.Int64(val, dt)
		case "cache_read_tokens":
			d.CacheReadToks, err = jsoncodec.Int64(val, dt)
		case "cache_create_tokens":
			d.CacheCreateTok, err = jsoncodec.Int64(val, dt)
		case "cost_usd":
			d.CostUSD, err = jsoncodec.Float64(val, dt)
		case "cost_estimated":
			d.CostEstimated, err = jsoncodec.Bool(val, dt)
		case "tools":
			d.Tools, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "tools_capped":
			d.ToolsCapped, err = jsoncodec.Bool(val, dt)
		case "shows_work":
			d.ShowsWork, err = jsoncodec.Bool(val, dt)
		case "has_work_start":
			d.HasWorkStart, err = jsoncodec.Bool(val, dt)
		case "latest_work_ns":
			d.LatestWorkNs, err = jsoncodec.Int64(val, dt)
		case "tenant_id":
			d.TenantID, err = jsoncodec.String(val, dt, &scratch)
		case "acl_groups":
			d.ACLGroups, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "mixed_tenant":
			d.MixedTenant, err = jsoncodec.Bool(val, dt)
		case "mixed_repo":
			d.MixedRepo, err = jsoncodec.Bool(val, dt)
		case "saw_empty_repo":
			d.SawEmptyRepo, err = jsoncodec.Bool(val, dt)
		case "mixed_acl":
			d.MixedACL, err = jsoncodec.Bool(val, dt)
		case "dirty":
			d.Dirty, err = jsoncodec.Bool(val, dt)
		case "dirty_flag":
			d.DirtyFlag, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
	return d, err
}

func decodeTraceSummariesState(raw []byte) (traceSummariesStateDoc, error) {
	var st traceSummariesStateDoc
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "v":
			st.V, err = jsoncodec.Int64(val, dt)
		case "ready":
			st.Ready, err = jsoncodec.Bool(val, dt)
		case "rebuilt_at_ns":
			st.RebuiltAt, err = jsoncodec.Int64(val, dt)
		case "prune_gen":
			var n int64
			n, err = jsoncodec.Int64(val, dt)
			if n >= 0 {
				st.PruneGen = uint64(n)
			}
		}
		return err
	})
	return st, err
}

func (s *TraceStore) openTraceSummaries() error {
	indexes := []collections.IndexDefinition{
		{Name: "last_span_ns_desc", Field: "last_span_ns_desc", ValueType: collections.IndexValueInt64},
		{Name: "start_ns", Field: "start_ns", ValueType: collections.IndexValueInt64},
		{Name: "dirty", Field: "dirty_flag", ValueType: collections.IndexValueInt64},
	}
	col, err := s.manager.OpenCollection(ColTraceSummaries)
	if errors.Is(err, collections.ErrCollectionNotFound) {
		if _, err := s.manager.CreateCollection(&collections.CollectionMeta{
			Name: ColTraceSummaries,
			Options: collections.CollectionOptions{
				DocumentFormat: collections.DocumentFormatTemplateV1,
			},
			Indexes: indexes,
		}); err != nil {
			return fmt.Errorf("traces: create collection %q: %w", ColTraceSummaries, err)
		}
		col, err = s.manager.OpenCollection(ColTraceSummaries)
	}
	if err != nil {
		return fmt.Errorf("traces: open collection %q: %w", ColTraceSummaries, err)
	}
	if _, err := ensureTraceIndexes(col, indexes); err != nil {
		return fmt.Errorf("traces: reconcile %q indexes: %w", ColTraceSummaries, err)
	}
	if s.summaries.wake == nil {
		s.summaries.wake = make(chan struct{}, 1)
		s.summaries.pendingRebuild = make(map[string]struct{})
		s.summaries.activeRebuilds = make(map[string]*activeRebuild)
		s.summaries.readyCh = make(chan struct{})
		s.summaries.stopCh = make(chan struct{})
	}
	s.summaries.col.Store(col)
	if st, found, err := s.readSummariesState(context.Background()); err == nil && found && st.V == traceSummaryVersion && st.Ready {
		s.summaries.hasReadyState.Store(true)
		if s.summaries.keptClean.Load() {
			dirtyIDs, _, dErr := col.FindByIndexValueLimit("dirty", int64(1), 1)
			if dErr == nil && len(dirtyIDs) == 0 {
				s.markSummariesReady(true)
			} else {
				s.summaries.keptClean.Store(false)
			}
		}
	} else {
		s.summaries.keptClean.Store(false)
	}
	return nil
}

func (s *TraceStore) withSummaries(ctx context.Context, fn func(*collections.Collection) error) error {
	for attempt := 0; ; attempt++ {
		col := s.summaries.col.Load()
		if col == nil {
			return errors.New("traces: trace_summaries collection unavailable")
		}
		err := fn(col)
		// Another goroutine may have replaced the collection, see resetSummaries.
		if err == nil || attempt == 15 || (!isRetriableWriteSpanErr(err) && s.summaries.col.Load() == col) {
			return err
		}
		_ = s.reopenSummariesCollection()
		if err := sleepContext(ctx, writeSpanRetryBackoff(attempt)); err != nil {
			return err
		}
	}
}

func (s *TraceStore) mutateSummaries(ctx context.Context, fn func(*collections.Collection) error) error {
	return s.withSummaries(ctx, func(col *collections.Collection) error {
		if s.summaries.failWrite != nil {
			if err := s.summaries.failWrite(); err != nil {
				return err
			}
		}
		return fn(col)
	})
}

// flushSummaries stores the buffered changes of trace_summaries so they do not
// wedge later flushes or checkpoints if storage maintenance moves the stored
// root. A stuck collection is replaced in stores without a durable log. The
// caller holds writeSem.
func (s *TraceStore) flushSummaries(ctx context.Context) error {
	if s.summaries.col.Load() == nil {
		if !s.summaries.inUse.Load() {
			return errors.New("traces: trace_summaries collection unavailable")
		}
		if err := s.openTraceSummaries(); err != nil {
			return err
		}
	}
	err := s.mutateSummaries(ctx, func(col *collections.Collection) error {
		return col.Flush()
	})
	if err == nil || ctx.Err() != nil {
		return err
	}
	return s.resetSummaries(err)
}

func (s *TraceStore) flushSummariesLocked(ctx context.Context) error {
	if err := s.lockWriteOp(ctx, "summaries:flush"); err != nil {
		return err
	}
	defer s.unlockWrite()
	if err := s.flushSummaries(ctx); err != nil {
		return fmt.Errorf("traces: flush summaries: %w", err)
	}
	return nil
}

// resetSummaries replaces trace_summaries with an empty collection when cause
// says that storage keeps refusing its buffered changes. The builder fills it
// again. Any other cause is returned. The caller holds writeSem.
//
// A store with a durable log keeps the collection, because there storage
// flushes before it drops, which fails for the same reason.
func (s *TraceStore) resetSummaries(cause error) error {
	if s.durableLog || !isRetriableReadSpanErr(cause) {
		return cause
	}
	if _, err := s.manager.DropCollection(ColTraceSummaries); err != nil {
		return errors.Join(cause, fmt.Errorf("traces: drop collection %q: %w", ColTraceSummaries, err))
	}
	s.summaries.col.Store(nil)
	s.summaries.resetGen.Add(1)
	s.summaries.keptClean.Store(false)
	s.summaries.hasReadyState.Store(false)
	s.markSummariesReady(false)
	s.summaries.reconciledPruneGen.Store(0)
	s.summaries.unreadable.Clear()
	s.summaries.unreadableCount.Store(0)
	clear(s.summaries.pendingRebuild)
	for _, ar := range s.summaries.activeRebuilds {
		ar.dirty = true
	}
	s.summaries.refill.Store(true)
	s.wakeSummaries()
	if err := s.openTraceSummaries(); err != nil {
		return errors.Join(cause, err)
	}
	if s.opts.NotifyError != nil {
		s.opts.NotifyError(fmt.Errorf("traces: trace summaries are built again, because storage failed: %w", cause))
	}
	return nil
}

func (s *TraceStore) markSummaryUnreadable(traceID string, cause error) {
	if traceID == "" {
		return
	}
	if _, loaded := s.summaries.unreadable.LoadOrStore(traceID, struct{}{}); !loaded {
		s.summaries.unreadableCount.Add(1)
		if s.opts.NotifyError != nil {
			s.opts.NotifyError(fmt.Errorf("traces: trace summary for %q cannot be updated, falling back to span scan: %w", traceID, cause))
		}
	}
}

func (s *TraceStore) clearSummaryUnreadable(traceID string) {
	if _, loaded := s.summaries.unreadable.LoadAndDelete(traceID); loaded {
		for {
			cur := s.summaries.unreadableCount.Load()
			if cur <= 0 {
				return
			}
			if s.summaries.unreadableCount.CompareAndSwap(cur, cur-1) {
				return
			}
		}
	}
}

// summariesTrusted reports whether the stored trace_summaries collection is
// complete and matches spans. State such as pendingRebuild, activeRebuilds,
// unreadable entries, and unreconciled prunes is only known in memory. The
// caller holds s.mu.Lock() with summaries stopped and manager still open.
func (s *TraceStore) summariesTrusted() bool {
	col := s.summaries.col.Load()
	if col == nil || s.summaries.refill.Load() || s.summaries.backfilling.Load() {
		return false
	}
	if !s.summaries.hasReadyState.Load() {
		return false
	}
	if s.summaries.inUse.Load() && !s.summaries.ready.Load() {
		return false
	}
	if s.summaries.unreadableCount.Load() > 0 || s.summaries.droppedPending.Load() {
		return false
	}
	trusted := true
	s.summaries.unreadable.Range(func(_, _ any) bool {
		trusted = false
		return false
	})
	if !trusted {
		return false
	}
	if len(s.summaries.pendingRebuild) > 0 || len(s.summaries.activeRebuilds) > 0 {
		return false
	}
	if s.pruneMutationGen.Load() != s.summaries.reconciledPruneGen.Load() {
		return false
	}
	dirtyIDs, _, err := col.FindByIndexValueLimit("dirty", int64(1), 1)
	return err == nil && len(dirtyIDs) == 0
}

func (s *TraceStore) reopenSummariesCollection() error {
	if s.manager == nil {
		return nil
	}
	col, err := s.manager.OpenCollection(ColTraceSummaries)
	if err == nil && col != nil {
		s.summaries.col.Store(col)
	}
	return err
}

func (s *TraceStore) readSummariesState(ctx context.Context) (traceSummariesStateDoc, bool, error) {
	var st traceSummariesStateDoc
	var found bool
	err := s.withSummaries(ctx, func(col *collections.Collection) error {
		raw, err := doccodec.GetJSON(col, summaryStateKey)
		if err != nil || len(raw) == 0 {
			return err
		}
		found = true
		st, err = decodeTraceSummariesState(raw)
		if err != nil {
			st = traceSummariesStateDoc{}
			found = false
		}
		return nil
	})
	return st, found, err
}

// upsertSummariesBatch atomically replaces existing rows via UpdateBatchJSON
// and inserts new rows via InsertBatchJSON, never leaving a delete-then-insert
// gap where readers or crash recovery could miss a row.
func upsertSummariesBatch(col *collections.Collection, ids, docs [][]byte) error {
	if len(ids) == 0 {
		return nil
	}
	var updIDs, updDocs, insIDs, insDocs [][]byte
	for i, id := range ids {
		raw, err := col.Get(id)
		if err != nil {
			return err
		}
		if len(raw) > 0 {
			updIDs = append(updIDs, id)
			updDocs = append(updDocs, docs[i])
		} else {
			insIDs = append(insIDs, id)
			insDocs = append(insDocs, docs[i])
		}
	}
	if len(updIDs) > 0 {
		if _, err := doccodec.UpdateBatchJSON(col, updIDs, updDocs); err != nil {
			return err
		}
	}
	if len(insIDs) > 0 {
		if _, err := doccodec.InsertBatchJSON(col, insIDs, insDocs); err != nil {
			return err
		}
	}
	return nil
}

// writeSummariesState writes and flushes m:state. The caller holds writeSem.
func (s *TraceStore) writeSummariesState(ctx context.Context, st traceSummariesStateDoc) error {
	raw, err := jsoncodec.Marshal(&st)
	if err != nil {
		return err
	}
	err = s.mutateSummaries(ctx, func(col *collections.Collection) error {
		return upsertSummariesBatch(col, [][]byte{summaryStateKey}, [][]byte{raw})
	})
	if err == nil {
		return s.flushSummaries(ctx)
	}
	if ctx.Err() != nil {
		return err
	}
	return s.resetSummaries(err)
}

func (s *TraceStore) summariesActive() bool {
	return s.summaries.col.Load() != nil && (s.summaries.inUse.Load() || s.summaries.hasReadyState.Load())
}

// SummariesReady reports whether the trace_summaries collection is built and
// serving ListTraces queries.
func (s *TraceStore) SummariesReady() bool {
	return s != nil && s.summaries.inUse.Load() && s.summaries.ready.Load()
}

// WaitSummariesReady blocks until the background summary backfill finishes or
// ctx expires. Returns nil immediately if StartSummaries was not called.
func (s *TraceStore) WaitSummariesReady(ctx context.Context) error {
	if s == nil || !s.summaries.inUse.Load() {
		return nil
	}
	if s.summaries.ready.Load() {
		return nil
	}
	s.summaries.readyMu.Lock()
	ch := s.summaries.readyCh
	s.summaries.readyMu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *TraceStore) markSummariesReady(ready bool) {
	prev := s.summaries.ready.Swap(ready)
	s.summaries.readyMu.Lock()
	if ready && !prev {
		close(s.summaries.readyCh)
	} else if !ready && prev {
		s.summaries.readyCh = make(chan struct{})
	}
	s.summaries.readyMu.Unlock()
}

func (s *TraceStore) wakeSummaries() {
	if s.summaries.wake == nil {
		return
	}
	select {
	case s.summaries.wake <- struct{}{}:
	default:
	}
}

// StartSummaries starts the background builder and maintainer for the
// TreeDB-native trace_summaries collection. It never blocks startup or reads;
// ListTraces falls back to the span scan until the summary collection is ready.
func (s *TraceStore) StartSummaries() {
	if s == nil || s.summaries.col.Load() == nil {
		return
	}
	sm := &s.summaries
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.stopped || sm.done != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	sm.cancel, sm.done = cancel, make(chan struct{})
	sm.inUse.Store(true)
	go func() {
		defer close(sm.done)
		s.runSummaries(ctx)
	}()
}

func (s *TraceStore) stopSummaries() {
	sm := &s.summaries
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.stopped = true
	if sm.stopCh != nil {
		sm.stopOnce.Do(func() { close(sm.stopCh) })
	}
	if sm.done != nil {
		sm.cancel()
		<-sm.done
	}
}

// lockWriteUntilStop acquires writeSem unless stopCh closes first, keeping
// summary cleanup and pending restoration from blocking Close() on a stalled
// writeSem holder while still preserving memory-only state on non-shutdown
// cancellations.
func (s *TraceStore) lockWriteUntilStop(stopCh <-chan struct{}, op string) bool {
	if stopCh == nil {
		return s.lockWriteOp(context.Background(), op) == nil
	}
	select {
	case <-stopCh:
		return false
	default:
	}
	select {
	case s.writeSem <- struct{}{}:
		s.writeHolder.Store(&writeSemHolder{op: op, startedNs: time.Now().UnixNano()})
		return true
	default:
	}
	s.writeWaiters.Add(1)
	defer s.writeWaiters.Add(-1)
	select {
	case s.writeSem <- struct{}{}:
		s.writeHolder.Store(&writeSemHolder{op: op, startedNs: time.Now().UnixNano()})
		return true
	case <-stopCh:
		return false
	}
}

func (s *TraceStore) runSummaries(ctx context.Context) {
	if err := s.flushSummariesLocked(ctx); err != nil && ctx.Err() == nil && s.opts.NotifyError != nil {
		s.opts.NotifyError(fmt.Errorf("traces: summary flush: %w", err))
	}
	if err := s.ensureSummariesReady(ctx); err != nil && ctx.Err() == nil && s.opts.NotifyError != nil {
		s.opts.NotifyError(fmt.Errorf("traces: summary startup: %w", err))
	}
	for {
		if ctx.Err() != nil {
			return
		}
		if err := s.flushSummariesLocked(ctx); err != nil && ctx.Err() == nil && s.opts.NotifyError != nil {
			s.opts.NotifyError(fmt.Errorf("traces: summary flush: %w", err))
		}
		if !s.summaries.ready.Load() || s.summaries.refill.Load() {
			if err := s.ensureSummariesReady(ctx); err != nil && ctx.Err() == nil && s.opts.NotifyError != nil {
				s.opts.NotifyError(fmt.Errorf("traces: summary backfill: %w", err))
			}
		} else {
			if err := s.reconcileDirtySummaries(ctx); err != nil && ctx.Err() == nil && s.opts.NotifyError != nil {
				s.opts.NotifyError(fmt.Errorf("traces: summary reconcile dirty: %w", err))
			}
			curPruneGen := s.pruneMutationGen.Load()
			if curPruneGen != s.summaries.reconciledPruneGen.Load() {
				// Prune may have used a caller-supplied cutoff, so perform a full
				// O(1)-RAM backfill rebuild to guarantee exact consistency without
				// touching internal/traces/prune.go.
				if err := s.backfillAllSummaries(ctx); err != nil && ctx.Err() == nil && s.opts.NotifyError != nil {
					s.opts.NotifyError(fmt.Errorf("traces: summary reconcile prune: %w", err))
				}
			}
		}

		idle := time.NewTimer(summaryIdleWait)
		select {
		case <-ctx.Done():
			idle.Stop()
			return
		case <-idle.C:
		case <-s.summaries.wake:
			idle.Stop()
			if err := sleepContext(ctx, summaryRemovedWait); err != nil {
				return
			}
		}
	}
}

func (s *TraceStore) ensureSummariesReady(ctx context.Context) error {
	if s.summaries.keptClean.Swap(false) && s.summaries.ready.Load() && s.summaries.hasReadyState.Load() && !s.summaries.refill.Load() {
		if s.summaries.unreadableCount.Load() == 0 && s.pruneMutationGen.Load() == s.summaries.reconciledPruneGen.Load() {
			return s.reconcileDirtySummaries(ctx)
		}
		s.markSummariesReady(false)
	}
	// Otherwise run a full O(1)-RAM rebuild on startup so summaries are exact
	// even if a previous process ran Prune with a non-wall-clock cutoff or
	// crashed mid-prune (internal/traces/prune.go stays untouched).
	return s.backfillAllSummaries(ctx)
}

func (s *TraceStore) backfillAllSummaries(ctx context.Context) error {
	s.summaries.backfilling.Store(true)
	s.summaries.buildGen.Add(1)
	finished := false
	defer func() {
		if !finished {
			s.summaries.buildGen.Add(1)
			s.summaries.backfilling.Store(false)
		}
	}()

	// Fence any in-flight WriteSpans that checked summariesActive() and got a
	// nil plan before StartSummaries set inUse=true so it commits before we scan,
	// and flush any buffered changes (replacing a stuck collection in no_wal_fast).
	if err := s.lockWriteOp(ctx, "summaries:backfill_start"); err != nil {
		return err
	}
	flushErr := s.flushSummaries(ctx)
	startResetGen := s.summaries.resetGen.Load()
	if flushErr == nil {
		s.summaries.refill.Store(false)
	}
	// Capture pruneMutationGen BEFORE scanning spans so any overlapping Prune
	// is reconciled instead of acknowledged as already swept.
	startPruneGen := s.pruneMutationGen.Load()
	if flushErr != nil {
		s.unlockWrite()
		return flushErr
	}
	stateErr := s.writeSummariesState(ctx, traceSummariesStateDoc{
		V:     traceSummaryVersion,
		Ready: false,
	})
	resetDuringState := s.summaries.resetGen.Load() != startResetGen
	if stateErr == nil && !resetDuringState {
		s.summaries.hasReadyState.Store(false)
		s.markSummariesReady(false)
	}
	s.unlockWrite()
	if stateErr != nil {
		return stateErr
	}
	if resetDuringState {
		return nil
	}

	// Clear any stale entries from an older version before scanning spans.
	if err := s.clearSummaryRows(ctx, startResetGen); err != nil {
		return err
	}
	if s.summaries.resetGen.Load() != startResetGen {
		return nil
	}

	// Scan all spans in primary-key order! Because SpanKey is
	// `<len(traceID)>:<traceID>:<spanID>`, all spans of the same trace are
	// strictly contiguous, so backfill runs in O(1) RAM (one active trace at a time)!
	var curID string
	var curDoc traceSummaryDoc
	var hasCur bool

	flushIDs := make([][]byte, 0, summaryBackfillPage)
	flushDocs := make([][]byte, 0, summaryBackfillPage)
	flushBatch := func() error {
		if len(flushIDs) == 0 {
			return nil
		}
		if err := s.lockWriteOp(ctx, fmt.Sprintf("summaries:backfill_batch(%d)", len(flushIDs))); err != nil {
			return err
		}
		defer s.unlockWrite()
		if s.summaries.resetGen.Load() != startResetGen {
			flushIDs = flushIDs[:0]
			flushDocs = flushDocs[:0]
			return nil
		}
		err := s.mutateSummaries(ctx, func(col *collections.Collection) error {
			return upsertSummariesBatch(col, flushIDs, flushDocs)
		})
		if err == nil {
			err = s.flushSummaries(ctx)
		} else if ctx.Err() == nil {
			err = s.resetSummaries(err)
		}
		// Do not clear unreadable markers here: a write that failed after this
		// trace was scanned would not be included in this batch. Leave clearing
		// to rebuildSingleSummary after its activeRebuilds check and flush.
		flushIDs = flushIDs[:0]
		flushDocs = flushDocs[:0]
		return err
	}
	appendCur := func() error {
		if !hasCur {
			return nil
		}
		curDoc.setDirty(false)
		raw, err := jsoncodec.Marshal(&curDoc)
		if err != nil {
			return err
		}
		flushIDs = append(flushIDs, traceSummaryKey(curID))
		flushDocs = append(flushDocs, raw)
		hasCur = false
		if len(flushIDs) >= summaryBackfillPage {
			return flushBatch()
		}
		return nil
	}

	bypassCtx := s.rlsBypassContext(ctx)
	var afterID []byte
	var scratch []byte
	var rec SpanRecord
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.RLock()
		col := s.spansCollection()
		if s.closed || col == nil {
			s.mu.RUnlock()
			return errors.New("traces: store is closed")
		}
		reader, err := doccodec.NewReader(col)
		if err != nil {
			s.mu.RUnlock()
			return err
		}
		var lastID []byte
		var more bool
		var scanErr error
		handle := func(id, rawDoc []byte) (bool, error) {
			lastID = append(lastID[:0], id...)
			doc, err := reader.JSON(rawDoc)
			if err != nil {
				return false, err
			}
			if err := decodeSpanMetadataWithScratch(doc, &rec, &scratch); err != nil {
				return false, err
			}
			if rec.TraceID == "" {
				return true, nil
			}
			if hasCur && rec.TraceID != curID {
				if err := appendCur(); err != nil {
					return false, err
				}
			}
			if !hasCur {
				curID = rec.TraceID
				curDoc = newSummaryDoc(rec.TraceID, &rec)
				hasCur = true
			} else {
				curDoc.mergeSpan(&rec, false)
			}
			return true, nil
		}
		if s.opts.EnableEngineRLS {
			var opts collections.PrimaryKeyRangeScanOptions
			if len(afterID) > 0 {
				opts.Start = afterID
				opts.HasStart = true
				opts.StartInclusive = false
			}
			more, scanErr = col.ScanBorrowedDocumentsRangeFuncContext(bypassCtx, opts, summaryBackfillPage, func(r collections.BorrowedDocumentRecord) (bool, error) {
				return handle(r.ID, r.Document)
			})
		} else {
			more, scanErr = col.ScanDocumentsAfterFunc(afterID, summaryBackfillPage, func(r collections.DocumentRecord) (bool, error) {
				return handle(r.ID, r.Document)
			})
		}
		_ = reader.Close()
		s.mu.RUnlock()
		if scanErr != nil {
			return scanErr
		}
		if !more || len(lastID) == 0 {
			break
		}
		afterID = append(afterID[:0], lastID...)
	}
	if err := appendCur(); err != nil {
		return err
	}
	if err := flushBatch(); err != nil {
		return err
	}
	if s.summaries.resetGen.Load() != startResetGen {
		return nil
	}

	// Reconcile any traces written concurrently during the backfill scan in
	// bounded passes, and verify under writeSem that no unreadable marker or
	// trace rebuild remains before publishing readiness.
	const maxBackfillDrainPasses = 4
	for drainPass := 0; drainPass < maxBackfillDrainPasses; drainPass++ {
		if err := s.reconcileDirtySummaries(ctx); err != nil {
			return err
		}
		if s.summaries.resetGen.Load() != startResetGen {
			return nil
		}
		if err := s.lockWriteOp(ctx, "summaries:backfill_finish"); err != nil {
			return err
		}
		if s.summaries.resetGen.Load() != startResetGen {
			s.unlockWrite()
			return nil
		}
		pruneSettled := startPruneGen == s.pruneMutationGen.Load()
		repairPending := s.summaries.unreadableCount.Load() > 0 ||
			len(s.summaries.pendingRebuild) > 0 ||
			len(s.summaries.activeRebuilds) > 0
		if !pruneSettled || !repairPending || drainPass == maxBackfillDrainPasses-1 {
			// Do not mark ready while any prune, unreadable marker, or trace
			// rebuild remains pending.
			ready := pruneSettled && !repairPending
			if !ready {
				s.wakeSummaries()
			}
			stateErr = s.writeSummariesState(ctx, traceSummariesStateDoc{
				V:         traceSummaryVersion,
				Ready:     ready,
				RebuiltAt: time.Now().UTC().UnixNano(),
				PruneGen:  startPruneGen,
			})
			resetAfterState := s.summaries.resetGen.Load() != startResetGen
			if stateErr == nil && !resetAfterState {
				s.summaries.reconciledPruneGen.Store(startPruneGen)
				if ready {
					s.summaries.hasReadyState.Store(true)
					// Finalize buildGen and backfilling before publishing ready
					// so WaitSummariesReady callers never see a post-ready
					// buildGen bump trigger a spurious span-scan fallback.
					s.summaries.buildGen.Add(1)
					s.summaries.backfilling.Store(false)
					finished = true
					s.markSummariesReady(true)
				}
			}
			s.unlockWrite()
			if finished && s.summaries.afterBackfillReady != nil {
				s.summaries.afterBackfillReady()
			}
			return stateErr
		}
		s.unlockWrite()
	}
	return nil
}

func (s *TraceStore) clearSummaryRows(ctx context.Context, startResetGen uint64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var delIDs [][]byte
		if err := s.lockWriteOp(ctx, "summaries:clear"); err != nil {
			return err
		}
		if s.summaries.resetGen.Load() != startResetGen {
			s.unlockWrite()
			return nil
		}
		err := s.mutateSummaries(ctx, func(col *collections.Collection) error {
			_, sErr := col.ScanBorrowedDocumentsRangeFunc(collections.PrimaryKeyRangeScanOptions{
				Start:          summaryKeyPrefix,
				HasStart:       true,
				StartInclusive: true,
				End:            []byte("s;"),
				HasEnd:         true,
				EndInclusive:   false,
			}, summaryBackfillPage, func(rec collections.BorrowedDocumentRecord) (bool, error) {
				delIDs = append(delIDs, bytes.Clone(rec.ID))
				return true, nil
			})
			if sErr != nil || len(delIDs) == 0 {
				return sErr
			}
			_, sErr = col.DeleteBatch(delIDs)
			return sErr
		})
		if err == nil && len(delIDs) > 0 {
			err = s.flushSummaries(ctx)
		} else if err != nil && ctx.Err() == nil {
			err = s.resetSummaries(err)
		}
		resetNow := s.summaries.resetGen.Load() != startResetGen
		s.unlockWrite()
		if err != nil {
			return err
		}
		if resetNow || len(delIDs) < summaryBackfillPage {
			return nil
		}
	}
}

func (s *TraceStore) reconcileDirtySummaries(ctx context.Context) error {
	attempted := make(map[string]struct{})
	var errs []error
	for rounds := 0; rounds < 4; rounds++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		var traceIDs []string
		var fromPending map[string]struct{}
		if err := s.lockWriteOp(ctx, "summaries:drain_dirty"); err != nil {
			return err
		}
		startResetGen := s.summaries.resetGen.Load()
		for tid := range s.summaries.pendingRebuild {
			if _, seen := attempted[tid]; seen {
				continue
			}
			traceIDs = append(traceIDs, tid)
			if len(traceIDs) >= summaryDirtyRepairPage {
				break
			}
		}
		if len(traceIDs) > 0 {
			fromPending = make(map[string]struct{}, len(traceIDs))
			for _, tid := range traceIDs {
				delete(s.summaries.pendingRebuild, tid)
				fromPending[tid] = struct{}{}
			}
		}
		s.unlockWrite()

		requeuePending := func(ids []string) {
			if len(fromPending) == 0 || len(ids) == 0 {
				return
			}
			if s.summaries.resetGen.Load() != startResetGen {
				return
			}
			if !s.lockWriteUntilStop(s.summaries.stopCh, "summaries:requeue_pending") {
				s.summaries.droppedPending.Store(true)
				return
			}
			defer s.unlockWrite()
			if s.summaries.resetGen.Load() != startResetGen {
				return
			}
			if s.closed {
				s.summaries.droppedPending.Store(true)
				return
			}
			if s.summaries.pendingRebuild == nil {
				s.summaries.pendingRebuild = make(map[string]struct{}, len(ids))
			}
			for _, id := range ids {
				if _, ok := fromPending[id]; ok {
					s.summaries.pendingRebuild[id] = struct{}{}
				}
			}
		}

		// Also pick up any unreadable traces whose prior dirty/update write failed.
		if len(traceIDs) < summaryDirtyRepairPage && s.summaries.unreadableCount.Load() > 0 {
			s.summaries.unreadable.Range(func(k, _ any) bool {
				tid, ok := k.(string)
				if !ok || tid == "" || slices.Contains(traceIDs, tid) {
					return true
				}
				if _, seen := attempted[tid]; seen {
					return true
				}
				traceIDs = append(traceIDs, tid)
				return len(traceIDs) < summaryDirtyRepairPage
			})
		}

		// Also pick up any persisted dirty_flag == 1 rows left by a crash.
		if len(traceIDs) < summaryDirtyRepairPage {
			var indexedIDs [][]byte
			err := s.withSummaries(ctx, func(col *collections.Collection) error {
				var fErr error
				indexedIDs, _, fErr = col.FindByIndexValueLimit("dirty", int64(1), summaryDirtyRepairPage)
				return fErr
			})
			if err != nil {
				if s.summaries.resetGen.Load() != startResetGen {
					return nil
				}
				requeuePending(traceIDs)
				return err
			}
			for _, id := range indexedIDs {
				if bytes.HasPrefix(id, summaryKeyPrefix) {
					tid := string(id[len(summaryKeyPrefix):])
					if tid == "" || slices.Contains(traceIDs, tid) {
						continue
					}
					if _, seen := attempted[tid]; seen {
						continue
					}
					traceIDs = append(traceIDs, tid)
				}
			}
		}
		if len(traceIDs) == 0 {
			return errors.Join(errs...)
		}
		var failed []string
		for i, tid := range traceIDs {
			if s.summaries.resetGen.Load() != startResetGen {
				return nil
			}
			if err := ctx.Err(); err != nil {
				requeuePending(failed)
				requeuePending(traceIDs[i:])
				return err
			}
			attempted[tid] = struct{}{}
			if err := s.rebuildSingleSummary(ctx, tid); err != nil {
				if s.summaries.resetGen.Load() != startResetGen {
					return nil
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					requeuePending(failed)
					requeuePending(traceIDs[i:])
					return err
				}
				failed = append(failed, tid)
				errs = append(errs, err)
			}
		}
		if len(failed) > 0 {
			requeuePending(failed)
		}
	}
	// Deferred traces remain marked dirty on disk and are retried in later worker passes.
	s.wakeSummaries()
	return errors.Join(errs...)
}

func (s *TraceStore) rebuildSingleSummary(ctx context.Context, traceID string) error {
	if s.summaries.rebuildHook != nil {
		if err := s.summaries.rebuildHook(traceID); err != nil {
			return err
		}
	}
	// Register an active rebuild entry under writeSem only for the duration of
	// this unlocked scan so heap usage stays bounded to active rebuilds.
	if err := s.lockWriteOp(ctx, "summaries:rebuild_register"); err != nil {
		return err
	}
	ar := s.summaries.activeRebuilds[traceID]
	if ar == nil {
		ar = &activeRebuild{}
		s.summaries.activeRebuilds[traceID] = ar
	}
	ar.refs++
	s.unlockWrite()
	releaseActive := func() (dirty bool) {
		if !s.lockWriteUntilStop(s.summaries.stopCh, "summaries:rebuild_unregister") {
			s.summaries.droppedPending.Store(true)
			return false
		}
		dirty = ar.dirty
		ar.refs--
		if ar.refs == 0 {
			delete(s.summaries.activeRebuilds, traceID)
		}
		s.unlockWrite()
		return dirty
	}

	var doc traceSummaryDoc
	hasAny := false
	err := func() error {
		s.mu.RLock()
		defer s.mu.RUnlock()
		col := s.spansCollection()
		if s.closed || col == nil {
			return errors.New("traces: store is closed")
		}
		bypassCtx := s.rlsBypassContext(ctx)
		var ids [][]byte
		var scanErr error
		var view *collections.CollectionReadView
		if s.opts.EnableEngineRLS {
			idSet, evalErr := col.EvaluateIndexPredicate(bypassCtx, collections.IndexedScalarPredicate{
				IndexName: "trace_id",
				Op:        collections.IndexedPredicateEq,
				Value:     traceID,
			})
			ids = idSet.IDs
			scanErr = evalErr
		} else if v, vErr := col.OpenCollectionReadView(); vErr == nil {
			view = v
			defer view.Close()
			_, scanErr = view.VisitIndexRangeIDs("trace_id", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: traceID, Inclusive: true},
				Upper: collections.IndexRangeBound{Value: traceID, Inclusive: true},
			}, func(id []byte) (bool, error) {
				if cErr := ctx.Err(); cErr != nil {
					return false, cErr
				}
				ids = append(ids, bytes.Clone(id))
				return true, nil
			})
		} else {
			ids, scanErr = col.FindByIndexValue("trace_id", traceID)
		}
		if scanErr != nil || len(ids) == 0 {
			return scanErr
		}
		reader, rErr := doccodec.NewReader(col)
		if rErr != nil {
			return rErr
		}
		defer reader.Close()
		var rawBuf, scratch []byte
		var rec SpanRecord
		for _, id := range ids {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			var rawJSON []byte
			var found bool
			var gErr error
			if view != nil {
				raw, _, ok, vErr := view.GetIntoWithFormat(id, rawBuf[:0])
				rawBuf = raw
				gErr = vErr
				if gErr == nil && ok && len(raw) > 0 {
					rawJSON, gErr = reader.JSON(raw)
					found = gErr == nil
				}
			} else {
				var buf []byte
				rawJSON, buf, found, gErr = reader.GetIntoJSONContext(bypassCtx, id, rawBuf)
				rawBuf = buf
			}
			if gErr != nil {
				return gErr
			}
			if !found || len(rawJSON) == 0 {
				continue
			}
			if dErr := decodeSpanMetadataWithScratch(rawJSON, &rec, &scratch); dErr != nil {
				return dErr
			}
			if !hasAny {
				doc = newSummaryDoc(traceID, &rec)
				hasAny = true
			} else {
				doc.mergeSpan(&rec, false)
			}
		}
		return nil
	}()
	if err != nil {
		releaseActive()
		return err
	}

	if err := s.lockWriteOp(ctx, "summaries:rebuild_commit"); err != nil {
		releaseActive()
		return err
	}
	dirty := ar.dirty
	ar.refs--
	if ar.refs == 0 {
		delete(s.summaries.activeRebuilds, traceID)
	}
	if dirty {
		s.summaries.pendingRebuild[traceID] = struct{}{}
		s.wakeSummaries()
		s.unlockWrite()
		return nil
	}
	defer s.unlockWrite()

	startResetGen := s.summaries.resetGen.Load()
	key := traceSummaryKey(traceID)
	var writeErr error
	if !hasAny {
		writeErr = s.mutateSummaries(ctx, func(sc *collections.Collection) error {
			_, err := sc.DeleteBatch([][]byte{key})
			return err
		})
	} else {
		doc.setDirty(false)
		raw, mErr := jsoncodec.Marshal(&doc)
		if mErr != nil {
			s.summaries.pendingRebuild[traceID] = struct{}{}
			return mErr
		}
		writeErr = s.mutateSummaries(ctx, func(sc *collections.Collection) error {
			return upsertSummariesBatch(sc, [][]byte{key}, [][]byte{raw})
		})
	}
	if writeErr == nil {
		writeErr = s.flushSummaries(ctx)
	} else if ctx.Err() == nil {
		writeErr = s.resetSummaries(writeErr)
	}
	if writeErr == nil {
		if s.summaries.resetGen.Load() == startResetGen {
			s.clearSummaryUnreadable(traceID)
		}
		return nil
	}
	if ctx.Err() != nil {
		s.summaries.pendingRebuild[traceID] = struct{}{}
		return writeErr
	}
	if !s.durableLog {
		s.markSummaryUnreadable(traceID, writeErr)
	}
	s.summaries.pendingRebuild[traceID] = struct{}{}
	s.wakeSummaries()
	return writeErr
}

type summaryWritePlan struct {
	traceIDs    []string
	existing    map[string]traceSummaryDoc
	hasExisting map[string]bool
	needRebuild map[string]bool
	dirtyOnly   bool
}

// prepareSummariesWrite marks every affected trace_id dirty in trace_summaries
// BEFORE ColSpans is mutated (under writeSem), preserving crash safety: a crash
// between the ColSpans write and finishSummariesWrite leaves dirty_flag==1 with
// a conservative last_span_ns_desc bound so queries fall back and the background
// worker rebuilds those traces from ColSpans.
func (s *TraceStore) prepareSummariesWrite(ctx context.Context, spans []SpanRecord, spanIDs [][]byte) (*summaryWritePlan, error) {
	if !s.summariesActive() || len(spans) == 0 {
		return nil, nil
	}
	plan := &summaryWritePlan{
		existing:    make(map[string]traceSummaryDoc),
		hasExisting: make(map[string]bool),
		needRebuild: make(map[string]bool),
		dirtyOnly:   s.summaries.backfilling.Load() || !s.summaries.ready.Load(),
	}
	minDesc := make(map[string]int64)
	minStart := make(map[string]int64)
	maxStart := make(map[string]int64)
	seen := make(map[string]struct{})
	for i := range spans {
		tid := spans[i].TraceID
		if tid == "" {
			continue
		}
		d := startNsDesc(spans[i].StartNs)
		if _, ok := seen[tid]; !ok {
			seen[tid] = struct{}{}
			plan.traceIDs = append(plan.traceIDs, tid)
			minDesc[tid] = d
			minStart[tid] = spans[i].StartNs
			maxStart[tid] = spans[i].StartNs
		} else {
			if d < minDesc[tid] {
				minDesc[tid] = d
			}
			if spans[i].StartNs < minStart[tid] {
				minStart[tid] = spans[i].StartNs
			}
			if spans[i].StartNs > maxStart[tid] {
				maxStart[tid] = spans[i].StartNs
			}
		}
	}
	if len(plan.traceIDs) == 0 {
		return nil, nil
	}
	for _, tid := range plan.traceIDs {
		if ar := s.summaries.activeRebuilds[tid]; ar != nil {
			ar.dirty = true
		}
	}

	// If not currently backfilling, detect overwrites (including duplicates
	// within the same batch) so we never double-count.
	if !plan.dirtyOnly {
		batchKeys := make(map[string]struct{}, len(spanIDs))
		spansCol := s.spansCollection()
		var reader *doccodec.Reader
		if spansCol != nil {
			if r, rErr := doccodec.NewReader(spansCol); rErr == nil {
				reader = r
				defer reader.Close()
			}
		}
		bypassCtx := s.rlsBypassContext(ctx)
		var rawBuf []byte
		for i, id := range spanIDs {
			tid := spans[i].TraceID
			if tid == "" || plan.needRebuild[tid] {
				continue
			}
			ks := string(id)
			if _, dup := batchKeys[ks]; dup {
				plan.needRebuild[tid] = true
				continue
			}
			batchKeys[ks] = struct{}{}
			if reader == nil {
				plan.needRebuild[tid] = true
				continue
			}
			doc, buf, found, gErr := reader.GetIntoJSONContext(bypassCtx, id, rawBuf)
			rawBuf = buf
			if gErr != nil || (found && len(doc) > 0) {
				plan.needRebuild[tid] = true
			}
		}
	}

	startResetGen := s.summaries.resetGen.Load()
	dirtyIDs := make([][]byte, 0, len(plan.traceIDs))
	dirtyDocs := make([][]byte, 0, len(plan.traceIDs))
	err := s.mutateSummaries(ctx, func(col *collections.Collection) error {
		dirtyIDs = dirtyIDs[:0]
		dirtyDocs = dirtyDocs[:0]
		for _, tid := range plan.traceIDs {
			key := traceSummaryKey(tid)
			var doc traceSummaryDoc
			raw, err := doccodec.GetJSON(col, key)
			if err != nil {
				return err
			}
			if len(raw) > 0 {
				if parsed, dErr := decodeTraceSummaryDoc(raw); dErr == nil && parsed.V == traceSummaryVersion {
					doc = parsed
					plan.existing[tid] = parsed
					plan.hasExisting[tid] = true
					if parsed.Dirty {
						plan.needRebuild[tid] = true
					}
					if minDesc[tid] < doc.LastSpanNsDesc {
						doc.LastSpanNsDesc = minDesc[tid]
					}
					if minStart[tid] < doc.StartNs {
						doc.StartNs = minStart[tid]
					}
					if maxStart[tid] > doc.LatestStartNs {
						doc.LatestStartNs = maxStart[tid]
					}
				} else {
					plan.needRebuild[tid] = true
					doc = traceSummaryDoc{
						V:              traceSummaryVersion,
						TraceID:        tid,
						StartNs:        minStart[tid],
						LatestStartNs:  maxStart[tid],
						LastSpanNsDesc: minDesc[tid],
						Status:         "ok",
					}
				}
			} else {
				doc = traceSummaryDoc{
					V:              traceSummaryVersion,
					TraceID:        tid,
					StartNs:        minStart[tid],
					LatestStartNs:  maxStart[tid],
					LastSpanNsDesc: minDesc[tid],
					Status:         "ok",
				}
			}
			doc.setDirty(true)
			enc, mErr := jsoncodec.Marshal(&doc)
			if mErr != nil {
				return mErr
			}
			dirtyIDs = append(dirtyIDs, key)
			dirtyDocs = append(dirtyDocs, enc)
		}
		return upsertSummariesBatch(col, dirtyIDs, dirtyDocs)
	})
	if err == nil {
		err = s.flushSummaries(ctx)
	} else if ctx.Err() == nil {
		err = s.resetSummaries(err)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if s.durableLog {
			return nil, fmt.Errorf("traces: mark summaries dirty: %w", err)
		}
		for _, tid := range plan.traceIDs {
			s.markSummaryUnreadable(tid, err)
			s.summaries.pendingRebuild[tid] = struct{}{}
		}
		s.wakeSummaries()
		return nil, nil
	}
	if s.summaries.resetGen.Load() != startResetGen {
		return nil, nil
	}
	return plan, nil
}

// finishSummariesWrite applies O(1) incremental updates for clean new-span
// batches and queues dirty/overwritten traces for background rebuild.
// Caller holds writeSem.
func (s *TraceStore) finishSummariesWrite(ctx context.Context, plan *summaryWritePlan, spans []SpanRecord) error {
	if plan == nil {
		return nil
	}
	if plan.dirtyOnly {
		for _, tid := range plan.traceIDs {
			s.summaries.pendingRebuild[tid] = struct{}{}
		}
		s.wakeSummaries()
		return nil
	}

	merged := make(map[string]*traceSummaryDoc, len(plan.traceIDs))
	for i := range spans {
		tid := spans[i].TraceID
		if tid == "" || plan.needRebuild[tid] {
			continue
		}
		doc, ok := merged[tid]
		if !ok {
			if plan.hasExisting[tid] {
				cp := plan.existing[tid]
				cp.mergeSpan(&spans[i], false)
				merged[tid] = &cp
			} else {
				nd := newSummaryDoc(tid, &spans[i])
				merged[tid] = &nd
			}
			continue
		}
		doc.mergeSpan(&spans[i], false)
	}

	if len(merged) > 0 {
		ids := make([][]byte, 0, len(merged))
		docs := make([][]byte, 0, len(merged))
		for tid, doc := range merged {
			doc.setDirty(false)
			raw, err := jsoncodec.Marshal(doc)
			if err != nil {
				plan.needRebuild[tid] = true
				continue
			}
			ids = append(ids, traceSummaryKey(tid))
			docs = append(docs, raw)
		}
		if len(ids) > 0 {
			startResetGen := s.summaries.resetGen.Load()
			err := s.mutateSummaries(ctx, func(col *collections.Collection) error {
				return upsertSummariesBatch(col, ids, docs)
			})
			if err == nil {
				err = s.flushSummaries(ctx)
			} else if ctx.Err() == nil {
				err = s.resetSummaries(err)
			}
			if err != nil {
				if ctx.Err() != nil {
					for tid := range merged {
						s.summaries.pendingRebuild[tid] = struct{}{}
					}
					s.wakeSummaries()
					return err
				}
				if s.durableLog {
					for tid := range merged {
						s.summaries.pendingRebuild[tid] = struct{}{}
					}
					s.wakeSummaries()
					return err
				}
				for tid := range merged {
					s.markSummaryUnreadable(tid, err)
					s.summaries.pendingRebuild[tid] = struct{}{}
				}
				s.wakeSummaries()
				return nil
			}
			if s.summaries.resetGen.Load() != startResetGen {
				return nil
			}
		}
	}

	needWake := false
	for tid, rebuild := range plan.needRebuild {
		if rebuild {
			s.summaries.pendingRebuild[tid] = struct{}{}
			needWake = true
		}
	}
	if needWake {
		s.wakeSummaries()
	}
	return nil
}

func (cs *compiledScope) allowsSummary(d *traceSummaryDoc) (allowed bool, ambiguous bool) {
	if cs == nil {
		return true, false
	}
	if cs.tenantID != "" {
		if d.MixedTenant {
			return false, true
		}
		if d.TenantID != cs.tenantID {
			return false, false
		}
	}
	if len(cs.allowedRepos) > 0 {
		if d.MixedRepo {
			return false, true
		}
		if _, ok := cs.allowedRepos[strings.ToLower(strings.TrimSpace(d.Repo))]; !ok {
			return false, false
		}
	}
	if len(cs.aclGroups) > 0 {
		if d.MixedACL {
			return false, true
		}
		matched := false
		for _, g := range d.ACLGroups {
			if _, ok := cs.aclGroups[strings.ToLower(strings.TrimSpace(g))]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return false, false
		}
	}
	return true, false
}

// listTracesFromSummaries attempts to answer ListTraces directly from the
// TreeDB-native trace_summaries collection. When ok is false, the caller falls
// back cleanly to the span scan path.
func (s *TraceStore) listTracesFromSummaries(ctx context.Context, q ListTracesQuery) (ListTracesResult, bool, error) {
	var zero ListTracesResult
	if s == nil || !s.SummariesReady() {
		return zero, false, nil
	}
	if s.summaries.unreadableCount.Load() > 0 {
		s.wakeSummaries()
		return zero, false, nil
	}
	genAtStart := s.summaries.buildGen.Load()
	resetGenAtStart := s.summaries.resetGen.Load()
	pruneAtStart := s.pruneMutationGen.Load()
	// If Prune ran since the last summary reconciliation, fall back until the
	// background worker completes a full rebuild (Prune may use any cutoff).
	if pruneAtStart != s.summaries.reconciledPruneGen.Load() {
		s.wakeSummaries()
		return zero, false, nil
	}
	if strings.TrimSpace(q.Query) != "" || q.MaxScanSpans > 0 || q.UntilNs > 0 {
		return zero, false, nil
	}
	// Per-span attribute filters use the existing secondary-index span scan
	// path so per-span counts/tokens remain exact. Repo is allowed on
	// single-repo traces (falling back on MixedRepo).
	if strings.TrimSpace(q.AgentID) != "" ||
		strings.TrimSpace(q.SessionID) != "" ||
		strings.TrimSpace(q.Client) != "" ||
		strings.TrimSpace(q.Model) != "" ||
		strings.TrimSpace(q.ToolName) != "" ||
		strings.TrimSpace(q.Status) != "" {
		return zero, false, nil
	}
	cs := compileScope(q.Scope)
	if s.engineScoped(ctx, cs) {
		return zero, false, nil
	}

	limit := q.Limit
	if limit <= 0 {
		limit = DefaultTraceLimit
	}
	if limit > MaxTraceLimit {
		limit = MaxTraceLimit
	}
	offset := min(max(q.Offset, 0), math.MaxInt32)
	want := offset + limit + 1
	repoFilter := strings.TrimSpace(q.Repo)

	metaCutoff := int64(0)
	if s.opts.MetadataTTL > 0 {
		// Always guard rows older than Tier-2 retention because Prune deletes
		// spans without pre-dirtying trace_summaries.
		metaCutoff = time.Now().UTC().Add(-s.opts.MetadataTTL).UnixNano()
	}

	type straddleRef struct {
		idx     int
		traceID string
	}
	rows := make([]TraceSummary, 0, min(want, 64))
	seenTrace := make(map[string]struct{}, min(want, 64))
	summariesRead := 0
	lowerBound := collections.IndexRangeBound{Unbounded: true}
	upperBound := collections.IndexRangeBound{Unbounded: true}
	if q.SinceNs > 0 {
		upperBound = collections.IndexRangeBound{Value: startNsDesc(q.SinceNs), Inclusive: true}
	}
	remainingLimit := maxSummaryScanLimit
	rangeTruncated := false
	hasCutoff := false
	var lastCutoffDescKey int64
	needFallback := false

	for {
		if remainingLimit <= 0 {
			rangeTruncated = true
			break
		}
		s.mu.RLock()
		col := s.summaries.col.Load()
		if s.closed || col == nil {
			s.mu.RUnlock()
			return zero, false, nil
		}
		reader, err := doccodec.NewReader(col)
		if err != nil {
			s.mu.RUnlock()
			return zero, false, err
		}

		opts := collections.IndexRangeOptions{
			Lower: lowerBound,
			Upper: upperBound,
			Limit: remainingLimit,
		}
		var straddles []straddleRef
		var cutoffDescKey int64
		roundCutoff := false
		hasCutoff = false
		roundStartLen := len(rows)
		roundRead := 0
		var rawBuf []byte

		roundTrunc, scanErr := col.ScanIndexRange("last_span_ns_desc", opts, func(id []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if !bytes.HasPrefix(id, summaryKeyPrefix) {
				return true, nil
			}
			tid := string(id[len(summaryKeyPrefix):])
			if _, seen := seenTrace[tid]; seen {
				return true, nil
			}
			docBytes, buf, found, gErr := reader.GetIntoJSON(id, rawBuf)
			rawBuf = buf
			if gErr != nil {
				return false, gErr
			}
			if !found || len(docBytes) == 0 {
				return true, nil
			}
			roundRead++
			summariesRead++
			d, dErr := decodeTraceSummaryDoc(docBytes)
			if dErr != nil || d.V != traceSummaryVersion {
				needFallback = true
				return false, nil
			}
			if d.Dirty {
				s.wakeSummaries()
				needFallback = true
				return false, nil
			}
			if _, unreadable := s.summaries.unreadable.Load(tid); unreadable {
				s.wakeSummaries()
				needFallback = true
				return false, nil
			}
			if d.ToolsCapped {
				needFallback = true
				return false, nil
			}
			if metaCutoff > 0 && d.StartNs < metaCutoff {
				s.wakeSummaries()
				needFallback = true
				return false, nil
			}
			if roundCutoff && d.LastSpanNsDesc > cutoffDescKey {
				return false, nil
			}
			seenTrace[tid] = struct{}{}
			if repoFilter != "" {
				if d.MixedRepo {
					needFallback = true
					return false, nil
				}
				if d.Repo != repoFilter {
					return true, nil
				}
			}
			if allowed, ambiguous := cs.allowsSummary(&d); ambiguous {
				needFallback = true
				return false, nil
			} else if !allowed {
				return true, nil
			}
			if q.HideInternal {
				if !d.ShowsWork {
					return true, nil
				}
				// For large straddling traces, verify work actually occurred in the window.
				if q.SinceNs > 0 && d.StartNs < q.SinceNs && d.SpanCount > summarySmallRecompute {
					if !d.HasWorkStart || d.LatestWorkNs < q.SinceNs {
						return true, nil
					}
				}
			}
			idx := len(rows)
			rows = append(rows, d.toTraceSummary())
			if q.SinceNs > 0 && d.StartNs < q.SinceNs {
				if d.SpanCount > summarySmallRecompute {
					needFallback = true
					return false, nil
				}
				straddles = append(straddles, straddleRef{idx: idx, traceID: d.TraceID})
			}
			if !roundCutoff && len(rows) >= want {
				roundCutoff = true
				cutoffDescKey = d.LastSpanNsDesc
			}
			return true, nil
		})
		_ = reader.Close()
		s.mu.RUnlock()
		if scanErr != nil {
			if s.summaries.resetGen.Load() != resetGenAtStart {
				return zero, false, nil
			}
			return zero, false, scanErr
		}
		if needFallback {
			return zero, false, nil
		}
		remainingLimit -= roundRead
		if roundTrunc {
			rangeTruncated = true
		}

		// Recompute small traces that straddle SinceNs without holding RLock across calls.
		droppedAny := false
		if len(straddles) > 0 {
			drop := make([]bool, len(rows))
			for _, st := range straddles {
				recomputed, ok, rErr := s.recomputeTraceWindowSummary(ctx, st.traceID, q.SinceNs, cs)
				if rErr != nil {
					return zero, false, rErr
				}
				if !ok {
					return zero, false, nil
				}
				if q.HideInternal && recomputed.Internal {
					drop[st.idx] = true
					droppedAny = true
					continue
				}
				rows[st.idx] = recomputed
			}
			if droppedAny {
				filtered := rows[:0]
				for i := range rows {
					if !drop[i] {
						filtered = append(filtered, rows[i])
					}
				}
				rows = filtered
			}
		}

		if roundCutoff {
			hasCutoff = true
			lastCutoffDescKey = cutoffDescKey
			if len(rows) >= want {
				break
			}
			// Straddler drops left fewer than want eligible rows; continue after cutoffDescKey.
			if cutoffDescKey == math.MaxInt64 {
				break
			}
			lowerBound = collections.IndexRangeBound{Value: cutoffDescKey + 1, Inclusive: true}
			if len(rows) == roundStartLen && roundRead == 0 {
				break
			}
			continue
		}
		break
	}
	if rangeTruncated && len(rows) < want {
		return zero, false, nil
	}
	// Non-positive timestamps all share math.MaxInt64 in last_span_ns_desc; if
	// the scan cap truncated inside that bucket, fall back so ordering stays exact.
	if rangeTruncated && hasCutoff && lastCutoffDescKey == math.MaxInt64 {
		return zero, false, nil
	}
	if !s.SummariesReady() || s.summaries.unreadableCount.Load() > 0 ||
		s.summaries.resetGen.Load() != resetGenAtStart ||
		s.summaries.buildGen.Load() != genAtStart ||
		s.pruneMutationGen.Load() != pruneAtStart ||
		s.pruneMutationGen.Load() != s.summaries.reconciledPruneGen.Load() {
		return zero, false, nil
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].LatestStartNs != rows[j].LatestStartNs {
			return rows[i].LatestStartNs > rows[j].LatestStartNs
		}
		return rows[i].TraceID < rows[j].TraceID
	})

	res := ListTracesResult{
		Traces:        []TraceSummary{},
		TotalTraces:   len(rows),
		TotalPartial:  rangeTruncated || hasCutoff,
		ScannedSpans:  0,
		SummariesRead: summariesRead,
		ExecutionPath: ExecutionPathTraceSummaries,
		Truncated:     rangeTruncated,
	}
	if offset < len(rows) {
		end := min(offset+limit, len(rows))
		res.Traces = rows[offset:end]
		res.HasMore = end < len(rows)
	}
	res.setOlder(&q, 0, "", 0)
	return res, true, nil
}

func (s *TraceStore) recomputeTraceWindowSummary(ctx context.Context, traceID string, sinceNs int64, cs *compiledScope) (TraceSummary, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return TraceSummary{}, false, errors.New("traces: store is closed")
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return TraceSummary{}, false, err
	}
	defer reader.Close()
	rlsCtx := s.rlsScopeContext(ctx, cs)
	spans, _, trunc, err := s.listSpanMetadataByTraceIDLocked(ctx, col, reader, rlsCtx, nil, traceID, summarySmallRecompute)
	if err != nil || trunc {
		return TraceSummary{}, false, err
	}
	var doc traceSummaryDoc
	first := true
	for i := range spans {
		sp := &spans[i]
		if !cs.allows(sp) || sp.StartNs < sinceNs {
			continue
		}
		if first {
			doc = newSummaryDoc(traceID, sp)
			first = false
		} else {
			doc.mergeSpan(sp, false)
		}
	}
	if first {
		return TraceSummary{}, false, nil
	}
	return doc.toTraceSummary(), true, nil
}
