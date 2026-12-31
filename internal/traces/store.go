package traces

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"
	treedb "treedb.dev"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const startNsDescBackfillMarker = ".start_ns_desc_backfilled_v1"

// TraceStore persists denormalized LLM/agent observability spans in a dedicated
// TreeDB database (traces-db) isolated from control-db and repo stores.
type TraceStore struct {
	dir        string
	opts       TraceStoreOptions
	backend    *backenddb.DB
	closeDB    func() error
	manager    *collections.CollectionManager
	durableLog bool

	spansColPtr     atomic.Pointer[collections.Collection]
	columnarEnabled bool
	bm25Enabled     bool
	issues          issueTimes

	closeMu      sync.Mutex                     // serializes Close() across async queue drain and DB teardown
	mu           sync.RWMutex                   // RLock for active operations; Lock ONLY for Close()
	writeSem     chan struct{}                  // 1-buffered semaphore serializing span mutations (context-cancellable)
	writeWaiters atomic.Int64                   // count of callers blocked waiting on writeSem (signals Prune to yield)
	writeHolder  atomic.Pointer[writeSemHolder] // active writeSem holder for timeout diagnostics
	encMu        sync.Mutex                     // serializes reusable TemplateV1Encoder + batch insert
	compactMu    sync.Mutex                     // serializes explicit CompactIfNeeded / CompactColumnParts / MaintainTextIndexes
	syncSem      chan struct{}                  // 1-buffered semaphore serializing FlushAll + Checkpoint (context-cancellable)
	closed       bool

	asyncQueueMu         sync.Mutex
	asyncQueue           *IngestQueue
	asyncClosed          atomic.Bool
	asyncClosedRejected  atomic.Int64
	lastAsyncQueueStats  IngestQueueStats
	asyncFlushTimeout    time.Duration // 0 defaults to defaultAsyncQueueFlushTimeout (2s)
	asyncShutdownTimeout time.Duration // 0 defaults to 5s

	tmplEnc                          collections.TemplateV1Encoder
	unflushedBytes                   atomic.Int64
	leafPackUnsupported              atomic.Bool
	pruneMutationGen                 atomic.Uint64
	pruneSyncedGen                   atomic.Uint64
	pruneStripGen                    atomic.Uint64
	pruneStripSyncedGen              atomic.Uint64
	pruneWatermarkMu                 sync.Mutex
	pruneWatermarkPersistMu          sync.Mutex
	pruneWatermarkLoaded             bool
	pruneWatermarkPendingRewind      bool
	pruneWatermarkDirty              bool
	hasPersistedPruneStripWatermark  bool
	persistedPruneStripCoveredFromNs int64
	persistedPruneStrippedUntilNs    int64
	hasPruneStripWatermark           bool                   // true once [pruneStripCoveredFromNs, pruneStrippedUntilNs) is initialized
	pruneStripCoveredFromNs          int64                  // inclusive lower start_ns bound already verified stripped
	pruneStrippedUntilNs             int64                  // exclusive upper start_ns bound already verified stripped
	pruneWatermarkGen                uint64                 // bumped on any strippable write affecting an active strip pass or rewinding watermark
	pruneStrippableInFlight          int                    // active WriteSpans batches with strippable spans between BeforeInsert and AfterInsert
	pruneStripActivePasses           int                    // active Prune Tier-1 strip passes
	pruneStripActiveMaxCutoff        int64                  // max payloadCutoff among active Tier-1 strip passes
	pruneStripCursor                 pruneStripWindowCursor // in-memory mid-window resume cursor across budget pauses
	pruneFinalSyncMu                 sync.Mutex
	pruneFinalSyncClosing            atomic.Bool
	pruneFinalSyncWG                 sync.WaitGroup
	issuePruneMu                     sync.Mutex
	issuePruneCursor                 []byte
	issuePrunePending                []uint64
	issuePrunePendingEnd             []byte
	errorSpanWriteGen                atomic.Uint64
	issuePruneBeforeDeleteHook       func()                         // optional test hook called before pruneIssues deletes expired overrides
	syncDurableHook                  func() error                   // optional test hook for syncDurable failure injection
	pruneAfterChunkHook              func(phase string, cursor int) // optional test hook called unlocked after each Prune chunk
	ownerUnlock                      func()                         // releases per-directory ownership lock on Close
	closeAfterBackendHook            func()                         // optional test hook called after backend close and before releasing owner lock
	sessionRepoLookup                atomic.Pointer[SessionRepoBatchLookup]
}

// OpenTraceStore opens or creates a dedicated TreeDB trace store at dir.
func OpenTraceStore(dir string, opts TraceStoreOptions) (*TraceStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("traces: traces_db_dir is required")
	}
	opts = opts.withDefaults()
	if opts.RawPayloadTTL >= opts.MetadataTTL {
		return nil, fmt.Errorf("traces: invalid retention tiers: RawPayloadTTL (%s) must be less than MetadataTTL (%s)", opts.RawPayloadTTL, opts.MetadataTTL)
	}
	dbDir := filepath.Join(dir, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		return nil, fmt.Errorf("traces: create dir: %w", err)
	}
	// Hold per-directory ownership across backend open, lifetime, and close so
	// competing processes cannot open the same traces-db concurrently.
	ownerUnlock, err := tryLockTraceStoreDir(dir)
	if err != nil {
		return nil, err
	}
	releaseOwner := ownerUnlock
	defer func() {
		if releaseOwner != nil {
			releaseOwner()
		}
	}()

	persisted, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile(dbDir)
	if err != nil {
		return nil, fmt.Errorf("traces: load durability profile %q: %w", dbDir, err)
	}
	profile := treedb.ProfileCommandWALDurable
	if opts.DisableColumnar && (!hasPersisted || string(persisted) != string(treedb.ProfileCommandWALDurable)) {
		profile = treedb.ProfileNoWALFast
	} else if hasPersisted && string(persisted) == string(treedb.ProfileNoWALFast) {
		profile = treedb.ProfileNoWALFast
	}

	tdbOpts := buildTraceStoreTreeDBOptions(profile, dbDir, opts)

	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(tdbOpts)
	if err != nil {
		return nil, fmt.Errorf("traces: open treedb %q: %w", dbDir, err)
	}
	mgr := collections.NewCollectionManager(backend)
	ts := &TraceStore{
		dir:         dir,
		opts:        opts,
		backend:     backend,
		closeDB:     closeFn,
		manager:     mgr,
		durableLog:  profile == treedb.ProfileCommandWALDurable,
		writeSem:    make(chan struct{}, 1),
		syncSem:     make(chan struct{}, 1),
		ownerUnlock: ownerUnlock,
	}
	if opts.LookupSessionRepos != nil {
		ts.SetSessionRepoLookup(opts.LookupSessionRepos)
	}
	releaseOwner = nil
	if err := ts.ensureCollections(); err != nil {
		_ = ts.Close()
		return nil, err
	}
	// One-time legacy upgrade cleanup: trace_totals and trace_summaries were
	// retired in favor of native typed_column_part / indexed scans on spans.
	for _, legacyCol := range []string{"trace_totals", "trace_summaries"} {
		if _, err := mgr.DropCollection(legacyCol); err != nil {
			_ = ts.Close()
			return nil, fmt.Errorf("traces: drop legacy collection %q: %w", legacyCol, err)
		}
	}
	for _, legacyMarker := range []string{".totals_clean_v1", ".summaries_clean_v1"} {
		if err := os.Remove(filepath.Join(dir, legacyMarker)); err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = ts.Close()
			return nil, fmt.Errorf("traces: remove legacy clean-close marker %q: %w", legacyMarker, err)
		}
	}
	if err := ts.openIssues(); err != nil {
		_ = ts.Close()
		return nil, err
	}
	return ts, nil
}

func buildTraceStoreTreeDBOptions(profile treedb.Profile, dbDir string, opts TraceStoreOptions) treedb.Options {
	tdbOpts := treedb.OptionsForSemantic(profile, dbDir)
	tdbOpts.IndexOuterLeavesInValueLog = true
	tdbOpts.ValueLog.PointerThreshold = 512
	tdbOpts.LeafPageReadCacheEntries = DefaultLeafPageReadCacheEntries
	if opts.LeafPageReadCacheEntries != 0 {
		tdbOpts.LeafPageReadCacheEntries = opts.LeafPageReadCacheEntries
	}
	tdbOpts.ValueLog.GroupedFrameCacheEntries = DefaultGroupedFrameCacheEntries
	if opts.GroupedFrameCacheEntries != 0 {
		tdbOpts.ValueLog.GroupedFrameCacheEntries = opts.GroupedFrameCacheEntries
	}
	tdbOpts.ValueLog.GroupedFrameCacheMaxBytes = DefaultGroupedFrameCacheMaxBytes
	if opts.GroupedFrameCacheMaxBytes != 0 {
		tdbOpts.ValueLog.GroupedFrameCacheMaxBytes = opts.GroupedFrameCacheMaxBytes
	}
	if opts.NotifyError != nil {
		notify := opts.NotifyError
		tdbOpts.NotifyError = func(err error) {
			if err != nil {
				notify(err)
			}
		}
	}
	tdbOpts.FlushThreshold = 64 << 20
	if opts.EncryptionKeyRing != nil {
		tdbOpts.EncryptionKeyRing = opts.EncryptionKeyRing
	}
	return tdbOpts
}

// Dir returns the root directory of the TraceStore.
func (s *TraceStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// DBDir returns the physical TreeDB storage directory (<dir>/db).
func (s *TraceStore) DBDir() string {
	if s == nil || strings.TrimSpace(s.dir) == "" {
		return ""
	}
	return filepath.Join(s.dir, "db")
}

// DirInfo returns the open-time os.FileInfo of the backing TreeDB directory.
func (s *TraceStore) DirInfo() os.FileInfo {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	b := s.backend
	closed := s.closed
	s.mu.RUnlock()
	if closed || b == nil {
		return nil
	}
	return b.DirInfo()
}

// Options returns the resolved TraceStoreOptions.
func (s *TraceStore) Options() TraceStoreOptions {
	if s == nil {
		return TraceStoreOptions{}.withDefaults()
	}
	return s.opts
}

func (s *TraceStore) spansCollection() *collections.Collection {
	if s == nil {
		return nil
	}
	return s.spansColPtr.Load()
}

func (s *TraceStore) setSpansCollection(col *collections.Collection) {
	if s == nil {
		return
	}
	s.spansColPtr.Store(col)
}

// EngineRLSEnabled reports whether native TreeDB engine-level Row-Level
// Security is enabled on the spans collection.
func (s *TraceStore) EngineRLSEnabled() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	return s.opts.EnableEngineRLS && col != nil && col.RLSEnabled()
}

func (s *TraceStore) applyEngineRLSPolicy(col *collections.Collection) {
	if col == nil || !s.opts.EnableEngineRLS {
		return
	}
	col.SetRLSPolicy(collections.RLSPolicy{
		Enabled:     true,
		TenantField: "tenant_id",
		ReadFilter: func(p collections.Principal) ([]collections.RLSPredicate, bool) {
			if len(p.ACLGroups) == 0 {
				return nil, true
			}
			trimmed := make([]string, 0, len(p.ACLGroups))
			for _, g := range p.ACLGroups {
				if v := strings.TrimSpace(g); v != "" {
					trimmed = append(trimmed, v)
				}
			}
			if len(trimmed) == 0 {
				// Fail closed when caller supplies non-empty ACLGroups whose
				// entries all trim to empty: empty StrVals on ContainsAny
				// matches 0 rows cleanly on both columnar and document paths.
				return []collections.RLSPredicate{{
					Field:           "acl_groups",
					Op:              collections.RLSPredicateContainsAny,
					StrVals:         nil,
					CaseInsensitive: true,
				}}, true
			}
			return []collections.RLSPredicate{{
				Field:           "acl_groups",
				Op:              collections.RLSPredicateContainsAny,
				StrVals:         trimmed,
				CaseInsensitive: true,
			}}, true
		},
	})
}

func (s *TraceStore) rlsBypassContext(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.opts.EnableEngineRLS {
		return ctx
	}
	if _, ok := collections.PrincipalFromContext(ctx); ok {
		return ctx
	}
	return collections.WithPrincipal(ctx, collections.Principal{AllowBypass: true})
}

func (s *TraceStore) rlsScopeContext(ctx context.Context, scope *compiledScope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.opts.EnableEngineRLS {
		return ctx
	}
	if _, ok := collections.PrincipalFromContext(ctx); ok {
		return ctx
	}
	if scope != nil && scope.tenantID != "" {
		return collections.WithPrincipal(ctx, collections.Principal{
			TenantID:  scope.tenantID,
			ACLGroups: scope.aclGroupList,
		})
	}
	return collections.WithPrincipal(ctx, collections.Principal{AllowBypass: true})
}

func (s *TraceStore) rlsWriteContext(ctx context.Context, spans []SpanRecord) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.opts.EnableEngineRLS {
		return ctx
	}
	if _, ok := collections.PrincipalFromContext(ctx); ok {
		return ctx
	}
	var singleTenant string
	mixed := false
	for i := range spans {
		tid := strings.TrimSpace(spans[i].TenantID)
		if tid == "" {
			mixed = true
			break
		}
		if singleTenant == "" {
			singleTenant = tid
		} else if tid != singleTenant {
			mixed = true
			break
		}
	}
	if !mixed && singleTenant != "" {
		return collections.WithPrincipal(ctx, collections.Principal{TenantID: singleTenant})
	}
	return collections.WithPrincipal(ctx, collections.Principal{AllowBypass: true})
}

// ColumnarEnabled reports whether the spans collection has active
// typed_column_part columnar sidecars for analytical rollups.
func (s *TraceStore) ColumnarEnabled() bool {
	if s == nil {
		return false
	}
	return s.columnarEnabled
}

// BM25Enabled reports whether the spans collection has an active native TreeDB
// text_v2 BM25 index on input_text, output_text, and error_message.
func (s *TraceStore) BM25Enabled() bool {
	if s == nil {
		return false
	}
	return s.bm25Enabled
}

func spanColumnarColumns() []collections.ColumnStoreColumn {
	return []collections.ColumnStoreColumn{
		{Name: "trace_id", Path: "trace_id", ValueType: collections.ColumnStoreValueString, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "span_id", Path: "span_id", ValueType: collections.ColumnStoreValueString, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "session_id", Path: "session_id", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "agent_id", Path: "agent_id", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "client", Path: "client", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "repo", Path: "repo", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "model", Path: "model", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "status", Path: "status", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "error_type", Path: "error_type", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "tenant_id", Path: "tenant_id", ValueType: collections.ColumnStoreValueString, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "start_ns", Path: "start_ns", ValueType: collections.ColumnStoreValueInt64, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "duration_ms", Path: "duration_ms", ValueType: collections.ColumnStoreValueInt64, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "input_tokens", Path: "input_tokens", ValueType: collections.ColumnStoreValueInt64, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "output_tokens", Path: "output_tokens", ValueType: collections.ColumnStoreValueInt64, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "reasoning_tokens", Path: "reasoning_tokens", ValueType: collections.ColumnStoreValueInt64, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "cache_read_tokens", Path: "cache_read_tokens", ValueType: collections.ColumnStoreValueInt64, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "cache_create_tokens", Path: "cache_create_tokens", ValueType: collections.ColumnStoreValueInt64, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "cost_usd", Path: "cost_usd", ValueType: collections.ColumnStoreValueDouble, Nullable: false, Owner: collections.TypedStorageOwnerColumnPart},
		// Online-evolved columns (appended in B4 #938). Declared Nullable: true
		// because legacy persisted storedSpanRecord documents omit these keys when
		// empty and ReconcileColumnSidecars validates existing docs against native
		// extractors before mutating catalog metadata.
		{Name: "error_group", Path: "error_group", ValueType: collections.ColumnStoreValueString, Nullable: true, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "cost_source", Path: "cost_source", ValueType: collections.ColumnStoreValueString, Nullable: true, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		{Name: "op_name", Path: "op_name", ValueType: collections.ColumnStoreValueString, Nullable: true, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
		// Online-evolved string_list column (#983). MUST be Nullable: false:
		// ColumnStoreValueStringList rejects Nullable: true fail-closed and
		// natively encodes missing, null, or empty arrays as [].
		{Name: "acl_groups", Path: "acl_groups", ValueType: collections.ColumnStoreValueStringList, Nullable: false, Dictionary: true, Owner: collections.TypedStorageOwnerColumnPart},
	}
}

// trimNonEmptyACLGroups trims surrounding whitespace and drops empty entries
// without mutating the caller's backing slice. Returns in unchanged when no
// entry requires trimming or removal.
func trimNonEmptyACLGroups(in []string) []string {
	if len(in) == 0 {
		return in
	}
	needsCopy := false
	for _, g := range in {
		trimmed := strings.TrimSpace(g)
		if trimmed == "" || trimmed != g {
			needsCopy = true
			break
		}
	}
	if !needsCopy {
		return in
	}
	out := make([]string, 0, len(in))
	for _, g := range in {
		if trimmed := strings.TrimSpace(g); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func spanBM25TextIndexDef() collections.TextIndexDefinition {
	return collections.TextIndexDefinition{
		Name:           SpanTextIndexName,
		Version:        collections.TextIndexVersionV2,
		Analyzer:       store.TextAnalyzer,
		StorePositions: false,
		Fields: []collections.TextIndexField{
			{Field: "error_message", Weight: 3.0},
			{Field: "input_text", Weight: 1.5},
			{Field: "output_text", Weight: 1.0},
		},
	}
}

func hasSpanTextIndex(col *collections.Collection, name string) bool {
	if col == nil || name == "" {
		return false
	}
	for _, ti := range col.MetaView().TextIndexes {
		if ti.Name == name {
			return true
		}
	}
	return false
}

func (s *TraceStore) ensureCollections() error {
	indexes := []collections.IndexDefinition{
		{Name: "trace_id", Field: "trace_id", ValueType: collections.IndexValueString},
		{Name: "session_id", Field: "session_id", ValueType: collections.IndexValueString},
		{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
		{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
		{Name: "model", Field: "model", ValueType: collections.IndexValueString},
		{Name: "tool_name", Field: "tool_name", ValueType: collections.IndexValueString},
		{Name: "start_ns", Field: "start_ns", ValueType: collections.IndexValueInt64},
		{Name: "start_ns_desc", Field: "start_ns_desc", ValueType: collections.IndexValueInt64},
	}
	dropUnused := []string{"status"}
	if s.opts.EnableEngineRLS {
		indexes = append(indexes, collections.IndexDefinition{
			Name:      "tenant_id",
			Field:     "tenant_id",
			ValueType: collections.IndexValueString,
		})
	} else {
		dropUnused = append(dropUnused, "tenant_id")
	}
	wantBM25 := s.opts.EnableBM25 && s.opts.PayloadCipher == nil
	meta := &collections.CollectionMeta{
		Name: ColSpans,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
		Indexes: indexes,
	}
	if !s.opts.DisableColumnar {
		meta.Options.PrimaryLayout = collections.PrimaryLayoutRow
		meta.Options.ColumnSidecars = &collections.ProjectedColumnSidecarsConfig{
			Columns: spanColumnarColumns(),
		}
	}
	if wantBM25 {
		meta.TextIndexes = []collections.TextIndexDefinition{spanBM25TextIndexDef()}
	}

	col, err := s.manager.OpenCollection(ColSpans)
	if errors.Is(err, collections.ErrCollectionNotFound) {
		if _, err := s.manager.CreateCollection(meta); err != nil {
			return fmt.Errorf("traces: create collection %q: %w", ColSpans, err)
		}
		col, err = s.manager.OpenCollection(ColSpans)
	}
	if err != nil {
		return fmt.Errorf("traces: open collection %q: %w", ColSpans, err)
	}
	createdStartNsDesc, err := ensureTraceIndexes(col, indexes, dropUnused)
	if err != nil {
		return fmt.Errorf("traces: reconcile indexes: %w", err)
	}
	if !s.opts.DisableColumnar && col.StorageLayoutSummary().HasColumnSidecars {
		if _, err := col.ReconcileColumnSidecars(spanColumnarColumns()); err != nil {
			return fmt.Errorf("traces: reconcile column sidecars: %w", err)
		}
	}
	if wantBM25 && !hasSpanTextIndex(col, SpanTextIndexName) {
		if _, _, err := col.CreateTextIndex(spanBM25TextIndexDef()); err != nil {
			return fmt.Errorf("traces: create text index %q: %w", SpanTextIndexName, err)
		}
	}
	s.applyEngineRLSPolicy(col)
	s.setSpansCollection(col)
	s.columnarEnabled = !s.opts.DisableColumnar && col.StorageLayoutSummary().HasColumnSidecars
	s.bm25Enabled = wantBM25 && hasSpanTextIndex(col, SpanTextIndexName)
	if err := s.backfillStartNsDesc(createdStartNsDesc); err != nil {
		return fmt.Errorf("traces: backfill start_ns_desc: %w", err)
	}
	return nil
}

func ensureTraceIndexes(col *collections.Collection, desired []collections.IndexDefinition, dropNames []string) (bool, error) {
	if col == nil {
		return false, nil
	}
	existing := make(map[string]struct{}, len(col.MetaView().Indexes))
	for _, idx := range col.MetaView().Indexes {
		existing[idx.Name] = struct{}{}
	}
	for _, name := range dropNames {
		if _, ok := existing[name]; !ok {
			continue
		}
		var dropErr error
		for attempt := 0; attempt < 16; attempt++ {
			_, dropErr = col.DropIndex(name)
			if dropErr == nil || errors.Is(dropErr, collections.ErrIndexNotFound) {
				dropErr = nil
				break
			}
			if !isRetriableRootPublishErr(dropErr) {
				break
			}
			time.Sleep(writeSpanRetryBackoff(attempt))
		}
		if dropErr != nil {
			return false, fmt.Errorf("drop unused index %q: %w", name, dropErr)
		}
		delete(existing, name)
	}
	createdStartNsDesc := false
	for _, idx := range desired {
		if _, ok := existing[idx.Name]; ok {
			continue
		}
		if _, err := col.CreateIndex(idx); err != nil {
			return createdStartNsDesc, fmt.Errorf("create index %q: %w", idx.Name, err)
		}
		if idx.Name == "start_ns_desc" {
			createdStartNsDesc = true
		}
	}
	return createdStartNsDesc, nil
}

// backfillStartNsDesc idempotently populates start_ns_desc on legacy span
// documents created before the descending timestamp index existed. Once a
// non-empty store is verified/backfilled, a lightweight marker file makes
// subsequent opens O(1).
func (s *TraceStore) backfillStartNsDesc(force bool) error {
	col := s.spansCollection()
	if s == nil || col == nil {
		return nil
	}
	markerPath := filepath.Join(s.dir, startNsDescBackfillMarker)
	if !force {
		if _, err := os.Stat(markerPath); err == nil {
			return nil
		}
	}

	reader, err := doccodec.NewReader(col)
	if err != nil {
		return err
	}
	defer reader.Close()

	const pageSize = 256
	var afterID []byte
	var scratch []byte
	var spanRec SpanRecord
	updIDs := make([][]byte, 0, pageSize)
	updDocs := make([][]byte, 0, pageSize)
	scanned := 0
	updated := 0

	bypassCtx := s.rlsBypassContext(context.Background())
	for {
		var lastID []byte
		var more bool
		handleRec := func(id, rawDoc []byte) (bool, error) {
			lastID = append(lastID[:0], id...)
			scanned++
			doc, mErr := reader.JSON(rawDoc)
			if mErr != nil {
				return false, mErr
			}
			needs, nErr := needsStartNsDescBackfill(doc)
			if nErr != nil {
				return false, nErr
			}
			if !needs {
				return true, nil
			}
			if err := decodeSpanRecordWithScratch(doc, &spanRec, &scratch); err != nil {
				return false, err
			}
			spanRec.StartNsDesc = startNsDesc(spanRec.StartNs)
			raw, err := marshalSpanForStorage(&spanRec)
			if err != nil {
				return false, err
			}
			updIDs = append(updIDs, bytes.Clone(id))
			updDocs = append(updDocs, raw)
			return true, nil
		}
		if s.opts.EnableEngineRLS {
			var opts collections.PrimaryKeyRangeScanOptions
			if len(afterID) > 0 {
				opts.Start = afterID
				opts.HasStart = true
				opts.StartInclusive = false
			}
			more, err = col.ScanBorrowedDocumentsRangeFuncContext(bypassCtx, opts, pageSize, func(rec collections.BorrowedDocumentRecord) (bool, error) {
				return handleRec(rec.ID, rec.Document)
			})
		} else {
			more, err = col.ScanDocumentsAfterFunc(afterID, pageSize, func(rec collections.DocumentRecord) (bool, error) {
				return handleRec(rec.ID, rec.Document)
			})
		}
		if err != nil {
			return err
		}
		if len(updIDs) > 0 {
			if err := doccodec.UpdateBatchJSONContext(bypassCtx, col, updIDs, updDocs); err != nil {
				return err
			}
			updated += len(updIDs)
			updIDs = updIDs[:0]
			updDocs = updDocs[:0]
		}
		if !more || len(lastID) == 0 {
			break
		}
		afterID = append(afterID[:0], lastID...)
	}

	if updated > 0 {
		if err := s.syncDurable(); err != nil {
			return err
		}
	}
	if scanned > 0 {
		_ = os.WriteFile(markerPath, []byte("v1\n"), 0o644)
	}
	return nil
}

func needsStartNsDescBackfill(raw []byte) (bool, error) {
	var startNs, curDesc int64
	var hasDesc bool
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "start_ns":
			v, err := jsoncodec.Int64(val, dt)
			if err != nil {
				return err
			}
			startNs = v
		case "start_ns_desc":
			v, err := jsoncodec.Int64(val, dt)
			if err != nil {
				return err
			}
			curDesc = v
			hasDesc = true
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	expected := startNsDesc(startNs)
	return !hasDesc || curDesc != expected, nil
}

type writeSemHolder struct {
	op        string
	startedNs int64
}

func (s *TraceStore) lockWrite(ctx context.Context) error {
	return s.lockWriteOp(ctx, "unspecified")
}

func (s *TraceStore) lockWriteOp(ctx context.Context, op string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return s.wrapWriteWaitErr("lock_write", err)
	}
	if op == "" {
		op = "unspecified"
	}
	select {
	case s.writeSem <- struct{}{}:
		s.writeHolder.Store(&writeSemHolder{op: op, startedNs: time.Now().UnixNano()})
		return nil
	default:
	}
	s.writeWaiters.Add(1)
	defer s.writeWaiters.Add(-1)
	select {
	case s.writeSem <- struct{}{}:
		s.writeHolder.Store(&writeSemHolder{op: op, startedNs: time.Now().UnixNano()})
		return nil
	case <-ctx.Done():
		return s.wrapWriteWaitErr("lock_write", ctx.Err())
	}
}

func (s *TraceStore) wrapWriteWaitErr(phase string, err error) error {
	if err == nil {
		return nil
	}
	if h := s.writeHolder.Load(); h != nil && h.op != "" {
		heldFor := time.Since(time.Unix(0, h.startedNs)).Round(time.Millisecond)
		if heldFor < 0 {
			heldFor = 0
		}
		return fmt.Errorf("traces: %s (held_by=%q held_for=%s): %w", phase, h.op, heldFor, err)
	}
	return fmt.Errorf("traces: %s: %w", phase, err)
}

func (s *TraceStore) unlockWrite() {
	s.writeHolder.Store(nil)
	<-s.writeSem
}

func (s *TraceStore) lockSync(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.syncSem <- struct{}{}:
		return nil
	default:
	}
	select {
	case s.syncSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *TraceStore) unlockSync() {
	<-s.syncSem
}

func (s *TraceStore) subtractUnflushedBytes(flushed int64) {
	if flushed <= 0 {
		return
	}
	for {
		cur := s.unflushedBytes.Load()
		next := cur - flushed
		if next < 0 {
			next = 0
		}
		if s.unflushedBytes.CompareAndSwap(cur, next) {
			return
		}
	}
}

const (
	defaultAsyncQueueBatchSize     = 256
	defaultAsyncQueueFlushInterval = 500 * time.Millisecond
	// Keep per-attempt FlushTimeout strictly below asyncShutdownTimeout (5s) so
	// a single stalled batch times out during Close() without exhausting the
	// drain window for healthy batches behind it, while MaxRetries sustains ~60s
	// of transient writeSem contention during normal operation.
	defaultAsyncQueueFlushTimeout = 2 * time.Second
	defaultAsyncQueueMaxRetries   = 20
)

// EnqueueAsync buffers spans into a bounded non-blocking background
// IngestQueue (DropOnFull=true) so latency-sensitive callers such as live MCP
// tool handlers never stall on traces-db writes, checkpoints, or TTL pruning.
// The queue is lazily started on first call and drained during Close().
func (s *TraceStore) EnqueueAsync(spans []SpanRecord) (enqueued int, dropped int, err error) {
	if s == nil {
		return 0, len(spans), ErrQueueClosed
	}
	if len(spans) == 0 {
		return 0, 0, nil
	}
	if s.asyncClosed.Load() {
		s.asyncClosedRejected.Add(int64(len(spans)))
		return 0, len(spans), ErrQueueClosed
	}
	s.asyncQueueMu.Lock()
	if s.asyncClosed.Load() {
		s.asyncQueueMu.Unlock()
		s.asyncClosedRejected.Add(int64(len(spans)))
		return 0, len(spans), ErrQueueClosed
	}
	q := s.asyncQueue
	if q == nil {
		flushTimeout := s.asyncFlushTimeout
		if flushTimeout <= 0 {
			flushTimeout = defaultAsyncQueueFlushTimeout
		}
		var logf func(format string, args ...any)
		if notify := s.opts.NotifyError; notify != nil {
			logf = func(format string, args ...any) {
				notify(fmt.Errorf(format, args...))
			}
		}
		q = NewIngestQueue(s, IngestQueueOptions{
			Capacity:          DefaultIngestQueueCapacity,
			BatchSize:         defaultAsyncQueueBatchSize,
			FlushInterval:     defaultAsyncQueueFlushInterval,
			FlushTimeout:      flushTimeout,
			MaxRetries:        defaultAsyncQueueMaxRetries,
			DropOnFull:        true,
			IsolateSpanErrors: true,
			Logf:              logf,
		})
		s.asyncQueue = q
	}
	s.asyncQueueMu.Unlock()
	enqueued, dropped, err = q.Enqueue(spans)
	if errors.Is(err, ErrQueueClosed) {
		s.asyncClosedRejected.Add(int64(dropped))
	}
	return enqueued, dropped, err
}

// AsyncQueueStats returns a point-in-time snapshot of the lazy async ingest
// queue counters (including closed-queue rejections and the final drained
// counters after Close).
func (s *TraceStore) AsyncQueueStats() IngestQueueStats {
	if s == nil {
		return IngestQueueStats{}
	}
	s.asyncQueueMu.Lock()
	q := s.asyncQueue
	finalStats := s.lastAsyncQueueStats
	s.asyncQueueMu.Unlock()
	var st IngestQueueStats
	if q == nil {
		st = finalStats
	} else {
		st = q.Stats()
	}
	st.ClosedRejectedSpans = s.asyncClosedRejected.Load()
	return st
}

type spanBatchKey struct {
	traceID string
	spanID  string
}

// SetSessionRepoLookup installs or clears the read-only batch callback used on
// ingest to populate an empty SpanRecord.Repo from each session's currently
// registered project. Passing nil disables derivation.
func (s *TraceStore) SetSessionRepoLookup(fn SessionRepoBatchLookup) {
	if s == nil {
		return
	}
	if fn == nil {
		s.sessionRepoLookup.Store(nil)
		return
	}
	s.sessionRepoLookup.Store(&fn)
}

func (s *TraceStore) lookupSessionReposFn() SessionRepoBatchLookup {
	if s == nil {
		return nil
	}
	if p := s.sessionRepoLookup.Load(); p != nil {
		return *p
	}
	return nil
}

func selectDerivedSessionRepo(candidates []SessionRepoCandidate, agentID string) string {
	if len(candidates) == 0 {
		return ""
	}
	wantAgent := strings.TrimSpace(agentID)
	var fallback string
	for i := range candidates {
		repo := strings.TrimSpace(candidates[i].Repo)
		if repo == "" {
			continue
		}
		if wantAgent != "" && strings.EqualFold(strings.TrimSpace(candidates[i].AgentID), wantAgent) {
			return repo
		}
		if fallback == "" {
			fallback = repo
		}
	}
	return fallback
}

// WriteSpans validates, redacts, optionally encrypts, and persists a batch of
// SpanRecords. Spans missing non-empty trace_id or span_id are skipped
// (incrementing WriteResult.Rejected and recording WriteResult.FirstErr).
// Repeated span IDs (within the same batch or already stored) are skipped
// (keeping the first occurrence / existing stored span and incrementing
// WriteResult.Duplicates) rather than failing the batch or counting as
// rejected. When at least one span is accepted or skipped as a duplicate
// (Accepted > 0 || Duplicates > 0), err is nil even if some spans in a mixed
// batch were rejected — unless the optional post-insert auto-flush sync fails,
// in which case Accepted still reports the stored spans alongside the sync
// error. When Accepted == 0 && Duplicates == 0 && Rejected > 0, WriteSpans
// returns an error wrapping ErrInvalidSpan.
func (s *TraceStore) WriteSpans(ctx context.Context, spans []SpanRecord) (WriteResult, error) {
	return s.writeSpans(ctx, spans, false)
}

func (s *TraceStore) writeSpans(ctx context.Context, spans []SpanRecord, isolatePrepErrors bool) (WriteResult, error) {
	var res WriteResult
	if s == nil {
		return res, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if len(spans) == 0 {
		return res, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.spansCollection() == nil {
		return res, errors.New("traces: store is closed")
	}

	var (
		callerPrincipal    collections.Principal
		hasCallerPrincipal bool
	)
	if s.opts.EnableEngineRLS {
		callerPrincipal, hasCallerPrincipal = collections.PrincipalFromContext(ctx)
		if hasCallerPrincipal && !callerPrincipal.AllowBypass {
			if len(callerPrincipal.EffectiveTenantIDs()) == 0 {
				return res, collections.ErrRLSMissingPrincipal
			}
			if callerPrincipal.TenantID == "" {
				return res, collections.ErrRLSDenied
			}
		}
	}

	ids := make([][]byte, 0, len(spans))
	acceptedSpans := make([]SpanRecord, 0, len(spans))
	rawJSONDocs := make([][]byte, 0, len(spans))
	var (
		keyArena          []byte
		seenKeys          map[spanBatchKey]string
		inBatchDuplicates int
		redactedFlags     []bool
	)
	if len(spans) > 1 {
		seenKeys = make(map[spanBatchKey]string, len(spans))
	}
	var sessionRepoMap map[string][]SessionRepoCandidate
	if lookupSessionRepos := s.lookupSessionReposFn(); lookupSessionRepos != nil && !s.opts.EnableEngineRLS {
		var needSessions []string
		var seenSessions map[string]struct{}
		for i := range spans {
			sp := &spans[i]
			if strings.TrimSpace(sp.TraceID) == "" || strings.TrimSpace(sp.SpanID) == "" {
				continue
			}
			if strings.TrimSpace(sp.Repo) != "" ||
				strings.TrimSpace(sp.TenantID) != "" ||
				len(sp.ACLGroups) > 0 {
				continue
			}
			sess := strings.TrimSpace(sp.SessionID)
			if sess == "" {
				continue
			}
			sessLow := strings.ToLower(sess)
			if seenSessions == nil {
				seenSessions = make(map[string]struct{}, 4)
			}
			if _, dup := seenSessions[sessLow]; dup {
				continue
			}
			seenSessions[sessLow] = struct{}{}
			needSessions = append(needSessions, sess)
		}
		if len(needSessions) > 0 {
			sessionRepoMap = lookupSessionRepos(needSessions)
		}
	}
	for i := range spans {
		sp := spans[i]
		tid := strings.TrimSpace(sp.TraceID)
		sid := strings.TrimSpace(sp.SpanID)
		if tid == "" || sid == "" {
			res.Rejected++
			if res.FirstErr == nil {
				res.FirstErr = fmt.Errorf("%w: span[%d] missing required trace_id or span_id", ErrInvalidSpan, i)
			}
			continue
		}
		// Authorize every valid-ID span against an explicit non-bypass RLS
		// principal before deduplicating by (trace_id, span_id) so a
		// mismatched-tenant repeat is rejected with ErrRLSDenied rather than
		// skipped as a successful duplicate.
		if s.opts.EnableEngineRLS && hasCallerPrincipal && !callerPrincipal.AllowBypass {
			if sp.TenantID != callerPrincipal.TenantID {
				return WriteResult{}, collections.ErrRLSDenied
			}
		}
		if seenKeys != nil {
			k := spanBatchKey{traceID: tid, spanID: sid}
			if prevTenant, dup := seenKeys[k]; dup {
				if s.opts.EnableEngineRLS && prevTenant != strings.TrimSpace(sp.TenantID) {
					return WriteResult{}, collections.ErrRLSDenied
				}
				inBatchDuplicates++
				continue
			}
		}
		sp.TraceID = tid
		sp.SpanID = sid
		sp.StartNsDesc = startNsDesc(sp.StartNs)

		// Derive missing Repo on ingest from the session's currently registered
		// project. Coordination records have no tenant or ACL groups, so never
		// derive on tenant/ACL-scoped spans or engine-RLS stores.
		sp.RepoDerived = false
		if strings.TrimSpace(sp.Repo) == "" &&
			len(sessionRepoMap) > 0 &&
			!s.opts.EnableEngineRLS &&
			strings.TrimSpace(sp.TenantID) == "" &&
			len(sp.ACLGroups) == 0 &&
			strings.TrimSpace(sp.SessionID) != "" {
			sessLow := strings.ToLower(strings.TrimSpace(sp.SessionID))
			if derived := selectDerivedSessionRepo(sessionRepoMap[sessLow], sp.AgentID); derived != "" {
				sp.Repo = derived
				sp.RepoDerived = true
			}
		}
		sp.ACLGroups = trimNonEmptyACLGroups(sp.ACLGroups)

		setCostSource(&sp)
		wasRedacted := sanitizeSpanPayloads(&sp, s.opts.MaxPayloadBytes)
		setSpanErrorGroup(&sp, s.opts.PayloadCipher != nil)
		if hasStrippablePayload(&sp) {
			sp.PayloadStripped = false
		}
		if s.opts.PayloadCipher != nil {
			if err := encryptSpanPayloads(ctx, s.opts.PayloadCipher, s.opts.PayloadEncAlg, s.opts.PayloadKeyID, &sp); err != nil {
				if isolatePrepErrors && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					res.Rejected++
					if res.FirstErr == nil {
						res.FirstErr = err
					}
					continue
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return res, fmt.Errorf("traces: encrypt_payloads: %w", err)
				}
				return res, err
			}
		} else {
			sp.PayloadEncAlg = ""
			sp.PayloadKeyID = ""
		}

		raw, err := marshalSpanForStorage(&sp)
		if err != nil {
			mErr := fmt.Errorf("traces: marshal span %s/%s: %w", tid, sid, err)
			if isolatePrepErrors {
				res.Rejected++
				if res.FirstErr == nil {
					res.FirstErr = mErr
				}
				continue
			}
			return res, mErr
		}
		if seenKeys != nil {
			seenKeys[spanBatchKey{traceID: tid, spanID: sid}] = strings.TrimSpace(sp.TenantID)
		}
		if wasRedacted {
			res.Redacted++
			if redactedFlags == nil {
				redactedFlags = make([]bool, len(ids), len(spans))
			}
		}
		if redactedFlags != nil {
			redactedFlags = append(redactedFlags, wasRedacted)
		}
		start := len(keyArena)
		keyArena = appendSpanKey(keyArena, tid, sid)
		ids = append(ids, keyArena[start:len(keyArena):len(keyArena)])
		acceptedSpans = append(acceptedSpans, sp)
		rawJSONDocs = append(rawJSONDocs, raw)
	}

	if len(ids) == 0 {
		if res.Rejected > 0 {
			return res, res.FirstErr
		}
		return res, nil
	}

	if err := s.lockWriteOp(ctx, fmt.Sprintf("WriteSpans(batch=%d)", len(ids))); err != nil {
		return res, err
	}

	const maxWriteAttempts = 16
	const maxDuplicateResolveRounds = 2
	writeCtx := s.rlsWriteContext(ctx, acceptedSpans)
	storedDuplicates := 0
	dupRounds := 0

	// If any strippable span in this batch falls inside the existing Tier-1
	// prune strip watermark (e.g. a replay/backfill), filter visible already-
	// stored duplicates under writeSem BEFORE rewinding the persisted watermark
	// so replaying already-stripped spans never triggers unnecessary watermark
	// rewinds or disk syncs while preserving RLS cross-tenant conflict behavior.
	if s.batchNeedsWatermarkRewind(acceptedSpans) {
		var dropped, droppedRedacted int
		var dropErr error
		ids, acceptedSpans, rawJSONDocs, redactedFlags, dropped, droppedRedacted, dropErr = s.dropStoredDuplicateSpans(
			ctx, writeCtx, ids, acceptedSpans, rawJSONDocs, redactedFlags,
		)
		if dropErr != nil {
			s.unlockWrite()
			return res, dropErr
		}
		if dropped > 0 {
			storedDuplicates += dropped
			res.Redacted -= droppedRedacted
			if res.Redacted < 0 {
				res.Redacted = 0
			}
			if len(ids) == 0 {
				s.unlockWrite()
				res.Duplicates = inBatchDuplicates + storedDuplicates
				return res, nil
			}
			writeCtx = s.rlsWriteContext(ctx, acceptedSpans)
		}
	}

	// Before inserting spans into TreeDB, durably rewind any persisted Tier-1
	// prune strip watermark that covers any strippable span in this batch and
	// block concurrent watermark publication while the backfill is in flight so
	// a crash or concurrent empty scan can never hide a backfilled payload.
	releaseStrippableInFlight, err := s.noteStrippableWritesBeforeInsert(acceptedSpans)
	if err != nil {
		s.unlockWrite()
		return res, fmt.Errorf("traces: rewind prune watermark: %w", err)
	}
	defer releaseStrippableInFlight()
	for attempt := 0; attempt < maxWriteAttempts; attempt++ {
		if cErr := ctx.Err(); cErr != nil {
			s.unlockWrite()
			return res, fmt.Errorf("traces: insert_retry (attempt=%d): %w", attempt, cErr)
		}
		err = s.insertBatchEncoded(writeCtx, ids, rawJSONDocs)
		for i := range acceptedSpans {
			if isErrorSpan(&acceptedSpans[i]) {
				// Bump before returning any insert error so partial/accepted
				// commits still force concurrent pruneIssues to re-verify.
				s.errorSpanWriteGen.Add(1)
				break
			}
		}
		if err == nil {
			break
		}
		if errors.Is(err, collections.ErrDocumentExists) {
			if dupRounds >= maxDuplicateResolveRounds {
				if s.opts.EnableEngineRLS {
					err = collections.ErrRLSDenied
				}
				break
			}
			dupRounds++
			var (
				dropped         int
				droppedRedacted int
				dropErr         error
			)
			ids, acceptedSpans, rawJSONDocs, redactedFlags, dropped, droppedRedacted, dropErr = s.dropStoredDuplicateSpans(
				ctx, writeCtx, ids, acceptedSpans, rawJSONDocs, redactedFlags,
			)
			if dropErr != nil {
				err = dropErr
				break
			}
			if dropped == 0 {
				// Under engine RLS, a primary-key conflict with zero visible
				// matching documents means the key belongs to another tenant.
				// Return ErrRLSDenied so callers never learn that another
				// tenant's span exists.
				if s.opts.EnableEngineRLS {
					err = collections.ErrRLSDenied
				}
				break
			}
			storedDuplicates += dropped
			res.Redacted -= droppedRedacted
			if res.Redacted < 0 {
				res.Redacted = 0
			}
			if len(ids) == 0 {
				err = nil
				break
			}
			writeCtx = s.rlsWriteContext(ctx, acceptedSpans)
			attempt--
			continue
		}
		if !isRetriableWriteSpanErr(err) || attempt+1 == maxWriteAttempts {
			break
		}
		// Self-heal a poisoned buffered write domain or transient root-publish
		// conflict (e.g. after compaction or concurrent root advance) by
		// reopening the collection handle on current catalog roots under
		// exclusive writeSem and retrying with bounded jittered backoff.
		if s.manager != nil {
			if reopened, rErr := s.manager.OpenCollection(ColSpans); rErr == nil && reopened != nil {
				s.applyEngineRLSPolicy(reopened)
				s.setSpansCollection(reopened)
			}
		}
		backoff := writeSpanRetryBackoff(attempt)
		select {
		case <-ctx.Done():
			s.unlockWrite()
			return res, fmt.Errorf("traces: insert_backoff (attempt=%d): %w", attempt, ctx.Err())
		case <-time.After(backoff):
		}
	}
	if err != nil {
		s.unlockWrite()
		return res, err
	}
	s.noteStrippableWritesAfterInsert(acceptedSpans)
	releaseStrippableInFlight()
	var batchBytes int64
	for _, raw := range rawJSONDocs {
		batchBytes += int64(len(raw))
	}
	var totalUnflushed int64
	var needAutoFlush bool
	if batchBytes > 0 {
		totalUnflushed = s.unflushedBytes.Add(batchBytes)
		needAutoFlush = s.opts.AutoFlushBytes > 0 && totalUnflushed >= s.opts.AutoFlushBytes
	}
	// Release writeSem before waiting on syncSem/durable sync so a concurrent
	// prune sync cannot stall unrelated foreground writers behind autoflush.
	s.unlockWrite()
	// Record accepted and skipped-duplicate counts once insertBatchEncoded has
	// committed so a subsequent auto-flush failure does not cause callers to
	// retry or miscount already-stored spans as failed.
	res.Accepted = len(ids)
	res.Duplicates = inBatchDuplicates + storedDuplicates
	if needAutoFlush {
		if flushErr := s.syncDurableContext(ctx); flushErr != nil {
			return res, flushErr
		}
		s.subtractUnflushedBytes(totalUnflushed)
	}
	return res, nil
}

func (s *TraceStore) dropStoredDuplicateSpans(
	ctx context.Context,
	writeCtx context.Context,
	ids [][]byte,
	acceptedSpans []SpanRecord,
	rawJSONDocs [][]byte,
	redacted []bool,
) ([][]byte, []SpanRecord, [][]byte, []bool, int, int, error) {
	_, hasCallerPrincipal := collections.PrincipalFromContext(ctx)
	var (
		newIDs          = ids[:0]
		newSpans        = acceptedSpans[:0]
		newDocs         = rawJSONDocs[:0]
		newRedacted     []bool
		dropped         int
		droppedRedacted int
	)
	if redacted != nil {
		newRedacted = redacted[:0]
	}
	for i := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, nil, 0, 0, err
		}
		lookupCtx := writeCtx
		requireTenantless := false
		if s.opts.EnableEngineRLS && !hasCallerPrincipal {
			if tid := strings.TrimSpace(acceptedSpans[i].TenantID); tid != "" {
				lookupCtx = collections.WithPrincipal(ctx, collections.Principal{TenantID: tid})
			} else {
				requireTenantless = true
			}
		}
		exists, err := s.spanKeyExistsForWrite(ctx, lookupCtx, ids[i], requireTenantless)
		if err != nil {
			return nil, nil, nil, nil, 0, 0, err
		}
		if exists {
			dropped++
			if redacted != nil && redacted[i] {
				droppedRedacted++
			}
			continue
		}
		newIDs = append(newIDs, ids[i])
		newSpans = append(newSpans, acceptedSpans[i])
		newDocs = append(newDocs, rawJSONDocs[i])
		if redacted != nil {
			newRedacted = append(newRedacted, redacted[i])
		}
	}
	return newIDs, newSpans, newDocs, newRedacted, dropped, droppedRedacted, nil
}

func (s *TraceStore) spanKeyExistsForWrite(ctx, lookupCtx context.Context, key []byte, requireTenantless bool) (bool, error) {
	var (
		raw []byte
		err error
	)
	for attempt := 0; attempt < 6; attempt++ {
		col := s.spansCollection()
		if col == nil {
			return false, errors.New("traces: store is closed")
		}
		if requireTenantless {
			raw, err = doccodec.GetJSONContext(lookupCtx, col, key)
		} else if s.opts.EnableEngineRLS {
			raw, err = col.GetContext(lookupCtx, key)
		} else {
			raw, err = col.Get(key)
		}
		if err == nil {
			if len(raw) == 0 {
				return false, nil
			}
			if requireTenantless {
				storedTenant, gErr := jsonparser.GetString(raw, "tenant_id")
				if gErr != nil && !errors.Is(gErr, jsonparser.KeyPathNotFoundError) {
					return false, nil
				}
				return strings.TrimSpace(storedTenant) == "", nil
			}
			return true, nil
		}
		if errors.Is(err, collections.ErrNotFound) {
			return false, nil
		}
		if !isRetriableReadSpanErr(err) || attempt == 5 {
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(writeSpanRetryBackoff(attempt)):
		}
	}
	return false, err
}

func (s *TraceStore) insertBatchEncoded(writeCtx context.Context, ids, rawJSONDocs [][]byte) error {
	col := s.spansCollection()
	if col == nil {
		return errors.New("traces: store is closed")
	}
	templateV1 := doccodec.IsTemplateV1(col)
	if s.opts.EnableEngineRLS {
		docs := rawJSONDocs
		if templateV1 {
			docs = make([][]byte, len(rawJSONDocs))
			for i, raw := range rawJSONDocs {
				doc, err := collections.EncodeTemplateV1DocumentJSON(raw)
				if err != nil {
					return fmt.Errorf("traces: encode template-v1 doc %d: %w", i, err)
				}
				docs[i] = doc
			}
		}
		var err error
		for attempt := 0; attempt < 16; attempt++ {
			_, err = col.InsertBatchContext(writeCtx, ids, docs)
			if err == nil || !isRetriableRootPublishErr(err) {
				return err
			}
			time.Sleep(time.Duration(1<<min(attempt, 5)) * time.Microsecond)
		}
		return err
	}
	if !templateV1 {
		var err error
		for attempt := 0; attempt < 16; attempt++ {
			_, err = col.InsertBatch(ids, rawJSONDocs)
			if err == nil || !isRetriableRootPublishErr(err) {
				return err
			}
			time.Sleep(time.Duration(1<<min(attempt, 5)) * time.Microsecond)
		}
		return err
	}

	s.encMu.Lock()
	defer s.encMu.Unlock()

	encoded := make([][]byte, len(rawJSONDocs))
	for i, raw := range rawJSONDocs {
		doc, err := s.tmplEnc.EncodeDocumentJSON(raw)
		if err != nil {
			return fmt.Errorf("traces: encode template-v1 doc %d: %w", i, err)
		}
		encoded[i] = doc
	}

	var err error
	for attempt := 0; attempt < 16; attempt++ {
		_, err = col.InsertBatchWithTemplateV1Encoder(ids, encoded, &s.tmplEnc)
		if err == nil {
			return nil
		}
		if !isRetriableRootPublishErr(err) {
			// Discard any template IDs learned during this uncommitted batch so
			// subsequent retries or inserts never reference unpersisted templates.
			s.tmplEnc.Reset()
			return err
		}
		time.Sleep(time.Duration(1<<min(attempt, 5)) * time.Microsecond)
	}
	if err != nil {
		s.tmplEnc.Reset()
	}
	return err
}

// GetSpan fetches a single span by (traceID, spanID).
func (s *TraceStore) GetSpan(ctx context.Context, traceID, spanID string) (SpanRecord, bool, error) {
	return s.getSpan(ctx, traceID, spanID, nil)
}

// getSpan reports a span that cs may not see as not found, before it decrypts
// anything. A failed decryption would otherwise reveal that the span exists.
func (s *TraceStore) getSpan(ctx context.Context, traceID, spanID string, cs *compiledScope) (SpanRecord, bool, error) {
	if s == nil {
		return SpanRecord{}, false, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SpanRecord{}, false, err
	}
	traceID = strings.TrimSpace(traceID)
	spanID = strings.TrimSpace(spanID)
	if traceID == "" || spanID == "" {
		return SpanRecord{}, false, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.spansCollection() == nil {
		return SpanRecord{}, false, errors.New("traces: store is closed")
	}

	rlsCtx := s.rlsBypassContext(ctx)
	key := SpanKey(traceID, spanID)
	var raw []byte
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		col := s.spansCollection()
		if col == nil {
			return SpanRecord{}, false, errors.New("traces: store is closed")
		}
		raw, err = doccodec.GetJSONContext(rlsCtx, col, key)
		if err == nil || !isRetriableReadSpanErr(err) || attempt == 5 {
			break
		}
		select {
		case <-ctx.Done():
			return SpanRecord{}, false, ctx.Err()
		case <-time.After(writeSpanRetryBackoff(attempt)):
		}
	}
	if err != nil {
		return SpanRecord{}, false, err
	}
	if len(raw) == 0 {
		return SpanRecord{}, false, nil
	}
	rec, err := DecodeSpanRecord(raw)
	if err != nil {
		return SpanRecord{}, false, err
	}
	if !cs.allows(&rec) {
		return SpanRecord{}, false, nil
	}
	if cs != nil && cs.redactPayloads {
		stripSpanPayloads(&rec)
		return rec, true, nil
	}
	if err := decryptSpanPayloads(ctx, s.opts.PayloadCipher, &rec); err != nil {
		return SpanRecord{}, false, err
	}
	return rec, true, nil
}

// ListByTraceID returns all spans belonging to traceID using the native TreeDB
// `trace_id` secondary index, ordered by (StartNs, SpanID) ascending.
func (s *TraceStore) ListByTraceID(ctx context.Context, traceID string) ([]SpanRecord, error) {
	if s == nil {
		return nil, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	traceID = strings.TrimSpace(traceID)
	if traceID == "" {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.spansCollection() == nil {
		return nil, errors.New("traces: store is closed")
	}

	rlsCtx := s.rlsBypassContext(ctx)
	var ids [][]byte
	var err error
	var col *collections.Collection
	for attempt := 0; attempt < 6; attempt++ {
		col = s.spansCollection()
		if col == nil {
			return nil, errors.New("traces: store is closed")
		}
		if s.opts.EnableEngineRLS {
			idSet, evalErr := col.EvaluateIndexPredicate(rlsCtx, collections.IndexedScalarPredicate{
				IndexName: "trace_id",
				Op:        collections.IndexedPredicateEq,
				Value:     traceID,
			})
			ids = idSet.IDs
			err = evalErr
		} else {
			ids, err = col.FindByIndexValue("trace_id", traceID)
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
	if err != nil {
		return nil, fmt.Errorf("traces: find by trace_id: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	reader, err := doccodec.NewReader(col)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	out := make([]SpanRecord, 0, len(ids))
	var rawBuf, scratch []byte
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var doc []byte
		var found bool
		doc, rawBuf, found, err = reader.GetIntoJSONContext(rlsCtx, id, rawBuf)
		if err != nil {
			return nil, err
		}
		if !found || len(doc) == 0 {
			continue
		}
		var rec SpanRecord
		if err := decodeSpanRecordWithScratch(doc, &rec, &scratch); err != nil {
			return nil, err
		}
		if err := decryptSpanPayloads(ctx, s.opts.PayloadCipher, &rec); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartNs != out[j].StartNs {
			return out[i].StartNs < out[j].StartNs
		}
		return out[i].SpanID < out[j].SpanID
	})
	return out, nil
}

// SyncDurable ensures crash durability for pending trace writes: under
// ProfileCommandWALDurable it uses a CommandWAL write-concern sync barrier
// without forcing a full Checkpoint; under ProfileNoWALFast it flushes all
// collections and runs a backend Checkpoint.
func (s *TraceStore) SyncDurable() error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.syncDurableContext(context.Background())
}

func (s *TraceStore) syncDurable() error {
	return s.syncDurableContext(context.Background())
}

// engineScoped reports whether the engine has to enforce the caller's tenant.
func (s *TraceStore) engineScoped(ctx context.Context, scope *compiledScope) bool {
	if !s.opts.EnableEngineRLS {
		return false
	}
	if p, ok := collections.PrincipalFromContext(ctx); ok {
		return !p.AllowBypass
	}
	return scope != nil && scope.tenantID != ""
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

// syncDurableContext runs a CommandWAL write-concern sync barrier under syncSem
// when s.durableLog and CommandWAL are enabled, or falls back to a full
// FlushAll + backend.Checkpoint when opened without a durable CommandWAL.
//
// Note: CollectionManager.SyncForStandaloneWriteConcern returns
// physicalSync=false, err=nil when the applied CommandWAL prefix is already
// durable on disk (for example after a synchronous DurabilityDurable flush or
// when no new commands were appended since the prior sync). Never treat
// physicalSync=false as a failure to fall back to Checkpoint, or every
// already-durable write / idle sync would trigger a full Checkpoint storm.
func (s *TraceStore) syncDurableContext(ctx context.Context) error {
	if s.closed {
		return nil
	}
	if err := s.lockSync(ctx); err != nil {
		return err
	}
	defer s.unlockSync()
	if s.closed {
		return nil
	}
	mutGen := s.pruneMutationGen.Load()
	stripGen := s.pruneStripGen.Load()
	if s.syncDurableHook != nil {
		if err := s.syncDurableHook(); err != nil {
			return err
		}
	}
	if s.durableLog && (s.backend == nil || s.backend.CommandWALEnabled()) {
		if err := s.syncStandaloneWriteConcernWithRetry(); err != nil {
			return err
		}
	} else {
		if err := s.checkpointLocked(); err != nil {
			return err
		}
	}
	s.advancePruneSyncedGens(stripGen, mutGen)
	return nil
}

// Checkpoint flushes all pending span writes and commits an explicit TreeDB
// backend checkpoint barrier under syncSem. It rejects nil or closed stores so
// callers cannot silently treat a skipped checkpoint as durable.
func (s *TraceStore) Checkpoint(ctx context.Context) error {
	if s == nil {
		return errors.New("traces: cannot checkpoint nil trace store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return errors.New("traces: cannot checkpoint closed trace store")
	}
	return s.checkpointDurableContext(ctx)
}

// checkpointDurableContext runs a full FlushAll + backend.Checkpoint boundary
// under syncSem for maintenance callers (such as CompactIfNeeded) that require
// durable roots to be published to index.db.
func (s *TraceStore) checkpointDurableContext(ctx context.Context) error {
	if s.closed {
		return nil
	}
	if err := s.lockSync(ctx); err != nil {
		return err
	}
	defer s.unlockSync()
	if s.closed {
		return nil
	}
	mutGen := s.pruneMutationGen.Load()
	stripGen := s.pruneStripGen.Load()
	if s.syncDurableHook != nil {
		if err := s.syncDurableHook(); err != nil {
			return err
		}
	}
	if err := s.checkpointLocked(); err != nil {
		return err
	}
	s.advancePruneSyncedGens(stripGen, mutGen)
	return nil
}

func (s *TraceStore) checkpointLocked() error {
	if err := s.flushAllWithRetry(); err != nil {
		return err
	}
	if s.backend != nil {
		var err error
		for attempt := 0; attempt < 16; attempt++ {
			err = s.backend.Checkpoint()
			if err == nil || !isRetriableRootPublishErr(err) {
				return err
			}
			time.Sleep(writeSpanRetryBackoff(attempt))
		}
		return err
	}
	return nil
}

func (s *TraceStore) syncStandaloneWriteConcernWithRetry() error {
	if s.manager == nil {
		return nil
	}
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		_, err = s.manager.SyncForStandaloneWriteConcern()
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(time.Duration(1<<min(attempt, 6)) * 50 * time.Microsecond)
	}
	return err
}

func (s *TraceStore) advancePruneSyncedGens(stripGen, mutGen uint64) {
	for {
		cur := s.pruneStripSyncedGen.Load()
		if cur >= stripGen || s.pruneStripSyncedGen.CompareAndSwap(cur, stripGen) {
			break
		}
	}
	for {
		cur := s.pruneSyncedGen.Load()
		if cur >= mutGen || s.pruneSyncedGen.CompareAndSwap(cur, mutGen) {
			break
		}
	}
}

func (s *TraceStore) flushAllWithRetry() error {
	if s.manager == nil {
		return nil
	}
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		err = s.manager.FlushAll()
		if err == nil || !isRetriableRootPublishErr(err) {
			return err
		}
		time.Sleep(time.Duration(1<<min(attempt, 6)) * time.Microsecond)
	}
	return err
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
		strings.Contains(msg, "concurrent mutation")
}

func isBufferedRootBaseMismatchErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "buffered root base mismatch")
}

func isRetriableWriteSpanErr(err error) bool {
	if err == nil {
		return false
	}
	if backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) {
		return false
	}
	return isBufferedRootBaseMismatchErr(err) ||
		isRetriableRootPublishErr(err) ||
		isTransientCompactConflict(err)
}

func isRetriableQueueFlushErr(err error) bool {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) {
		return false
	}
	return true
}

func isRetriableReadSpanErr(err error) bool {
	if err == nil {
		return false
	}
	if backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) {
		return false
	}
	return isBufferedRootBaseMismatchErr(err) || isRetriableRootPublishErr(err)
}

func writeSpanRetryBackoff(attempt int) time.Duration {
	baseMs := 1 << min(attempt, 5) // 1ms..32ms
	base := time.Duration(baseMs) * time.Millisecond
	jitter := time.Duration(rand.Int64N(int64(base/2 + time.Microsecond)))
	return base + jitter
}

// Close drains any lazily started async ingest queue, flushes, checkpoints,
// and closes the dedicated traces-db store.
func (s *TraceStore) Close() error {
	if s == nil {
		return nil
	}
	// Serialize concurrent Close() calls across both async queue draining and
	// database teardown so a second caller cannot close the DB while the first
	// is still draining queued spans. s.mu remains unlocked during the drain
	// so the queue worker can complete in-flight WriteSpans calls.
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	s.pruneFinalSyncMu.Lock()
	s.pruneFinalSyncClosing.Store(true)
	s.pruneFinalSyncMu.Unlock()
	s.pruneFinalSyncWG.Wait()

	var errs []error
	s.asyncQueueMu.Lock()
	s.asyncClosed.Store(true)
	asyncQ := s.asyncQueue
	s.asyncQueueMu.Unlock()
	if asyncQ != nil {
		failedBefore := asyncQ.Stats().FailedSpans
		timeout := s.asyncShutdownTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		shutCtx, cancel := context.WithTimeout(context.Background(), timeout)
		shutErr := asyncQ.Shutdown(shutCtx)
		cancel()
		if shutErr != nil {
			// Explicitly abort the store-owned queue worker so any in-flight
			// WriteSpans blocked on lockWrite releases s.mu.RLock() promptly
			// instead of deadlocking s.mu.Lock() below. Keep s.asyncQueue live
			// so AsyncQueueStats() continues reporting real-time counters
			// rather than freezing a stale pre-exit snapshot.
			asyncQ.Abort()
			errs = append(errs, fmt.Errorf("traces: shutdown async queue: %w", shutErr))
			if notify := s.opts.NotifyError; notify != nil {
				st := asyncQ.Stats()
				notify(fmt.Errorf("[traces/queue] async shutdown timed out: dropped=%d failed=%d pending=%d closed_rejected=%d",
					st.DroppedSpans, st.FailedSpans, st.QueueDepth, s.asyncClosedRejected.Load()))
			}
		} else {
			finalStats := asyncQ.Stats()
			finalStats.ClosedRejectedSpans = s.asyncClosedRejected.Load()
			s.asyncQueueMu.Lock()
			s.lastAsyncQueueStats = finalStats
			s.asyncQueue = nil
			s.asyncQueueMu.Unlock()
			if drainFailed := finalStats.FailedSpans - failedBefore; drainFailed > 0 {
				errs = append(errs, fmt.Errorf("traces: async queue failed %d span(s) during drain", drainFailed))
			}
			if notify := s.opts.NotifyError; notify != nil && (finalStats.DroppedSpans > 0 || finalStats.FailedSpans > 0) {
				notify(fmt.Errorf("[traces/queue] async shutdown summary: dropped=%d failed=%d closed_rejected=%d",
					finalStats.DroppedSpans, finalStats.FailedSpans, finalStats.ClosedRejectedSpans))
			}
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.Join(errs...)
	}
	s.closed = true
	unlockOwner := s.ownerUnlock
	s.ownerUnlock = nil
	if unlockOwner != nil {
		defer unlockOwner()
	}
	if s.manager != nil {
		_ = s.lockSync(context.Background())
		if err := s.checkpointLocked(); err != nil {
			errs = append(errs, err)
		}
		s.unlockSync()
		if err := s.manager.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.closeDB != nil {
		if err := s.closeDB(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.closeAfterBackendHook != nil {
		s.closeAfterBackendHook()
	}
	return errors.Join(errs...)
}

// InspectStorageHygiene inspects traces-db's on-disk footprint and
// CompactStoragePlan debt without mutating storage or acquiring s.mu.Lock().
func (s *TraceStore) InspectStorageHygiene(ctx context.Context) store.StorageHygieneSnapshot {
	if s == nil {
		return store.StorageHygieneSnapshot{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rootDir := filepath.Clean(s.dir)
	dbDir := filepath.Join(rootDir, "db")
	usage, walkErr := store.ScanDBDirStorageUsageContext(ctx, dbDir)
	snap := store.StorageHygieneSnapshot{
		DataDir:                 rootDir,
		DBDir:                   dbDir,
		TotalBytes:              usage.TotalBytes,
		IndexDBBytes:            usage.IndexDBBytes,
		LeafLogBytes:            usage.LeafLogBytes,
		ValueLogBytes:           usage.ValueLogBytes,
		ColumnAssetsBytes:       usage.ColumnAssetsBytes,
		ColumnAssetSegmentFiles: usage.ColumnAssetSegmentFiles,
	}
	if walkErr != nil {
		snap.ScanError = walkErr.Error()
		return snap
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed || s.manager == nil || ctx.Err() != nil {
		return snap
	}
	snap.BGCompactStats = store.ExtractBGCompactStats(s.backend)

	plan, err := s.manager.CompactStoragePlan(ctx, store.CompactStoragePlanOptionsForHygiene(snap.TotalBytes))
	if err != nil {
		snap.CompactPlanError = err.Error()
	} else {
		snap.HasCompactPlan = true
		snap.HasCompactDebt = plan.HasDebt()
		snap.CompactPlanMetadataFastPath = plan.Storage.Audit.MetadataFastPath
		snap.LeafPackUnsupported = s.leafPackUnsupported.Load()
		snap.CompactDebt = plan.Storage.RemainingDebt
		snap.TypedStorageDebt = plan.TypedStorage
		reclaimable := store.CompactStorageDebtBytes(plan.Storage.RemainingDebt)
		if snap.LeafPackUnsupported && plan.Storage.RemainingDebt.LeafPackBytes > 0 {
			reclaimable -= plan.Storage.RemainingDebt.LeafPackBytes
			if reclaimable < 0 {
				reclaimable = 0
			}
		}
		snap.CompactReclaimableBytes = reclaimable
	}
	return snap
}
