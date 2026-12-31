package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	treedb "treedb.dev"
	"treedb.dev/collections"
	"treedb.dev/collections/embedding"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	_ "github.com/tree-db/treedb-repo-mcp/internal/localembed"
)

const (
	SchemaVersion = 2

	ColRepoChunks    = "repo_chunks"
	ColRepoSymbols   = "repo_symbols"
	ColRepoEdges     = "repo_edges"
	ColCodeGraphAdj  = "code_graph_adj"
	ColRepoFilesMeta = "repo_files_meta"
	ColDocOutlines   = "doc_outlines"
	ColDocEdges      = "doc_edges"
	ColGHItems       = "gh_items"
	ColGHComments    = "gh_comments"
	ColAgentMemories = "agent_memories"
	ColMemoryEdges   = "memory_edges"
	ColFacts         = "facts"
	ColFactsMeta     = "facts_meta"
	ColSyncState     = "sync_state"

	TextIndexName            = "lexical"
	SMTrigramTextIndexName   = "sm_trigrams"
	TextAnalyzer             = collections.TextAnalyzerCode
	VectorIndexName          = "embedding_graph"
	VectorQuantizedIndexName = "embedding_scalar_u8"

	// DefaultOnlineDeltaMaxVectors configures the in-memory + persisted online
	// delta buffer for column_graph vector indexes so small incremental polls are
	// served immediately under quantized_rerank without full HNSW rebuilds.
	DefaultOnlineDeltaMaxVectors = 4096
	// OnlineDeltaRebuildMinVectors is the live delta vector count at which
	// incremental maintenance triggers a full column_graph HNSW rebuild.
	OnlineDeltaRebuildMinVectors = 1024
	// OnlineDeltaRebuildMinTombstoneRatio is the fraction of base graph nodes
	// tombstoned in online_delta at which incremental maintenance triggers a
	// full column_graph HNSW rebuild.
	OnlineDeltaRebuildMinTombstoneRatio = 0.15

	// DefaultLeafPageReadCacheEntries, DefaultGroupedFrameCacheEntries, and
	// DefaultGroupedFrameCacheMaxBytes bound per-store TreeDB native caches
	// (~32 MiB leaf + 16 MiB grouped-frame = ~48 MiB ceiling per repo, down from
	// ~216 MiB so multi-repo daemons stay well within host RSS budgets).
	DefaultLeafPageReadCacheEntries  = 8192
	DefaultGroupedFrameCacheEntries  = 1024
	DefaultGroupedFrameCacheMaxBytes = int64(16 << 20)

	// ColdLeafPageReadCacheEntries, ColdGroupedFrameCacheEntries, and
	// ColdGroupedFrameCacheMaxBytes further bound native caches for unpinned/cold
	// repositories in multi-repo daemon mode (~8 MiB leaf + 8 MiB frame = ~16 MiB).
	ColdLeafPageReadCacheEntries  = 2048
	ColdGroupedFrameCacheEntries  = 256
	ColdGroupedFrameCacheMaxBytes = int64(8 << 20)

	// DefaultTypedStorageCompactThreshold matches TreeDB's per-collection
	// typed-storage part compaction threshold (16). Compacting once live or
	// mutation parts reach 16 prevents collections from crossing telemetry's >16
	// typed_storage_part_fragmentation warning threshold while keeping small
	// incremental delta polls zero-copy.
	DefaultTypedStorageCompactThreshold = collections.DefaultTypedStorageCompactPartThreshold

	// DefaultColumnAssetSegmentsSoftBudget triggers opportunistic multi-part
	// compaction across ColumnStore collections before total column_assets
	// segment files cross telemetry's >96 warning threshold. Healthy 4-collection
	// vector-enabled repos sit around 50-55 segments at rest, so 80 provides
	// headroom without thrashing HNSW rebuilds every few polls.
	DefaultColumnAssetSegmentsSoftBudget = 80

	// DefaultColumnAssetSegmentsWarnBudget matches telemetry's column_assets
	// segment warning threshold (96). When projected segment count remains above
	// this budget after GC and cheaper soft-budget candidates, mixed-part
	// collections with 1..7 mutation parts are admitted so hygiene does not leave
	// segment-pressure warnings unresolved.
	DefaultColumnAssetSegmentsWarnBudget = 96

	// minPartsForSoftSegmentBudgetCompaction avoids rewriting a large collection
	// with only a few mutation parts (and forcing a full HNSW rebuild) when
	// relieving DB-wide segment file pressure below the warning threshold.
	minPartsForSoftSegmentBudgetCompaction = 8

	// minPartsForWarnSegmentBudgetCompaction allows smaller multi-part
	// collections (4..7 live parts) to compact when projected DB-wide segment
	// files still exceed DefaultColumnAssetSegmentsWarnBudget (>96) after GC and
	// higher-priority soft-budget candidates.
	minPartsForWarnSegmentBudgetCompaction = 4
)

// ErrEmbeddingBackfillPending indicates a scope has been indexed lexically on a
// vector-enabled store and is waiting for background GPU embedding backfill.
var ErrEmbeddingBackfillPending = errors.New("embedding backfill in progress")

// IsReopenRequiredError reports whether err indicates TreeDB entered
// command-WAL recovery-required / reopen-required state and must be closed and
// reopened read-write before subsequent operations can proceed.
func IsReopenRequiredError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, backenddb.ErrRecoveryRequired) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "reopen required") || strings.Contains(msg, "collectionwal: recovery required")
}

// ConservativeStopWords filters only ultra-high-frequency English glue words
// while preserving single letters and scientific/code tokens (e.g. a, e, s, h,
// x, z, e0, e1, sb18, no, not, in, on, or, and).
var ConservativeStopWords = []string{
	"the", "of", "to", "is", "are", "was", "were", "be", "been", "being",
	"this", "that", "these", "those", "for", "with", "from", "by", "as",
	"at", "it", "its", "an", "have", "has", "had", "will", "would",
}

type repoVectorPolicyStamp struct {
	liveDocs    uint64
	manifestGen uint64
}

type colHygieneStamp struct {
	manifestGen       uint64
	mutationParts     uint64
	baseGraphGen      uint64
	colSegmentFiles   int
	unmergeableAtGen  uint64
	baseGraphGenKnown bool
	nsDirs            [8]storageHygieneDirStat
	nsDirsValid       bool
}

type contextMutex struct {
	once sync.Once
	ch   chan struct{}
}

func (m *contextMutex) init() {
	m.once.Do(func() {
		m.ch = make(chan struct{}, 1)
	})
}

func (m *contextMutex) Lock() {
	m.init()
	m.ch <- struct{}{}
}

func (m *contextMutex) LockContext(ctx context.Context) bool {
	m.init()
	if ctx == nil {
		m.ch <- struct{}{}
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	select {
	case m.ch <- struct{}{}:
		if ctx.Err() != nil {
			<-m.ch
			return false
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (m *contextMutex) Unlock() {
	<-m.ch
}

// Store owns the TreeDB database handle, collection handles, and optional
// embedder for one repository.
type Store struct {
	cfg                config.Config
	aliases            atomic.Pointer[[]string]
	readOnly           bool
	memoryOnly         bool
	serverMemoryCompat bool
	durabilityProfile  treedb.Profile

	backend       *backenddb.DB
	closeDB       func() error
	closeMu       sync.RWMutex
	closingAtomic atomic.Bool
	closed        bool
	closeCancelMu sync.Mutex
	closeCtx      context.Context
	closeCancel   context.CancelFunc
	manager       *collections.CollectionManager

	// Optional test seam for gcColumnAssetsWithRetry; nil in production.
	columnAssetGCFn func(ctx context.Context, col *collections.Collection, opts collections.ColumnAssetGCOptions) (collections.ColumnAssetGCStats, error)
	embedder        embedding.Embedder
	embMu           sync.Mutex
	queryEmbedder   embedding.Embedder
	queryEmbOnce    sync.Once
	queryEmbSem     chan struct{}
	placeholderVec  []float32

	syncStateMu                 sync.RWMutex
	syncStateGen                uint64
	syncStateCache              map[string]SyncStateRecord
	syncStateLoaded             map[string]bool
	syncStatePersistedAt        map[string]time.Time
	codeGraphMu                 sync.RWMutex
	reachBuildMu                sync.Mutex
	nativeReachGen              atomic.Uint64
	reachDirtyBaseValid         bool
	reachDirtyOverflow          bool
	reachDirtyCap               int
	reachDirtyCallees           map[string]struct{}
	reachFullRebuildRowsWritten atomic.Int64
	reachFullRebuildRowsSkipped atomic.Int64
	reachFullRebuildRowsDeleted atomic.Int64
	maintainMu                  contextMutex
	recallRepairMu              sync.Mutex
	recallRepairFlights         map[*collections.Collection]*recallVectorRepairFlight
	recallRepairStates          map[*collections.Collection]*recallVectorHealState
	recallRepairHook            atomic.Pointer[func(context.Context)]
	recallRebuildCount          atomic.Uint64
	leafPackUnsupported         atomic.Bool
	repoVectorHealthy           atomic.Pointer[repoVectorPolicyStamp]
	hygieneStampMu              sync.RWMutex
	colHygieneHealthy           map[*collections.Collection]colHygieneStamp
	cleanColAssetRootValid      bool
	cleanColAssetRootStat       storageHygieneDirStat
	hygieneMemoMu               sync.Mutex
	hygieneMemo                 *storageHygieneMemoEntry
	hygieneMemoGen              atomic.Uint64
	hygieneMemoMaxAgeNs         atomic.Int64
	hygieneCacheHits            atomic.Uint64
	hygieneFullScans            atomic.Uint64
	hygieneGCDryRuns            atomic.Uint64

	RepoChunks    *collections.Collection
	RepoSymbols   *collections.Collection
	RepoEdges     *collections.Collection
	CodeGraphAdj  *collections.Collection
	RepoFilesMeta *collections.Collection
	DocOutlines   *collections.Collection
	DocEdges      *collections.Collection
	GHItems       *collections.Collection
	GHComments    *collections.Collection
	AgentMemories *collections.Collection
	MemoryEdges   *collections.Collection
	Facts         *collections.Collection
	FactsMeta     *collections.Collection
	SyncState     *collections.Collection

	// Immutable snapshots populated once during Open/ensureCollections so
	// concurrent searches never race with collection metadata updates during writes.
	textAnalyzers     map[*collections.Collection]TextAnalyzerSpec
	colNames          map[*collections.Collection]string
	hasSMTrigramIndex bool
}

// TextAnalyzerSpec holds a collection's immutable lexical analyzer configuration.
type TextAnalyzerSpec struct {
	Analyzer collections.TextAnalyzer
	Options  *collections.TextAnalyzerOptions
}

// SyncStateRecord persists repo or GitHub sync watermarks inside sync_state.
type SyncStateRecord struct {
	SchemaVersion          int       `json:"schema_version,omitempty"`
	GitHubRepo             string    `json:"github_repo,omitempty"`
	RepoDir                string    `json:"repo_dir,omitempty"`
	SourceKind             string    `json:"source_kind,omitempty"`
	HeadSHA                string    `json:"head_sha,omitempty"`
	WorkingTreeClean       *bool     `json:"working_tree_clean,omitempty"`
	BaseInvalidated        bool      `json:"base_invalidated,omitempty"`
	OldTextDocs            []string  `json:"old_text_docs,omitempty"` // documents whose stored text is older than HeadSHA
	FilesIndexed           int       `json:"files_indexed,omitempty"`
	ChunksIndexed          int       `json:"chunks_indexed,omitempty"`
	SymbolsIndexed         int       `json:"symbols_indexed,omitempty"`
	EdgesIndexed           int       `json:"edges_indexed,omitempty"`
	CaptionAnchorsCount    int       `json:"caption_anchors_count,omitempty"`
	CaptionAnchorsCountSet bool      `json:"caption_anchors_count_set,omitempty"`
	EdgesBackfillPending   bool      `json:"edges_backfill_pending,omitempty"`
	FilesSkipped           int       `json:"files_skipped,omitempty"`
	IssuesCount            int       `json:"issues_count,omitempty"`
	PRsCount               int       `json:"prs_count,omitempty"`
	CommentsCount          int       `json:"comments_count,omitempty"`
	LastIssueAt            time.Time `json:"last_issue_at,omitempty"`
	LastPRAt               time.Time `json:"last_pr_at,omitempty"`
	LastIssueObservedAt    time.Time `json:"last_issue_observed_at,omitempty"`
	LastPRObservedAt       time.Time `json:"last_pr_observed_at,omitempty"`
	LastPRProbeFingerprint string    `json:"last_pr_probe_fingerprint,omitempty"`
	SyncedAt               time.Time `json:"synced_at,omitempty"`
	EmbedProvider          string    `json:"embed_provider,omitempty"`
	EmbedModel             string    `json:"embed_model,omitempty"`
	EmbedDims              int       `json:"embed_dims,omitempty"`
	EmbedFingerprint       string    `json:"embed_fingerprint,omitempty"`
	BotConfigFingerprint   string    `json:"bot_config_fingerprint,omitempty"`
	ChunkConfigFingerprint string    `json:"chunk_config_fingerprint,omitempty"`
}

// MatchesEmbedding reports whether this persisted sync record was indexed with
// an embedding configuration compatible with e.
func (r SyncStateRecord) MatchesEmbedding(e config.EmbeddingConfig) bool {
	if !e.Enabled() {
		return true
	}
	if r.EmbedFingerprint != "" {
		return e.MatchesFingerprint(r.EmbedFingerprint)
	}
	if !strings.EqualFold(strings.TrimSpace(r.EmbedProvider), strings.TrimSpace(e.Provider)) || r.EmbedDims != e.Dimensions {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(e.Provider), "hashing") {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(e.Provider), "managed_llama") {
		return strings.TrimSpace(r.EmbedModel) == strings.TrimSpace(e.Model)
	}
	return config.CanonicalModelSlug(r.EmbedModel) == e.CanonicalModelSlug()
}

type openOptions struct {
	ReadOnly              bool
	BulkSync              bool
	BackgroundIndexVacuum bool
	MemoryOnly            bool
	LowMemoryCache        bool
	ColdCache             bool
	ServerMemoryCompat    bool
	NotifyError           func(error)
	RemoteSegments        []treedb.RemoteValueLogSegment
	RemoteColumnAssets    []treedb.RemoteColumnAsset
}

// DaemonOpenOptions configures optional per-store caching and background error
// reporting when opening a Store in long-lived daemon mode.
type DaemonOpenOptions struct {
	// ColdCache lowers default native TreeDB read/frame caches for unpinned or
	// infrequently accessed repositories when explicit cache overrides are unset
	// in config.Config.
	ColdCache bool
	// NotifyError receives asynchronous TreeDB background errors (such as
	// emergency leaf GC fallback timeouts). When nil, OpenForDaemonWithOptions
	// logs them via standard log.Printf.
	NotifyError func(error)
}

func applyStoreCacheOptions(opts *treedb.Options, cfg config.Config, bulkSync, lowMemoryCache, coldCache bool) {
	if bulkSync {
		opts.LeafPageReadCacheEntries = DefaultLeafPageReadCacheEntries
		opts.ValueLog.GroupedFrameCacheEntries = 512
		opts.ValueLog.GroupedFrameCacheMaxBytes = DefaultGroupedFrameCacheMaxBytes
	} else if coldCache {
		opts.LeafPageReadCacheEntries = ColdLeafPageReadCacheEntries
		opts.ValueLog.GroupedFrameCacheEntries = ColdGroupedFrameCacheEntries
		opts.ValueLog.GroupedFrameCacheMaxBytes = ColdGroupedFrameCacheMaxBytes
	} else {
		// Standard RW daemon, RO, and lowMemoryCache opens share the right-sized
		// bounded default (~32 MiB leaf + 16 MiB grouped-frame = ~48 MiB ceiling).
		opts.LeafPageReadCacheEntries = DefaultLeafPageReadCacheEntries
		opts.ValueLog.GroupedFrameCacheEntries = DefaultGroupedFrameCacheEntries
		opts.ValueLog.GroupedFrameCacheMaxBytes = DefaultGroupedFrameCacheMaxBytes
	}
	if cfg.LeafPageReadCacheEntries != 0 {
		opts.LeafPageReadCacheEntries = cfg.LeafPageReadCacheEntries
	}
	if cfg.GroupedFrameCacheEntries != 0 {
		opts.ValueLog.GroupedFrameCacheEntries = cfg.GroupedFrameCacheEntries
	}
	if cfg.GroupedFrameCacheMaxBytes != 0 {
		opts.ValueLog.GroupedFrameCacheMaxBytes = cfg.GroupedFrameCacheMaxBytes
	}
}

func wrapNotifyError(dbDir string, fn func(error), defaultToLog bool) func(error) {
	if fn != nil {
		return func(err error) {
			if err != nil {
				fn(err)
			}
		}
	}
	if !defaultToLog {
		return nil
	}
	return func(err error) {
		if err != nil {
			log.Printf("[store] treedb background error (%s): %v", dbDir, err)
		}
	}
}

func buildRWTreeDBOptions(profile treedb.Profile, dbDir string, bulkSync, backgroundIndexVacuum, lowMemoryCache bool) treedb.Options {
	opts := treedb.OptionsForSemantic(profile, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	if bulkSync {
		// One-shot bulk sync: disable background storage compaction and index
		// vacuuming so finite jobs run compaction deterministically via explicit
		// Maintain() -> CompactStorage, and bound read/frame cache memory.
		opts.BackgroundIndexVacuumInterval = -1
		opts.BackgroundStorageCompactionInterval = -1
	} else if !backgroundIndexVacuum {
		// Keep one-shot Open(cfg, false) callers (CLI/snapshot/import/tests)
		// out of background index vacuuming so finite jobs stay deterministic.
		opts.BackgroundIndexVacuumInterval = -1
	}
	applyStoreCacheOptions(&opts, config.Config{}, bulkSync, lowMemoryCache, false)
	return opts
}

// Open opens (or initializes) the TreeDB store for cfg.
func Open(cfg config.Config, readOnly bool) (*Store, error) {
	return openWithOptions(cfg, openOptions{ReadOnly: readOnly})
}

// OpenForMemory opens (or initializes) a lean memory-only TreeDB store with
// right-sized caches and only the agent_memories and memory_edges collections.
// When serverMemoryCompat is true, fresh agent_memories collections use the
// lean server-memory compat index schema (namespace + sm_trigrams).
func OpenForMemory(cfg config.Config, readOnly bool, serverMemoryCompat bool) (*Store, error) {
	return openWithOptions(cfg, openOptions{
		ReadOnly:              readOnly,
		BackgroundIndexVacuum: !readOnly,
		MemoryOnly:            true,
		LowMemoryCache:        true,
		ServerMemoryCompat:    serverMemoryCompat,
	})
}

// OpenForDaemon opens (or initializes) the TreeDB store in long-lived daemon
// read-write serving mode with conservative background index vacuuming enabled.
func OpenForDaemon(cfg config.Config) (*Store, error) {
	return OpenForDaemonWithOptions(cfg, DaemonOpenOptions{})
}

// OpenForDaemonWithOptions opens (or initializes) the TreeDB store in
// long-lived daemon read-write serving mode with optional cold-repo cache
// sizing and background error notification logging.
func OpenForDaemonWithOptions(cfg config.Config, opts DaemonOpenOptions) (*Store, error) {
	return openWithOptions(cfg, openOptions{
		BackgroundIndexVacuum: true,
		ColdCache:             opts.ColdCache,
		NotifyError:           opts.NotifyError,
	})
}

// OpenReadOnlyWithRemoteSegments opens the TreeDB store in read-only mode using
// caller-supplied remote value-log and leaf-log segments (e.g. HTTP Range
// readers) so only index.db and small metadata files are required on local disk.
func OpenReadOnlyWithRemoteSegments(cfg config.Config, remoteSegments []treedb.RemoteValueLogSegment) (*Store, error) {
	return OpenReadOnlyWithRemoteAssets(cfg, remoteSegments, nil)
}

// OpenReadOnlyWithRemoteAssets opens the TreeDB store in read-only mode using
// caller-supplied remote value-log/leaf-log segments and remote column_assets/
// files (e.g. HTTP Range readers) so only index.db and small metadata files are
// required on local disk.
func OpenReadOnlyWithRemoteAssets(cfg config.Config, remoteSegments []treedb.RemoteValueLogSegment, remoteColumnAssets []treedb.RemoteColumnAsset) (*Store, error) {
	return openWithOptions(cfg, openOptions{
		ReadOnly:           true,
		RemoteSegments:     remoteSegments,
		RemoteColumnAssets: remoteColumnAssets,
	})
}

// OpenForSync opens (or initializes) the TreeDB store in read-write mode with
// bounded memtable and read-cache footprints tuned for bulk one-shot syncs.
func OpenForSync(cfg config.Config) (*Store, error) {
	return openWithOptions(cfg, openOptions{BulkSync: true})
}

func openWithOptions(cfg config.Config, openOpts openOptions) (*Store, error) {
	readOnly := openOpts.ReadOnly
	if err := cfg.Embedding.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.ValidateDurabilityProfile(); err != nil {
		return nil, err
	}
	dbDir := cfg.DBDir()
	if !readOnly {
		if err := os.MkdirAll(dbDir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	var backend *backenddb.DB
	var closeFn func() error
	var durabilityProfile treedb.Profile
	var err error
	if readOnly {
		opts := treedb.Options{
			Dir:                    dbDir,
			ReadOnly:               true,
			DisableBackgroundPrune: true,
			NotifyError:            wrapNotifyError(dbDir, openOpts.NotifyError, false),
		}
		applyStoreCacheOptions(&opts, cfg, false, openOpts.LowMemoryCache, openOpts.ColdCache)
		if len(openOpts.RemoteSegments) > 0 {
			opts.ValueLog.RemoteSegments = append([]treedb.RemoteValueLogSegment(nil), openOpts.RemoteSegments...)
		}
		if len(openOpts.RemoteColumnAssets) > 0 {
			opts.RemoteColumnAssets = append([]treedb.RemoteColumnAsset(nil), openOpts.RemoteColumnAssets...)
		}
		backend, closeFn, err = treedb.OpenBackendWithCachedLeafLog(opts)
		if err != nil {
			return nil, fmt.Errorf("open treedb read-only %q: %w", dbDir, err)
		}
	} else {
		// Open via the top-level TreeDB wrapper so value-log and leaf-log appenders
		// are wired (compressing outer B+tree leaves in leaf_vlog while keeping
		// index.db small with internal B+tree nodes, and storing values > 512 B in
		// value_vlog).
		// - auto (default): uses ProfileCommandWALDurable for new stores and
		//   whenever embeddings are enabled (required by column_store); preserves
		//   persisted ProfileNoWALFast when reopening an existing lexical/memory
		//   store without embeddings, and uses ProfileNoWALFast for fresh
		//   ES-write lexical stores until scalar/range catalog index mutations
		//   are supported under command_wal_v2 (tree-db/treedb#860).
		// - command_wal_durable: forces WAL-on ProfileCommandWALDurable.
		// - no_wal_fast: forces ProfileNoWALFast (fails closed if embeddings are
		//   enabled or if reopening a persisted ProfileCommandWALDurable store).
		// MaintainTextIndexes runs uniformly across both durability profiles.
		persisted, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile(dbDir)
		if err != nil {
			return nil, fmt.Errorf("load persisted durability profile %q: %w", dbDir, err)
		}
		var profile treedb.Profile
		switch cfg.EffectiveDurabilityProfile() {
		case config.DurabilityProfileCommandWALDurable:
			profile = treedb.ProfileCommandWALDurable
		case config.DurabilityProfileNoWALFast:
			if hasPersisted && string(persisted) == string(treedb.ProfileCommandWALDurable) {
				return nil, fmt.Errorf("open treedb %q: cannot open persisted %s store with explicit durability_profile=%q", dbDir, persisted, config.DurabilityProfileNoWALFast)
			}
			profile = treedb.ProfileNoWALFast
		default:
			profile = treedb.ProfileCommandWALDurable
			if !cfg.Embedding.Enabled() && hasPersisted && string(persisted) == string(treedb.ProfileNoWALFast) {
				profile = treedb.ProfileNoWALFast
			} else if !hasPersisted && !cfg.Embedding.Enabled() && cfg.EnableESCompat && cfg.EnableESWrite {
				// Dynamic ES scalar/range catalog indexes (PUT /_mapping -> CreateIndex)
				// are rejected under command_wal_v2 until tree-db/treedb#860 lands.
				profile = treedb.ProfileNoWALFast
			}
		}
		durabilityProfile = profile
		opts := buildRWTreeDBOptions(profile, dbDir, openOpts.BulkSync, openOpts.BackgroundIndexVacuum, openOpts.LowMemoryCache)
		applyStoreCacheOptions(&opts, cfg, openOpts.BulkSync, openOpts.LowMemoryCache, openOpts.ColdCache)
		opts.NotifyError = wrapNotifyError(dbDir, openOpts.NotifyError, openOpts.BackgroundIndexVacuum)
		backend, closeFn, err = treedb.OpenBackendWithCachedLeafLog(opts)
		if err != nil {
			return nil, fmt.Errorf("open treedb %q: %w", dbDir, err)
		}
	}

	cfg.Aliases = append([]string(nil), cfg.Aliases...)
	mgr := collections.NewCollectionManager(backend)
	s := &Store{
		cfg:                  cfg,
		readOnly:             readOnly,
		memoryOnly:           openOpts.MemoryOnly,
		serverMemoryCompat:   openOpts.ServerMemoryCompat,
		durabilityProfile:    durabilityProfile,
		backend:              backend,
		closeDB:              closeFn,
		manager:              mgr,
		syncStateCache:       make(map[string]SyncStateRecord, 2),
		syncStateLoaded:      make(map[string]bool, 2),
		syncStatePersistedAt: make(map[string]time.Time, 2),
		colHygieneHealthy:    make(map[*collections.Collection]colHygieneStamp, 4),
	}
	if len(cfg.Aliases) > 0 {
		cp := append([]string(nil), cfg.Aliases...)
		s.aliases.Store(&cp)
	}

	if cfg.Embedding.Enabled() {
		emb, qEmb, err := buildStoreEmbedders(cfg.Embedding)
		if err != nil {
			_ = s.Close()
			return nil, err
		}
		s.embedder = emb
		s.queryEmbedder = qEmb
		ph := make([]float32, cfg.Embedding.Dimensions)
		ph[0] = 1.0
		s.placeholderVec = ph

		if !readOnly {
			effectiveMaxTokens := effectiveEmbedderMaxTokens(cfg.Embedding.MaxContextTokens, s.embedder)
			if effectiveMaxTokens > 0 {
				chunkSize := cfg.ChunkSizeRunes
				if chunkSize <= 0 {
					chunkSize = 3000
				}
				if err := embedding.ValidateChunkSizeForEmbedder(chunkSize, s.embedder, embedding.ContextBudgetOptions{
					MaxContextTokens:   effectiveMaxTokens,
					MinRunesPerToken:   2.5,
					HeaderReserveRunes: 256,
				}); err != nil {
					_ = s.Close()
					return nil, fmt.Errorf("store: chunk size %d runes exceeds embedder context window: %w (reduce --chunk-size or adjust --embed-max-tokens)", chunkSize, err)
				}
			}
		}
	}

	if err := s.ensureCollections(); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Config() config.Config {
	cfg := s.cfg
	if p := s.aliases.Load(); p != nil {
		cfg.Aliases = append([]string(nil), (*p)...)
	}
	return cfg
}

// DBDir returns the physical TreeDB storage directory (<data_dir>/treedb),
// excluding sibling directories such as gh-cache/.
func (s *Store) DBDir() string {
	if s == nil {
		return ""
	}
	return s.cfg.DBDir()
}

// DirInfo returns the open-time os.FileInfo of the backing TreeDB directory.
func (s *Store) DirInfo() os.FileInfo {
	if s == nil {
		return nil
	}
	s.closeMu.RLock()
	b := s.backend
	closed := s.closed
	s.closeMu.RUnlock()
	if closed || b == nil {
		return nil
	}
	return b.DirInfo()
}

// SetAliases atomically updates the configured repository aliases visible via
// Config() so aliases added after mount take effect for subsequent operations
// such as alias-aware GitHub repo-rename migration.
func (s *Store) SetAliases(aliases []string) {
	if s == nil {
		return
	}
	cp := append([]string(nil), aliases...)
	s.aliases.Store(&cp)
}
func (s *Store) ReadOnly() bool                          { return s.readOnly }
func (s *Store) DurabilityProfile() treedb.Profile       { return s.durabilityProfile }
func (s *Store) HasSMTrigramIndex() bool                 { return s != nil && s.hasSMTrigramIndex }
func (s *Store) HasEmbedder() bool                       { return s.embedder != nil && s.queryEmbedder != nil }
func (s *Store) QueryPrefix() string                     { return s.cfg.Embedding.QueryPrefix }
func (s *Store) Manager() *collections.CollectionManager { return s.manager }

// HasMemoryVectors reports whether agent_memories has both an active embedder
// and the ColumnStore + VectorIndex schema required for hybrid/vector recall.
func (s *Store) HasMemoryVectors() bool {
	if s == nil || !s.HasEmbedder() || s.AgentMemories == nil {
		return false
	}
	meta := s.AgentMemories.Meta()
	if meta.Options.ColumnStore == nil || !meta.Options.ColumnStore.Enabled {
		return false
	}
	for _, vi := range meta.VectorIndexes {
		if vi.Name == VectorIndexName && vi.Dimensions == s.cfg.Embedding.Dimensions {
			return true
		}
	}
	return false
}

// CountOversizedEmbedTexts checks each prepared embedding text (which already
// includes contextual headers) against the embedder's context window using
// HeaderReserveRunes=0 and returns how many texts exceed the conservative budget.
func (s *Store) CountOversizedEmbedTexts(texts [][]byte) int {
	if s == nil || !s.HasEmbedder() || len(texts) == 0 {
		return 0
	}
	maxTokens := effectiveEmbedderMaxTokens(s.cfg.Embedding.MaxContextTokens, s.embedder)
	if maxTokens <= 0 {
		return 0
	}
	opts := embedding.ContextBudgetOptions{
		MaxContextTokens:   maxTokens,
		MinRunesPerToken:   2.5,
		HeaderReserveRunes: 0,
	}
	oversized := 0
	for i := range texts {
		if err := embedding.ValidateTextsForContextWindow(texts[i:i+1], s.embedder, opts); err != nil {
			oversized++
		}
	}
	return oversized
}

// EmbedTexts embeds a batch of texts using the bulk-ingest TreeDB embedder.
// If the embedder rejects a batch due to an oversized input (e.g. llama-server
// physical batch size or context-window limit), EmbedTexts isolates the
// offending item(s) via bisection, progressively truncates on UTF-8 rune
// boundaries, and falls back to a placeholder vector with a warning rather than
// aborting the entire sync.
func (s *Store) EmbedTexts(ctx context.Context, texts [][]byte) ([][]float32, error) {
	if s.embedder == nil {
		return nil, errors.New("store: embeddings are not configured")
	}
	s.embMu.Lock()
	defer s.embMu.Unlock()
	return s.embedTextsLocked(ctx, texts)
}

func (s *Store) acquireQueryEmbedSlot(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.queryEmbOnce.Do(func() {
		s.queryEmbSem = make(chan struct{}, 1)
	})
	select {
	case s.queryEmbSem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.queryEmbSem
			return nil, err
		}
		return func() { <-s.queryEmbSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Store) expectedQueryEmbedDims() int {
	if s.cfg.Embedding.Dimensions > 0 {
		return s.cfg.Embedding.Dimensions
	}
	if s.queryEmbedder != nil {
		return s.queryEmbedder.Dimensions()
	}
	return 0
}

func (s *Store) validateQueryEmbedVector(vec []float32, wantDims int) error {
	if len(vec) == 0 {
		return errors.New("store: query embedder returned empty vector")
	}
	if wantDims > 0 && len(vec) != wantDims {
		return fmt.Errorf("store: query embedder returned vector dim %d, want %d", len(vec), wantDims)
	}
	return nil
}

// EmbedQuery embeds a single search query using the dedicated query embedder so
// live searches never block behind bulk ingest EmbedTexts calls.
func (s *Store) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	if s == nil || s.queryEmbedder == nil {
		return nil, errors.New("store: embeddings are not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fp := s.cfg.Embedding.Fingerprint()
	if cached, ok := defaultQueryEmbedCache.Get(fp, text); ok {
		return cached, nil
	}
	release, err := s.acquireQueryEmbedSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if cached, ok := defaultQueryEmbedCache.Get(fp, text); ok {
		return cached, nil
	}
	vecs, err := s.queryEmbedder.EmbedBatch(ctx, [][]byte{[]byte(text)})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, fmt.Errorf("store: query embedder returned %d vectors, want 1", len(vecs))
	}
	if err := s.validateQueryEmbedVector(vecs[0], s.expectedQueryEmbedDims()); err != nil {
		return nil, err
	}
	defaultQueryEmbedCache.Put(fp, text, vecs[0])
	return vecs[0], nil
}

// EmbedQueryBatch embeds a batch of query texts using the dedicated query
// embedder and bounded defaultQueryEmbedCache. All cache hits are served
// without waiting on the query-embedder slot; remaining unique cache misses are
// embedded in a single EmbedBatch RPC under a context-aware semaphore with a
// cache double-check.
func (s *Store) EmbedQueryBatch(ctx context.Context, texts []string) ([][]float32, error) {
	if s == nil || s.queryEmbedder == nil {
		return nil, errors.New("store: embeddings are not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(texts) == 0 {
		return nil, nil
	}
	fp := s.cfg.Embedding.Fingerprint()
	out := make([][]float32, len(texts))
	var missIdx []int
	for i, text := range texts {
		if cached, ok := defaultQueryEmbedCache.Get(fp, text); ok {
			out[i] = cached
			continue
		}
		missIdx = append(missIdx, i)
	}
	if len(missIdx) == 0 {
		return out, nil
	}

	release, err := s.acquireQueryEmbedSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	uniqueMissIdx := make(map[string][]int, len(missIdx))
	uniqueTexts := make([]string, 0, len(missIdx))
	missBytes := make([][]byte, 0, len(missIdx))
	for _, idx := range missIdx {
		text := texts[idx]
		if existing, dup := uniqueMissIdx[text]; dup {
			uniqueMissIdx[text] = append(existing, idx)
			continue
		}
		if cached, ok := defaultQueryEmbedCache.Get(fp, text); ok {
			out[idx] = cached
			continue
		}
		uniqueMissIdx[text] = []int{idx}
		uniqueTexts = append(uniqueTexts, text)
		missBytes = append(missBytes, []byte(text))
	}
	if len(missBytes) == 0 {
		return out, nil
	}

	vecs, err := s.queryEmbedder.EmbedBatch(ctx, missBytes)
	if err != nil {
		return nil, err
	}
	if len(vecs) != len(uniqueTexts) {
		return nil, fmt.Errorf("store: query embedder returned %d vectors, want %d", len(vecs), len(uniqueTexts))
	}
	wantDims := s.expectedQueryEmbedDims()
	for j := range uniqueTexts {
		if err := s.validateQueryEmbedVector(vecs[j], wantDims); err != nil {
			return nil, err
		}
	}
	for j, text := range uniqueTexts {
		vec := vecs[j]
		defaultQueryEmbedCache.Put(fp, text, vec)
		for k, idx := range uniqueMissIdx[text] {
			if k == 0 {
				out[idx] = vec
				continue
			}
			cloned := make([]float32, len(vec))
			copy(cloned, vec)
			out[idx] = cloned
		}
	}
	return out, nil
}

// WarmupVectorIndex runs one lightweight vector search probe on RepoChunks so
// TreeDB's quantized/packed vector assets and OS page cache are warm before the
// first agent query arrives.
func (s *Store) WarmupVectorIndex(ctx context.Context) error {
	if s == nil || !s.HasEmbedder() || s.RepoChunks == nil || s.cfg.Embedding.Dimensions <= 0 {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err := s.VerifyEmbeddingForScope("repo"); err != nil {
		return nil
	}
	ts, tsErr := s.RepoChunks.TextIndexStatus(TextIndexName)
	if tsErr != nil || !ts.Ready || ts.FailClosed || ts.LiveDocuments == 0 {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	q := make([]float32, s.cfg.Embedding.Dimensions)
	q[0] = 1.0
	opts := collections.VectorIndexSearchOptions{
		IndexName: VectorIndexName,
		Query:     q,
		TopK:      1,
		EfSearch:  16,
		StatsMode: collections.VectorIndexSearchStatsModeProduction,
	}
	if s.cfg.Embedding.EffectiveVectorMode() == config.VectorModeQuantizedRerank {
		opts.QueryMode = collections.VectorIndexQueryModeQuantizedRerank
		opts.QuantizedIndexName = VectorQuantizedIndexName
		opts.QuantizedRerankCandidates = 4
	}
	var buf collections.VectorIndexSearchBuffer
	defer buf.Reset()
	_, err := s.RepoChunks.SearchVectorIndexWithBuffer(opts, &buf)
	if errors.Is(err, collections.ErrVectorIndexSearchUnavailable) {
		return nil
	}
	return err
}

// InsertBatchWithVectors writes a batch of non-vector retained JSON documents
// (and aligned float32 vectors when embeddings are enabled) to col.
func (s *Store) InsertBatchWithVectors(col *collections.Collection, ids, retainedDocs [][]byte, vecs [][]float32) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) != len(retainedDocs) {
		return fmt.Errorf("store: InsertBatchWithVectors id/doc count mismatch (%d vs %d)", len(ids), len(retainedDocs))
	}
	if !s.HasEmbedder() {
		if col != nil && col == s.RepoChunks {
			s.InvalidateRepoVectorPolicyCache()
		}
		_, err := doccodec.InsertBatchJSON(col, ids, retainedDocs)
		return err
	}
	if col != nil && col == s.RepoChunks {
		s.InvalidateRepoVectorPolicyCache()
	}
	if len(vecs) == 0 {
		// Lexical-first Stage 1 on a vector-enabled ColumnStore collection:
		// supply a shared L2-normalized unit-axis placeholder vector per row.
		// Searches never touch the vector index while EmbeddingPending(scope) is true,
		// and Stage 2 GPU backfill replaces all rows with real embeddings + ColumnAssetGC.
		vecs = make([][]float32, len(ids))
		for i := range vecs {
			vecs[i] = s.placeholderVec
		}
	} else if len(vecs) != len(ids) {
		return fmt.Errorf("store: InsertBatchWithVectors vector count mismatch (%d vs %d)", len(vecs), len(ids))
	}
	docs := retainedDocs
	if doccodec.IsTemplateV1(col) {
		docs = make([][]byte, len(retainedDocs))
		for i, raw := range retainedDocs {
			enc, err := collections.EncodeTemplateV1DocumentJSON(raw)
			if err != nil {
				return fmt.Errorf("store: encode template-v1 doc %d: %w", i, err)
			}
			docs[i] = enc
		}
	}
	_, _, err := col.InsertBatchWithStatsValidatedFloat32Projection(
		ids,
		docs,
		"embedding",
		collections.VectorMetricCosine,
		vecs,
		docs,
	)
	return err
}

func (s *Store) backgroundRepairContext() context.Context {
	s.closeCancelMu.Lock()
	defer s.closeCancelMu.Unlock()
	if s.closingAtomic.Load() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	if s.closeCtx == nil {
		s.closeCtx, s.closeCancel = context.WithCancel(context.Background())
	}
	return s.closeCtx
}

func (s *Store) cancelBackgroundRepairContext() {
	s.closeCancelMu.Lock()
	cancel := s.closeCancel
	s.closeCancel = nil
	s.closeCancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close flushes, closes the collection manager, and cleanly closes TreeDB.
// Close is idempotent and safe to call more than once.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closingAtomic.Store(true)
	s.cancelBackgroundRepairContext()
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.InvalidateStorageHygieneCache()

	var errs []error
	if s.manager != nil {
		if !s.readOnly {
			if err := s.manager.FlushAll(); err != nil {
				errs = append(errs, err)
			}
		}
		if err := s.manager.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.closeDB != nil {
		if err := s.closeDB(); err != nil {
			errs = append(errs, err)
		}
	}
	if c, ok := s.embedder.(io.Closer); ok {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.queryEmbedder != nil && s.queryEmbedder != s.embedder {
		if c, ok := s.queryEmbedder.(io.Closer); ok {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// SyncDurable ensures crash durability for pending collection writes:
// under ProfileCommandWALDurable it commits a fast WAL sync barrier via
// SyncForStandaloneWriteConcern (which syncs the native command WAL directly
// without forcing a full FlushAll + checkpoint), while under ProfileNoWALFast
// it flushes all collections and runs a TreeDB backend Checkpoint.
func (s *Store) SyncDurable() error {
	if s == nil {
		return nil
	}
	defer s.InvalidateStorageHygieneCache()
	if s.readOnly {
		return nil
	}
	if s.durabilityProfile == treedb.ProfileCommandWALDurable {
		_, err := s.manager.SyncForStandaloneWriteConcern()
		return err
	}
	if err := s.manager.FlushAll(); err != nil {
		return err
	}
	if s.backend != nil {
		if err := s.backend.Checkpoint(); err != nil {
			return err
		}
	}
	return nil
}

func defaultStorageCompactionOptions() collections.CompactStorageOptions {
	return collections.CompactStorageOptions{
		Mode:                               backenddb.CompactStorageFull,
		LeafPackForce:                      false,
		LeafPackMinExpectedReclaimBytes:    64 << 10,
		LeafPackMinExpectedReclaimRatioPPM: 250_000,
	}
}

func compactStorageHasUnsupportedLeafPack(phases []backenddb.CompactStoragePhaseStats) bool {
	for _, p := range phases {
		if (strings.HasPrefix(p.Name, "leaf-generation-pack") || strings.HasPrefix(p.Name, "settle-leaf-generation-pack")) &&
			p.Status == backenddb.CompactStoragePhaseStatusUnsupported {
			return true
		}
	}
	return false
}

// settleRetiringLeafGenerations converges the alternate durable fallback root
// slot and physically reclaims any leaf_vlog generations left in state="retiring"
// after CompactStorage packs outer leaves post-vacuum.
func (s *Store) settleRetiringLeafGenerations(ctx context.Context, storage *backenddb.CompactStorageStats) error {
	if s == nil || s.backend == nil || storage == nil {
		return nil
	}
	if compactStorageHasUnsupportedLeafPack(storage.Phases) {
		s.leafPackUnsupported.Store(true)
	}
	if storage.RemainingDebt.LeafGCGenerations == 0 &&
		storage.RemainingDebt.LeafGCBytes == 0 &&
		storage.LeafGenerationGC.GenerationsRetiring == 0 {
		return nil
	}
	const maxAttempts = 4
	var (
		gcStats backenddb.LeafGenerationGCStats
		err     error
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		gcStats, err = s.backend.LeafGenerationGC(ctx, backenddb.LeafGenerationGCOptions{
			ConvergeFallback:           true,
			DetachSealedCurrentWriters: true,
		})
		if err == nil {
			break
		}
		if !isRetryableMaintainError(err) {
			return fmt.Errorf("settle retiring leaf generations: %w", err)
		}
		if attempt+1 == maxAttempts {
			// Concurrent writers or auto-maintenance kept advancing the
			// recoverable root set; defer physical leaf-generation GC cleanly
			// instead of failing Maintain/CompactStorage.
			return nil
		}
		if waitErr := waitRetryBackoff(ctx, attempt); waitErr != nil {
			return waitErr
		}
	}
	storage.LeafGenerationGC.GenerationsRetiring = gcStats.GenerationsRetiring
	storage.LeafGenerationGC.GenerationsDeleted += gcStats.GenerationsDeleted
	storage.LeafGenerationGC.FilesDeleted += gcStats.FilesDeleted
	storage.LeafGenerationGC.BytesDeleted += gcStats.BytesDeleted
	if gcStats.GenerationsRetiring == 0 {
		storage.RemainingDebt.LeafGCGenerations = 0
		storage.RemainingDebt.LeafGCBytes = 0
	}
	return nil
}

// CompactStorage flushes all pending collection writes and runs TreeDB storage
// compaction (reclaiming dead COW leaf_vlog/value_vlog segments, coalescing
// fragmented typed-storage parts, and vacuuming index.db slack) without
// running text-v2 logical rewrites.
func (s *Store) CompactStorage(ctx context.Context) error {
	defer s.InvalidateStorageHygieneCache()
	if s.readOnly {
		return errors.New("store: cannot compact read-only store")
	}
	if err := s.manager.FlushAll(); err != nil {
		return err
	}
	res, err := s.manager.CompactStorage(ctx, defaultStorageCompactionOptions())
	if err != nil {
		return err
	}
	return s.settleRetiringLeafGenerations(ctx, &res.Storage)
}

// Maintain runs TreeDB text-v2 logical rewrite (sealing posting blocks for
// optimal Block-Max WAND pruning + purging tombstones), debt-driven storage
// compaction (including typed-storage coalescing and index.db online vacuum),
// and delta-gated vector index maintenance.
func (s *Store) Maintain(ctx context.Context, force bool, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
	defer s.InvalidateStorageHygieneCache()
	if s.readOnly {
		return collections.TextIndexMaintenanceManagerStats{}, errors.New("store: cannot maintain read-only store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return collections.TextIndexMaintenanceManagerStats{}, err
	}
	if !s.maintainMu.LockContext(ctx) {
		return collections.TextIndexMaintenanceManagerStats{}, ctx.Err()
	}
	defer s.maintainMu.Unlock()
	stats, err := runMaintainRetryLoop(ctx, func(ctx context.Context) (collections.TextIndexMaintenanceManagerStats, error) {
		if flushErr := s.manager.FlushAll(); flushErr != nil {
			return collections.TextIndexMaintenanceManagerStats{}, flushErr
		}
		var policy collections.TextIndexMaintenancePolicy
		if !force {
			policy = collections.TextIndexMaintenancePolicy{
				MinDeletedDocuments:     1,
				MinMicroPostingBlocks:   1,
				MinDeltaPostingBlocks:   1,
				MinStalePostings:        1,
				MinRewritePostingBlocks: 1,
			}
		}
		opts := collections.TextIndexMaintenanceOptions{
			Policy:                            policy,
			Force:                             force,
			RunStorageCompaction:              compact,
			RunStorageCompactionOnStorageDebt: compact,
			StorageCompactionOptions:          defaultStorageCompactionOptions(),
		}
		return s.manager.MaintainTextIndexes(ctx, opts)
	}, nil)
	if err != nil {
		return stats, err
	}
	if stats.StorageCompacted && stats.StorageCompaction != nil {
		if err := s.settleRetiringLeafGenerations(ctx, &stats.StorageCompaction.Storage); err != nil {
			return stats, err
		}
	}
	if s.HasEmbedder() {
		var readyCols []*collections.Collection
		if !s.EmbeddingPending("repo") {
			readyCols = append(readyCols, s.RepoChunks)
		}
		if !s.EmbeddingPending("github") {
			readyCols = append(readyCols, s.GHItems, s.GHComments)
		}
		if s.HasMemoryVectors() {
			readyCols = append(readyCols, s.AgentMemories)
		}
		if len(readyCols) > 0 {
			if err := s.rebuildVectorIndexesContextLocked(ctx, force, compact, nil, readyCols...); err != nil {
				return stats, err
			}
		}
	}
	return stats, nil
}

// Checkpoint flushes all pending collection writes and commits an explicit
// TreeDB backend checkpoint barrier. It rejects nil, closed, or read-only
// stores so callers cannot silently assume a durable checkpoint occurred.
func (s *Store) Checkpoint() error {
	if s == nil {
		return errors.New("store: cannot checkpoint nil store")
	}
	defer s.InvalidateStorageHygieneCache()
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed {
		return errors.New("store: cannot checkpoint closed store")
	}
	if s.readOnly {
		return errors.New("store: cannot checkpoint read-only store")
	}
	if s.manager == nil || s.backend == nil {
		return errors.New("store: cannot checkpoint uninitialized store")
	}
	if err := s.manager.FlushAll(); err != nil {
		return err
	}
	return s.backend.Checkpoint()
}

// PreparePortableSnapshot flushes, maintains/compacts text and vector indexes,
// and executes an explicit TreeDB Checkpoint barrier so both command_wal_durable
// (including lexical-only stores) and no_wal_fast stores have a complete durable
// physical image prior to closing and WAL exclusion.
func (s *Store) PreparePortableSnapshot(ctx context.Context) error {
	if s == nil {
		return errors.New("store: cannot prepare portable snapshot on nil store")
	}
	s.closeMu.RLock()
	closed := s.closed
	readOnly := s.readOnly
	uninitialized := s.manager == nil || s.backend == nil
	s.closeMu.RUnlock()
	if closed {
		return errors.New("store: cannot prepare portable snapshot on closed store")
	}
	if readOnly {
		return errors.New("store: cannot prepare portable snapshot on read-only store")
	}
	if uninitialized {
		return errors.New("store: cannot prepare portable snapshot on uninitialized store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := s.Maintain(ctx, true, true); err != nil {
		return err
	}
	return s.Checkpoint()
}

// TextAnalyzerOptions returns the persisted analyzer options used by all text indexes.
func TextAnalyzerOptions() *collections.TextAnalyzerOptions {
	return &collections.TextAnalyzerOptions{
		Stemmer:   collections.TextStemmerEnglish,
		StopWords: ConservativeStopWords,
	}
}

func smTrigramTextIndexDef() collections.TextIndexDefinition {
	return collections.TextIndexDefinition{
		Name:           SMTrigramTextIndexName,
		Version:        collections.TextIndexVersionV2,
		Analyzer:       collections.TextAnalyzerTrigram,
		StorePositions: false,
		Fields: []collections.TextIndexField{
			{Field: "title", Weight: 1.0},
			{Field: "tags_text", Weight: 1.0},
			{Field: "observations", Weight: 1.0},
		},
	}
}

func smTrigramLegacyBackfillTextIndexDef() collections.TextIndexDefinition {
	return collections.TextIndexDefinition{
		Name:           SMTrigramTextIndexName,
		Version:        collections.TextIndexVersionV2,
		Analyzer:       collections.TextAnalyzerTrigram,
		StorePositions: false,
		Fields: []collections.TextIndexField{
			{Field: "title", Weight: 1.0},
			{Field: "tags_text", Weight: 1.0},
			{Field: "body", Weight: 1.0},
		},
	}
}

func agentMemoriesFullIndexes() []collections.IndexDefinition {
	return []collections.IndexDefinition{
		{Name: "namespace", Field: "namespace", ValueType: collections.IndexValueString},
		{Name: "kind", Field: "kind", ValueType: collections.IndexValueString},
		{Name: "tier", Field: "tier", ValueType: collections.IndexValueString},
		{Name: "verification_status", Field: "verification_status", ValueType: collections.IndexValueString},
		{Name: "tags", Field: "tags", ValueType: collections.IndexValueString},
		{Name: "linked_paths", Field: "linked_paths", ValueType: collections.IndexValueString},
		{Name: "active", Field: "active", ValueType: collections.IndexValueBool},
		{Name: "valid_from", Field: "valid_from", ValueType: collections.IndexValueInt64},
		{Name: "valid_until", Field: "valid_until", ValueType: collections.IndexValueInt64},
		{Name: "updated_at", Field: "updated_at", ValueType: collections.IndexValueInt64},
	}
}

func agentMemoriesLexicalTextIndexDef() collections.TextIndexDefinition {
	return collections.TextIndexDefinition{
		Name:            TextIndexName,
		Version:         collections.TextIndexVersionV2,
		Analyzer:        TextAnalyzer,
		AnalyzerOptions: TextAnalyzerOptions(),
		StorePositions:  true,
		Fields: []collections.TextIndexField{
			{Field: "title", Weight: 3.0},
			{Field: "tags_text", Weight: 2.0},
			{Field: "linked_text", Weight: 1.5},
			{Field: "body", Weight: 1.0},
		},
	}
}

// TextAnalyzerFingerprintFor returns a deterministic fingerprint encoding the
// lexical analyzer, stemmer, and normalized stopword list.
func TextAnalyzerFingerprintFor(analyzer collections.TextAnalyzer, opts *collections.TextAnalyzerOptions) string {
	a := strings.TrimSpace(string(analyzer))
	if a == "" {
		a = string(collections.TextAnalyzerSimple)
	}
	stemmer := ""
	var stops []string
	if opts != nil {
		stemmer = strings.TrimSpace(string(opts.Stemmer))
		if len(opts.StopWords) > 0 {
			stops = make([]string, 0, len(opts.StopWords))
			for _, w := range opts.StopWords {
				if tw := strings.ToLower(strings.TrimSpace(w)); tw != "" {
					stops = append(stops, tw)
				}
			}
			sort.Strings(stops)
			dedup := stops[:0]
			for _, w := range stops {
				if len(dedup) == 0 || dedup[len(dedup)-1] != w {
					dedup = append(dedup, w)
				}
			}
			stops = dedup
		}
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "analyzer=%s\nstemmer=%s\nstopwords_count=%d\n", a, stemmer, len(stops))
	for _, w := range stops {
		_, _ = fmt.Fprintf(h, "sw=%s\n", w)
	}
	return fmt.Sprintf("%s:stem=%s:sw=%d:%s", a, stemmer, len(stops), hex.EncodeToString(h.Sum(nil))[:16])
}

// TextAnalyzerFingerprint returns the deterministic fingerprint for the
// default store TextAnalyzer and TextAnalyzerOptions().
func TextAnalyzerFingerprint() string {
	return TextAnalyzerFingerprintFor(TextAnalyzer, TextAnalyzerOptions())
}

// TextAnalyzerFor returns the immutable persisted text-v2 analyzer and options
// snapshotted when col was opened, avoiding concurrent col.Meta() reads during
// writes while keeping legacy stores consistent across queries, snippets, and phrases.
func (s *Store) TextAnalyzerFor(col *collections.Collection) TextAnalyzerSpec {
	if s != nil && col != nil {
		if spec, ok := s.textAnalyzers[col]; ok {
			return spec
		}
	}
	return TextAnalyzerSpec{
		Analyzer: TextAnalyzer,
		Options:  TextAnalyzerOptions(),
	}
}

// CollectionName returns the immutable collection name snapshotted at Open.
func (s *Store) CollectionName(col *collections.Collection) string {
	if s != nil && col != nil {
		if name, ok := s.colNames[col]; ok {
			return name
		}
	}
	return ""
}

func snapshotCollectionTextAnalyzer(col *collections.Collection) TextAnalyzerSpec {
	if col != nil {
		for _, ti := range col.Meta().TextIndexes {
			if ti.Name == TextIndexName {
				analyzer := ti.Analyzer
				if analyzer == "" {
					analyzer = collections.TextAnalyzerSimple
				}
				var optsCopy *collections.TextAnalyzerOptions
				if ti.AnalyzerOptions != nil {
					cp := *ti.AnalyzerOptions
					if len(ti.AnalyzerOptions.StopWords) > 0 {
						cp.StopWords = append([]string(nil), ti.AnalyzerOptions.StopWords...)
					}
					optsCopy = &cp
				}
				return TextAnalyzerSpec{Analyzer: analyzer, Options: optsCopy}
			}
		}
	}
	return TextAnalyzerSpec{
		Analyzer: TextAnalyzer,
		Options:  TextAnalyzerOptions(),
	}
}

func (s *Store) optionalVectorIndexes() []collections.VectorIndexDefinition {
	if !s.cfg.Embedding.Enabled() {
		return nil
	}
	return []collections.VectorIndexDefinition{{
		Name:                  VectorIndexName,
		Field:                 "embedding",
		Dimensions:            s.cfg.Embedding.Dimensions,
		Metric:                collections.VectorMetricCosine,
		Strategy:              collections.VectorIndexStrategyColumnGraph,
		M:                     24,
		EfConstruction:        200,
		OnlineDeltaMaxVectors: DefaultOnlineDeltaMaxVectors,
		QuantizedIndexes: []collections.QuantizedVectorIndexDefinition{{
			Name:    VectorQuantizedIndexName,
			Codec:   collections.QuantizedVectorCodecScalarU8,
			Version: 1,
			ScalarU8Calibration: &collections.ScalarU8CalibrationConfig{
				Mode:     collections.ScalarU8CalibrationModePerGranuleAlpha,
				Grouping: collections.ScalarU8CalibrationGroupingStorageLayoutGranule,
				AlphaPolicy: collections.ScalarU8AlphaPolicy{
					Name:        collections.ScalarU8AlphaPolicyAbsQuantile,
					QuantilePPM: collections.ScalarU8AlphaPolicyAbsQuantilePPM999,
				},
			},
		}},
	}}
}

func (s *Store) optionalColumnStore() *collections.ColumnStoreConfig {
	if !s.cfg.Embedding.Enabled() {
		return nil
	}
	return &collections.ColumnStoreConfig{
		Enabled:                 true,
		RetainedPayload:         collections.ColumnRetainedPayloadNonColumn,
		RetainedPayloadEncoding: collections.ColumnRetainedPayloadEncodingTemplateV1,
		Columns: []collections.ColumnStoreColumn{
			{
				Name:       "embedding",
				Path:       "embedding",
				Owner:      collections.TypedStorageOwnerColumnPart,
				ValueType:  collections.ColumnStoreValueFloat32Vector,
				VectorDims: s.cfg.Embedding.Dimensions,
			},
		},
	}
}

func repoEdgesV2Indexes() []collections.IndexDefinition {
	return []collections.IndexDefinition{
		{Name: "callees", Field: "callees", ValueType: collections.IndexValueString, MultiKey: true},
		{Name: "caller_lower", Field: "cl", ValueType: collections.IndexValueString},
		{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
	}
}

func needsRepoEdgesV2Upgrade(meta collections.CollectionMeta) bool {
	hasCallees, hasCallerLower, hasChunkParent := false, false, false
	for _, idx := range meta.Indexes {
		switch idx.Name {
		case "callees":
			if idx.Field == "callees" && (idx.MultiKey || meta.Options.AllowArrayValuesInIndex) {
				hasCallees = true
			}
		case "caller_lower":
			if idx.Field == "cl" {
				hasCallerLower = true
			}
		case "chunk_parent":
			if idx.Field == "chunk_parent" {
				hasChunkParent = true
			}
		default:
			return true
		}
	}
	return !(hasCallees && hasCallerLower && hasChunkParent)
}

func upgradeRepoEdgesToV2(col *collections.Collection) error {
	if _, err := col.DropAllIndexes(); err != nil {
		return fmt.Errorf("drop legacy repo_edges indexes: %w", err)
	}
	const batchSize = 4096
	for {
		ids := make([][]byte, 0, batchSize)
		_, err := col.ScanDocumentIDsFunc(batchSize, func(id []byte) (bool, error) {
			ids = append(ids, append([]byte(nil), id...))
			return true, nil
		})
		if err != nil {
			return fmt.Errorf("scan legacy repo_edges docs: %w", err)
		}
		if len(ids) == 0 {
			break
		}
		deleted, err := col.DeleteBatch(ids)
		if err != nil {
			return fmt.Errorf("delete legacy repo_edges docs: %w", err)
		}
		if deleted == 0 {
			break
		}
	}
	for _, idx := range repoEdgesV2Indexes() {
		if _, err := col.CreateIndex(idx); err != nil {
			return fmt.Errorf("create repo_edges v2 index %q: %w", idx.Name, err)
		}
	}
	return nil
}

func (s *Store) ensureCollections() error {
	// All 10 non-BSON repo collections use DocumentFormatTemplateV1 (alongside
	// the 7 control/coord collections = 17 total TemplateV1 collections), with
	// ColumnRetainedPayloadEncodingTemplateV1 on the 4 vector-enabled
	// ColumnStore collections; only code_graph_adj stays DocumentFormatBSON.
	// Reopening pre-existing DocumentFormatJSON stores remains supported.
	agentMemoriesIndexes := agentMemoriesFullIndexes()
	agentMemoriesTextIndexes := []collections.TextIndexDefinition{
		agentMemoriesLexicalTextIndexDef(),
		smTrigramTextIndexDef(),
	}
	if s.serverMemoryCompat {
		agentMemoriesIndexes = []collections.IndexDefinition{
			{Name: "namespace", Field: "namespace", ValueType: collections.IndexValueString},
		}
		agentMemoriesTextIndexes = []collections.TextIndexDefinition{
			smTrigramTextIndexDef(),
		}
	}
	agentMemoriesMeta := &collections.CollectionMeta{
		Name: ColAgentMemories,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			AllowArrayValuesInIndex: true,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
			ColumnStore:             s.optionalColumnStore(),
		},
		Indexes:       agentMemoriesIndexes,
		TextIndexes:   agentMemoriesTextIndexes,
		VectorIndexes: s.optionalVectorIndexes(),
	}
	memoryEdgesMeta := &collections.CollectionMeta{
		Name: ColMemoryEdges,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
		Indexes: []collections.IndexDefinition{
			{Name: "src_entity", Field: "src_entity", ValueType: collections.IndexValueString},
			{Name: "dst_entity", Field: "dst_entity", ValueType: collections.IndexValueString},
			{Name: "relation", Field: "relation", ValueType: collections.IndexValueString},
			{Name: "memory_id", Field: "memory_id", ValueType: collections.IndexValueString},
			{Name: "namespace", Field: "namespace", ValueType: collections.IndexValueString},
			{Name: "active", Field: "active", ValueType: collections.IndexValueBool},
		},
	}

	var metas []*collections.CollectionMeta
	if s.memoryOnly {
		metas = []*collections.CollectionMeta{
			agentMemoriesMeta,
			memoryEdgesMeta,
		}
	} else {
		metas = []*collections.CollectionMeta{
			{
				Name: ColRepoChunks,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
					ColumnStore:             s.optionalColumnStore(),
				},
				Indexes: []collections.IndexDefinition{
					{Name: "top_dir", Field: "meta.top_dir", ValueType: collections.IndexValueString},
					{Name: "sub_dir", Field: "meta.sub_dir", ValueType: collections.IndexValueString},
					{Name: "ext", Field: "meta.ext", ValueType: collections.IndexValueString},
					{Name: "lang", Field: "meta.lang", ValueType: collections.IndexValueString},
					{Name: "path", Field: "path", ValueType: collections.IndexValueString},
					{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
					{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
				},
				TextIndexes: []collections.TextIndexDefinition{{
					Name:            TextIndexName,
					Version:         collections.TextIndexVersionV2,
					Analyzer:        TextAnalyzer,
					AnalyzerOptions: TextAnalyzerOptions(),
					StorePositions:  true,
					Fields: []collections.TextIndexField{
						{Field: "title", Weight: 3.0},
						{Field: "heading", Weight: 2.5},
						{Field: "path", Weight: 2.0},
						{Field: "body", Weight: 1.0},
					},
				}},
				VectorIndexes: s.optionalVectorIndexes(),
			},
			{
				Name: ColRepoSymbols,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
				Indexes: []collections.IndexDefinition{
					{Name: "name", Field: "name", ValueType: collections.IndexValueString},
					{Name: "name_lower", Field: "name_lower", ValueType: collections.IndexValueString},
					{Name: "qualified_name", Field: "scoped_name", ValueType: collections.IndexValueString},
					{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
				},
				TextIndexes: []collections.TextIndexDefinition{{
					Name:            TextIndexName,
					Version:         collections.TextIndexVersionV2,
					Analyzer:        TextAnalyzer,
					AnalyzerOptions: TextAnalyzerOptions(),
					StorePositions:  false,
					Fields: []collections.TextIndexField{
						{Field: "name", Weight: 6.0},
						{Field: "scoped_name", Weight: 4.0},
					},
				}},
			},
			{
				Name: ColRepoEdges,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					AllowArrayValuesInIndex: true,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
				Indexes: repoEdgesV2Indexes(),
			},
			{
				Name: ColRepoFilesMeta,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
			},
			{
				Name: ColDocOutlines,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					AllowArrayValuesInIndex: true,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
				Indexes: []collections.IndexDefinition{
					{Name: "doc_ids", Field: "doc_ids", ValueType: collections.IndexValueString},
				},
			},
			{
				Name: ColDocEdges,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
				Indexes: []collections.IndexDefinition{
					{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
					{Name: "source_path", Field: "source_path", ValueType: collections.IndexValueString},
					{Name: "target_key", Field: "target_key", ValueType: collections.IndexValueString},
					{Name: "kind", Field: "kind", ValueType: collections.IndexValueString},
				},
			},
			{
				Name: ColGHItems,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					AllowArrayValuesInIndex: true,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
					ColumnStore:             s.optionalColumnStore(),
				},
				Indexes: []collections.IndexDefinition{
					{Name: "kind", Field: "meta.kind", ValueType: collections.IndexValueString},
					{Name: "number", Field: "meta.number", ValueType: collections.IndexValueInt64},
					{Name: "state", Field: "meta.state", ValueType: collections.IndexValueString},
					{Name: "author", Field: "meta.author", ValueType: collections.IndexValueString},
					{Name: "is_bot", Field: "meta.is_bot", ValueType: collections.IndexValueBool},
					{Name: "labels", Field: "meta.labels", ValueType: collections.IndexValueString},
					{Name: "created_at", Field: "meta.created_at", ValueType: collections.IndexValueInt64},
					{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
					{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
				},
				TextIndexes: []collections.TextIndexDefinition{{
					Name:            TextIndexName,
					Version:         collections.TextIndexVersionV2,
					Analyzer:        TextAnalyzer,
					AnalyzerOptions: TextAnalyzerOptions(),
					StorePositions:  true,
					Fields: []collections.TextIndexField{
						{Field: "title", Weight: 3.5},
						{Field: "labels_text", Weight: 2.0},
						{Field: "files_changed", Weight: 1.5},
						{Field: "body", Weight: 1.0},
					},
				}},
				VectorIndexes: s.optionalVectorIndexes(),
			},
			{
				Name: ColGHComments,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
					ColumnStore:             s.optionalColumnStore(),
				},
				Indexes: []collections.IndexDefinition{
					{Name: "parent_kind", Field: "meta.parent_kind", ValueType: collections.IndexValueString},
					{Name: "parent_number", Field: "meta.parent_number", ValueType: collections.IndexValueInt64},
					{Name: "comment_kind", Field: "meta.comment_kind", ValueType: collections.IndexValueString},
					{Name: "author", Field: "meta.author", ValueType: collections.IndexValueString},
					{Name: "is_bot", Field: "meta.is_bot", ValueType: collections.IndexValueBool},
					{Name: "created_at", Field: "meta.created_at", ValueType: collections.IndexValueInt64},
					{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
					{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
				},
				TextIndexes: []collections.TextIndexDefinition{{
					Name:            TextIndexName,
					Version:         collections.TextIndexVersionV2,
					Analyzer:        TextAnalyzer,
					AnalyzerOptions: TextAnalyzerOptions(),
					StorePositions:  true,
					Fields: []collections.TextIndexField{
						{Field: "parent_title", Weight: 1.5},
						{Field: "review_path", Weight: 1.5},
						{Field: "body", Weight: 1.0},
					},
				}},
				VectorIndexes: s.optionalVectorIndexes(),
			},
			agentMemoriesMeta,
			memoryEdgesMeta,
			{
				Name: ColFacts,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
				Indexes: []collections.IndexDefinition{
					{Name: "row_key", Field: "row_key", ValueType: collections.IndexValueString},
					{Name: "namespace", Field: "namespace", ValueType: collections.IndexValueString},
					{Name: "source", Field: "source", ValueType: collections.IndexValueString},
					{Name: "subject_id", Field: "subject_id", ValueType: collections.IndexValueString},
					{Name: "attr", Field: "attr", ValueType: collections.IndexValueString},
					{Name: "value", Field: "value", ValueType: collections.IndexValueString},
					{Name: "value_num", Field: "value_num", ValueType: collections.IndexValueDouble},
				},
				TextIndexes: []collections.TextIndexDefinition{{
					Name:            TextIndexName,
					Version:         collections.TextIndexVersionV2,
					Analyzer:        TextAnalyzer,
					AnalyzerOptions: TextAnalyzerOptions(),
					StorePositions:  false,
					Fields: []collections.TextIndexField{
						{Field: "subject_id", Weight: 3.0},
						{Field: "attr", Weight: 2.0},
						{Field: "value", Weight: 1.0},
						{Field: "namespace", Weight: 1.5},
					},
				}},
			},
			{
				Name: ColFactsMeta,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
			},
			{
				Name: ColSyncState,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatTemplateV1,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
			},
			{
				Name: ColCodeGraphAdj,
				Options: collections.CollectionOptions{
					DocumentFormat:          collections.DocumentFormatBSON,
					DataRootStoragePolicy:   collections.RootStorageDefault,
					IndexStateStoragePolicy: collections.RootStorageDefault,
				},
			},
		}
	}

	opened := make(map[string]*collections.Collection, len(metas))
	for _, meta := range metas {
		col, err := s.manager.OpenCollection(meta.Name)
		if errors.Is(err, collections.ErrCollectionNotFound) {
			if s.readOnly {
				if meta.Name == ColRepoSymbols || meta.Name == ColRepoEdges || meta.Name == ColCodeGraphAdj || meta.Name == ColDocOutlines || meta.Name == ColDocEdges || meta.Name == ColAgentMemories || meta.Name == ColMemoryEdges || meta.Name == ColFacts || meta.Name == ColFactsMeta {
					continue
				}
				return fmt.Errorf("collection %q not found in read-only db %q", meta.Name, s.cfg.DBDir())
			}
			if _, err := s.manager.CreateCollection(meta); err != nil {
				return fmt.Errorf("create collection %q: %w", meta.Name, err)
			}
			col, err = s.manager.OpenCollection(meta.Name)
		}
		if err != nil {
			return fmt.Errorf("open collection %q: %w", meta.Name, err)
		}
		opened[meta.Name] = col
	}

	s.RepoChunks = opened[ColRepoChunks]
	s.RepoSymbols = opened[ColRepoSymbols]
	s.RepoEdges = opened[ColRepoEdges]
	s.CodeGraphAdj = opened[ColCodeGraphAdj]
	s.RepoFilesMeta = opened[ColRepoFilesMeta]
	s.DocOutlines = opened[ColDocOutlines]
	s.DocEdges = opened[ColDocEdges]
	s.GHItems = opened[ColGHItems]
	s.GHComments = opened[ColGHComments]
	s.AgentMemories = opened[ColAgentMemories]
	s.MemoryEdges = opened[ColMemoryEdges]
	s.Facts = opened[ColFacts]
	s.FactsMeta = opened[ColFactsMeta]
	s.SyncState = opened[ColSyncState]
	s.colNames = make(map[*collections.Collection]string, len(opened))
	s.textAnalyzers = make(map[*collections.Collection]TextAnalyzerSpec, 6)
	if s.RepoChunks != nil {
		s.colNames[s.RepoChunks] = ColRepoChunks
		s.textAnalyzers[s.RepoChunks] = snapshotCollectionTextAnalyzer(s.RepoChunks)
	}
	if s.RepoFilesMeta != nil {
		s.colNames[s.RepoFilesMeta] = ColRepoFilesMeta
	}
	if s.GHItems != nil {
		s.colNames[s.GHItems] = ColGHItems
		s.textAnalyzers[s.GHItems] = snapshotCollectionTextAnalyzer(s.GHItems)
	}
	if s.GHComments != nil {
		s.colNames[s.GHComments] = ColGHComments
		s.textAnalyzers[s.GHComments] = snapshotCollectionTextAnalyzer(s.GHComments)
	}
	if s.SyncState != nil {
		s.colNames[s.SyncState] = ColSyncState
	}
	if s.RepoSymbols != nil {
		s.colNames[s.RepoSymbols] = ColRepoSymbols
		s.textAnalyzers[s.RepoSymbols] = snapshotCollectionTextAnalyzer(s.RepoSymbols)
	}
	if s.RepoEdges != nil {
		s.colNames[s.RepoEdges] = ColRepoEdges
	}
	if s.AgentMemories != nil {
		s.colNames[s.AgentMemories] = ColAgentMemories
		meta := s.AgentMemories.Meta()
		hasTrigram := false
		hasLexical := false
		for _, ti := range meta.TextIndexes {
			switch ti.Name {
			case SMTrigramTextIndexName:
				hasTrigram = true
			case TextIndexName:
				hasLexical = true
			}
		}
		if !s.readOnly && s.durabilityProfile != treedb.ProfileCommandWALDurable {
			if !hasTrigram {
				trigramDef := smTrigramTextIndexDef()
				hasExistingDocs := false
				if _, scanErr := s.AgentMemories.ScanDocumentsFunc(1, func(collections.DocumentRecord) (bool, error) {
					hasExistingDocs = true
					return false, nil
				}); scanErr == nil && hasExistingDocs {
					// Pre-trigram stores may hold legacy server-memory records
					// whose observations live only in JSON Body. Indexing body
					// covers both legacy records and new Wave-9 records (which
					// populate Body with newline-joined observations).
					trigramDef = smTrigramLegacyBackfillTextIndexDef()
				}
				if _, _, err := s.AgentMemories.CreateTextIndex(trigramDef); err != nil && !errors.Is(err, backenddb.ErrCommandWALRejected) {
					return fmt.Errorf("create %q text index %q: %w", ColAgentMemories, SMTrigramTextIndexName, err)
				} else if err == nil {
					hasTrigram = true
				}
			}
			if !s.serverMemoryCompat {
				existingIdx := make(map[string]struct{}, len(meta.Indexes))
				for _, idx := range meta.Indexes {
					existingIdx[idx.Name] = struct{}{}
				}
				for _, idx := range agentMemoriesFullIndexes() {
					if _, ok := existingIdx[idx.Name]; ok {
						continue
					}
					if _, err := s.AgentMemories.CreateIndex(idx); err != nil {
						if errors.Is(err, backenddb.ErrCommandWALRejected) {
							break
						}
						return fmt.Errorf("create %q index %q: %w", ColAgentMemories, idx.Name, err)
					}
				}
				if !hasLexical {
					if _, _, err := s.AgentMemories.CreateTextIndex(agentMemoriesLexicalTextIndexDef()); err != nil && !errors.Is(err, backenddb.ErrCommandWALRejected) {
						return fmt.Errorf("create %q text index %q: %w", ColAgentMemories, TextIndexName, err)
					}
				}
			}
		}
		s.textAnalyzers[s.AgentMemories] = snapshotCollectionTextAnalyzer(s.AgentMemories)
		s.hasSMTrigramIndex = hasTrigram
	}
	if s.MemoryEdges != nil {
		s.colNames[s.MemoryEdges] = ColMemoryEdges
	}
	if s.DocOutlines != nil {
		s.colNames[s.DocOutlines] = ColDocOutlines
	}
	if s.DocEdges != nil {
		s.colNames[s.DocEdges] = ColDocEdges
	}
	if s.Facts != nil {
		s.colNames[s.Facts] = ColFacts
		s.textAnalyzers[s.Facts] = snapshotCollectionTextAnalyzer(s.Facts)
	}
	if s.FactsMeta != nil {
		s.colNames[s.FactsMeta] = ColFactsMeta
	}

	if s.HasEmbedder() {
		for _, col := range []*collections.Collection{s.RepoChunks, s.GHItems, s.GHComments} {
			if col == nil {
				continue
			}
			cs := col.Meta().Options.ColumnStore
			if cs == nil || !cs.Enabled ||
				cs.RetainedPayload != collections.ColumnRetainedPayloadNonColumn ||
				len(cs.Columns) != 1 || cs.Columns[0].Name != "embedding" {
				return fmt.Errorf("store: collection %q has incompatible legacy column_store layout (want retained_payload=%q with single \"embedding\" column); rebuild data dir to upgrade schema", col.Meta().Name, collections.ColumnRetainedPayloadNonColumn)
			}
			found := false
			hasQuantized := false
			for _, vi := range col.Meta().VectorIndexes {
				if vi.Name == VectorIndexName {
					if vi.Dimensions != s.cfg.Embedding.Dimensions {
						return fmt.Errorf("store: collection %q has vector dimensions %d, requested %d (rebuild data dir to change vector dimensions)", col.Meta().Name, vi.Dimensions, s.cfg.Embedding.Dimensions)
					}
					found = true
					for _, qi := range vi.QuantizedIndexes {
						if qi.Name == VectorQuantizedIndexName && qi.Codec == collections.QuantizedVectorCodecScalarU8 && qi.Version == 1 {
							hasQuantized = true
							break
						}
					}
					break
				}
			}
			if !found {
				return fmt.Errorf("store: collection %q was created without vector index %q (rebuild data dir to enable embeddings)", col.Meta().Name, VectorIndexName)
			}
			if !hasQuantized {
				return fmt.Errorf("store: collection %q vector index %q is missing required quantized index %q (%s v1); rebuild data dir to upgrade schema", col.Meta().Name, VectorIndexName, VectorQuantizedIndexName, collections.QuantizedVectorCodecScalarU8)
			}
		}
	}

	if !s.readOnly && s.RepoEdges != nil && needsRepoEdgesV2Upgrade(s.RepoEdges.Meta()) {
		if rec, ok, err := s.GetSyncState("repo"); err == nil && ok && rec.FilesIndexed > 0 {
			rec.EdgesBackfillPending = true
			if err := s.PutSyncState("repo", rec); err != nil {
				return fmt.Errorf("mark edges_backfill_pending before %q v2 upgrade: %w", ColRepoEdges, err)
			}
		}
		if err := upgradeRepoEdgesToV2(s.RepoEdges); err != nil {
			return fmt.Errorf("upgrade collection %q to v2: %w", ColRepoEdges, err)
		}
	}
	return nil
}

// RepoChunksManifestGeneration returns the active ColumnStore manifest
// generation for col, or 0 when column storage or an active manifest is absent.
func RepoChunksManifestGeneration(col *collections.Collection) uint64 {
	if col == nil {
		return 0
	}
	cs := col.Meta().Options.ColumnStore
	if cs == nil || !cs.Enabled || cs.ActiveManifest == nil {
		return 0
	}
	return cs.ActiveManifest.Generation
}

// InvalidateRepoVectorPolicyCache clears the cached healthy status stamp for
// RepoChunks so the next zero-delta SyncRepo/SyncRepoPaths checks VectorIndexStatus.
func (s *Store) InvalidateRepoVectorPolicyCache() {
	if s == nil {
		return
	}
	s.repoVectorHealthy.Store(nil)
}

// MarkRepoVectorPolicyHealthy records that RepoChunks passed the vector rebuild
// policy check at liveDocs and the current ColumnStore manifest generation.
func (s *Store) MarkRepoVectorPolicyHealthy(liveDocs uint64) {
	if s == nil || s.RepoChunks == nil {
		return
	}
	s.repoVectorHealthy.Store(&repoVectorPolicyStamp{
		liveDocs:    liveDocs,
		manifestGen: RepoChunksManifestGeneration(s.RepoChunks),
	})
}

// IsRepoVectorPolicyHealthy reports whether RepoChunks already passed the
// vector rebuild policy check with the same liveDocs and manifest generation
// and no intervening invalidation.
func (s *Store) IsRepoVectorPolicyHealthy(liveDocs uint64) bool {
	if s == nil || s.RepoChunks == nil {
		return false
	}
	stamp := s.repoVectorHealthy.Load()
	if stamp == nil {
		return false
	}
	return stamp.liveDocs == liveDocs && stamp.manifestGen == RepoChunksManifestGeneration(s.RepoChunks)
}

// CollectionLiveDocsForVectorPolicy returns the live document count for col to
// feed into ShouldRebuildVectorIndex. It prefers an exact ready non-fail-closed
// TextIndexStatus count (setting definitelyEmpty=true only when TextIndexStatus
// cleanly reports 0 live docs), and falls back to EstimatedDocumentCount when
// the text index is unavailable, unready, or fail-closed so callers never
// synthesize a spurious 100% tombstone ratio from an unknown liveDocs=0.
func CollectionLiveDocsForVectorPolicy(col *collections.Collection) (liveDocs uint64, definitelyEmpty bool) {
	if col == nil {
		return 0, false
	}
	if ts, tsErr := col.TextIndexStatus(TextIndexName); tsErr == nil && ts.Ready && !ts.FailClosed {
		if ts.LiveDocuments == 0 {
			return 0, true
		}
		return ts.LiveDocuments, false
	}
	if est, estErr := col.EstimatedDocumentCount(); estErr == nil && est > 0 {
		return uint64(est), false
	}
	return 0, false
}

// ShouldRebuildVectorIndex reports whether a declared column_graph vector index
// should run a full RebuildVectorIndex pass given its current status and live
// document count. When a base graph exists (BaseGraphGeneration > 0) and
// online_delta is active, small incremental mutations are served directly via
// quantized_rerank + online_delta without full HNSW rebuilds until delta count
// or tombstone ratio crosses production thresholds (or force is true).
func ShouldRebuildVectorIndex(status collections.VectorIndexStatus, liveDocs uint64, force bool) bool {
	rebuild, _ := ShouldRebuildVectorIndexReason(status, liveDocs, force)
	return rebuild
}

// ShouldRebuildVectorIndexReason behaves identically to ShouldRebuildVectorIndex
// and also returns a concise diagnostic reason explaining the decision.
func ShouldRebuildVectorIndexReason(status collections.VectorIndexStatus, liveDocs uint64, force bool) (bool, string) {
	if status.Loaded && !status.RebuildNeeded && !status.OnlineDeltaActive {
		return false, "clean_loaded"
	}
	if force {
		return true, "force"
	}
	if status.BaseGraphGeneration == 0 {
		return true, "no_base_graph"
	}
	if status.State == collections.VectorIndexStateColumnGraphUnavailable ||
		(status.RebuildNeeded && status.Reason != collections.VectorIndexReasonColumnGraphUnsupportedVisibility) {
		return true, fmt.Sprintf("unhealthy_base_graph(online_delta=%t,loaded=%t,rebuild=%t,state=%s,reason=%s)",
			status.OnlineDeltaActive, status.Loaded, status.RebuildNeeded, status.State, status.Reason)
	}
	if !status.OnlineDeltaActive {
		if !status.Loaded || status.RebuildNeeded {
			return true, fmt.Sprintf("online_delta_inactive(loaded=%t,rebuild=%t,state=%s,reason=%s)", status.Loaded, status.RebuildNeeded, status.State, status.Reason)
		}
		return false, "online_delta_inactive_clean"
	}
	if status.Definition.OnlineDeltaMaxVectors > 0 && status.OnlineDeltaVectors >= status.Definition.OnlineDeltaMaxVectors {
		return true, fmt.Sprintf("delta_max_exceeded(delta=%d,max=%d)", status.OnlineDeltaVectors, status.Definition.OnlineDeltaMaxVectors)
	}
	if status.OnlineDeltaVectors >= OnlineDeltaRebuildMinVectors {
		return true, fmt.Sprintf("delta_min_reached(delta=%d,min=%d)", status.OnlineDeltaVectors, OnlineDeltaRebuildMinVectors)
	}
	if status.OnlineDeltaTombstones > 0 {
		baseNodes := uint64(status.Stats.Nodes)
		if baseNodes == 0 {
			if liveDocs == 0 {
				// Avoid fabricating baseNodes = tombstones (ratio=1.0) when
				// neither Stats.Nodes nor liveDocs is known on a non-loaded
				// index that already has a valid base graph.
				return false, fmt.Sprintf("tombstone_ratio_unknown_base(tomb=%d,delta=%d,live=%d,base_gen=%d)", status.OnlineDeltaTombstones, status.OnlineDeltaVectors, liveDocs, status.BaseGraphGeneration)
			}
			withTombstones := liveDocs + uint64(status.OnlineDeltaTombstones)
			if withTombstones > uint64(status.OnlineDeltaVectors) {
				baseNodes = withTombstones - uint64(status.OnlineDeltaVectors)
			} else {
				baseNodes = uint64(status.OnlineDeltaTombstones)
			}
		}
		if baseNodes > 0 {
			ratio := float64(status.OnlineDeltaTombstones) / float64(baseNodes)
			if ratio >= OnlineDeltaRebuildMinTombstoneRatio {
				return true, fmt.Sprintf("tombstone_ratio(tomb=%d,base=%d,ratio=%.3f)", status.OnlineDeltaTombstones, baseNodes, ratio)
			}
		}
	}
	return false, fmt.Sprintf("below_thresholds(delta=%d,tomb=%d,live=%d,base_gen=%d)", status.OnlineDeltaVectors, status.OnlineDeltaTombstones, liveDocs, status.BaseGraphGeneration)
}

// RebuildVectorIndexes flushes pending collection writes, rebuilds any vector
// graph index that requires a full rebuild under the online_delta policy, and
// runs ColumnAssetGC to reclaim superseded column/graph asset segments.
func (s *Store) RebuildVectorIndexes(cols ...*collections.Collection) error {
	return s.RebuildVectorIndexesContext(context.Background(), cols...)
}

// RebuildVectorIndexesContext flushes pending collection writes, compacts
// fragmented typed-storage parts when per-collection or DB-wide segment
// thresholds are exceeded, rebuilds any vector graph index that requires a full
// rebuild under the online_delta policy (initial build, overflow, >= 1024 delta
// vectors, >= 15% tombstones, legacy non-delta index, or post-part-compaction
// serving continuity), and runs ColumnAssetGC whenever superseded column/graph
// asset segments are eligible for reclamation. Small delta-served polls below
// thresholds perform zero rebuild, Checkpoint, or ColumnAssetGC work.
func (s *Store) RebuildVectorIndexesContext(ctx context.Context, cols ...*collections.Collection) error {
	return s.rebuildVectorIndexesContext(ctx, false, false, nil, cols...)
}

// RebuildVectorIndexesContextWithLogf behaves like RebuildVectorIndexesContext
// and emits structured phase-timing and rebuild-reason diagnostics via logf
// when a vector graph rebuild or column compaction runs or when total wall time
// reaches 5s.
func (s *Store) RebuildVectorIndexesContextWithLogf(ctx context.Context, logf func(format string, args ...any), cols ...*collections.Collection) error {
	return s.rebuildVectorIndexesContext(ctx, false, false, logf, cols...)
}

// ForceRebuildVectorIndexesContext flushes pending collection writes and forces
// a full vector graph rebuild (folding any active online_delta and regenerating
// base/quantized/search-pack assets even when VectorIndexStatus reported
// Loaded: true) plus single-generation ColumnAssetGC for every non-empty
// rebuild-eligible collection in cols.
func (s *Store) ForceRebuildVectorIndexesContext(ctx context.Context, cols ...*collections.Collection) error {
	return s.rebuildVectorIndexesContextWithOptions(ctx, true, true, true, nil, cols...)
}

// RecallVectorHealCooldown is the store-scoped cooldown armed after a non-canceled
// Recall-triggered vector-index repair or post-repair retry fails on a collection.
const RecallVectorHealCooldown = 30 * time.Second

type recallVectorHealState struct {
	epoch              uint64
	eventSeq           uint64
	lastHealedEventSeq uint64
	lastFailUnixNano   int64
}

type recallVectorRepairFlight struct {
	done           chan struct{}
	rebuilt        bool
	alreadyHealthy bool
	attemptSeq     uint64
	err            error
}

// SetRecallVectorRepairInRebuildHookForTest installs an optional hook invoked
// inside the deduplicated Recall vector repair worker after acquiring maintainMu
// and before tearing down prepared search caches / rebuilding the vector graph.
func (s *Store) SetRecallVectorRepairInRebuildHookForTest(fn func(context.Context)) {
	if s == nil {
		return
	}
	if fn == nil {
		s.recallRepairHook.Store(nil)
		return
	}
	s.recallRepairHook.Store(&fn)
}

// RecallVectorRebuildCount reports how many Recall-triggered forced vector
// rebuild passes were executed on s.
func (s *Store) RecallVectorRebuildCount() uint64 {
	if s == nil {
		return 0
	}
	return s.recallRebuildCount.Load()
}

// NeedsMemoryVectorIndexMaintenance reports whether AgentMemories requires a
// vector graph rebuild without treating unrepairable fail-closed column_assets
// reachability states (such as foreign asset files) as actionable maintenance
// triggers.
func (s *Store) NeedsMemoryVectorIndexMaintenance() bool {
	if s == nil || s.readOnly || !s.HasMemoryVectors() {
		return false
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed || s.closingAtomic.Load() || s.manager == nil || s.AgentMemories == nil {
		return false
	}
	liveDocs, definitelyEmpty := CollectionLiveDocsForVectorPolicy(s.AgentMemories)
	if definitelyEmpty {
		return false
	}
	vs, vsErr := s.AgentMemories.VectorIndexStatus(VectorIndexName)
	return vsErr != nil || ShouldRebuildVectorIndex(vs, liveDocs, false)
}

func (s *Store) recallVectorHealStateLocked(col *collections.Collection) *recallVectorHealState {
	if s.recallRepairStates == nil {
		s.recallRepairStates = make(map[*collections.Collection]*recallVectorHealState, 1)
	}
	st := s.recallRepairStates[col]
	if st == nil {
		st = &recallVectorHealState{}
		s.recallRepairStates[col] = st
	}
	return st
}

// RecallVectorHealEpoch returns the monotonic count of completed Recall-triggered
// vector-index self-heal repairs (or recheck-confirmed concurrent repairs) for col
// across all Services sharing this Store.
func (s *Store) RecallVectorHealEpoch(col *collections.Collection) uint64 {
	if s == nil || col == nil {
		return 0
	}
	s.recallRepairMu.Lock()
	defer s.recallRepairMu.Unlock()
	if s.recallRepairStates == nil {
		return 0
	}
	st := s.recallRepairStates[col]
	if st == nil {
		return 0
	}
	return st.epoch
}

// RecordRecallVectorRetryFailure arms the store-scoped 30s vector self-heal
// cooldown for col when a post-heal retry search matching basisSeq fails with a
// heal-eligible error. Successful retries never clear newer failures because
// completed repair flights already reset lastFailUnixNano atomically with
// advancing eventSeq.
func (s *Store) RecordRecallVectorRetryFailure(col *collections.Collection, basisSeq uint64, failUnixNano int64) {
	if s == nil || col == nil || basisSeq == 0 || failUnixNano <= 0 {
		return
	}
	s.recallRepairMu.Lock()
	defer s.recallRepairMu.Unlock()
	st := s.recallVectorHealStateLocked(col)
	if st.eventSeq != basisSeq {
		return
	}
	st.eventSeq++
	st.lastFailUnixNano = failUnixNano
}

func isRecallRepairCancelOrClosed(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, backenddb.ErrClosed) ||
		errors.Is(err, os.ErrClosed)
}

// RunDeduplicatedRecallVectorRepair executes or joins a single store-owned
// background vector-index repair flight for col so canceled Recall callers and
// MCP fan-out deadlines return immediately when waitCtx expires, even while
// prepared-cache teardown or RebuildVectorIndex is in flight. Shutdown read
// admission is acquired non-blockingly before recallRepairMu to preserve lock
// ordering with Store.Close; new flights atomically recheck failEpoch and the
// store-scoped 30s failure cooldown under recallRepairMu.
func (s *Store) RunDeduplicatedRecallVectorRepair(
	waitCtx context.Context,
	col *collections.Collection,
	failEpoch uint64,
	checkEpoch bool,
	nowFn func() time.Time,
	recheckLocked func(context.Context) bool,
) (healed bool, attemptSeq uint64, err error) {
	if s == nil || s.readOnly || !s.HasEmbedder() || col == nil {
		return false, 0, nil
	}
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	if err := waitCtx.Err(); err != nil {
		return false, 0, err
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if s.closingAtomic.Load() || !s.closeMu.TryRLock() {
		return false, 0, backenddb.ErrClosed
	}
	closeHeld := true
	defer func() {
		if closeHeld {
			s.closeMu.RUnlock()
		}
	}()
	if s.closed || s.closingAtomic.Load() || s.manager == nil {
		return false, 0, backenddb.ErrClosed
	}

	s.recallRepairMu.Lock()
	flight := s.recallRepairFlights[col]
	if flight == nil {
		st := s.recallVectorHealStateLocked(col)
		if checkEpoch && st.epoch != failEpoch {
			seq := st.lastHealedEventSeq
			s.recallRepairMu.Unlock()
			return true, seq, nil
		}
		if st.lastFailUnixNano > 0 {
			now := nowFn()
			elapsed := now.Sub(time.Unix(0, st.lastFailUnixNano))
			if elapsed >= 0 && elapsed < RecallVectorHealCooldown {
				s.recallRepairMu.Unlock()
				return false, 0, nil
			}
		}
		repairCtx := s.backgroundRepairContext()
		flight = &recallVectorRepairFlight{done: make(chan struct{})}
		if s.recallRepairFlights == nil {
			s.recallRepairFlights = make(map[*collections.Collection]*recallVectorRepairFlight, 1)
		}
		s.recallRepairFlights[col] = flight
		closeHeld = false
		go func(f *recallVectorRepairFlight) {
			defer func() {
				didHeal := f.rebuilt || f.alreadyHealthy
				var failNano int64
				if !didHeal && f.err != nil && !isRecallRepairCancelOrClosed(repairCtx, f.err) {
					failNano = nowFn().UnixNano()
				}
				s.recallRepairMu.Lock()
				stDone := s.recallVectorHealStateLocked(col)
				if didHeal {
					stDone.epoch++
					stDone.eventSeq++
					stDone.lastHealedEventSeq = stDone.eventSeq
					stDone.lastFailUnixNano = 0
					f.attemptSeq = stDone.eventSeq
				} else if failNano > 0 {
					stDone.eventSeq++
					stDone.lastFailUnixNano = failNano
				}
				if s.recallRepairFlights[col] == f {
					delete(s.recallRepairFlights, col)
				}
				s.recallRepairMu.Unlock()
				close(f.done)
				s.closeMu.RUnlock()
			}()
			if !s.maintainMu.LockContext(repairCtx) {
				f.err = repairCtx.Err()
				return
			}
			defer s.maintainMu.Unlock()
			if s.closingAtomic.Load() {
				f.err = backenddb.ErrClosed
				return
			}
			if recheckLocked != nil && recheckLocked(repairCtx) {
				f.alreadyHealthy = true
				return
			}
			if hook := s.recallRepairHook.Load(); hook != nil && *hook != nil {
				(*hook)(repairCtx)
			}
			if err := repairCtx.Err(); err != nil {
				f.err = err
				return
			}
			_ = col.CloseVectorIndexPreparedSearchCache()
			s.recallRebuildCount.Add(1)
			f.rebuilt, f.err = s.rebuildVectorIndexesContextLockedWithWork(repairCtx, true, true, true, nil, true, false, col)
		}(flight)
	}
	s.recallRepairMu.Unlock()
	if closeHeld {
		s.closeMu.RUnlock()
		closeHeld = false
	}

	select {
	case <-flight.done:
		if err := waitCtx.Err(); err != nil {
			return false, 0, err
		}
		return flight.rebuilt || flight.alreadyHealthy, flight.attemptSeq, flight.err
	case <-waitCtx.Done():
		return false, 0, waitCtx.Err()
	}
}

// ForceRebuildVectorIndexForRecallContext performs a context-cancellable forced
// vector graph rebuild for a single collection on the live Recall self-heal path.
func (s *Store) ForceRebuildVectorIndexForRecallContext(ctx context.Context, col *collections.Collection) (bool, error) {
	healed, _, err := s.RunDeduplicatedRecallVectorRepair(ctx, col, 0, false, nil, nil)
	return healed, err
}

type colHygieneProbeSnapshot struct {
	valid             bool
	manifestGen       uint64
	mutationParts     uint64
	baseGraphGen      uint64
	baseGraphGenKnown bool
	vectorHealthy     bool
}

func (s *Store) snapshotColHygieneState(col *collections.Collection) colHygieneProbeSnapshot {
	if col == nil {
		return colHygieneProbeSnapshot{}
	}
	cs := col.Meta().Options.ColumnStore
	if cs == nil || !cs.Enabled || cs.ActiveManifest == nil {
		return colHygieneProbeSnapshot{}
	}
	snap := colHygieneProbeSnapshot{
		valid:         true,
		manifestGen:   cs.ActiveManifest.Generation,
		mutationParts: cs.PhysicalMutationParts,
	}
	var (
		vs       collections.VectorIndexStatus
		vsErr    error
		probedVS bool
	)
	if len(col.Meta().VectorIndexes) > 0 {
		vs, vsErr = col.VectorIndexStatus(VectorIndexName)
		probedVS = true
		if vsErr == nil {
			snap.baseGraphGen = vs.BaseGraphGeneration
			snap.baseGraphGenKnown = true
		}
	}
	if !s.canRebuildVectorIndexForCol(col, false) {
		snap.vectorHealthy = true
		return snap
	}
	liveDocs, definitelyEmpty := CollectionLiveDocsForVectorPolicy(col)
	if definitelyEmpty {
		snap.vectorHealthy = true
		return snap
	}
	if !probedVS {
		vs, vsErr = col.VectorIndexStatus(VectorIndexName)
		if vsErr == nil {
			snap.baseGraphGen = vs.BaseGraphGeneration
			snap.baseGraphGenKnown = true
		}
	}
	snap.vectorHealthy = vsErr == nil && !ShouldRebuildVectorIndex(vs, liveDocs, false)
	return snap
}

func isFatalStoreMaintenanceError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, backenddb.ErrClosed) ||
		errors.Is(err, backenddb.ErrReadOnly) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) ||
		errors.Is(err, os.ErrClosed)
}

func (s *Store) getColHygieneStamp(col *collections.Collection) (colHygieneStamp, bool) {
	if s == nil || col == nil {
		return colHygieneStamp{}, false
	}
	s.hygieneStampMu.RLock()
	defer s.hygieneStampMu.RUnlock()
	if s.colHygieneHealthy == nil {
		return colHygieneStamp{}, false
	}
	st, ok := s.colHygieneHealthy[col]
	return st, ok
}

func (s *Store) setColHygieneStamp(col *collections.Collection, st colHygieneStamp) {
	if s == nil || col == nil {
		return
	}
	s.hygieneStampMu.Lock()
	if s.colHygieneHealthy == nil {
		s.colHygieneHealthy = make(map[*collections.Collection]colHygieneStamp, 4)
	}
	s.colHygieneHealthy[col] = st
	s.hygieneStampMu.Unlock()
}

func (s *Store) clearColHygieneStamp(col *collections.Collection) {
	if s == nil || col == nil {
		return
	}
	s.hygieneStampMu.Lock()
	if s.colHygieneHealthy != nil {
		delete(s.colHygieneHealthy, col)
	}
	s.cleanColAssetRootValid = false
	s.hygieneStampMu.Unlock()
}

func (s *Store) invalidateCleanColAssetRoot() {
	if s == nil {
		return
	}
	s.hygieneStampMu.Lock()
	s.cleanColAssetRootValid = false
	s.hygieneStampMu.Unlock()
}

func (s *Store) colStampedCleanFast(assetRootDir string, col *collections.Collection) (clean bool, stampedSegs int) {
	if s == nil || col == nil {
		return true, 0
	}
	cs := col.Meta().Options.ColumnStore
	if cs == nil || !cs.Enabled || cs.ActiveManifest == nil {
		return true, 0
	}
	if s.scopeEmbeddingPendingForCol(col) {
		return false, 0
	}
	stamp, hasStamp := s.getColHygieneStamp(col)
	if !hasStamp || !stamp.nsDirsValid {
		return false, 0
	}
	if stamp.manifestGen != cs.ActiveManifest.Generation || stamp.mutationParts != cs.PhysicalMutationParts {
		return false, 0
	}
	snap := s.snapshotColHygieneState(col)
	if !snap.valid || !snap.vectorHealthy ||
		snap.manifestGen != stamp.manifestGen ||
		snap.mutationParts != stamp.mutationParts ||
		(stamp.baseGraphGenKnown && (!snap.baseGraphGenKnown || snap.baseGraphGen != stamp.baseGraphGen)) {
		return false, 0
	}
	if assetRootDir == "" {
		return false, 0
	}
	dirs, dirsOK := statColumnAssetNamespaceDirs(assetRootDir, col.Meta().Name)
	if !dirsOK || dirs != stamp.nsDirs {
		return false, 0
	}
	return true, stamp.colSegmentFiles
}

func (s *Store) columnAssetRootDir() string {
	if s != nil && s.backend != nil {
		if dir := strings.TrimSpace(s.backend.ColumnAssetRootDir()); dir != "" {
			return filepath.Clean(dir)
		}
	}
	if s == nil {
		return ""
	}
	cleanDir := filepath.Clean(strings.TrimSpace(s.cfg.DBDir()))
	if cleanDir == "" || cleanDir == "." {
		return ""
	}
	if IsLiveNestedMainDBLayout(cleanDir) {
		return filepath.Join(cleanDir, "maindb", "column_assets")
	}
	return filepath.Join(cleanDir, "column_assets")
}

func countColumnAssetSegmentsInDir(ctx context.Context, dir string) (int, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." {
		return 0, true, nil
	}
	if _, err := os.Stat(cleanDir); err != nil {
		if os.IsNotExist(err) {
			return 0, true, nil
		}
		return 0, false, err
	}
	count := 0
	walkOK := true
	walkErr := filepath.WalkDir(cleanDir, func(path string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if !os.IsNotExist(err) {
				walkOK = false
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		nameLow := strings.ToLower(d.Name())
		if strings.HasSuffix(nameLow, ".tca") || filepath.Base(filepath.Dir(path)) == "segments" {
			count++
		}
		return nil
	})
	if walkErr != nil && ctx.Err() != nil {
		return count, false, ctx.Err()
	}
	return count, walkOK, nil
}

// CountDBColumnAssetSegmentFilesContext counts .tca / segments files under
// dbDir's column_assets directory without walking leaf_vlog or value_vlog.
func CountDBColumnAssetSegmentFilesContext(ctx context.Context, dbDir string) (int, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dbDir))
	if cleanDir == "" || cleanDir == "." {
		return 0, nil
	}
	root := filepath.Join(cleanDir, "column_assets")
	if IsLiveNestedMainDBLayout(cleanDir) {
		root = filepath.Join(cleanDir, "maindb", "column_assets")
	}
	n, _, err := countColumnAssetSegmentsInDir(ctx, root)
	return n, err
}

func (s *Store) scopeEmbeddingPendingForCol(col *collections.Collection) bool {
	if s == nil || col == nil {
		return false
	}
	switch col {
	case s.RepoChunks:
		return s.EmbeddingPending("repo")
	case s.GHItems, s.GHComments:
		return s.EmbeddingPending("github")
	default:
		return false
	}
}

func (s *Store) canRebuildVectorIndexForCol(col *collections.Collection, allowPendingScope bool) bool {
	if s == nil || s.readOnly || !s.HasEmbedder() || col == nil || len(col.Meta().VectorIndexes) == 0 {
		return false
	}
	if !allowPendingScope && s.scopeEmbeddingPendingForCol(col) {
		return false
	}
	if col == s.AgentMemories {
		return s.HasMemoryVectors()
	}
	return true
}

func (s *Store) allColumnStoreCollections() []*collections.Collection {
	if s == nil {
		return nil
	}
	candidates := []*collections.Collection{s.GHItems, s.GHComments, s.AgentMemories, s.RepoChunks}
	out := make([]*collections.Collection, 0, len(candidates))
	for _, col := range candidates {
		if col == nil {
			continue
		}
		if cs := col.Meta().Options.ColumnStore; cs != nil && cs.Enabled {
			out = append(out, col)
		}
	}
	return out
}

func isPartCompactionUnmergeableAtCurrentGen(cs *collections.ColumnStoreConfig, hasStamp bool, stamp colHygieneStamp) bool {
	if !hasStamp || cs == nil || cs.ActiveManifest == nil {
		return false
	}
	return cs.PhysicalMutationParts == 0 &&
		stamp.unmergeableAtGen != 0 &&
		stamp.unmergeableAtGen == cs.ActiveManifest.Generation
}

// reachabilityLivePartUpperBound returns an authoritative upper bound on live
// manifest parts from a ColumnAssetReachabilityPlan. Multiple insert-only parts
// can share one .tca segment file (Segments.Total < LivePartsBefore), whereas
// every live TCS1PartImage part contributes a manifest record and active ref.
func reachabilityLivePartUpperBound(plan collections.ColumnAssetReachabilityPlan) int {
	ub := plan.Segments.Total
	if plan.Sources.ActiveManifestRefs > ub {
		ub = plan.Sources.ActiveManifestRefs
	}
	if plan.Sources.ManifestRecords > ub {
		ub = plan.Sources.ManifestRecords
	}
	return ub
}

func (s *Store) probeColumnAssetGCDryRun(ctx context.Context, col *collections.Collection, hasStamp bool, stamp colHygieneStamp) (collections.ColumnAssetGCStats, error, uint64, bool, error) {
	var (
		baseGraphGen      uint64
		baseGraphGenKnown bool
	)
	if len(col.Meta().VectorIndexes) > 0 {
		if vs, vsErr := col.VectorIndexStatus(VectorIndexName); vsErr == nil {
			baseGraphGen = vs.BaseGraphGeneration
			baseGraphGenKnown = true
		}
	}
	if hasStamp && stamp.baseGraphGenKnown && baseGraphGenKnown && baseGraphGen != stamp.baseGraphGen {
		if cErr := col.CloseVectorIndexPreparedSearchCache(); cErr != nil {
			return collections.ColumnAssetGCStats{}, nil, baseGraphGen, baseGraphGenKnown, cErr
		}
	}
	dry, dryErr := col.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true})
	if !hasStamp && dryErr == nil && dry.SegmentsEligible == 0 && len(col.Meta().VectorIndexes) > 0 &&
		(dry.Plan.Sources.PreparedRefs > 0 || dry.Plan.Sources.PreparedQueryRefs > 0 || dry.Plan.Sources.MappedResourcePins > 0) {
		// On the initial uncached probe for a handle, close any potentially
		// stale prepared search cache once and re-probe so a superseded HNSW or
		// scalar_u8 generation from an out-of-band RebuildVectorIndex cannot
		// mask eligible segments as protected.
		if cErr := col.CloseVectorIndexPreparedSearchCache(); cErr != nil {
			return dry, dryErr, baseGraphGen, baseGraphGenKnown, cErr
		}
		dry, dryErr = col.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true})
	}
	return dry, dryErr, baseGraphGen, baseGraphGenKnown, nil
}

func (s *Store) collectionNeedsColumnHygieneAtSnapshot(ctx context.Context, col *collections.Collection, dbSegs int, dbSegsOK bool) bool {
	if s == nil || col == nil || ctx.Err() != nil {
		return false
	}
	cs := col.Meta().Options.ColumnStore
	if cs == nil || !cs.Enabled || cs.ActiveManifest == nil {
		return false
	}
	manifestGenBefore := cs.ActiveManifest.Generation
	mutationPartsBefore := cs.PhysicalMutationParts
	stamp, hasStamp := s.getColHygieneStamp(col)
	assetRootDir := s.columnAssetRootDir()
	if hasStamp && stamp.nsDirsValid && dbSegsOK && dbSegs <= DefaultColumnAssetSegmentsSoftBudget {
		if clean, _ := s.colStampedCleanFast(assetRootDir, col); clean {
			return false
		}
	}
	colName := col.Meta().Name
	nsDirsBefore, nsDirsOKBefore := statColumnAssetNamespaceDirs(assetRootDir, colName)
	colDir := filepath.Join(assetRootDir, colName)
	colSegs, colSegsOK, _ := countColumnAssetSegmentsInDir(ctx, colDir)
	if hasStamp && dbSegsOK && dbSegs <= DefaultColumnAssetSegmentsSoftBudget && colSegsOK &&
		stamp.manifestGen == manifestGenBefore &&
		stamp.mutationParts == mutationPartsBefore &&
		stamp.colSegmentFiles == colSegs {
		snap := s.snapshotColHygieneState(col)
		if snap.valid && snap.vectorHealthy &&
			(!stamp.baseGraphGenKnown || (snap.baseGraphGenKnown && snap.baseGraphGen == stamp.baseGraphGen)) {
			return false
		}
	}
	dry, dryErr, baseGraphGen, baseGraphGenKnown, closeErr := s.probeColumnAssetGCDryRun(ctx, col, hasStamp, stamp)
	if closeErr != nil || dryErr != nil || dry.SegmentsEligible > 0 || !dry.Plan.Complete {
		return true
	}
	if s.canRebuildVectorIndexForCol(col, false) {
		if liveDocs, definitelyEmpty := CollectionLiveDocsForVectorPolicy(col); !definitelyEmpty {
			if vs, vsErr := col.VectorIndexStatus(VectorIndexName); vsErr != nil || ShouldRebuildVectorIndex(vs, liveDocs, false) {
				return true
			}
		}
	}
	pendingScope := s.scopeEmbeddingPendingForCol(col)
	if !pendingScope && !isPartCompactionUnmergeableAtCurrentGen(cs, hasStamp, stamp) {
		partUB := reachabilityLivePartUpperBound(dry.Plan)
		possiblePerCol := mutationPartsBefore >= DefaultTypedStorageCompactThreshold ||
			partUB >= DefaultTypedStorageCompactThreshold
		minSoftParts := softBudgetMinLiveParts(dbSegs, dbSegsOK)
		possibleSoft := (!dbSegsOK || dbSegs > DefaultColumnAssetSegmentsSoftBudget) &&
			partUB >= minSoftParts &&
			softBudgetMutationEligible(int(min(mutationPartsBefore, uint64(minPartsForSoftSegmentBudgetCompaction))), dbSegs, dbSegsOK)
		if possiblePerCol || possibleSoft {
			if _, definitelyEmpty := CollectionLiveDocsForVectorPolicy(col); !definitelyEmpty {
				plan, planErr := col.CompactStoragePlan(ctx, CompactStoragePlanOptionsForHygiene(HygieneMetadataOnlyThresholdBytes))
				if planErr != nil {
					return true
				}
				if ts, ok := plan.TypedStorage[col.Meta().Name]; ok && ts.Enabled {
					if ts.LivePartsBefore >= DefaultTypedStorageCompactThreshold || ts.MutationPartsBefore >= DefaultTypedStorageCompactThreshold {
						return true
					}
					if (!dbSegsOK || dbSegs > DefaultColumnAssetSegmentsSoftBudget) &&
						ts.LivePartsBefore >= minSoftParts &&
						softBudgetMutationEligible(ts.MutationPartsBefore, dbSegs, dbSegsOK) {
						return true
					}
				}
			}
		}
	}
	// Latch clean stamp only when 0 debt, healthy vector state, and 0 snapshot
	// pins were confirmed, scope embeddings are not pending backfill, and no
	// concurrent commit mutated the collection's manifest during the probe.
	if !pendingScope && colSegsOK && dry.Plan.Sources.PinnedRefs == 0 {
		colSegsNow, segOKNow, _ := countColumnAssetSegmentsInDir(ctx, colDir)
		nsDirsNow, nsDirsOKNow := statColumnAssetNamespaceDirs(assetRootDir, colName)
		afterSnap := s.snapshotColHygieneState(col)
		if segOKNow && colSegsNow == colSegs && afterSnap.valid && afterSnap.vectorHealthy &&
			afterSnap.manifestGen == manifestGenBefore &&
			afterSnap.mutationParts == mutationPartsBefore &&
			(!baseGraphGenKnown || (afterSnap.baseGraphGenKnown && afterSnap.baseGraphGen == baseGraphGen)) {
			unmergeableGen := uint64(0)
			if hasStamp && stamp.unmergeableAtGen == manifestGenBefore && mutationPartsBefore == 0 {
				unmergeableGen = stamp.unmergeableAtGen
			}
			validDirs := nsDirsOKBefore && nsDirsOKNow && nsDirsNow == nsDirsBefore
			var stampedDirs [8]storageHygieneDirStat
			if validDirs {
				stampedDirs = nsDirsNow
			}
			s.setColHygieneStamp(col, colHygieneStamp{
				manifestGen:       manifestGenBefore,
				mutationParts:     mutationPartsBefore,
				baseGraphGen:      afterSnap.baseGraphGen,
				colSegmentFiles:   colSegsNow,
				unmergeableAtGen:  unmergeableGen,
				baseGraphGenKnown: afterSnap.baseGraphGenKnown,
				nsDirs:            stampedDirs,
				nsDirsValid:       validDirs,
			})
		}
	}
	return false
}

// CollectionNeedsColumnHygiene reports whether col has reclaimable/incomplete
// column_assets segments or actionable typed-storage part fragmentation without
// mutating on-disk storage.
func (s *Store) CollectionNeedsColumnHygiene(ctx context.Context, col *collections.Collection) bool {
	if s == nil || col == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed || s.readOnly || s.manager == nil {
		return false
	}
	assetRootDir := s.columnAssetRootDir()
	if s.allColumnsStampedCleanFastLocked(assetRootDir) {
		return false
	}
	dbSegs, dbSegsOK, _ := countColumnAssetSegmentsInDir(ctx, assetRootDir)
	return s.collectionNeedsColumnHygieneAtSnapshot(ctx, col, dbSegs, dbSegsOK)
}

func (s *Store) allColumnsStampedCleanFastLocked(assetRootDir string) bool {
	if assetRootDir == "" {
		return false
	}
	s.hygieneStampMu.RLock()
	rootValid := s.cleanColAssetRootValid
	wantRootStat := s.cleanColAssetRootStat
	s.hygieneStampMu.RUnlock()
	if !rootValid {
		return false
	}
	curRootStat, ok := statStorageHygienePath(assetRootDir)
	if !ok || curRootStat != wantRootStat {
		return false
	}
	totalSegs := 0
	for _, c := range s.allColumnStoreCollections() {
		clean, segs := s.colStampedCleanFast(assetRootDir, c)
		if !clean {
			return false
		}
		totalSegs += segs
	}
	return totalSegs <= DefaultColumnAssetSegmentsSoftBudget
}

// NeedsColumnHygiene reports whether any ColumnStore collection in s has
// reclaimable/incomplete column_assets segments or actionable typed-storage
// part fragmentation.
func (s *Store) NeedsColumnHygiene(ctx context.Context) bool {
	if s == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed || s.readOnly || s.manager == nil || !s.HasEmbedder() {
		return false
	}
	assetRootDir := s.columnAssetRootDir()
	if s.allColumnsStampedCleanFastLocked(assetRootDir) {
		return false
	}
	rootStatBefore, rootStatOK := statStorageHygienePath(assetRootDir)
	dbSegs, dbSegsOK, _ := countColumnAssetSegmentsInDir(ctx, assetRootDir)
	cols := s.allColumnStoreCollections()
	for _, col := range cols {
		if s.collectionNeedsColumnHygieneAtSnapshot(ctx, col, dbSegs, dbSegsOK) {
			return true
		}
	}
	if rootStatOK && dbSegsOK && dbSegs <= DefaultColumnAssetSegmentsSoftBudget && ctx.Err() == nil {
		allStamped := true
		for _, col := range cols {
			if clean, _ := s.colStampedCleanFast(assetRootDir, col); !clean {
				allStamped = false
				break
			}
		}
		if allStamped {
			if rootStatAfter, okAfter := statStorageHygienePath(assetRootDir); okAfter && rootStatAfter == rootStatBefore {
				s.hygieneStampMu.Lock()
				s.cleanColAssetRootStat = rootStatBefore
				s.cleanColAssetRootValid = true
				s.hygieneStampMu.Unlock()
			}
		}
	}
	return false
}

// MaintainColumnHygieneIfNeeded inspects ColumnStore collections without
// blocking when clean and, when actionable typed-storage part fragmentation or
// reclaimable/incomplete column_assets segments exist, compacts fragmented
// parts, maintains vector serving continuity, advances durable fallback when
// required, and runs ColumnAssetGC.
func (s *Store) MaintainColumnHygieneIfNeeded(ctx context.Context) (bool, error) {
	if s == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.closeMu.RLock()
	skip := s.closed || s.readOnly || s.manager == nil || !s.HasEmbedder()
	s.closeMu.RUnlock()
	if skip {
		return false, nil
	}
	if !s.NeedsColumnHygiene(ctx) {
		return false, nil
	}
	if !s.maintainMu.LockContext(ctx) {
		return false, ctx.Err()
	}
	defer s.maintainMu.Unlock()
	s.closeMu.RLock()
	skip = s.closed || s.readOnly || s.manager == nil || !s.HasEmbedder()
	s.closeMu.RUnlock()
	if skip {
		return false, nil
	}
	return s.rebuildVectorIndexesContextLockedWithWork(ctx, false, false, false, nil, false, true, s.allColumnStoreCollections()...)
}

func (s *Store) compactCollectionColumnStoreLocked(ctx context.Context, col *collections.Collection, opts collections.ColumnStoreCompactOptions) (collections.ColumnStoreCompactStats, error) {
	defer s.InvalidateStorageHygieneCache()
	const maxAttempts = 6
	var (
		stats collections.ColumnStoreCompactStats
		err   error
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err = ctx.Err(); err != nil {
			return stats, err
		}
		if attempt > 0 {
			if fErr := s.manager.FlushAll(); fErr != nil {
				return stats, fErr
			}
		}
		stats, err = col.ColumnStoreCompact(ctx, opts)
		if err == nil {
			return stats, nil
		}
		if !isRetryableMaintainError(err) || attempt+1 >= maxAttempts {
			return stats, err
		}
		if isRetryableColumnAssetGCError(err) && s.backend != nil {
			if cpErr := s.backend.Checkpoint(); cpErr != nil {
				return stats, cpErr
			}
		}
		if waitErr := waitRetryBackoff(ctx, attempt); waitErr != nil {
			return stats, waitErr
		}
	}
	return stats, err
}

func (s *Store) rebuildVectorIndexesContext(ctx context.Context, force bool, gcAll bool, logf func(format string, args ...any), cols ...*collections.Collection) error {
	return s.rebuildVectorIndexesContextWithOptions(ctx, force, false, gcAll, logf, cols...)
}

func (s *Store) rebuildVectorIndexesContextWithOptions(ctx context.Context, force bool, forceEvenIfClean bool, gcAll bool, logf func(format string, args ...any), cols ...*collections.Collection) error {
	if s.readOnly || !s.HasEmbedder() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.maintainMu.LockContext(ctx) {
		return ctx.Err()
	}
	defer s.maintainMu.Unlock()
	_, err := s.rebuildVectorIndexesContextLockedWithWork(ctx, force, forceEvenIfClean, gcAll, logf, true, false, cols...)
	return err
}

func (s *Store) rebuildVectorIndexesContextLocked(ctx context.Context, force bool, gcAll bool, logf func(format string, args ...any), cols ...*collections.Collection) error {
	_, err := s.rebuildVectorIndexesContextLockedWithWork(ctx, force, false, gcAll, logf, true, false, cols...)
	return err
}

func (s *Store) rebuildVectorIndexesContextLockedWithWork(ctx context.Context, force bool, forceEvenIfClean bool, gcAll bool, logf func(format string, args ...any), allowPendingExplicit bool, isolateColErrors bool, cols ...*collections.Collection) (bool, error) {
	defer s.InvalidateStorageHygieneCache()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	totalStart := time.Now()
	flushStart := time.Now()
	if err := s.manager.FlushAll(); err != nil {
		return false, err
	}
	flushDur := time.Since(flushStart)
	var (
		gcCols             []*collections.Collection
		gcColSeen          = make(map[*collections.Collection]struct{}, len(cols)+4)
		rebuiltAny         bool
		compactedAny       bool
		rebuiltReqAny      bool
		compactedReqAny    bool
		softBudgetWarnAny  bool
		compactDur         time.Duration
		statusDur          time.Duration
		rebuildDur         time.Duration
		fallbackDur        time.Duration
		gcDur              time.Duration
		reasons            []string
		repoChunksChecked  bool
		repoChunksMutated  bool
		repoChunksLiveDocs uint64
		repoChunksReason   string
	)
	addGCCol := func(col *collections.Collection) {
		if col == nil {
			return
		}
		if _, ok := gcColSeen[col]; ok {
			return
		}
		gcColSeen[col] = struct{}{}
		gcCols = append(gcCols, col)
	}
	emitLog := func(resErr error) {
		if logf == nil {
			return
		}
		totalDur := time.Since(totalStart)
		if !rebuiltAny && !compactedAny && !softBudgetWarnAny && resErr == nil && totalDur < 5*time.Second {
			return
		}
		reasonStr := strings.Join(reasons, ";")
		if reasonStr == "" {
			reasonStr = "none"
		}
		logf("[store] vector index sync: rebuilt=%t compacted=%t total=%s flush=%s compact=%s status=%s rebuild=%s fallback=%s gc=%s reasons=[%s] err=%v",
			rebuiltAny, compactedAny, totalDur.Round(time.Millisecond), flushDur.Round(time.Millisecond), compactDur.Round(time.Millisecond),
			statusDur.Round(time.Millisecond), rebuildDur.Round(time.Millisecond), fallbackDur.Round(time.Millisecond), gcDur.Round(time.Millisecond), reasonStr, resErr)
	}

	type colWorkItem struct {
		col               *collections.Collection
		colName           string
		softBudgetOnly    bool
		softBudgetSkipped bool
		allowPending      bool
		liveDocs          uint64
		definitelyEmpty   bool
		csEnabled         bool
		hasActiveManifest bool
		manifestGen       uint64
		mutationParts     uint64
		stamp             colHygieneStamp
		hasStamp          bool
		nsDirsBefore      [8]storageHygieneDirStat
		nsDirsOKBefore    bool
		colSegs           int
		colSegsOK         bool
		fastCleanHygiene  bool
		probedGC          bool
		dry               collections.ColumnAssetGCStats
		dryErr            error
		baseGraphGen      uint64
		baseGraphGenKnown bool
		needsGC           bool
		hasTSPlan         bool
		ts                collections.TypedStorageCompactionStats
		compactParts      bool
		unmergeableAtGen  uint64
		partCleanGen      uint64
	}

	assetRootDir := s.columnAssetRootDir()
	dbSegs, dbSegsOK, _ := countColumnAssetSegmentsInDir(ctx, assetRootDir)

	seenInput := make(map[*collections.Collection]struct{}, len(cols)+4)
	items := make([]colWorkItem, 0, len(cols)+4)
	for _, col := range cols {
		if col == nil {
			continue
		}
		if _, dup := seenInput[col]; dup {
			continue
		}
		cs := col.Meta().Options.ColumnStore
		csEnabled := cs != nil && cs.Enabled
		if len(col.Meta().VectorIndexes) == 0 && !csEnabled {
			continue
		}
		seenInput[col] = struct{}{}
		items = append(items, colWorkItem{
			col:          col,
			colName:      col.Meta().Name,
			allowPending: allowPendingExplicit,
		})
	}
	if !force && dbSegsOK && dbSegs > DefaultColumnAssetSegmentsSoftBudget {
		for _, extra := range s.allColumnStoreCollections() {
			if _, dup := seenInput[extra]; dup {
				continue
			}
			if s.scopeEmbeddingPendingForCol(extra) {
				continue
			}
			seenInput[extra] = struct{}{}
			items = append(items, colWorkItem{
				col:            extra,
				colName:        extra.Meta().Name,
				softBudgetOnly: true,
			})
		}
	}

	var isolatedColErrs []error
	handleIsolatedColErr := func(col *collections.Collection, colName, phase string, softOnly bool, err error) bool {
		if (!softOnly && !isolateColErrors) || isFatalStoreMaintenanceError(ctx, err) {
			return false
		}
		softBudgetWarnAny = true
		s.clearColHygieneStamp(col)
		if col == s.RepoChunks {
			s.InvalidateRepoVectorPolicyCache()
		}
		tag := "isolated"
		if softOnly {
			tag = "soft_budget"
		}
		reasons = append(reasons, fmt.Sprintf("%s:%s_%s_err(%v)", colName, tag, phase, err))
		if !softOnly {
			isolatedColErrs = append(isolatedColErrs, fmt.Errorf("%s (%s): %w", colName, phase, err))
		}
		return true
	}

	totalEligibleGCSegments := 0
	for i := range items {
		it := &items[i]
		if err := ctx.Err(); err != nil {
			if it.col == s.RepoChunks {
				s.InvalidateRepoVectorPolicyCache()
			}
			emitLog(err)
			return false, err
		}
		it.liveDocs, it.definitelyEmpty = CollectionLiveDocsForVectorPolicy(it.col)
		cs := it.col.Meta().Options.ColumnStore
		it.csEnabled = cs != nil && cs.Enabled
		if it.csEnabled && cs.ActiveManifest != nil {
			it.hasActiveManifest = true
			it.manifestGen = cs.ActiveManifest.Generation
			it.mutationParts = cs.PhysicalMutationParts
		}
		it.stamp, it.hasStamp = s.getColHygieneStamp(it.col)
		if it.hasStamp {
			it.unmergeableAtGen = it.stamp.unmergeableAtGen
		}
		if it.definitelyEmpty {
			if it.col == s.RepoChunks && !it.softBudgetOnly {
				s.InvalidateRepoVectorPolicyCache()
			}
			if err := it.col.CloseVectorIndexPreparedSearchCache(); err != nil {
				if handleIsolatedColErr(it.col, it.colName, "close_cache", it.softBudgetOnly, err) {
					it.softBudgetSkipped = true
					continue
				}
				emitLog(err)
				return false, fmt.Errorf("close vector prepared search cache on %s: %w", it.colName, err)
			}
			if it.hasActiveManifest {
				it.probedGC = true
				it.dry, it.dryErr = it.col.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true})
				if it.dryErr != nil || it.dry.SegmentsEligible > 0 || !it.dry.Plan.Complete {
					it.needsGC = true
					if it.dryErr == nil && it.dry.SegmentsEligible > 0 {
						totalEligibleGCSegments += it.dry.SegmentsEligible
					}
				}
			}
			continue
		}
		if !it.hasActiveManifest {
			continue
		}
		it.nsDirsBefore, it.nsDirsOKBefore = statColumnAssetNamespaceDirs(assetRootDir, it.colName)
		it.colSegs, it.colSegsOK, _ = countColumnAssetSegmentsInDir(ctx, filepath.Join(assetRootDir, it.colName))
		if !force && !gcAll && dbSegsOK && dbSegs <= DefaultColumnAssetSegmentsSoftBudget && it.colSegsOK &&
			it.hasStamp &&
			it.stamp.manifestGen == it.manifestGen &&
			it.stamp.mutationParts == it.mutationParts &&
			it.stamp.colSegmentFiles == it.colSegs {
			it.fastCleanHygiene = true
			it.baseGraphGen = it.stamp.baseGraphGen
			it.baseGraphGenKnown = it.stamp.baseGraphGenKnown
			it.partCleanGen = it.manifestGen
			continue
		}
		var closeErr error
		it.probedGC = true
		it.dry, it.dryErr, it.baseGraphGen, it.baseGraphGenKnown, closeErr = s.probeColumnAssetGCDryRun(ctx, it.col, it.hasStamp, it.stamp)
		if closeErr != nil {
			if handleIsolatedColErr(it.col, it.colName, "probe_cache", it.softBudgetOnly, closeErr) {
				it.softBudgetSkipped = true
				continue
			}
			if it.col == s.RepoChunks {
				s.InvalidateRepoVectorPolicyCache()
			}
			emitLog(closeErr)
			return false, fmt.Errorf("close vector prepared search cache on %s: %w", it.colName, closeErr)
		}
		if it.dryErr != nil || it.dry.SegmentsEligible > 0 || !it.dry.Plan.Complete {
			it.needsGC = true
			if it.dryErr == nil && it.dry.SegmentsEligible > 0 {
				totalEligibleGCSegments += it.dry.SegmentsEligible
			}
		}
		if !it.allowPending && s.scopeEmbeddingPendingForCol(it.col) {
			continue
		}
		if isPartCompactionUnmergeableAtCurrentGen(cs, it.hasStamp, it.stamp) {
			it.partCleanGen = it.manifestGen
			continue
		}
		partUB := reachabilityLivePartUpperBound(it.dry.Plan)
		possiblePerCol := it.mutationParts >= DefaultTypedStorageCompactThreshold ||
			partUB >= DefaultTypedStorageCompactThreshold
		possibleSoft := (!dbSegsOK || dbSegs > DefaultColumnAssetSegmentsSoftBudget) &&
			partUB >= softBudgetMinLiveParts(dbSegs, dbSegsOK)
		if !possiblePerCol && !possibleSoft {
			it.partCleanGen = it.manifestGen
			continue
		}
		plan, planErr := it.col.CompactStoragePlan(ctx, CompactStoragePlanOptionsForHygiene(HygieneMetadataOnlyThresholdBytes))
		if planErr != nil {
			if handleIsolatedColErr(it.col, it.colName, "plan", it.softBudgetOnly, planErr) {
				it.softBudgetSkipped = true
				it.needsGC = false
				continue
			}
			if it.col == s.RepoChunks {
				s.InvalidateRepoVectorPolicyCache()
			}
			emitLog(planErr)
			return false, fmt.Errorf("plan typed storage compaction on %s: %w", it.colName, planErr)
		}
		if ts, ok := plan.TypedStorage[it.colName]; ok && ts.Enabled {
			it.hasTSPlan = true
			it.ts = ts
			if ts.LivePartsBefore < DefaultTypedStorageCompactThreshold && ts.MutationPartsBefore < DefaultTypedStorageCompactThreshold {
				it.partCleanGen = it.manifestGen
			}
		} else {
			it.partCleanGen = it.manifestGen
		}
	}

	projectedDBSegments := dbSegs - totalEligibleGCSegments
	if projectedDBSegments < 0 {
		projectedDBSegments = 0
	}
	for i := range items {
		it := &items[i]
		if it.definitelyEmpty || !it.hasTSPlan {
			continue
		}
		if it.ts.LivePartsBefore >= DefaultTypedStorageCompactThreshold || it.ts.MutationPartsBefore >= DefaultTypedStorageCompactThreshold {
			it.compactParts = true
			if saved := it.ts.LivePartsBefore - 1; saved > 0 {
				projectedDBSegments -= saved
			}
		}
	}
	if !dbSegsOK || projectedDBSegments > DefaultColumnAssetSegmentsSoftBudget {
		cands := make([]softBudgetCompactionCandidate, 0, len(items))
		for i := range items {
			it := &items[i]
			if it.definitelyEmpty || it.compactParts || !it.hasTSPlan {
				continue
			}
			cands = append(cands, softBudgetCompactionCandidate{
				index:         i,
				colName:       it.colName,
				liveParts:     it.ts.LivePartsBefore,
				mutationParts: it.ts.MutationPartsBefore,
				totalBytes:    it.ts.ColumnAssetsTotalBytes,
			})
		}
		for _, idx := range selectSoftBudgetCompactionIndexes(cands, projectedDBSegments, dbSegsOK) {
			it := &items[idx]
			it.compactParts = true
			if saved := it.ts.LivePartsBefore - 1; saved > 0 {
				projectedDBSegments -= saved
			}
		}
	}

	for i := range items {
		it := &items[i]
		if err := ctx.Err(); err != nil {
			if it.col == s.RepoChunks {
				s.InvalidateRepoVectorPolicyCache()
			}
			emitLog(err)
			return false, err
		}
		if it.softBudgetSkipped {
			continue
		}
		if it.definitelyEmpty {
			if it.needsGC {
				addGCCol(it.col)
			}
			continue
		}
		if it.softBudgetOnly && !it.compactParts && !it.needsGC {
			continue
		}

		forceColRebuild := force && !it.softBudgetOnly
		forceColEvenIfClean := forceEvenIfClean && !it.softBudgetOnly
		didColCompact := false
		if it.compactParts {
			cStart := time.Now()
			cStats, cErr := s.compactCollectionColumnStoreLocked(ctx, it.col, collections.ColumnStoreCompactOptions{
				MergeInsertOnlyParts: true,
			})
			compactDur += time.Since(cStart)
			if cErr != nil {
				if handleIsolatedColErr(it.col, it.colName, "compact", it.softBudgetOnly, cErr) {
					continue
				}
				if it.col == s.RepoChunks {
					s.InvalidateRepoVectorPolicyCache()
				}
				emitLog(cErr)
				return false, fmt.Errorf("compact column store on %s: %w", it.colName, cErr)
			}
			if cStats.Compacted {
				didColCompact = true
				compactedAny = true
				if !it.softBudgetOnly {
					compactedReqAny = true
				}
				it.unmergeableAtGen = 0
				it.partCleanGen = 0
				if cStats.PartsAfter < DefaultTypedStorageCompactThreshold && cStats.MutationPartsAfter < DefaultTypedStorageCompactThreshold {
					if postSnap := s.snapshotColHygieneState(it.col); postSnap.valid {
						it.partCleanGen = postSnap.manifestGen
					}
				}
				reasons = append(reasons, fmt.Sprintf("%s:column_compact(parts=%d->%d,mut=%d->%d)",
					it.colName, cStats.PartsBefore, cStats.PartsAfter, cStats.MutationPartsBefore, cStats.MutationPartsAfter))
				addGCCol(it.col)
				if shouldForceVectorRebuildAfterCompact(cStats, s.canRebuildVectorIndexForCol(it.col, it.allowPending)) {
					forceColRebuild = true
				}
			} else if csNow := it.col.Meta().Options.ColumnStore; csNow != nil && csNow.ActiveManifest != nil && csNow.PhysicalMutationParts == 0 {
				it.unmergeableAtGen = csNow.ActiveManifest.Generation
				it.partCleanGen = csNow.ActiveManifest.Generation
			} else {
				it.partCleanGen = 0
			}
		}

		rebuilt := false
		reason := ""
		if (!it.softBudgetOnly || didColCompact || forceColRebuild) && s.canRebuildVectorIndexForCol(it.col, it.allowPending) {
			var (
				cStatusDur  time.Duration
				cRebuildDur time.Duration
				err         error
			)
			rebuilt, cStatusDur, cRebuildDur, reason, err = s.rebuildCollectionVectorIndexLockedDetailed(ctx, it.col, it.liveDocs, forceColRebuild, forceColEvenIfClean)
			statusDur += cStatusDur
			rebuildDur += cRebuildDur
			if reason != "" {
				reasons = append(reasons, it.colName+":"+reason)
			}
			if rebuilt {
				rebuiltAny = true
				if !it.softBudgetOnly {
					rebuiltReqAny = true
				}
			}
			if err != nil {
				if handleIsolatedColErr(it.col, it.colName, "rebuild", it.softBudgetOnly, err) {
					if didColCompact {
						addGCCol(it.col)
					}
					continue
				}
				if it.col == s.RepoChunks {
					s.InvalidateRepoVectorPolicyCache()
				}
				emitLog(err)
				return false, fmt.Errorf("rebuild vector index on %s: %w", it.colName, err)
			}
			if rebuilt && !didColCompact && it.partCleanGen == it.manifestGen {
				if postSnap := s.snapshotColHygieneState(it.col); postSnap.valid && postSnap.mutationParts < DefaultTypedStorageCompactThreshold {
					it.partCleanGen = postSnap.manifestGen
				}
			} else if rebuilt && didColCompact && it.partCleanGen != 0 {
				if postSnap := s.snapshotColHygieneState(it.col); postSnap.valid && postSnap.mutationParts < DefaultTypedStorageCompactThreshold {
					it.partCleanGen = postSnap.manifestGen
				}
			}
		}

		if it.col == s.RepoChunks && (!it.softBudgetOnly || didColCompact || rebuilt) {
			repoChunksChecked = true
			repoChunksMutated = didColCompact || rebuilt
			repoChunksLiveDocs = it.liveDocs
			repoChunksReason = reason
		}

		if it.csEnabled {
			if rebuilt || didColCompact || it.needsGC {
				addGCCol(it.col)
			} else if (it.allowPending || !s.scopeEmbeddingPendingForCol(it.col)) &&
				it.partCleanGen != 0 && it.partCleanGen == it.manifestGen &&
				it.probedGC && it.dryErr == nil && it.dry.Plan.Complete &&
				it.dry.SegmentsEligible == 0 && it.dry.Plan.Sources.PinnedRefs == 0 {
				colSegsNow, segOKNow, _ := countColumnAssetSegmentsInDir(ctx, filepath.Join(assetRootDir, it.colName))
				nsDirsNow, nsDirsOKNow := statColumnAssetNamespaceDirs(assetRootDir, it.colName)
				afterSnap := s.snapshotColHygieneState(it.col)
				if it.hasActiveManifest && it.colSegsOK && segOKNow && colSegsNow == it.colSegs &&
					afterSnap.valid && afterSnap.vectorHealthy &&
					afterSnap.manifestGen == it.manifestGen &&
					afterSnap.mutationParts == it.mutationParts &&
					(!it.baseGraphGenKnown || (afterSnap.baseGraphGenKnown && afterSnap.baseGraphGen == it.baseGraphGen)) {
					validDirs := it.nsDirsOKBefore && nsDirsOKNow && nsDirsNow == it.nsDirsBefore
					var stampedDirs [8]storageHygieneDirStat
					if validDirs {
						stampedDirs = nsDirsNow
					}
					s.setColHygieneStamp(it.col, colHygieneStamp{
						manifestGen:       it.manifestGen,
						mutationParts:     it.mutationParts,
						baseGraphGen:      afterSnap.baseGraphGen,
						colSegmentFiles:   colSegsNow,
						unmergeableAtGen:  it.unmergeableAtGen,
						baseGraphGenKnown: afterSnap.baseGraphGenKnown,
						nsDirs:            stampedDirs,
						nsDirsValid:       validDirs,
					})
				} else {
					s.clearColHygieneStamp(it.col)
				}
			}
		}
	}

	updateRepoVectorHealthy := func() {
		if !repoChunksChecked {
			return
		}
		if strings.HasPrefix(repoChunksReason, "status_err(") || repoChunksReason == "empty_after_retry" {
			s.InvalidateRepoVectorPolicyCache()
			return
		}
		if repoChunksMutated {
			if liveDocs, definitelyEmpty := CollectionLiveDocsForVectorPolicy(s.RepoChunks); !definitelyEmpty {
				s.MarkRepoVectorPolicyHealthy(liveDocs)
			} else {
				s.InvalidateRepoVectorPolicyCache()
			}
			return
		}
		s.MarkRepoVectorPolicyHealthy(repoChunksLiveDocs)
	}
	if len(gcCols) == 0 {
		updateRepoVectorHealthy()
		joinedErr := errors.Join(isolatedColErrs...)
		emitLog(joinedErr)
		return compactedAny || rebuiltAny, joinedErr
	}
	if err := ctx.Err(); err != nil {
		if repoChunksChecked {
			s.InvalidateRepoVectorPolicyCache()
		}
		emitLog(err)
		return false, err
	}
	unmergeableByCol := make(map[*collections.Collection]uint64, len(items))
	partCleanGenByCol := make(map[*collections.Collection]uint64, len(items))
	allowPendingByCol := make(map[*collections.Collection]bool, len(items))
	softBudgetOnlyByCol := make(map[*collections.Collection]bool, len(items))
	for i := range items {
		if items[i].unmergeableAtGen != 0 {
			unmergeableByCol[items[i].col] = items[i].unmergeableAtGen
		}
		if items[i].partCleanGen != 0 {
			partCleanGenByCol[items[i].col] = items[i].partCleanGen
		}
		if items[i].allowPending {
			allowPendingByCol[items[i].col] = true
		}
		if items[i].softBudgetOnly {
			softBudgetOnlyByCol[items[i].col] = true
		}
	}
	if rebuiltAny || compactedAny {
		// Advance the shared durable fallback root past newly superseded
		// column/graph generations once before sweeping gcCols so ColumnAssetGC
		// physically reclaims old HNSW and part assets in a single pass.
		fallbackCol := gcCols[0]
		for _, c := range gcCols {
			if !softBudgetOnlyByCol[c] {
				fallbackCol = c
				break
			}
		}
		fallbackStart := time.Now()
		fbErr := fallbackCol.AdvanceColumnAssetDurableFallback(ctx)
		fallbackDur = time.Since(fallbackStart)
		if fbErr != nil {
			if !rebuiltReqAny && !compactedReqAny && !isFatalStoreMaintenanceError(ctx, fbErr) {
				softBudgetWarnAny = true
				reasons = append(reasons, fmt.Sprintf("soft_budget_fallback_err(%v)", fbErr))
				for _, c := range gcCols {
					if softBudgetOnlyByCol[c] {
						s.clearColHygieneStamp(c)
					}
				}
			} else {
				if repoChunksChecked {
					s.InvalidateRepoVectorPolicyCache()
				}
				emitLog(fbErr)
				return compactedAny || rebuiltAny, fmt.Errorf("advance column asset durable fallback: %w", fbErr)
			}
		}
	}
	gcStart := time.Now()
	didGCWork := false
	for _, col := range gcCols {
		if err := ctx.Err(); err != nil {
			if repoChunksChecked {
				s.InvalidateRepoVectorPolicyCache()
			}
			gcDur = time.Since(gcStart)
			emitLog(err)
			return compactedAny || rebuiltAny || didGCWork, err
		}
		isSoftOnly := softBudgetOnlyByCol[col]
		// Release any superseded prepared search handles (including scalar_u8
		// quantized mmap views) before running ColumnAssetGC so stale generation
		// assets are not pinned against reclamation.
		if err := col.CloseVectorIndexPreparedSearchCache(); err != nil {
			if handleIsolatedColErr(col, col.Meta().Name, "gc_cache", isSoftOnly, err) {
				continue
			}
			if repoChunksChecked {
				s.InvalidateRepoVectorPolicyCache()
			}
			gcDur = time.Since(gcStart)
			emitLog(err)
			return compactedAny || rebuiltAny || didGCWork, fmt.Errorf("close vector prepared search cache on %s: %w", col.Meta().Name, err)
		}
		gcClean, deletedAny, gcSnap, expectedPostGCSegs, evacuatedCleanGen, err := s.gcColumnAssetsDetailed(ctx, col, allowPendingByCol[col])
		if deletedAny {
			didGCWork = true
		}
		if err != nil {
			s.clearColHygieneStamp(col)
			if handleIsolatedColErr(col, col.Meta().Name, "gc", isSoftOnly, err) {
				continue
			}
			if repoChunksChecked {
				s.InvalidateRepoVectorPolicyCache()
			}
			gcDur = time.Since(gcStart)
			emitLog(err)
			return compactedAny || rebuiltAny || didGCWork, fmt.Errorf("column asset gc on %s: %w", col.Meta().Name, err)
		}
		assessedPartGen := partCleanGenByCol[col]
		if evacuatedCleanGen != 0 {
			assessedPartGen = evacuatedCleanGen
		}
		if gcClean && gcSnap.valid && gcSnap.vectorHealthy && assessedPartGen != 0 && gcSnap.manifestGen == assessedPartGen &&
			(allowPendingByCol[col] || !s.scopeEmbeddingPendingForCol(col)) {
			colName := col.Meta().Name
			nsDirsBefore, nsDirsOKBefore := statColumnAssetNamespaceDirs(assetRootDir, colName)
			colSegsNow, segOKNow, _ := countColumnAssetSegmentsInDir(ctx, filepath.Join(assetRootDir, colName))
			nsDirsNow, nsDirsOKNow := statColumnAssetNamespaceDirs(assetRootDir, colName)
			afterSnap := s.snapshotColHygieneState(col)
			if segOKNow && (expectedPostGCSegs < 0 || colSegsNow == expectedPostGCSegs) &&
				afterSnap.valid && afterSnap.vectorHealthy &&
				afterSnap.manifestGen == gcSnap.manifestGen &&
				afterSnap.mutationParts == gcSnap.mutationParts &&
				afterSnap.baseGraphGenKnown == gcSnap.baseGraphGenKnown &&
				afterSnap.baseGraphGen == gcSnap.baseGraphGen {
				unmergeableGen := uint64(0)
				if uGen := unmergeableByCol[col]; uGen != 0 && uGen == gcSnap.manifestGen && gcSnap.mutationParts == 0 {
					unmergeableGen = uGen
				}
				validDirs := expectedPostGCSegs >= 0 && colSegsNow == expectedPostGCSegs &&
					nsDirsOKBefore && nsDirsOKNow && nsDirsNow == nsDirsBefore
				var stampedDirs [8]storageHygieneDirStat
				if validDirs {
					stampedDirs = nsDirsNow
				}
				s.setColHygieneStamp(col, colHygieneStamp{
					manifestGen:       gcSnap.manifestGen,
					mutationParts:     gcSnap.mutationParts,
					baseGraphGen:      gcSnap.baseGraphGen,
					colSegmentFiles:   colSegsNow,
					unmergeableAtGen:  unmergeableGen,
					baseGraphGenKnown: gcSnap.baseGraphGenKnown,
					nsDirs:            stampedDirs,
					nsDirsValid:       validDirs,
				})
			} else {
				s.clearColHygieneStamp(col)
			}
		} else {
			s.clearColHygieneStamp(col)
		}
	}
	gcDur = time.Since(gcStart)
	updateRepoVectorHealthy()
	joinedErr := errors.Join(isolatedColErrs...)
	emitLog(joinedErr)
	return compactedAny || rebuiltAny || didGCWork, joinedErr
}

// isRetryableVectorIndexRebuildError reports whether err is a strictly
// pre-commit concurrent manifest-progress rejection (for example, when gomap's
// online-delta background auto-compaction publishes a newer column-graph
// generation during RebuildVectorIndex's preparePublication lock handoff).
// Ambiguous commits, recovery-required/closed/read-only errors, context
// cancellation, and actual schema modifications are never retried.
func isAllowedVectorIndexRebuildRetryLeaf(err error) (hasRetryable bool, allowed bool) {
	if err == nil {
		return false, true
	}
	if backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrColumnAssetReachabilityIncomplete) ||
		errors.Is(err, backenddb.ErrClosed) ||
		errors.Is(err, backenddb.ErrReadOnly) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrClosed) {
		return false, false
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false, false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return false, false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		hasRetry := false
		for _, child := range joined.Unwrap() {
			if child == nil {
				continue
			}
			childRetry, childAllowed := isAllowedVectorIndexRebuildRetryLeaf(child)
			if !childAllowed {
				return false, false
			}
			if childRetry {
				hasRetry = true
			}
		}
		return hasRetry, true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		if inner := wrapped.Unwrap(); inner != nil {
			return isAllowedVectorIndexRebuildRetryLeaf(inner)
		}
	}
	if errors.Is(err, collections.ErrConcurrentMutation) {
		return true, true
	}
	msg := err.Error()
	if strings.Contains(msg, "concurrent schema modification detected") &&
		strings.Contains(msg, "diff=manifest_progress") {
		return true, true
	}
	// Ordered root publication and column-asset/compaction preflight join these
	// pre-apply stage markers alongside ErrConcurrentMutation. Permit them
	// strictly as companions to a retryable cause (never standalone).
	if errors.Is(err, backenddb.ErrStorageMaintenancePublishPreApplyFailed) ||
		msg == "collections: column asset rewrite publish preflight failed" {
		return false, true
	}
	return false, false
}

func isRetryableVectorIndexRebuildError(err error) bool {
	if err == nil {
		return false
	}
	hasRetryable, allowed := isAllowedVectorIndexRebuildRetryLeaf(err)
	return hasRetryable && allowed
}

func isRetryableOrderedRootPublishConflict(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, backenddb.ErrConcurrentModification) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "durable-root candidate base changed:") ||
		strings.Contains(msg, "concurrent modification detected during ordered root publish") ||
		strings.Contains(msg, "concurrent modification detected during ordered root group publish")
}

func isRetryableMaintainError(err error) bool {
	if err == nil ||
		backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrColumnAssetReachabilityIncomplete) ||
		errors.Is(err, backenddb.ErrClosed) ||
		errors.Is(err, backenddb.ErrReadOnly) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrClosed) {
		return false
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return false
	}
	return isRetryableVectorIndexRebuildError(err) ||
		isRetryableColumnAssetGCError(err) ||
		isRetryableOrderedRootPublishConflict(err) ||
		errors.Is(err, backenddb.ErrCompactStorageAuditStale) ||
		errors.Is(err, backenddb.ErrRecoverableRootSetStale)
}

func waitRetryBackoff(ctx context.Context, attempt int) error {
	delay := time.Duration(attempt+1) * 10 * time.Millisecond
	if delay > 50*time.Millisecond {
		delay = 50 * time.Millisecond
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func shouldForceVectorRebuildAfterCompact(cStats collections.ColumnStoreCompactStats, canRebuild bool) bool {
	if !canRebuild || !cStats.Compacted {
		return false
	}
	// Mutation rewrites replace row sets and should force a vector rebuild.
	// Insert-only merges (MutationPartsBefore == 0) defer to
	// ShouldRebuildVectorIndexReason so if the engine invalidates the base graph
	// (RebuildNeeded=true) it still rebuilds, whereas if the graph remains valid
	// with an active online delta below threshold it avoids an unnecessary HNSW
	// rebuild.
	return cStats.MutationPartsBefore > 0
}

type softBudgetCompactionCandidate struct {
	index         int
	colName       string
	liveParts     int
	mutationParts int
	totalBytes    int64
}

func softBudgetMinLiveParts(dbSegs int, dbSegsOK bool) int {
	if dbSegsOK && dbSegs > DefaultColumnAssetSegmentsWarnBudget {
		return minPartsForWarnSegmentBudgetCompaction
	}
	return minPartsForSoftSegmentBudgetCompaction
}

func softBudgetMutationEligible(mutationParts int, dbSegs int, dbSegsOK bool) bool {
	if mutationParts == 0 || mutationParts >= minPartsForSoftSegmentBudgetCompaction {
		return true
	}
	return dbSegsOK && dbSegs > DefaultColumnAssetSegmentsWarnBudget
}

// selectSoftBudgetCompactionIndexes chooses collections to compact under
// DB-wide column_assets segment pressure. Pass 1 (target <= 80) selects
// collections with >=8 live parts that are either insert-only (0 mutations) or
// have >=8 mutation parts so a few mutations never trigger full rewrites under
// ordinary pressure. If projected segments still exceed the warning threshold
// (>96), Pass 2 admits eligible collections with >=4 live parts (including 1..7
// mutation parts) down to <=96 so telemetry warnings are resolved.
func selectSoftBudgetCompactionIndexes(cands []softBudgetCompactionCandidate, projectedDBSegments int, dbSegsOK bool) []int {
	if len(cands) == 0 || (dbSegsOK && projectedDBSegments <= DefaultColumnAssetSegmentsSoftBudget) {
		return nil
	}
	selected := make([]bool, len(cands))
	var out []int
	runPass := func(targetBudget int, minLiveParts int, allowLowMutation bool) {
		var eligible []int
		for i, c := range cands {
			if selected[i] || c.liveParts < minLiveParts {
				continue
			}
			if !allowLowMutation && c.mutationParts > 0 && c.mutationParts < minPartsForSoftSegmentBudgetCompaction {
				continue
			}
			eligible = append(eligible, i)
		}
		sort.Slice(eligible, func(a, b int) bool {
			ia, ib := cands[eligible[a]], cands[eligible[b]]
			if ia.liveParts != ib.liveParts {
				return ia.liveParts > ib.liveParts
			}
			if ia.mutationParts != ib.mutationParts {
				return ia.mutationParts > ib.mutationParts
			}
			if ia.totalBytes != ib.totalBytes {
				return ia.totalBytes < ib.totalBytes
			}
			return ia.colName < ib.colName
		})
		for _, pos := range eligible {
			if dbSegsOK && projectedDBSegments <= targetBudget {
				break
			}
			selected[pos] = true
			out = append(out, cands[pos].index)
			if saved := cands[pos].liveParts - 1; saved > 0 {
				projectedDBSegments -= saved
			}
		}
	}
	runPass(DefaultColumnAssetSegmentsSoftBudget, minPartsForSoftSegmentBudgetCompaction, false)
	if dbSegsOK && projectedDBSegments > DefaultColumnAssetSegmentsWarnBudget {
		runPass(DefaultColumnAssetSegmentsWarnBudget, minPartsForWarnSegmentBudgetCompaction, true)
	}
	return out
}

func (s *Store) rebuildCollectionVectorIndexLocked(ctx context.Context, col *collections.Collection, liveDocs uint64, force bool) (bool, error) {
	rebuilt, _, _, _, err := s.rebuildCollectionVectorIndexLockedDetailed(ctx, col, liveDocs, force, false)
	return rebuilt, err
}

func (s *Store) rebuildCollectionVectorIndexLockedDetailed(ctx context.Context, col *collections.Collection, liveDocs uint64, force bool, forceEvenIfClean bool) (bool, time.Duration, time.Duration, string, error) {
	const maxAttempts = 6
	sawConcurrentProgress := false
	var (
		lastErr    error
		statusDur  time.Duration
		rebuildDur time.Duration
		lastReason string
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return false, statusDur, rebuildDur, lastReason, err
		}
		if attempt > 0 {
			if err := s.manager.FlushAll(); err != nil {
				return false, statusDur, rebuildDur, lastReason, err
			}
			var definitelyEmpty bool
			liveDocs, definitelyEmpty = CollectionLiveDocsForVectorPolicy(col)
			if definitelyEmpty {
				if err := col.CloseVectorIndexPreparedSearchCache(); err != nil {
					return false, statusDur, rebuildDur, "empty_after_retry", err
				}
				return sawConcurrentProgress, statusDur, rebuildDur, "empty_after_retry", nil
			}
		}
		stStart := time.Now()
		status, statusErr := col.VectorIndexStatus(VectorIndexName)
		statusDur += time.Since(stStart)
		if statusErr == nil {
			shouldRebuild, reason := ShouldRebuildVectorIndexReason(status, liveDocs, force)
			lastReason = reason
			if !shouldRebuild && forceEvenIfClean {
				shouldRebuild = true
				lastReason = "force_rebuild"
			}
			if !shouldRebuild {
				return sawConcurrentProgress, statusDur, rebuildDur, lastReason, nil
			}
		} else {
			lastReason = fmt.Sprintf("status_err(%v)", statusErr)
		}
		rbStart := time.Now()
		_, err := col.RebuildVectorIndex(VectorIndexName)
		rebuildDur += time.Since(rbStart)
		if err == nil {
			return true, statusDur, rebuildDur, lastReason, nil
		}
		lastErr = err
		if !isRetryableVectorIndexRebuildError(err) || attempt+1 >= maxAttempts {
			return false, statusDur, rebuildDur, lastReason, err
		}
		sawConcurrentProgress = true
	}
	return false, statusDur, rebuildDur, lastReason, lastErr
}

func isAllowedColumnAssetGCStaleLeaf(err error) (isStaleSentinel bool, allowed bool) {
	if err == nil {
		return false, true
	}
	if backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrColumnAssetReachabilityIncomplete) ||
		errors.Is(err, backenddb.ErrClosed) ||
		errors.Is(err, backenddb.ErrReadOnly) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrClosed) {
		return false, false
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false, false
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return false, false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		hasStale := false
		for _, child := range joined.Unwrap() {
			if child == nil {
				continue
			}
			childStale, childAllowed := isAllowedColumnAssetGCStaleLeaf(child)
			if !childAllowed {
				return false, false
			}
			if childStale {
				hasStale = true
			}
		}
		return hasStale, true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		if inner := wrapped.Unwrap(); inner != nil {
			return isAllowedColumnAssetGCStaleLeaf(inner)
		}
	}
	if errors.Is(err, backenddb.ErrRecoverableRootSetStale) || errors.Is(err, collections.ErrColumnAssetGCPlanStale) {
		return true, true
	}
	// RecoverableRootSet.Revalidate joins ErrRecoverableRootSetStale with
	// internal rootpublication.ErrInvalidCandidate ("invalid root publication candidate").
	// Permit it strictly as a companion to a stale sentinel (never standalone).
	if err.Error() == "invalid root publication candidate" {
		return false, true
	}
	return false, false
}

func isRetryableColumnAssetGCError(err error) bool {
	if err == nil {
		return false
	}
	hasStale, allowed := isAllowedColumnAssetGCStaleLeaf(err)
	return hasStale && allowed
}

func shouldRetryColumnAssetGC(stats collections.ColumnAssetGCStats, err error) bool {
	// Any already-unlinked segments in stats.SegmentsDeleted were validated
	// pre-unlink and durably directory-synced by ColumnAssetGC's deleter.finish
	// (if Sync or Close failed, that OS/close error is joined into err and
	// rejected fail-closed by isRetryableColumnAssetGCError). Untouched
	// remaining segments can therefore be safely re-planned from fresh roots.
	_ = stats
	return isRetryableColumnAssetGCError(err)
}

// canEvacuateUnknownColumnSegments reports whether an incomplete column-asset
// reachability plan can be safely self-healed by forcing a column-store
// compaction to evacuate live refs out of canonical unknown segments (such as a
// shared segment-000001.tca with untracked interior/prefix bytes). Any
// non-canonical file, unreferenced unknown file, missing segment, uncertain
// ref, out-of-bounds ref, quarantine mismatch, or unconvertible pin stays
// strictly fail-closed.
func canEvacuateUnknownColumnSegments(plan collections.ColumnAssetReachabilityPlan) bool {
	if plan.Complete ||
		plan.Segments.Unknown <= 0 ||
		plan.Refs.Uncertain != 0 ||
		plan.Segments.Missing != 0 ||
		plan.Segments.OutOfBoundsRefs != 0 ||
		plan.Segments.QuarantineSegmentMismatches != 0 ||
		plan.MappedResources.UnconvertiblePins != 0 ||
		len(plan.SegmentEntries) == 0 {
		return false
	}
	unknownCount := 0
	for _, entry := range plan.SegmentEntries {
		if entry.Status != collections.ColumnAssetReachabilitySegmentUnknown {
			continue
		}
		unknownCount++
		if entry.FileID == 0 || entry.ProtectedBytes <= 0 {
			return false
		}
	}
	return unknownCount == plan.Segments.Unknown
}

// gcColumnAssetsWithRetry runs ColumnAssetGC (with safe opt-in unpublished tail
// truncation) under a single end-to-end bounded retry budget on transient
// recoverable-root or plan-identity churn. It keeps MaxStalePlanRetries=0 so
// every single pass is filtered by shouldRetryColumnAssetGC (ensuring joined
// close/sync/I/O errors are never hidden by an inner retry) and avoids calling
// s.backend.Checkpoint() between stale-plan retries (which creates extra
// durable-root publication churn under concurrent vector compaction;
// gcColumnAssetsDetailed already advances the durable fallback root explicitly
// whenever SegmentsRetainedByRecoverableRoots > 0).
const (
	maxMaintainNonGCAttempts       = 8
	maxMaintainTotalAttempts       = 16
	columnAssetGCMaxRetryAttempts  = 16
	columnAssetGCMaxProgressPasses = 128
)

func maintainRetryPolicy(err error) (isGC bool, maxAttempts int, waitFn func(context.Context, int) error) {
	if isRetryableColumnAssetGCError(err) {
		return true, columnAssetGCMaxRetryAttempts, waitColumnAssetGCRetryBackoff
	}
	return false, maxMaintainNonGCAttempts, waitRetryBackoff
}

// runMaintainRetryLoop retries Maintain with class-specific failure budgets
// and backoff counters while enforcing an overall attempt cap so maintainMu
// cannot be held past maxMaintainTotalAttempts. It intentionally avoids
// calling s.backend.Checkpoint() between stale-plan retries: under concurrent
// vector compaction that adds durable-root churn without resolving live
// publication races.
func runMaintainRetryLoop(
	ctx context.Context,
	step func(context.Context) (collections.TextIndexMaintenanceManagerStats, error),
	waitFn func(isGC bool, ctx context.Context, classAttempt int) error,
) (collections.TextIndexMaintenanceManagerStats, error) {
	var (
		stats      collections.TextIndexMaintenanceManagerStats
		err        error
		gcFailures int
		nonGCFails int
		totalTries int
	)
	for {
		if err = ctx.Err(); err != nil {
			return stats, err
		}
		stats, err = step(ctx)
		if err == nil || !isRetryableMaintainError(err) {
			return stats, err
		}
		totalTries++
		isGC, maxAttempts, defaultWait := maintainRetryPolicy(err)
		var classAttempt int
		if isGC {
			classAttempt = gcFailures
			gcFailures++
		} else {
			classAttempt = nonGCFails
			nonGCFails++
		}
		if classAttempt+1 >= maxAttempts || totalTries >= maxMaintainTotalAttempts {
			return stats, err
		}
		if waitFn != nil {
			if waitErr := waitFn(isGC, ctx, classAttempt); waitErr != nil {
				return stats, waitErr
			}
			continue
		}
		if waitErr := defaultWait(ctx, classAttempt); waitErr != nil {
			return stats, waitErr
		}
	}
}

func waitColumnAssetGCRetryBackoff(ctx context.Context, attempt int) error {
	shift := attempt
	if shift > 3 {
		shift = 3
	}
	delay := 5 * time.Millisecond << shift
	if delay > 25*time.Millisecond {
		delay = 25 * time.Millisecond
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Store) gcColumnAssetsWithRetry(ctx context.Context, col *collections.Collection) (collections.ColumnAssetGCStats, colHygieneProbeSnapshot, error) {
	defer s.InvalidateStorageHygieneCache()
	var (
		lastStats              collections.ColumnAssetGCStats
		lastSnap               colHygieneProbeSnapshot
		lastErr                error
		cumulativeDeleted      int
		cumulativeBytesDeleted int64
		stalledAttempts        int
		totalPasses            int
	)
	opts := collections.ColumnAssetGCOptions{
		TruncateUnpublishedTails: true,
		MaxStalePlanRetries:      0,
	}
	for {
		if err := ctx.Err(); err != nil {
			return lastStats, lastSnap, err
		}
		snapBefore := s.snapshotColHygieneState(col)
		var (
			stats collections.ColumnAssetGCStats
			err   error
		)
		if s.columnAssetGCFn != nil {
			stats, err = s.columnAssetGCFn(ctx, col, opts)
		} else {
			stats, err = col.ColumnAssetGC(ctx, opts)
		}
		passDeleted := stats.SegmentsDeleted
		priorDeleted := cumulativeDeleted
		priorBytesDeleted := cumulativeBytesDeleted
		if passDeleted > 0 {
			cumulativeDeleted += passDeleted
			if stats.BytesDeleted > 0 {
				cumulativeBytesDeleted += stats.BytesDeleted
			}
		}
		if priorDeleted > 0 {
			stats.SegmentsDeleted = priorDeleted + max(passDeleted, 0)
			stats.BytesDeleted = priorBytesDeleted + max(stats.BytesDeleted, 0)
			stats.SegmentsEligible = priorDeleted + stats.SegmentsEligible
			stats.BytesEligible = priorBytesDeleted + stats.BytesEligible
		}
		if err == nil {
			return stats, snapBefore, nil
		}
		lastStats = stats
		lastSnap = snapBefore
		lastErr = err
		totalPasses++
		if !shouldRetryColumnAssetGC(stats, err) {
			return stats, snapBefore, err
		}
		if passDeleted > 0 {
			// Real forward progress (validated, directory-synced unlinks) must
			// not consume the stalled-retry budget when a concurrent writer or
			// compaction advances the recoverable root set mid-sweep.
			stalledAttempts = 0
		} else {
			stalledAttempts++
		}
		if stalledAttempts >= columnAssetGCMaxRetryAttempts || totalPasses >= columnAssetGCMaxProgressPasses {
			return lastStats, lastSnap, lastErr
		}
		waitAttempt := stalledAttempts - 1
		if waitAttempt < 0 {
			waitAttempt = 0
		}
		if waitErr := waitColumnAssetGCRetryBackoff(ctx, waitAttempt); waitErr != nil {
			return lastStats, lastSnap, waitErr
		}
	}
}

func columnAssetGCStatsClean(stats collections.ColumnAssetGCStats) bool {
	return stats.Plan.Complete &&
		stats.SegmentsDeleted == stats.SegmentsEligible &&
		stats.SegmentsRetainedByRecoverableRoots == 0 &&
		stats.SegmentsRetainedByExternalPins == 0 &&
		stats.Plan.Sources.PinnedRefs == 0
}

// gcColumnAssets runs ColumnAssetGC with safe unpublished-tail truncation,
// advances the durable fallback root if eligible segments were retained only by
// a previous recoverable root, and, if reachability still fails closed solely
// because live refs reside in canonical unknown segments (for example, shared
// segment-000001.tca with a dead prefix/gap), executes a single bounded
// evacuation pass via ColumnStoreCompact(Force: true) before retrying GC once.
// Caller must hold s.maintainMu.
func (s *Store) gcColumnAssets(ctx context.Context, col *collections.Collection) error {
	_, _, _, _, _, err := s.gcColumnAssetsDetailed(ctx, col, false)
	return err
}

func expectedRemainingColumnAssetSegments(stats collections.ColumnAssetGCStats) int {
	if !stats.Plan.Complete || stats.Plan.Segments.Total < 0 {
		return -1
	}
	rem := stats.Plan.Segments.Total - max(stats.SegmentsDeleted, 0)
	if rem < 0 {
		return -1
	}
	return rem
}

func (s *Store) gcColumnAssetsDetailed(ctx context.Context, col *collections.Collection, allowPendingScope bool) (clean bool, deletedAny bool, gcSnap colHygieneProbeSnapshot, expectedPostGCSegs int, evacuatedCleanGen uint64, err error) {
	stats, snap, err := s.gcColumnAssetsWithRetry(ctx, col)
	if stats.SegmentsDeleted > 0 {
		deletedAny = true
	}
	if err == nil {
		if stats.SegmentsRetainedByRecoverableRoots > 0 {
			if fbErr := col.AdvanceColumnAssetDurableFallback(ctx); fbErr != nil {
				return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, fmt.Errorf("advance column asset durable fallback for retained segments: %w", fbErr)
			}
			if cacheErr := col.CloseVectorIndexPreparedSearchCache(); cacheErr != nil {
				return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, fmt.Errorf("close vector prepared search cache for retained segments: %w", cacheErr)
			}
			retryStats, retrySnap, retryErr := s.gcColumnAssetsWithRetry(ctx, col)
			if retryStats.SegmentsDeleted > 0 {
				deletedAny = true
			}
			if retryErr != nil {
				return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, retryErr
			}
			return columnAssetGCStatsClean(retryStats), deletedAny, retrySnap, expectedRemainingColumnAssetSegments(retryStats), 0, nil
		}
		return columnAssetGCStatsClean(stats), deletedAny, snap, expectedRemainingColumnAssetSegments(stats), 0, nil
	}
	if !errors.Is(err, collections.ErrColumnAssetReachabilityIncomplete) {
		return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, err
	}
	cs := col.Meta().Options.ColumnStore
	if cs == nil || !cs.Enabled {
		return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, err
	}
	dry, dryErr := col.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{
		DryRun:         true,
		SegmentDetails: true,
	})
	if dryErr != nil || !canEvacuateUnknownColumnSegments(dry.Plan) {
		return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, err
	}
	cStats, compactErr := s.compactCollectionColumnStoreLocked(ctx, col, collections.ColumnStoreCompactOptions{
		Force: true,
	})
	if compactErr != nil {
		return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, fmt.Errorf("evacuate unknown column segment: %w", compactErr)
	}
	deletedAny = true
	if cStats.PartsAfter < DefaultTypedStorageCompactThreshold && cStats.MutationPartsAfter < DefaultTypedStorageCompactThreshold {
		if postEvacSnap := s.snapshotColHygieneState(col); postEvacSnap.valid {
			evacuatedCleanGen = postEvacSnap.manifestGen
		}
	}
	if s.canRebuildVectorIndexForCol(col, allowPendingScope) {
		liveDocs, definitelyEmpty := CollectionLiveDocsForVectorPolicy(col)
		if !definitelyEmpty {
			rebuiltAfterEvac, rebuildErr := s.rebuildCollectionVectorIndexLocked(ctx, col, liveDocs, true)
			if rebuildErr != nil {
				return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, fmt.Errorf("rebuild vector index after unknown segment evacuation: %w", rebuildErr)
			}
			if rebuiltAfterEvac && evacuatedCleanGen != 0 {
				if postRebuildSnap := s.snapshotColHygieneState(col); postRebuildSnap.valid && postRebuildSnap.mutationParts < DefaultTypedStorageCompactThreshold {
					evacuatedCleanGen = postRebuildSnap.manifestGen
				}
			}
		}
	}
	if fbErr := col.AdvanceColumnAssetDurableFallback(ctx); fbErr != nil {
		return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, fmt.Errorf("advance column asset durable fallback after evacuation: %w", fbErr)
	}
	if cacheErr := col.CloseVectorIndexPreparedSearchCache(); cacheErr != nil {
		return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, fmt.Errorf("close vector prepared search cache after evacuation: %w", cacheErr)
	}
	retryStats, retrySnap, retryErr := s.gcColumnAssetsWithRetry(ctx, col)
	if retryStats.SegmentsDeleted > 0 {
		deletedAny = true
	}
	if retryErr != nil {
		return false, deletedAny, colHygieneProbeSnapshot{}, -1, 0, retryErr
	}
	return columnAssetGCStatsClean(retryStats), deletedAny, retrySnap, expectedRemainingColumnAssetSegments(retryStats), evacuatedCleanGen, nil
}

// EmbeddingPending reports whether scope ("repo" or "github") has been indexed
// lexically on an embedding-enabled store and is awaiting background embedding backfill.
func (s *Store) EmbeddingPending(scope string) bool {
	if !s.HasEmbedder() {
		return false
	}
	rec, ok, err := s.GetSyncState(scope)
	if err != nil || !ok {
		return false
	}
	hasDocs := false
	switch scope {
	case "repo":
		hasDocs = rec.FilesIndexed > 0 || rec.ChunksIndexed > 0
	case "github":
		hasDocs = rec.IssuesCount > 0 || rec.PRsCount > 0 || rec.CommentsCount > 0
	}
	if !hasDocs {
		return false
	}
	return strings.TrimSpace(rec.EmbedProvider) == "" && strings.TrimSpace(rec.EmbedFingerprint) == ""
}

// VerifyEmbeddingForScope checks that indexed documents in scope ("repo" or "github")
// were embedded with the currently configured embedding model before vector/hybrid search.
func (s *Store) VerifyEmbeddingForScope(scope string) error {
	if !s.HasEmbedder() {
		return nil
	}
	rec, ok, err := s.GetSyncState(scope)
	if err != nil || !ok {
		return err
	}
	hasDocs := false
	switch scope {
	case "repo":
		hasDocs = rec.FilesIndexed > 0 || rec.ChunksIndexed > 0
	case "github":
		hasDocs = rec.IssuesCount > 0 || rec.PRsCount > 0 || rec.CommentsCount > 0
	}
	if !hasDocs {
		return nil
	}
	if strings.TrimSpace(rec.EmbedProvider) == "" && strings.TrimSpace(rec.EmbedFingerprint) == "" {
		return ErrEmbeddingBackfillPending
	}
	if !rec.MatchesEmbedding(s.cfg.Embedding) {
		return fmt.Errorf("embedding model mismatch for %s (indexed with provider=%q model=%q dims=%d; current provider=%q model=%q dims=%d): run sync to re-embed existing corpus",
			scope, rec.EmbedProvider, rec.EmbedModel, rec.EmbedDims,
			s.cfg.Embedding.Provider, s.cfg.Embedding.Model, s.cfg.Embedding.Dimensions)
	}
	return nil
}

// NeedsEmbeddingBackfill reports whether this embedding-enabled store has not yet
// completed embeddings for repo or (when enabled) github scopes.
func (s *Store) NeedsEmbeddingBackfill() bool {
	if !s.HasEmbedder() {
		return false
	}
	if rec, ok, err := s.GetSyncState("repo"); err == nil {
		if !ok || (rec.FilesIndexed == 0 && rec.ChunksIndexed == 0) || s.EmbeddingPending("repo") {
			return true
		}
	}
	if !s.cfg.IsCorpus() && !s.cfg.DisableGitHub && strings.TrimSpace(s.cfg.GitHubRepo) != "" {
		if _, ok, err := s.GetSyncState("github"); err == nil {
			if !ok || s.EmbeddingPending("github") {
				return true
			}
		}
	}
	return false
}

// NeedsEmbeddingResync reports whether any indexed scope needs re-embedding due to
// an embedding model or configuration change.
func (s *Store) NeedsEmbeddingResync() bool {
	if !s.HasEmbedder() {
		return false
	}
	return s.VerifyEmbeddingForScope("repo") != nil || s.VerifyEmbeddingForScope("github") != nil
}

// GetSyncState loads one named state document from sync_state ("repo" or "github"),
// serving repeat reads from an in-memory cache kept coherent by PutSyncState.
func (s *Store) GetSyncState(key string) (SyncStateRecord, bool, error) {
	s.syncStateMu.RLock()
	if s.syncStateLoaded != nil && s.syncStateLoaded[key] {
		rec, ok := s.syncStateCache[key]
		s.syncStateMu.RUnlock()
		return rec, ok, nil
	}
	observedGen := s.syncStateGen
	s.syncStateMu.RUnlock()

	raw, err := doccodec.GetJSON(s.SyncState, []byte(key))
	if err != nil {
		return SyncStateRecord{}, false, err
	}
	if len(raw) == 0 {
		s.syncStateMu.Lock()
		if s.syncStateLoaded != nil && s.syncStateGen == observedGen {
			delete(s.syncStateCache, key)
			s.syncStateLoaded[key] = true
		}
		s.syncStateMu.Unlock()
		return SyncStateRecord{}, false, nil
	}
	var rec SyncStateRecord
	if err := DecodeSyncStateRecord(raw, &rec); err != nil {
		return SyncStateRecord{}, false, err
	}
	s.syncStateMu.Lock()
	if s.syncStateLoaded != nil && s.syncStateGen == observedGen {
		s.syncStateCache[key] = rec
		s.syncStateLoaded[key] = true
		if s.syncStatePersistedAt != nil && !rec.SyncedAt.IsZero() {
			s.syncStatePersistedAt[key] = rec.SyncedAt
		}
	}
	s.syncStateMu.Unlock()
	return rec, true, nil
}

// DecodeSyncStateRecord decodes a SyncStateRecord JSON document using buger/jsonparser.
func DecodeSyncStateRecord(raw []byte, rec *SyncStateRecord) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "schema_version":
			rec.SchemaVersion, err = jsoncodec.Int(val, dt)
		case "github_repo":
			rec.GitHubRepo, err = jsoncodec.String(val, dt, &scratch)
		case "repo_dir":
			rec.RepoDir, err = jsoncodec.String(val, dt, &scratch)
		case "source_kind":
			rec.SourceKind, err = jsoncodec.String(val, dt, &scratch)
		case "head_sha":
			rec.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
		case "working_tree_clean":
			rec.WorkingTreeClean, err = jsoncodec.BoolPtr(val, dt)
		case "base_invalidated":
			rec.BaseInvalidated, err = jsoncodec.Bool(val, dt)
		case "old_text_docs":
			rec.OldTextDocs, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "files_indexed":
			rec.FilesIndexed, err = jsoncodec.Int(val, dt)
		case "chunks_indexed":
			rec.ChunksIndexed, err = jsoncodec.Int(val, dt)
		case "symbols_indexed":
			rec.SymbolsIndexed, err = jsoncodec.Int(val, dt)
		case "edges_indexed":
			rec.EdgesIndexed, err = jsoncodec.Int(val, dt)
		case "caption_anchors_count":
			rec.CaptionAnchorsCount, err = jsoncodec.Int(val, dt)
		case "caption_anchors_count_set":
			rec.CaptionAnchorsCountSet, err = jsoncodec.Bool(val, dt)
		case "edges_backfill_pending":
			rec.EdgesBackfillPending, err = jsoncodec.Bool(val, dt)
		case "files_skipped":
			rec.FilesSkipped, err = jsoncodec.Int(val, dt)
		case "issues_count":
			rec.IssuesCount, err = jsoncodec.Int(val, dt)
		case "prs_count":
			rec.PRsCount, err = jsoncodec.Int(val, dt)
		case "comments_count":
			rec.CommentsCount, err = jsoncodec.Int(val, dt)
		case "last_issue_at":
			rec.LastIssueAt, err = jsoncodec.DecodeTime(val, dt)
		case "last_pr_at":
			rec.LastPRAt, err = jsoncodec.DecodeTime(val, dt)
		case "last_issue_observed_at":
			rec.LastIssueObservedAt, err = jsoncodec.DecodeTime(val, dt)
		case "last_pr_observed_at":
			rec.LastPRObservedAt, err = jsoncodec.DecodeTime(val, dt)
		case "last_pr_probe_fingerprint":
			rec.LastPRProbeFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "synced_at":
			rec.SyncedAt, err = jsoncodec.DecodeTime(val, dt)
		case "embed_provider":
			rec.EmbedProvider, err = jsoncodec.String(val, dt, &scratch)
		case "embed_model":
			rec.EmbedModel, err = jsoncodec.String(val, dt, &scratch)
		case "embed_dims":
			rec.EmbedDims, err = jsoncodec.Int(val, dt)
		case "embed_fingerprint":
			rec.EmbedFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "bot_config_fingerprint":
			rec.BotConfigFingerprint, err = jsoncodec.String(val, dt, &scratch)
		case "chunk_config_fingerprint":
			rec.ChunkConfigFingerprint, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// PutSyncState upserts one named state document in sync_state.
func (s *Store) PutSyncState(key string, rec SyncStateRecord) error {
	rec.SchemaVersion = SchemaVersion
	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return err
	}
	id := []byte(key)

	s.syncStateMu.Lock()
	defer s.syncStateMu.Unlock()
	s.syncStateGen++

	_, err = doccodec.UpsertJSON(s.SyncState, id, raw)
	if err != nil {
		if s.syncStateLoaded != nil {
			delete(s.syncStateCache, key)
			delete(s.syncStateLoaded, key)
		}
		return err
	}
	if s.syncStateLoaded != nil {
		s.syncStateCache[key] = rec
		s.syncStateLoaded[key] = true
		if s.syncStatePersistedAt != nil {
			persistedAt := rec.SyncedAt
			if persistedAt.IsZero() {
				persistedAt = time.Now().UTC()
			}
			s.syncStatePersistedAt[key] = persistedAt
		}
	}
	return nil
}

// TouchSyncState updates the in-memory sync_state cache without writing to
// TreeDB, avoiding idle COW index.db write amplification when a poll observes
// zero changes. LastPersistedSyncStateAt continues to track the last disk write.
func (s *Store) TouchSyncState(key string, rec SyncStateRecord) {
	if s == nil {
		return
	}
	rec.SchemaVersion = SchemaVersion
	s.syncStateMu.Lock()
	defer s.syncStateMu.Unlock()
	s.syncStateGen++
	if s.syncStateLoaded != nil {
		s.syncStateCache[key] = rec
		s.syncStateLoaded[key] = true
	}
}

// LastPersistedSyncStateAt returns the last SyncedAt timestamp persisted to
// disk for key via PutSyncState (or loaded from disk via GetSyncState).
func (s *Store) LastPersistedSyncStateAt(key string) time.Time {
	if s == nil {
		return time.Time{}
	}
	s.syncStateMu.RLock()
	defer s.syncStateMu.RUnlock()
	if s.syncStatePersistedAt == nil {
		return time.Time{}
	}
	return s.syncStatePersistedAt[key]
}

// SyncStateEqualExceptSyncedAt reports whether two SyncStateRecords are
// identical in all durable metadata fields other than SyncedAt and SchemaVersion.
func SyncStateEqualExceptSyncedAt(a, b SyncStateRecord) bool {
	wtEq := (a.WorkingTreeClean == nil && b.WorkingTreeClean == nil) ||
		(a.WorkingTreeClean != nil && b.WorkingTreeClean != nil && *a.WorkingTreeClean == *b.WorkingTreeClean)
	return a.GitHubRepo == b.GitHubRepo &&
		a.RepoDir == b.RepoDir &&
		a.SourceKind == b.SourceKind &&
		a.HeadSHA == b.HeadSHA &&
		wtEq &&
		a.BaseInvalidated == b.BaseInvalidated &&
		slices.Equal(a.OldTextDocs, b.OldTextDocs) &&
		a.FilesIndexed == b.FilesIndexed &&
		a.ChunksIndexed == b.ChunksIndexed &&
		a.SymbolsIndexed == b.SymbolsIndexed &&
		a.EdgesIndexed == b.EdgesIndexed &&
		a.CaptionAnchorsCount == b.CaptionAnchorsCount &&
		a.CaptionAnchorsCountSet == b.CaptionAnchorsCountSet &&
		a.EdgesBackfillPending == b.EdgesBackfillPending &&
		a.FilesSkipped == b.FilesSkipped &&
		a.IssuesCount == b.IssuesCount &&
		a.PRsCount == b.PRsCount &&
		a.CommentsCount == b.CommentsCount &&
		a.LastIssueAt.Equal(b.LastIssueAt) &&
		a.LastPRAt.Equal(b.LastPRAt) &&
		a.LastIssueObservedAt.Equal(b.LastIssueObservedAt) &&
		a.LastPRObservedAt.Equal(b.LastPRObservedAt) &&
		a.LastPRProbeFingerprint == b.LastPRProbeFingerprint &&
		a.EmbedProvider == b.EmbedProvider &&
		a.EmbedModel == b.EmbedModel &&
		a.EmbedDims == b.EmbedDims &&
		a.EmbedFingerprint == b.EmbedFingerprint &&
		a.BotConfigFingerprint == b.BotConfigFingerprint &&
		a.ChunkConfigFingerprint == b.ChunkConfigFingerprint
}

// IndexStorageSummary captures O(1) TreeDB text-v2 index status counters for status reporting.
type IndexStorageSummary struct {
	Collection          string `json:"collection"`
	LiveDocuments       uint64 `json:"live_documents"`
	DeletedDocuments    uint64 `json:"deleted_documents"`
	PostingBlocks       uint64 `json:"posting_blocks"`
	SealedPostingBlocks uint64 `json:"sealed_posting_blocks"`
	MicroPostingBlocks  uint64 `json:"micro_posting_blocks"`
	DeltaPostingBlocks  uint64 `json:"delta_posting_blocks"`
	StalePostings       uint64 `json:"stale_postings"`
	RootGeneration      uint64 `json:"root_generation"`
}

// StorageSummaries inspects O(1) TreeDB text-v2 index status counters across all indexed collections.
func (s *Store) StorageSummaries() ([]IndexStorageSummary, error) {
	cols := []*collections.Collection{s.RepoChunks, s.RepoSymbols, s.GHItems, s.GHComments, s.AgentMemories, s.Facts}
	out := make([]IndexStorageSummary, 0, len(cols))
	for _, col := range cols {
		if col == nil {
			continue
		}
		st, err := col.TextIndexStatus(TextIndexName)
		if err != nil {
			return nil, fmt.Errorf("text index status %s: %w", col.Meta().Name, err)
		}
		if !st.Ready || st.FailClosed {
			return nil, fmt.Errorf("text index status %s unavailable (ready=%v fail_closed=%v reason=%q)", col.Meta().Name, st.Ready, st.FailClosed, st.FailClosedReason)
		}
		out = append(out, IndexStorageSummary{
			Collection:          col.Meta().Name,
			LiveDocuments:       st.LiveDocuments,
			DeletedDocuments:    st.DeletedDocuments,
			PostingBlocks:       st.PostingBlocks,
			SealedPostingBlocks: st.SealedPostingBlocks,
			MicroPostingBlocks:  st.MicroPostingBlocks,
			DeltaPostingBlocks:  st.DeltaPostingBlocks,
			StalePostings:       st.StalePostings,
			RootGeneration:      st.RootGeneration,
		})
	}
	return out, nil
}

// NeedsStorageCompaction reports whether any text-v2 indexed collection has
// tombstones (DeletedDocuments > 0) or stale postings (StalePostings > 0) that
// benefit from storage compaction.
func (s *Store) NeedsStorageCompaction() (bool, error) {
	summaries, err := s.StorageSummaries()
	if err != nil {
		return false, err
	}
	for _, sum := range summaries {
		if sum.DeletedDocuments > 0 || sum.StalePostings > 0 {
			return true, nil
		}
	}
	return false, nil
}

func dirBytes(dir string) int64 {
	var total int64
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// LeafLogBytes returns the total on-disk bytes in leaf_vlog (supporting both
// direct DBDir/leaf_vlog and maindb/leaf_vlog layouts).
func (s *Store) LeafLogBytes() int64 {
	if s == nil {
		return 0
	}
	dbDir := s.cfg.DBDir()
	return dirBytes(filepath.Join(dbDir, "leaf_vlog")) + dirBytes(filepath.Join(dbDir, "maindb", "leaf_vlog"))
}

// ValueLogBytes returns the total on-disk bytes in value_vlog (supporting both
// direct DBDir/value_vlog and maindb/value_vlog layouts).
func (s *Store) ValueLogBytes() int64 {
	if s == nil {
		return 0
	}
	dbDir := s.cfg.DBDir()
	return dirBytes(filepath.Join(dbDir, "value_vlog")) + dirBytes(filepath.Join(dbDir, "maindb", "value_vlog"))
}

// NeedsLeafCompaction reports whether accumulated COW leaf_vlog segments are
// large enough (> 256 MiB and > 2x value_vlog) to warrant storage compaction
// even after a fresh cold sync with zero tombstones.
func (s *Store) NeedsLeafCompaction() bool {
	if s == nil {
		return false
	}
	leafBytes := s.LeafLogBytes()
	if leafBytes <= 256<<20 {
		return false
	}
	valBytes := s.ValueLogBytes()
	return leafBytes > valBytes*2
}

// DiskUsageBytes returns total on-disk bytes in the TreeDB directory.
func (s *Store) DiskUsageBytes() int64 {
	var total int64
	_ = filepath.Walk(s.cfg.DBDir(), func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// DBDirStorageUsage captures single-pass on-disk byte counts and column-asset
// segment file count for one TreeDB storage directory.
type DBDirStorageUsage struct {
	TotalBytes              int64
	IndexDBBytes            int64
	LeafLogBytes            int64
	ValueLogBytes           int64
	ColumnAssetsBytes       int64
	ColumnAssetSegmentFiles int
}

// IsLiveNestedMainDBLayout reports whether dbDir uses the legacy nested TreeDB
// directory layout (maindb/index.db exists while root index.db does not).
func IsLiveNestedMainDBLayout(dbDir string) bool {
	cleanDir := filepath.Clean(strings.TrimSpace(dbDir))
	if cleanDir == "" || cleanDir == "." {
		return false
	}
	if _, err := os.Stat(filepath.Join(cleanDir, "index.db")); err == nil {
		return false
	}
	_, err := os.Stat(filepath.Join(cleanDir, "maindb", "index.db"))
	return err == nil
}

// ScanDBDirStorageUsage walks dbDir once and aggregates total bytes, index.db,
// leaf_vlog, value_vlog, column_assets bytes, and column-asset segment file count.
// It supports both the flat layout (dbDir/{index.db,leaf_vlog,value_vlog}) and
// the legacy live nested layout (dbDir/maindb/{index.db,leaf_vlog,value_vlog}).
func ScanDBDirStorageUsage(dbDir string) DBDirStorageUsage {
	out, _ := ScanDBDirStorageUsageContext(context.Background(), dbDir)
	return out
}

// ScanDBDirStorageUsageContext walks dbDir once while honoring ctx cancellation
// and deadlines, aggregating total bytes, index.db, leaf_vlog, value_vlog,
// column_assets bytes, and column-asset segment file count.
func ScanDBDirStorageUsageContext(ctx context.Context, dbDir string) (DBDirStorageUsage, error) {
	var out DBDirStorageUsage
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	cleanDir := filepath.Clean(strings.TrimSpace(dbDir))
	if cleanDir == "" || cleanDir == "." {
		return out, nil
	}
	nestedMainDB := IsLiveNestedMainDBLayout(cleanDir)
	walkErr := filepath.WalkDir(cleanDir, func(path string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		sz := info.Size()
		out.TotalBytes += sz

		rel, relErr := filepath.Rel(cleanDir, path)
		if relErr != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if nestedMainDB {
			if strings.HasPrefix(rel, "maindb/") {
				rel = strings.TrimPrefix(rel, "maindb/")
			} else if strings.HasPrefix(rel, "dictdb/") {
				rel = strings.TrimPrefix(rel, "dictdb/")
			}
		}
		if rel == "index.db" {
			out.IndexDBBytes += sz
			return nil
		}
		top := rel
		if idx := strings.IndexByte(rel, '/'); idx >= 0 {
			top = rel[:idx]
		}
		switch top {
		case "leaf_vlog":
			out.LeafLogBytes += sz
		case "value_vlog":
			out.ValueLogBytes += sz
		case "column_assets":
			out.ColumnAssetsBytes += sz
			nameLow := strings.ToLower(d.Name())
			if strings.HasSuffix(nameLow, ".tca") || filepath.Base(filepath.Dir(path)) == "segments" {
				out.ColumnAssetSegmentFiles++
			}
		}
		return nil
	})
	if walkErr != nil && ctx.Err() != nil {
		return out, ctx.Err()
	}
	return out, nil
}

// CompactStorageDebtBytes returns total estimated reclaimable bytes reported in
// a TreeDB CompactStorageDebt snapshot.
func CompactStorageDebtBytes(d backenddb.CompactStorageDebt) int64 {
	total := d.ValueLogRewriteBytes + d.ValueLogGCBytes + d.LeafPackBytes + d.LeafGCBytes
	if d.IndexVacuumRequired && d.IndexVacuumFreelistReclaimablePages > 0 {
		total += int64(d.IndexVacuumFreelistReclaimablePages) * 4096
	}
	return total
}

// UnknownColumnSegmentInfo describes one unknown column-asset segment returned
// by a detailed ColumnAssetGC dry-run reachability plan.
type UnknownColumnSegmentInfo struct {
	FileID       uint32 `json:"file_id,omitempty"`
	Path         string `json:"path,omitempty"`
	UnknownBytes int64  `json:"unknown_bytes,omitempty"`
}

// IncompleteColumnReachabilityDetail describes one collection whose dry-run
// ColumnAssetGC reachability plan was incomplete.
type IncompleteColumnReachabilityDetail struct {
	Collection      string                     `json:"collection"`
	UnknownSegments int                        `json:"unknown_segments,omitempty"`
	Segments        []UnknownColumnSegmentInfo `json:"segments,omitempty"`
}

// StorageHygieneSnapshot captures live on-disk size breakdown, column-asset
// segment health, and TreeDB CompactStoragePlan debt for one Store.
type StorageHygieneSnapshot struct {
	DataDir                      string                                             `json:"data_dir,omitempty"`
	DBDir                        string                                             `json:"db_dir"`
	TotalBytes                   int64                                              `json:"total_bytes"`
	IndexDBBytes                 int64                                              `json:"index_db_bytes"`
	LeafLogBytes                 int64                                              `json:"leaf_vlog_bytes"`
	ValueLogBytes                int64                                              `json:"value_vlog_bytes"`
	ColumnAssetsBytes            int64                                              `json:"column_assets_bytes"`
	ColumnAssetSegmentFiles      int                                                `json:"column_asset_segment_files"`
	ReclaimableColumnSegments    int                                                `json:"reclaimable_column_segments"`
	ReclaimableColumnBytes       int64                                              `json:"reclaimable_column_bytes"`
	UnknownColumnSegments        int                                                `json:"unknown_column_segments,omitempty"`
	IncompleteColumnReachability int                                                `json:"incomplete_column_reachability,omitempty"`
	IncompleteColumnDetails      []IncompleteColumnReachabilityDetail               `json:"incomplete_column_details,omitempty"`
	HasCompactPlan               bool                                               `json:"has_compact_plan"`
	HasCompactDebt               bool                                               `json:"has_compact_debt,omitempty"`
	CompactPlanMetadataFastPath  bool                                               `json:"compact_plan_metadata_fast_path,omitempty"`
	LeafPackUnsupported          bool                                               `json:"leaf_pack_unsupported,omitempty"`
	CompactDebt                  backenddb.CompactStorageDebt                       `json:"compact_debt"`
	TypedStorageDebt             map[string]collections.TypedStorageCompactionStats `json:"typed_storage_debt,omitempty"`
	CompactReclaimableBytes      int64                                              `json:"compact_reclaimable_bytes"`
	CompactPlanError             string                                             `json:"compact_plan_error,omitempty"`
	ColumnAssetGCError           string                                             `json:"column_asset_gc_error,omitempty"`
	ScanError                    string                                             `json:"scan_error,omitempty"`
	BGCompactStats               map[string]string                                  `json:"-"`
}

// ExtractBGCompactStats extracts treedb.bg_storage_compact.* metrics from a
// backend TreeDB handle. It returns nil if backend is nil or the keys are absent.
func ExtractBGCompactStats(backend *backenddb.DB) map[string]string {
	if backend == nil {
		return nil
	}
	return extractBGCompactStatsFromMap(backend.Stats())
}

func extractBGCompactStatsFromMap(stats map[string]string) map[string]string {
	if len(stats) == 0 {
		return nil
	}
	if _, ok := stats["treedb.bg_storage_compact.enabled"]; !ok {
		return nil
	}
	const prefix = "treedb.bg_storage_compact."
	out := make(map[string]string, 7)
	for k, v := range stats {
		if strings.HasPrefix(k, prefix) {
			out[k] = v
		}
	}
	return out
}

// HygieneMetadataOnlyThresholdBytes is retained for callers and tests that
// reference the legacy 64 MiB fast-path constant; InspectStorageHygiene now
// uses TreeDB's O(1) metadata-only CompactStoragePlan across all DB sizes.
const HygieneMetadataOnlyThresholdBytes int64 = 64 << 20

// DefaultStorageHygieneCacheMaxAge bounds how long InspectStorageHygiene
// reuses a memoized clean hygiene snapshot on an unchanged idle Store.
const DefaultStorageHygieneCacheMaxAge = 10 * time.Minute

// StorageHygieneCacheStats reports InspectStorageHygiene memoization counters.
type StorageHygieneCacheStats struct {
	Hits                uint64
	FullScans           uint64
	ColumnAssetGCDryRun uint64
}

type storageHygieneDirStat struct {
	exists      bool
	size        int64
	modUnixNano int64
}

type storageHygieneColState struct {
	manifestGen        uint64
	recoveryGen        uint64
	recoveryAppliedLSN uint64
	mutationParts      uint64
	colSchemaHash      uint64
	vectorIndexCount   int
	vectorSchemaDigest uint64
	dirs               [8]storageHygieneDirStat
}

type storageHygieneMemoKey struct {
	commitSeq                      uint64
	rootPageID                     uint64
	systemRootPageID               uint64
	appliedCommandLSN              uint64
	leafGenerationStateVersion     uint64
	commandWALNextLSN              uint64
	commandWALActiveBytes          int64
	commandWALDurableLSN           string
	commandWALRemovedBytesTotal    string
	commandWALRemovedSegmentsTotal string
	activePins                     string
	minPinnedSeq                   string
	minPinnedSnapshotCommitSeq     string
	oldestRecoverableCommitSeq     string
	bgCompactRuns                  string
	bgCompactCompactions           string
	mgrDomains                     int
	mgrPendingDocuments            int
	mgrPendingBytes                int64
	mgrPendingRootRuns             int
	mgrPendingIndexedFlushUnits    int
	mgrOverlayMutableDocuments     int
	mgrIndexedStageBatches         uint64
	mgrPrimaryOnlyUpdateCalls      uint64
	mgrPrimaryOnlyBufferedCalls    uint64
	mgrUpdateBatchCalls            uint64
	mgrUpdateBatchBufferedBatches  uint64
	leafPackUnsupported            bool
	nestedMainDB                   bool
	dataDir                        storageHygieneDirStat
	dbDir                          storageHygieneDirStat
	storageRootDir                 storageHygieneDirStat
	indexDB                        storageHygieneDirStat
	dictDBDir                      storageHygieneDirStat
	dictIndexDB                    storageHygieneDirStat
	walDir                         storageHygieneDirStat
	commandWALDir                  storageHygieneDirStat
	leafVlogDir                    storageHygieneDirStat
	valueVlogDir                   storageHygieneDirStat
	columnAssetsDir                storageHygieneDirStat
	cols                           [4]storageHygieneColState
}

type storageHygieneMemoEntry struct {
	gen        uint64
	key        storageHygieneMemoKey
	capturedAt time.Time
	snap       StorageHygieneSnapshot
}

func fnvMixUint64(h, v uint64) uint64 {
	const prime64 = 1099511628211
	for shift := 0; shift < 64; shift += 8 {
		h ^= (v >> shift) & 0xff
		h *= prime64
	}
	return h
}

func fnvMixString(h uint64, s string) uint64 {
	const prime64 = 1099511628211
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return fnvMixUint64(h, uint64(len(s)))
}

func digestVectorIndexesMeta(defs []collections.VectorIndexDefinition) uint64 {
	if len(defs) == 0 {
		return 0
	}
	h := uint64(14695981039346656037)
	for _, vi := range defs {
		h = fnvMixString(h, vi.Name)
		h = fnvMixString(h, vi.Field)
		h = fnvMixString(h, string(vi.Strategy))
		h = fnvMixString(h, string(vi.Representation))
		h = fnvMixUint64(h, uint64(vi.Dimensions))
		h = fnvMixUint64(h, vi.SchemaGeneration)
		h = fnvMixUint64(h, uint64(vi.OnlineDeltaMaxVectors))
		h = fnvMixUint64(h, uint64(len(vi.QuantizedIndexes)))
		for _, qi := range vi.QuantizedIndexes {
			h = fnvMixString(h, qi.Name)
			h = fnvMixString(h, qi.Codec)
			h = fnvMixUint64(h, uint64(qi.Version))
		}
	}
	return h
}

func statStorageHygienePath(path string) (storageHygieneDirStat, bool) {
	clean := filepath.Clean(strings.TrimSpace(path))
	if clean == "" || clean == "." {
		return storageHygieneDirStat{}, true
	}
	info, err := os.Stat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return storageHygieneDirStat{}, true
		}
		return storageHygieneDirStat{}, false
	}
	var sz int64
	if !info.IsDir() {
		sz = info.Size()
	}
	return storageHygieneDirStat{
		exists:      true,
		size:        sz,
		modUnixNano: info.ModTime().UnixNano(),
	}, true
}

func statColumnAssetNamespaceDirs(assetRootDir, colName string) ([8]storageHygieneDirStat, bool) {
	var dirs [8]storageHygieneDirStat
	colRoot := filepath.Join(assetRootDir, colName)
	var ok bool
	if dirs[0], ok = statStorageHygienePath(colRoot); !ok || !dirs[0].exists {
		return dirs, ok
	}
	nsRoot := filepath.Join(colRoot, "column-assets")
	if dirs[1], ok = statStorageHygienePath(nsRoot); !ok || !dirs[1].exists {
		return dirs, ok
	}
	assetsDir := filepath.Join(nsRoot, "assets")
	if dirs[2], ok = statStorageHygienePath(assetsDir); !ok {
		return dirs, false
	}
	if dirs[2].exists {
		if dirs[3], ok = statStorageHygienePath(filepath.Join(assetsDir, "segments")); !ok {
			return dirs, false
		}
		if dirs[4], ok = statStorageHygienePath(filepath.Join(assetsDir, "indexes")); !ok {
			return dirs, false
		}
	}
	if dirs[5], ok = statStorageHygienePath(filepath.Join(nsRoot, "prepared")); !ok {
		return dirs, false
	}
	if dirs[6], ok = statStorageHygienePath(filepath.Join(nsRoot, "quarantine")); !ok {
		return dirs, false
	}
	if dirs[7], ok = statStorageHygienePath(filepath.Join(nsRoot, "tmp")); !ok {
		return dirs, false
	}
	return dirs, true
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneStorageHygieneSnapshot(in StorageHygieneSnapshot) StorageHygieneSnapshot {
	out := in
	if in.IncompleteColumnDetails != nil {
		details := make([]IncompleteColumnReachabilityDetail, len(in.IncompleteColumnDetails))
		for i, d := range in.IncompleteColumnDetails {
			details[i] = d
			if d.Segments != nil {
				details[i].Segments = append([]UnknownColumnSegmentInfo(nil), d.Segments...)
			}
		}
		out.IncompleteColumnDetails = details
	}
	if in.TypedStorageDebt != nil {
		ts := make(map[string]collections.TypedStorageCompactionStats, len(in.TypedStorageDebt))
		for k, v := range in.TypedStorageDebt {
			ts[k] = v
		}
		out.TypedStorageDebt = ts
	}
	if in.BGCompactStats != nil {
		out.BGCompactStats = cloneStringMap(in.BGCompactStats)
	}
	return out
}

func (snap StorageHygieneSnapshot) isCleanForMemo() bool {
	return snap.ScanError == "" &&
		snap.ColumnAssetGCError == "" &&
		snap.CompactPlanError == "" &&
		snap.HasCompactPlan &&
		snap.UnknownColumnSegments == 0 &&
		snap.IncompleteColumnReachability == 0
}

type columnAssetByteInterval struct {
	start int64
	end   int64
}

func hasUnconditionalColumnGCMemoVeto(dry collections.ColumnAssetGCStats) bool {
	src := dry.Plan.Sources
	mr := dry.Plan.MappedResources
	return src.PendingRefs > 0 ||
		src.PreparedRefs > 0 ||
		mr.UnconvertiblePins > 0 ||
		dry.SegmentsRetainedByRecoverableRoots > 0 ||
		dry.SegmentsRetainedByExternalPins > 0
}

func hasColumnGCQueryOrReaderPins(dry collections.ColumnAssetGCStats) bool {
	src := dry.Plan.Sources
	mr := dry.Plan.MappedResources
	return src.PreparedQueryRefs > 0 ||
		src.MappedResourcePins > 0 ||
		src.PinnedRefs > 0 ||
		mr.ActiveHandles > 0 ||
		mr.PinnedRefs > 0
}

func columnPlanPinsCoveredByActiveManifest(plan collections.ColumnAssetReachabilityPlan) bool {
	if !plan.Complete || plan.Segments.Mixed != 0 || plan.MappedResources.UnconvertiblePins != 0 {
		return false
	}
	if len(plan.Entries) == 0 {
		return plan.Sources.PreparedQueryRefs == 0 &&
			plan.Sources.MappedResourcePins == 0 &&
			plan.Sources.PinnedRefs == 0 &&
			plan.MappedResources.ActiveHandles == 0 &&
			plan.MappedResources.PinnedRefs == 0
	}

	activeByFile := make(map[uint32][]columnAssetByteInterval)
	var pinnedEntries []collections.ColumnAssetReachabilityRefEntry

	for _, entry := range plan.Entries {
		var hasActive, hasPin, hasDisallowed bool
		for _, src := range entry.Sources {
			switch src {
			case collections.ColumnAssetReachabilitySourceActiveManifest:
				hasActive = true
			case collections.ColumnAssetReachabilitySourceRecoveryManifest,
				collections.ColumnAssetReachabilitySourceCandidate,
				collections.ColumnAssetReachabilitySourceQuarantine:
				// Allowed when unpinned, or when covered by ActiveManifest intervals below.
			case collections.ColumnAssetReachabilitySourcePreparedQuery,
				collections.ColumnAssetReachabilitySourceMappedResourcePin,
				collections.ColumnAssetReachabilitySourcePinnedSnapshot:
				hasPin = true
			default:
				// PendingPublish, PreparedAsset, or unknown sources always veto memoization.
				hasDisallowed = true
			}
		}
		if hasDisallowed {
			return false
		}
		if hasActive {
			off := entry.Ref.Offset
			length := entry.Ref.Length
			if off < 0 || length < 0 || off > math.MaxInt64-length {
				return false
			}
			activeByFile[entry.Ref.FileID] = append(activeByFile[entry.Ref.FileID], columnAssetByteInterval{
				start: off,
				end:   off + length,
			})
		}
		if hasPin && !hasActive {
			pinnedEntries = append(pinnedEntries, entry)
		}
	}

	if len(pinnedEntries) == 0 {
		return true
	}

	for fileID, intervals := range activeByFile {
		sort.Slice(intervals, func(i, j int) bool {
			if intervals[i].start != intervals[j].start {
				return intervals[i].start < intervals[j].start
			}
			return intervals[i].end < intervals[j].end
		})
		merged := intervals[:0]
		for _, iv := range intervals {
			if len(merged) == 0 || iv.start > merged[len(merged)-1].end {
				merged = append(merged, iv)
			} else if iv.end > merged[len(merged)-1].end {
				merged[len(merged)-1].end = iv.end
			}
		}
		activeByFile[fileID] = merged
	}

	for _, entry := range pinnedEntries {
		off := entry.Ref.Offset
		length := entry.Ref.Length
		if off < 0 || length < 0 || off > math.MaxInt64-length {
			return false
		}
		if !intervalsContainSpan(activeByFile[entry.Ref.FileID], off, off+length) {
			return false
		}
	}
	return true
}

func intervalsContainSpan(merged []columnAssetByteInterval, start, end int64) bool {
	if len(merged) == 0 {
		return false
	}
	idx := sort.Search(len(merged), func(i int) bool {
		return merged[i].start > start
	}) - 1
	if idx < 0 {
		return false
	}
	return merged[idx].end >= end
}

func (s *Store) effectiveStorageHygieneCacheMaxAge() time.Duration {
	if s == nil {
		return 0
	}
	raw := s.hygieneMemoMaxAgeNs.Load()
	if raw < 0 {
		return 0
	}
	if raw == 0 {
		return DefaultStorageHygieneCacheMaxAge
	}
	return time.Duration(raw)
}

func (s *Store) captureStorageHygieneMemoKey(dbDir string) (storageHygieneMemoKey, map[string]string, bool, bool) {
	var key storageHygieneMemoKey
	if s == nil || s.closed || s.manager == nil || s.backend == nil {
		return key, nil, false, false
	}
	state := s.backend.State()
	if state == nil {
		return key, nil, false, false
	}
	rawStats := s.backend.Stats()
	bgStats := extractBGCompactStatsFromMap(rawStats)
	activePins := rawStats["treedb.pin.active_pins"]
	minPinnedSeq := rawStats["treedb.pin.min_pinned_seq"]
	commitSeqStr := strconv.FormatUint(state.CommitSeq, 10)
	hasHistoricalPin := activePins != "" && activePins != "0" && minPinnedSeq != commitSeqStr

	mgrStats := s.manager.StatsSnapshot()
	key.commitSeq = state.CommitSeq
	key.rootPageID = state.RootPageID
	key.systemRootPageID = state.SystemRootPageID
	key.appliedCommandLSN = state.AppliedCommandLSN
	key.leafGenerationStateVersion = state.LeafGenerationStateVersion
	key.commandWALNextLSN = s.backend.CommandWALNextLSN()
	key.commandWALActiveBytes = s.backend.CommandWALActiveBytes()
	key.commandWALDurableLSN = rawStats["treedb.command_wal.durable_wal_lsn"]
	key.commandWALRemovedBytesTotal = rawStats["treedb.command_wal.cleanup.removed_bytes_total"]
	key.commandWALRemovedSegmentsTotal = rawStats["treedb.command_wal.cleanup.removed_segments_total"]
	key.activePins = activePins
	key.minPinnedSeq = minPinnedSeq
	key.minPinnedSnapshotCommitSeq = rawStats["treedb.freelist.min_pinned_snapshot_commit_seq"]
	key.oldestRecoverableCommitSeq = rawStats["treedb.freelist.oldest_recoverable_commit_seq"]
	if bgStats != nil {
		key.bgCompactRuns = bgStats["treedb.bg_storage_compact.runs"]
		key.bgCompactCompactions = bgStats["treedb.bg_storage_compact.compactions"]
	}
	key.mgrDomains = mgrStats.Domains
	key.mgrPendingDocuments = mgrStats.PendingDocuments
	key.mgrPendingBytes = mgrStats.PendingBytes
	key.mgrPendingRootRuns = mgrStats.PendingRootRuns
	key.mgrPendingIndexedFlushUnits = mgrStats.PendingIndexedFlushUnits
	key.mgrOverlayMutableDocuments = mgrStats.OverlayMutableDocuments
	key.mgrIndexedStageBatches = mgrStats.IndexedStageBatches
	key.mgrPrimaryOnlyUpdateCalls = mgrStats.PrimaryOnlyUpdateCalls
	key.mgrPrimaryOnlyBufferedCalls = mgrStats.PrimaryOnlyBufferedCalls
	key.mgrUpdateBatchCalls = mgrStats.UpdateBatchCalls
	key.mgrUpdateBatchBufferedBatches = mgrStats.UpdateBatchBufferedBatches
	key.leafPackUnsupported = s.leafPackUnsupported.Load()
	key.nestedMainDB = IsLiveNestedMainDBLayout(dbDir)

	var ok bool
	if key.dataDir, ok = statStorageHygienePath(s.cfg.DataDir); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	if key.dbDir, ok = statStorageHygienePath(dbDir); !ok || !key.dbDir.exists {
		return key, bgStats, hasHistoricalPin, false
	}
	storageRoot := dbDir
	if key.nestedMainDB {
		storageRoot = filepath.Join(dbDir, "maindb")
		if key.dictDBDir, ok = statStorageHygienePath(filepath.Join(dbDir, "dictdb")); !ok {
			return key, bgStats, hasHistoricalPin, false
		}
		if key.dictIndexDB, ok = statStorageHygienePath(filepath.Join(dbDir, "dictdb", "index.db")); !ok {
			return key, bgStats, hasHistoricalPin, false
		}
	}
	if key.storageRootDir, ok = statStorageHygienePath(storageRoot); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	if key.indexDB, ok = statStorageHygienePath(filepath.Join(storageRoot, "index.db")); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	if key.walDir, ok = statStorageHygienePath(filepath.Join(storageRoot, "wal")); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	if key.commandWALDir, ok = statStorageHygienePath(filepath.Join(storageRoot, "command_wal")); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	if key.leafVlogDir, ok = statStorageHygienePath(filepath.Join(storageRoot, "leaf_vlog")); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	if key.valueVlogDir, ok = statStorageHygienePath(filepath.Join(storageRoot, "value_vlog")); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	assetRootDir := s.columnAssetRootDir()
	if key.columnAssetsDir, ok = statStorageHygienePath(assetRootDir); !ok {
		return key, bgStats, hasHistoricalPin, false
	}
	cols := [4]*collections.Collection{s.RepoChunks, s.GHItems, s.GHComments, s.AgentMemories}
	colNames := [4]string{ColRepoChunks, ColGHItems, ColGHComments, ColAgentMemories}
	for i, col := range cols {
		var csState storageHygieneColState
		if col != nil {
			meta := col.MetaView()
			csState.vectorIndexCount = len(meta.VectorIndexes)
			csState.vectorSchemaDigest = digestVectorIndexesMeta(meta.VectorIndexes)
			if cs := meta.Options.ColumnStore; cs != nil && cs.Enabled {
				csState.mutationParts = cs.PhysicalMutationParts
				csState.recoveryAppliedLSN = cs.RecoveryAuthoritativeAppliedCommandLSN
				csState.colSchemaHash = cs.SchemaHash
				if cs.ActiveManifest != nil {
					csState.manifestGen = cs.ActiveManifest.Generation
				}
				if cs.RecoveryAuthoritativeManifest != nil {
					csState.recoveryGen = cs.RecoveryAuthoritativeManifest.Generation
				}
			}
		}
		if key.columnAssetsDir.exists && assetRootDir != "" {
			dirs, dirsOK := statColumnAssetNamespaceDirs(assetRootDir, colNames[i])
			if !dirsOK {
				return key, bgStats, hasHistoricalPin, false
			}
			csState.dirs = dirs
		}
		key.cols[i] = csState
	}
	return key, bgStats, hasHistoricalPin, true
}

// StorageHygieneCacheStats returns cumulative InspectStorageHygiene memoization counters.
func (s *Store) StorageHygieneCacheStats() StorageHygieneCacheStats {
	if s == nil {
		return StorageHygieneCacheStats{}
	}
	return StorageHygieneCacheStats{
		Hits:                s.hygieneCacheHits.Load(),
		FullScans:           s.hygieneFullScans.Load(),
		ColumnAssetGCDryRun: s.hygieneGCDryRuns.Load(),
	}
}

// SetStorageHygieneCacheMaxAge configures the maximum age for memoized
// InspectStorageHygiene snapshots (0 resets to DefaultStorageHygieneCacheMaxAge;
// < 0 disables memoization).
func (s *Store) SetStorageHygieneCacheMaxAge(d time.Duration) {
	if s == nil {
		return
	}
	s.hygieneMemoMaxAgeNs.Store(int64(d))
}

// InvalidateStorageHygieneCache discards any memoized InspectStorageHygiene snapshot.
func (s *Store) InvalidateStorageHygieneCache() {
	if s == nil {
		return
	}
	s.hygieneMemoGen.Add(1)
	s.invalidateCleanColAssetRoot()
	s.hygieneMemoMu.Lock()
	s.hygieneMemo = nil
	s.hygieneMemoMu.Unlock()
}

// ColumnAssetGC runs ColumnAssetGC across cols (defaulting to all ColumnStore
// collections on s when cols is empty) and invalidates any memoized hygiene snapshot.
func (s *Store) ColumnAssetGC(ctx context.Context, cols ...*collections.Collection) error {
	if s == nil {
		return nil
	}
	defer s.InvalidateStorageHygieneCache()
	if s.readOnly {
		return errors.New("store: cannot run ColumnAssetGC on read-only store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.maintainMu.LockContext(ctx) {
		return ctx.Err()
	}
	defer s.maintainMu.Unlock()
	s.closeMu.RLock()
	closed := s.closed || s.manager == nil
	s.closeMu.RUnlock()
	if closed {
		return backenddb.ErrClosed
	}
	if len(cols) == 0 {
		cols = s.allColumnStoreCollections()
	}
	for _, col := range cols {
		if col == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		cs := col.Meta().Options.ColumnStore
		if cs == nil || !cs.Enabled || cs.ActiveManifest == nil {
			continue
		}
		if err := col.CloseVectorIndexPreparedSearchCache(); err != nil {
			return err
		}
		if err := s.gcColumnAssets(ctx, col); err != nil {
			return err
		}
	}
	return nil
}

// CompactColumnParts merges fragmented insert-only ColumnStore parts across cols
// (defaulting to all ColumnStore collections on s when cols is empty) and
// invalidates any memoized hygiene snapshot.
func (s *Store) CompactColumnParts(ctx context.Context, cols ...*collections.Collection) (bool, error) {
	if s == nil {
		return false, nil
	}
	defer s.InvalidateStorageHygieneCache()
	if s.readOnly {
		return false, errors.New("store: cannot compact column parts on read-only store")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.maintainMu.Lock()
	defer s.maintainMu.Unlock()
	s.closeMu.RLock()
	closed := s.closed || s.manager == nil
	s.closeMu.RUnlock()
	if closed {
		return false, backenddb.ErrClosed
	}
	if err := s.manager.FlushAll(); err != nil {
		return false, err
	}
	if len(cols) == 0 {
		cols = s.allColumnStoreCollections()
	}
	var compactedCols []*collections.Collection
	for _, col := range cols {
		if col == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return len(compactedCols) > 0, err
		}
		cs := col.Meta().Options.ColumnStore
		if cs == nil || !cs.Enabled || cs.ActiveManifest == nil {
			continue
		}
		stats, err := s.compactCollectionColumnStoreLocked(ctx, col, collections.ColumnStoreCompactOptions{
			MergeInsertOnlyParts: true,
		})
		if err != nil {
			return len(compactedCols) > 0, err
		}
		if stats.Compacted {
			compactedCols = append(compactedCols, col)
			if s.canRebuildVectorIndexForCol(col, false) {
				liveDocs, definitelyEmpty := CollectionLiveDocsForVectorPolicy(col)
				if !definitelyEmpty {
					forceRebuild := shouldForceVectorRebuildAfterCompact(stats, true)
					if _, err := s.rebuildCollectionVectorIndexLocked(ctx, col, liveDocs, forceRebuild); err != nil {
						return true, err
					}
				}
			}
		}
	}
	if len(compactedCols) > 0 {
		if err := compactedCols[0].AdvanceColumnAssetDurableFallback(ctx); err != nil {
			return true, err
		}
		for _, col := range compactedCols {
			if err := col.CloseVectorIndexPreparedSearchCache(); err != nil {
				return true, err
			}
			if err := s.gcColumnAssets(ctx, col); err != nil {
				return true, err
			}
		}
	}
	return len(compactedCols) > 0, nil
}

// CompactStoragePlanOptionsForHygiene returns the CompactStorageOptions used by
// InspectStorageHygiene for a database with the given on-disk byte size.
//
// MetadataOnly + AllowStaleAuditSnapshot are enabled unconditionally across all
// DB sizes so HTTP, alert, and watchdog hygiene inspections stay strictly O(1)
// using TreeDB's warm ref-tracker, cached leaf-generation live stats, and O(1)
// index-vacuum metadata without index walks or leaf_vlog decrypt scans.
func CompactStoragePlanOptionsForHygiene(totalBytes int64) collections.CompactStorageOptions {
	_ = totalBytes
	return collections.CompactStorageOptions{
		Mode:                    backenddb.CompactStorageExhaustive,
		AllowStaleAuditSnapshot: true,
		MetadataOnly:            true,
	}
}

// InspectStorageHygiene inspects on-disk footprint, dry-run ColumnAssetGC
// reachability, and CompactStoragePlan debt for this Store without mutating storage.
// When the Store is idle and unchanged (matching CommitSeq, LeafGenerationStateVersion,
// background compaction counters, ColumnStore manifest/segment directory state, and
// invalidation generation within the bounded max age), it reuses the last clean
// memoized snapshot in O(1) without WalkDir or dry-run ColumnAssetGC scans.
func (s *Store) InspectStorageHygiene(ctx context.Context) StorageHygieneSnapshot {
	if s == nil {
		return StorageHygieneSnapshot{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dbDir := s.cfg.DBDir()
	if err := ctx.Err(); err != nil {
		return StorageHygieneSnapshot{
			DataDir:   s.cfg.DataDir,
			DBDir:     dbDir,
			ScanError: err.Error(),
		}
	}

	maxAge := s.effectiveStorageHygieneCacheMaxAge()
	var (
		genBefore           uint64
		keyBefore           storageHygieneMemoKey
		bgStatsBefore       map[string]string
		historicalPinBefore bool
		haveBGStats         bool
		keyOK               bool
	)
	if maxAge > 0 {
		s.closeMu.RLock()
		if !s.closed && s.manager != nil && s.backend != nil {
			genBefore = s.hygieneMemoGen.Load()
			keyBefore, bgStatsBefore, historicalPinBefore, keyOK = s.captureStorageHygieneMemoKey(dbDir)
			haveBGStats = true
			if keyOK && !historicalPinBefore {
				now := time.Now()
				s.hygieneMemoMu.Lock()
				memo := s.hygieneMemo
				if memo != nil && memo.gen == genBefore && memo.key == keyBefore &&
					!now.Before(memo.capturedAt) && now.Sub(memo.capturedAt) < maxAge {
					cached := cloneStorageHygieneSnapshot(memo.snap)
					cached.BGCompactStats = cloneStringMap(bgStatsBefore)
					s.hygieneMemoMu.Unlock()
					s.closeMu.RUnlock()
					s.hygieneCacheHits.Add(1)
					return cached
				}
				s.hygieneMemoMu.Unlock()
			}
		}
		s.closeMu.RUnlock()
	}

	s.hygieneFullScans.Add(1)
	usage, walkErr := ScanDBDirStorageUsageContext(ctx, dbDir)
	snap := StorageHygieneSnapshot{
		DataDir:                 s.cfg.DataDir,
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

	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.closed || s.manager == nil || ctx.Err() != nil {
		return snap
	}
	if haveBGStats {
		snap.BGCompactStats = cloneStringMap(bgStatsBefore)
	} else {
		snap.BGCompactStats = ExtractBGCompactStats(s.backend)
	}

	canMemo := maxAge > 0 && keyOK && !historicalPinBefore
	var activeManifestCoversPins map[string]bool

	for _, col := range []*collections.Collection{s.RepoChunks, s.GHItems, s.GHComments, s.AgentMemories} {
		if col == nil || ctx.Err() != nil {
			continue
		}
		cs := col.Meta().Options.ColumnStore
		if cs == nil || !cs.Enabled || cs.ActiveManifest == nil {
			continue
		}
		colName := col.Meta().Name
		s.hygieneGCDryRuns.Add(1)
		dry, err := col.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true})
		if err != nil {
			canMemo = false
			if snap.ColumnAssetGCError == "" {
				snap.ColumnAssetGCError = fmt.Sprintf("%s: %v", colName, err)
			}
			continue
		}
		if hasUnconditionalColumnGCMemoVeto(dry) {
			canMemo = false
		} else if canMemo && dry.Plan.Complete && hasColumnGCQueryOrReaderPins(dry) {
			if ctx.Err() != nil {
				canMemo = false
			} else {
				s.hygieneGCDryRuns.Add(1)
				detailed, dErr := col.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, Detailed: true})
				if dErr != nil || hasUnconditionalColumnGCMemoVeto(detailed) || !columnPlanPinsCoveredByActiveManifest(detailed.Plan) {
					canMemo = false
				} else {
					if activeManifestCoversPins == nil {
						activeManifestCoversPins = make(map[string]bool, 4)
					}
					activeManifestCoversPins[colName] = true
				}
			}
		}
		snap.ReclaimableColumnSegments += dry.SegmentsEligible
		snap.ReclaimableColumnBytes += dry.BytesEligible
		snap.UnknownColumnSegments += dry.Plan.Segments.Unknown
		if !dry.Plan.Complete {
			canMemo = false
			snap.IncompleteColumnReachability++
			detail := IncompleteColumnReachabilityDetail{
				Collection:      colName,
				UnknownSegments: dry.Plan.Segments.Unknown,
			}
			if dry.Plan.Segments.Unknown > 0 && ctx.Err() == nil {
				s.hygieneGCDryRuns.Add(1)
				if detailed, dErr := col.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true}); dErr == nil {
					const maxUnknownSegmentDetails = 32
					var segs []UnknownColumnSegmentInfo
					for _, entry := range detailed.Plan.SegmentEntries {
						if entry.Status != collections.ColumnAssetReachabilitySegmentUnknown {
							continue
						}
						segs = append(segs, UnknownColumnSegmentInfo{
							FileID:       entry.FileID,
							Path:         entry.Path,
							UnknownBytes: entry.UnknownBytes,
						})
					}
					sort.Slice(segs, func(i, j int) bool {
						if segs[i].Path != segs[j].Path {
							return segs[i].Path < segs[j].Path
						}
						return segs[i].FileID < segs[j].FileID
					})
					if len(segs) > maxUnknownSegmentDetails {
						segs = segs[:maxUnknownSegmentDetails]
					}
					detail.Segments = segs
				}
			}
			snap.IncompleteColumnDetails = append(snap.IncompleteColumnDetails, detail)
		}
	}

	if ctx.Err() == nil {
		plan, err := s.manager.CompactStoragePlan(ctx, CompactStoragePlanOptionsForHygiene(snap.TotalBytes))
		if err != nil {
			canMemo = false
			snap.CompactPlanError = err.Error()
		} else {
			snap.HasCompactPlan = true
			snap.HasCompactDebt = plan.HasDebt()
			snap.CompactPlanMetadataFastPath = plan.Storage.Audit.MetadataFastPath
			snap.LeafPackUnsupported = s.leafPackUnsupported.Load()
			snap.CompactDebt = plan.Storage.RemainingDebt
			snap.TypedStorageDebt = plan.TypedStorage
			for colName, ts := range plan.TypedStorage {
				if ts.HasHiddenPinnedDebt && !activeManifestCoversPins[colName] {
					canMemo = false
					break
				}
			}
			reclaimable := CompactStorageDebtBytes(plan.Storage.RemainingDebt)
			if snap.LeafPackUnsupported && plan.Storage.RemainingDebt.LeafPackBytes > 0 {
				reclaimable -= plan.Storage.RemainingDebt.LeafPackBytes
				if reclaimable < 0 {
					reclaimable = 0
				}
			}
			snap.CompactReclaimableBytes = reclaimable
		}
	}

	if canMemo && ctx.Err() == nil && snap.isCleanForMemo() && s.hygieneMemoGen.Load() == genBefore {
		if keyAfter, bgStatsAfter, historicalPinAfter, afterOK := s.captureStorageHygieneMemoKey(dbDir); afterOK && !historicalPinAfter && keyAfter == keyBefore {
			snap.BGCompactStats = cloneStringMap(bgStatsAfter)
			cloned := cloneStorageHygieneSnapshot(snap)
			now := time.Now()
			s.hygieneMemoMu.Lock()
			if s.hygieneMemoGen.Load() == genBefore {
				s.hygieneMemo = &storageHygieneMemoEntry{
					gen:        genBefore,
					key:        keyBefore,
					capturedAt: now,
					snap:       cloned,
				}
			}
			s.hygieneMemoMu.Unlock()
		}
	}
	return cloneStorageHygieneSnapshot(snap)
}

// EncodeParentID escapes "#" in repo paths so they satisfy TreeDB chunking.ValidateParentID.
func EncodeParentID(rawPath string) string {
	if !utf8.ValidString(rawPath) {
		rawPath = strings.ToValidUTF8(rawPath, "_")
	}
	s := strings.ReplaceAll(rawPath, "%", "%25")
	s = strings.ReplaceAll(s, "#", "%23")
	return s
}
