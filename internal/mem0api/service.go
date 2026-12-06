package mem0api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const (
	ColRegistry   = "mem0_collections"
	ColGraphEdges = "mem0_graph_edges"
	colVecPrefix  = "mem0_vec_"

	defaultSearchLimit = 5
	maxSearchLimit     = 1000
	defaultListLimit   = 100
	maxListLimit       = 10000
	defaultGraphLimit  = 100
	maxGraphLimit      = 10000

	maxCachedVectorSearchers = 16
)

var (
	ErrNotFound     = errors.New("mem0api: not found")
	ErrInvalidInput = errors.New("mem0api: invalid input")
	ErrConflict     = errors.New("mem0api: conflict")
	ErrReadOnly     = errors.New("mem0api: store is read-only")
)

type cachedVectorSearcher struct {
	mu       sync.Mutex
	searcher *collections.VectorIndexSearcher
	token    collections.CollectionStateToken
	lastUsed uint64
	evicted  bool
}

// Service implements the mem0 unified vector + graph gateway backed 100% by
// native TreeDB collections (zero Go-heap sidecar indexes).
type Service struct {
	store   *store.Store
	mgr     *collections.CollectionManager
	writeMu sync.Mutex

	vecStateMu     sync.Mutex
	vecDirty       map[string]bool
	vecSearchers   map[string]*cachedVectorSearcher
	vecSearcherSeq uint64

	regCol   *collections.Collection
	graphCol *collections.Collection
}

var vectorSearchBufPool = sync.Pool{
	New: func() any {
		return new(collections.VectorIndexSearchBuffer)
	},
}

// NewService creates a mem0 Service backed by st's native TreeDB CollectionManager.
func NewService(st *store.Store) (*Service, error) {
	if st == nil || st.Manager() == nil {
		return nil, errors.New("mem0api: store and CollectionManager are required")
	}
	s := &Service{
		store:        st,
		mgr:          st.Manager(),
		vecDirty:     make(map[string]bool),
		vecSearchers: make(map[string]*cachedVectorSearcher),
	}
	if err := s.ensureSystemCollections(); err != nil {
		return nil, err
	}
	return s, nil
}

// Close releases any cached vector index searchers held by Service.
func (s *Service) Close() error {
	s.vecStateMu.Lock()
	entries := make([]*cachedVectorSearcher, 0, len(s.vecSearchers))
	for k, e := range s.vecSearchers {
		entries = append(entries, e)
		delete(s.vecSearchers, k)
	}
	s.vecStateMu.Unlock()
	var firstErr error
	for _, e := range entries {
		e.mu.Lock()
		e.evicted = true
		if e.searcher != nil {
			if err := e.searcher.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
			e.searcher = nil
			e.token = collections.CollectionStateToken{}
		}
		e.mu.Unlock()
	}
	return firstErr
}

func (s *Service) getVectorSearcherEntry(storageName string) *cachedVectorSearcher {
	var evicted []*cachedVectorSearcher
	s.vecStateMu.Lock()
	s.vecSearcherSeq++
	seq := s.vecSearcherSeq
	e, ok := s.vecSearchers[storageName]
	if ok {
		e.lastUsed = seq
		s.vecStateMu.Unlock()
		return e
	}
	for len(s.vecSearchers) >= maxCachedVectorSearchers {
		var victimKey string
		var victim *cachedVectorSearcher
		for k, cand := range s.vecSearchers {
			if victim == nil || cand.lastUsed < victim.lastUsed {
				victimKey = k
				victim = cand
			}
		}
		if victim == nil {
			break
		}
		delete(s.vecSearchers, victimKey)
		evicted = append(evicted, victim)
	}
	e = &cachedVectorSearcher{lastUsed: seq}
	s.vecSearchers[storageName] = e
	s.vecStateMu.Unlock()

	for _, victim := range evicted {
		victim.mu.Lock()
		victim.evicted = true
		if victim.searcher != nil {
			_ = victim.searcher.Close()
			victim.searcher = nil
			victim.token = collections.CollectionStateToken{}
		}
		victim.mu.Unlock()
	}
	return e
}

func (s *Service) removeVectorSearcher(storageName string) {
	if storageName == "" {
		return
	}
	s.vecStateMu.Lock()
	e := s.vecSearchers[storageName]
	delete(s.vecSearchers, storageName)
	s.vecStateMu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	e.evicted = true
	if e.searcher != nil {
		_ = e.searcher.Close()
		e.searcher = nil
		e.token = collections.CollectionStateToken{}
	}
	e.mu.Unlock()
}

func (s *Service) invalidateVectorSearcher(storageName string) {
	if storageName == "" {
		return
	}
	s.vecStateMu.Lock()
	e := s.vecSearchers[storageName]
	s.vecStateMu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	if e.searcher != nil {
		_ = e.searcher.Close()
		e.searcher = nil
		e.token = collections.CollectionStateToken{}
	}
	e.mu.Unlock()
}

func (s *Service) markVectorDirty(storageName string) {
	if storageName == "" {
		return
	}
	s.invalidateVectorSearcher(storageName)
	s.vecStateMu.Lock()
	s.vecDirty[storageName] = true
	s.vecStateMu.Unlock()
}

func (s *Service) clearVectorDirty(storageName string) {
	if storageName == "" {
		return
	}
	s.vecStateMu.Lock()
	delete(s.vecDirty, storageName)
	s.vecStateMu.Unlock()
}

func (s *Service) isVectorDirty(storageName string) bool {
	if storageName == "" {
		return false
	}
	s.vecStateMu.Lock()
	dirty := s.vecDirty[storageName]
	s.vecStateMu.Unlock()
	return dirty
}

func (s *Service) ensureSystemCollections() error {
	regMeta := &collections.CollectionMeta{
		Name: ColRegistry,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
	}
	graphMeta := &collections.CollectionMeta{
		Name: ColGraphEdges,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
		},
		Indexes: []collections.IndexDefinition{
			{Name: "scope", Field: "scope", ValueType: collections.IndexValueString},
			{Name: "user_id", Field: "user_id", ValueType: collections.IndexValueString},
			{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
			{Name: "run_id", Field: "run_id", ValueType: collections.IndexValueString},
			{Name: "source", Field: "source_lower", ValueType: collections.IndexValueString},
			{Name: "destination", Field: "destination_lower", ValueType: collections.IndexValueString},
			{Name: "scope_source", Field: "scope_source", ValueType: collections.IndexValueString},
			{Name: "scope_destination", Field: "scope_destination", ValueType: collections.IndexValueString},
		},
	}

	var err error
	s.regCol, err = s.openOrCreateCollection(regMeta)
	if err != nil {
		return fmt.Errorf("mem0api: open %s: %w", ColRegistry, err)
	}
	s.graphCol, err = s.openOrCreateCollection(graphMeta)
	if err != nil {
		return fmt.Errorf("mem0api: open %s: %w", ColGraphEdges, err)
	}
	return nil
}

func (s *Service) openOrCreateCollection(meta *collections.CollectionMeta) (*collections.Collection, error) {
	col, err := s.mgr.OpenCollection(meta.Name)
	if err == nil {
		return col, nil
	}
	if s.store.ReadOnly() {
		return nil, nil
	}
	if _, createErr := s.mgr.CreateCollection(meta); createErr != nil {
		// Handle benign race where collection already exists.
		if col2, openErr := s.mgr.OpenCollection(meta.Name); openErr == nil {
			return col2, nil
		}
		return nil, createErr
	}
	return s.mgr.OpenCollection(meta.Name)
}

func validateCollectionName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("%w: collection name is required", ErrInvalidInput)
	}
	if len(name) > 128 {
		return "", fmt.Errorf("%w: collection name exceeds 128 bytes", ErrInvalidInput)
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return "", fmt.Errorf("%w: invalid collection name %q", ErrInvalidInput, name)
	}
	return name, nil
}

func normalizeMetric(metric string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(metric)) {
	case "", "cosine", "cos":
		return "cosine", nil
	case "l2", "euclidean":
		return "l2", nil
	case "dot", "ip", "inner_product":
		return "dot", nil
	default:
		return "", fmt.Errorf("%w: unsupported metric %q (expected cosine, l2, or dot)", ErrInvalidInput, metric)
	}
}

func safeVectorStorageName(name string, gen int) string {
	var b strings.Builder
	modified := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			if b.Len() < 48 {
				b.WriteRune(r)
			} else {
				modified = true
			}
		} else {
			if b.Len() < 48 {
				b.WriteByte('_')
			}
			modified = true
		}
	}
	safe := strings.Trim(b.String(), "_")
	if safe == "" {
		safe = "col"
		modified = true
	}
	if modified || safe != name {
		sum := sha256.Sum256([]byte(name))
		safe = safe + "_" + hex.EncodeToString(sum[:4])
	}
	if gen > 1 {
		return fmt.Sprintf("%s%s_g%d", colVecPrefix, safe, gen)
	}
	return colVecPrefix + safe
}

func buildVectorCollectionMeta(storageName string, vectorSize int) *collections.CollectionMeta {
	return &collections.CollectionMeta{
		Name: storageName,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
			ColumnStore: &collections.ColumnStoreConfig{
				Enabled:                 true,
				RetainedPayload:         collections.ColumnRetainedPayloadNonColumn,
				RetainedPayloadEncoding: collections.ColumnRetainedPayloadEncodingTemplateV1,
				Columns: []collections.ColumnStoreColumn{
					{
						Name:       "embedding",
						Path:       "embedding",
						Owner:      collections.TypedStorageOwnerColumnPart,
						ValueType:  collections.ColumnStoreValueFloat32Vector,
						VectorDims: vectorSize,
					},
				},
			},
		},
		Indexes: []collections.IndexDefinition{
			{Name: "scope_key", Field: "scope_key", ValueType: collections.IndexValueString},
			{Name: "user_id", Field: "user_id", ValueType: collections.IndexValueString},
			{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
			{Name: "run_id", Field: "run_id", ValueType: collections.IndexValueString},
			{Name: "actor_id", Field: "actor_id", ValueType: collections.IndexValueString},
		},
		VectorIndexes: []collections.VectorIndexDefinition{{
			Name:                  store.VectorIndexName,
			Field:                 "embedding",
			Dimensions:            vectorSize,
			Metric:                collections.VectorMetricCosine,
			Strategy:              collections.VectorIndexStrategyColumnGraph,
			M:                     16,
			EfConstruction:        64,
			OnlineDeltaMaxVectors: store.DefaultOnlineDeltaMaxVectors,
			QuantizedIndexes: []collections.QuantizedVectorIndexDefinition{{
				Name:    store.VectorQuantizedIndexName,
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
		}},
	}
}

func (s *Service) lookupCollectionRecord(name string) (CollectionRecord, error) {
	if s.regCol == nil {
		return CollectionRecord{}, fmt.Errorf("%w: collection %q", ErrNotFound, name)
	}
	raw, err := doccodec.GetJSON(s.regCol, []byte(name))
	if err != nil {
		return CollectionRecord{}, err
	}
	if len(raw) == 0 {
		return CollectionRecord{}, fmt.Errorf("%w: collection %q", ErrNotFound, name)
	}
	return decodeCollectionRecord(raw)
}

func (s *Service) resolveVectorCollection(name string) (CollectionRecord, *collections.Collection, error) {
	name, err := validateCollectionName(name)
	if err != nil {
		return CollectionRecord{}, nil, err
	}
	rec, err := s.lookupCollectionRecord(name)
	if err != nil {
		return CollectionRecord{}, nil, err
	}
	col, err := s.mgr.OpenCollection(rec.StorageName)
	if err != nil {
		return CollectionRecord{}, nil, fmt.Errorf("%w: collection %q storage missing: %v", ErrNotFound, name, err)
	}
	return rec, col, nil
}

func countCollectionDocs(col *collections.Collection) (int, error) {
	if col == nil {
		return 0, nil
	}
	count := 0
	_, err := col.ScanDocumentIDsFunc(math.MaxInt, func(_ []byte) (bool, error) {
		count++
		return true, nil
	})
	return count, err
}

func collectionHasAnyDoc(col *collections.Collection) (bool, error) {
	if col == nil {
		return false, nil
	}
	found := false
	_, err := col.ScanDocumentIDsFunc(1, func(_ []byte) (bool, error) {
		found = true
		return false, nil
	})
	return found, err
}

func clearCollectionDocs(col *collections.Collection) (int, error) {
	if col == nil {
		return 0, nil
	}
	const batchSize = 4096
	total := 0
	for {
		ids := make([][]byte, 0, batchSize)
		_, err := col.ScanDocumentIDsFunc(batchSize, func(id []byte) (bool, error) {
			ids = append(ids, append([]byte(nil), id...))
			return true, nil
		})
		if err != nil {
			return total, err
		}
		if len(ids) == 0 {
			break
		}
		deleted, err := col.DeleteBatch(ids)
		if err != nil {
			return total, err
		}
		total += deleted
		if deleted == 0 {
			break
		}
	}
	return total, nil
}

// CreateCollection creates (or idempotently opens) a native TreeDB vector collection.
func (s *Service) CreateCollection(ctx context.Context, req CreateCollectionRequest) (CollectionInfo, error) {
	if s.store.ReadOnly() {
		return CollectionInfo{}, ErrReadOnly
	}
	name, err := validateCollectionName(req.Name)
	if err != nil {
		return CollectionInfo{}, err
	}
	if req.VectorSize <= 0 || req.VectorSize > 16384 {
		return CollectionInfo{}, fmt.Errorf("%w: vector_size must be between 1 and 16384", ErrInvalidInput)
	}
	metric, err := normalizeMetric(req.Metric)
	if err != nil {
		return CollectionInfo{}, err
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if existing, err := s.lookupCollectionRecord(name); err == nil {
		if existing.VectorSize != req.VectorSize {
			return CollectionInfo{}, fmt.Errorf("%w: collection %q already exists with vector_size=%d (requested %d)", ErrConflict, name, existing.VectorSize, req.VectorSize)
		}
		if existing.Metric != metric {
			return CollectionInfo{}, fmt.Errorf("%w: collection %q already exists with metric=%q (requested %q)", ErrConflict, name, existing.Metric, metric)
		}
		col, openErr := s.mgr.OpenCollection(existing.StorageName)
		if openErr != nil {
			return CollectionInfo{}, openErr
		}
		cnt, _ := countCollectionDocs(col)
		return CollectionInfo{
			Name:        existing.Name,
			VectorSize:  existing.VectorSize,
			Metric:      existing.Metric,
			PointsCount: cnt,
		}, nil
	}

	usedStorage := make(map[string]bool)
	if s.regCol != nil {
		_ = doccodec.ForEachJSON(s.regCol, 256, func(_, jsonDoc []byte) error {
			if existingRec, decErr := decodeCollectionRecord(jsonDoc); decErr == nil && existingRec.StorageName != "" {
				usedStorage[existingRec.StorageName] = true
			}
			return nil
		})
	}

	var storageName string
	for gen := 1; gen <= 1000; gen++ {
		cand := safeVectorStorageName(name, gen)
		if usedStorage[cand] {
			continue
		}
		if existingCol, openErr := s.mgr.OpenCollection(cand); openErr == nil {
			// Reuse an unowned, emptied collection only if dimensions match.
			meta := existingCol.MetaView()
			if len(meta.VectorIndexes) > 0 && meta.VectorIndexes[0].Dimensions == req.VectorSize {
				if _, err := clearCollectionDocs(existingCol); err != nil {
					return CollectionInfo{}, err
				}
				storageName = cand
				break
			}
			continue
		}
		meta := buildVectorCollectionMeta(cand, req.VectorSize)
		if _, err := s.mgr.CreateCollection(meta); err != nil {
			return CollectionInfo{}, fmt.Errorf("create vector collection %q: %w", cand, err)
		}
		storageName = cand
		break
	}
	if storageName == "" {
		return CollectionInfo{}, fmt.Errorf("unable to allocate storage collection for %q", name)
	}

	now := time.Now().Unix()
	rec := CollectionRecord{
		Name:        name,
		StorageName: storageName,
		VectorSize:  req.VectorSize,
		Metric:      metric,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return CollectionInfo{}, err
	}
	if _, err := doccodec.UpsertJSON(s.regCol, []byte(name), raw); err != nil {
		return CollectionInfo{}, err
	}
	if err := s.store.SyncDurable(); err != nil {
		return CollectionInfo{}, err
	}
	return CollectionInfo{
		Name:        rec.Name,
		VectorSize:  rec.VectorSize,
		Metric:      rec.Metric,
		PointsCount: 0,
	}, nil
}

// ListCollections returns all registered logical mem0 vector collection names.
func (s *Service) ListCollections(ctx context.Context) ([]string, error) {
	if s.regCol == nil {
		return []string{}, nil
	}
	names := make([]string, 0)
	err := doccodec.ForEachJSON(s.regCol, 256, func(id, jsonDoc []byte) error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		rec, err := decodeCollectionRecord(jsonDoc)
		if err != nil {
			return err
		}
		if rec.Name != "" {
			names = append(names, rec.Name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// GetCollectionInfo returns metadata and live point count for a collection.
func (s *Service) GetCollectionInfo(ctx context.Context, name string) (CollectionInfo, error) {
	rec, col, err := s.resolveVectorCollection(name)
	if err != nil {
		return CollectionInfo{}, err
	}
	cnt, err := countCollectionDocs(col)
	if err != nil {
		return CollectionInfo{}, err
	}
	return CollectionInfo{
		Name:        rec.Name,
		VectorSize:  rec.VectorSize,
		Metric:      rec.Metric,
		PointsCount: cnt,
	}, nil
}

// DeleteCollection removes all points from the collection and unregisters it.
func (s *Service) DeleteCollection(ctx context.Context, name string) error {
	if s.store.ReadOnly() {
		return ErrReadOnly
	}
	name, err := validateCollectionName(name)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	rec, err := s.lookupCollectionRecord(name)
	if err != nil {
		return err
	}
	if col, openErr := s.mgr.OpenCollection(rec.StorageName); openErr == nil {
		s.removeVectorSearcher(rec.StorageName)
		if _, err := clearCollectionDocs(col); err != nil {
			return err
		}
		_ = col.CloseVectorIndexPreparedSearchCache()
	} else {
		s.removeVectorSearcher(rec.StorageName)
	}
	if _, err := s.regCol.DeleteDocument([]byte(name)); err != nil {
		return err
	}
	s.clearVectorDirty(rec.StorageName)
	return s.store.SyncDurable()
}

// ResetCollection deletes all points in a collection while keeping its schema registered.
func (s *Service) ResetCollection(ctx context.Context, name string) (CollectionInfo, error) {
	if s.store.ReadOnly() {
		return CollectionInfo{}, ErrReadOnly
	}
	name, err := validateCollectionName(name)
	if err != nil {
		return CollectionInfo{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	rec, col, err := s.resolveVectorCollection(name)
	if err != nil {
		return CollectionInfo{}, err
	}
	s.invalidateVectorSearcher(rec.StorageName)
	if _, err := clearCollectionDocs(col); err != nil {
		return CollectionInfo{}, err
	}
	_ = col.CloseVectorIndexPreparedSearchCache()
	s.markVectorDirty(rec.StorageName)
	if err := s.store.SyncDurable(); err != nil {
		return CollectionInfo{}, err
	}
	return CollectionInfo{
		Name:        rec.Name,
		VectorSize:  rec.VectorSize,
		Metric:      rec.Metric,
		PointsCount: 0,
	}, nil
}

func extractScopeFields(payload map[string]any) (scopeKey, userID, agentID, runID, actorID string) {
	if len(payload) == 0 {
		return "", "", "", "", ""
	}
	if v, ok := stringFromAny(payload["user_id"]); ok {
		userID = v
	}
	if v, ok := stringFromAny(payload["agent_id"]); ok {
		agentID = v
	}
	if v, ok := stringFromAny(payload["run_id"]); ok {
		runID = v
	}
	if v, ok := stringFromAny(payload["actor_id"]); ok {
		actorID = v
	}
	scopeKey = buildPointScopeKey(userID, agentID, runID)
	return
}

func buildPointScopeKey(userID, agentID, runID string) string {
	if userID == "" && agentID == "" && runID == "" {
		return ""
	}
	return "u=" + userID + "|a=" + agentID + "|r=" + runID
}

func randomHexID() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func isRetryablePreparedVectorErr(err error, st collections.VectorIndexSearchStats) bool {
	return errors.Is(err, collections.ErrVectorIndexSearchUnavailable) &&
		(st.QuantizedAssetClosed > 0 || st.HNSWSearchPackClosed > 0 ||
			st.QuantizedAssetStale > 0 || st.HNSWSearchPackStale > 0)
}

func (s *Service) ensureVectorIndexReady(ctx context.Context, storageName string, col *collections.Collection, forceCheck bool) (bool, error) {
	if col == nil || s.store.ReadOnly() {
		return false, nil
	}
	if !forceCheck && !s.isVectorDirty(storageName) {
		return false, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !forceCheck && !s.isVectorDirty(storageName) {
		return false, nil
	}
	if err := s.mgr.FlushAll(); err != nil {
		return false, err
	}
	status, statusErr := col.VectorIndexStatus(store.VectorIndexName)
	if statusErr == nil && status.BaseGraphGeneration > 0 {
		liveDocs := uint64(status.Stats.Nodes)
		if status.OnlineDeltaTombstones > 0 && liveDocs == 0 {
			if cnt, cErr := countCollectionDocs(col); cErr == nil {
				liveDocs = uint64(cnt)
			}
		}
		if !store.ShouldRebuildVectorIndex(status, liveDocs, false) {
			s.clearVectorDirty(storageName)
			return false, nil
		}
	}
	hasDoc, hasErr := collectionHasAnyDoc(col)
	if hasErr != nil {
		return false, hasErr
	}
	if !hasDoc {
		_ = col.CloseVectorIndexPreparedSearchCache()
		s.clearVectorDirty(storageName)
		return true, nil
	}
	s.invalidateVectorSearcher(storageName)
	_ = col.CloseVectorIndexPreparedSearchCache()
	if _, err := col.RebuildVectorIndex(store.VectorIndexName); err != nil {
		return false, fmt.Errorf("rebuild vector index: %w", err)
	}
	s.clearVectorDirty(storageName)
	return false, nil
}

// UpsertPoints inserts or updates a batch of vector points in a collection.
func (s *Service) UpsertPoints(ctx context.Context, colName string, points []PointInput) ([]string, error) {
	if s.store.ReadOnly() {
		return nil, ErrReadOnly
	}
	if len(points) == 0 {
		return []string{}, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	rec, col, err := s.resolveVectorCollection(colName)
	if err != nil {
		return nil, err
	}

	now := time.Now().Unix()
	// Deduplicate within batch (last write wins) while preserving order of IDs.
	dedupIdx := make(map[string]int, len(points))
	ordered := make([]PointInput, 0, len(points))
	for _, pt := range points {
		id := strings.TrimSpace(pt.ID)
		if id == "" {
			id = randomHexID()
		}
		if len(pt.Vector) != rec.VectorSize {
			return nil, fmt.Errorf("%w: point %q vector length %d != collection vector_size %d", ErrInvalidInput, id, len(pt.Vector), rec.VectorSize)
		}
		pt.ID = id
		if prev, exists := dedupIdx[id]; exists {
			ordered[prev] = pt
		} else {
			dedupIdx[id] = len(ordered)
			ordered = append(ordered, pt)
		}
	}

	allIDs := make([][]byte, len(ordered))
	for i, pt := range ordered {
		allIDs[i] = []byte(pt.ID)
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	fetchResp, fetchErr := view.FetchDocumentsByID(allIDs, doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col))
	_ = view.Close()
	if fetchErr != nil {
		return nil, fetchErr
	}

	var insertIDs, insertDocs [][]byte
	var updateIDs, updateDocs [][]byte
	idsOut := make([]string, 0, len(ordered))

	for i, pt := range ordered {
		payload := pt.Payload
		if payload == nil {
			payload = map[string]any{}
		}
		scopeKey, userID, agentID, runID, actorID := extractScopeFields(payload)
		doc := PointDocument{
			ID:        pt.ID,
			ScopeKey:  scopeKey,
			UserID:    userID,
			AgentID:   agentID,
			RunID:     runID,
			ActorID:   actorID,
			Payload:   payload,
			Embedding: pt.Vector,
			UpdatedAt: now,
		}
		encoded, err := jsoncodec.Marshal(doc)
		if err != nil {
			return nil, err
		}
		idBytes := allIDs[i]
		found := i < len(fetchResp.Results) && fetchResp.Results[i].Found
		if found {
			updateIDs = append(updateIDs, idBytes)
			updateDocs = append(updateDocs, encoded)
		} else {
			insertIDs = append(insertIDs, idBytes)
			insertDocs = append(insertDocs, encoded)
		}
		idsOut = append(idsOut, pt.ID)
	}

	if len(insertIDs) > 0 {
		if _, err := doccodec.InsertBatchJSON(col, insertIDs, insertDocs); err != nil {
			return nil, fmt.Errorf("insert points: %w", err)
		}
	}
	if len(updateIDs) > 0 {
		if _, err := doccodec.UpdateBatchJSON(col, updateIDs, updateDocs); err != nil {
			return nil, fmt.Errorf("update points: %w", err)
		}
	}
	s.markVectorDirty(rec.StorageName)
	if err := s.store.SyncDurable(); err != nil {
		return nil, err
	}
	return idsOut, nil
}

// GetPoint retrieves a single point by ID.
func (s *Service) GetPoint(ctx context.Context, colName, id string) (PointResult, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return PointResult{}, fmt.Errorf("%w: point id is required", ErrInvalidInput)
	}
	_, col, err := s.resolveVectorCollection(colName)
	if err != nil {
		return PointResult{}, err
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return PointResult{}, err
	}
	defer view.Close()

	resp, err := view.FetchDocumentsByID([][]byte{[]byte(id)}, doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col))
	if err != nil {
		return PointResult{}, err
	}
	if len(resp.Results) == 0 || !resp.Results[0].Found {
		return PointResult{}, fmt.Errorf("%w: point %q", ErrNotFound, id)
	}
	if err := doccodec.MaterializeFetchResults(col, resp.Results); err != nil {
		return PointResult{}, err
	}
	doc, err := decodePointDocument(resp.Results[0].Document, false)
	if err != nil {
		return PointResult{}, err
	}
	if doc.Payload == nil {
		doc.Payload = map[string]any{}
	}
	return PointResult{
		ID:      doc.ID,
		Payload: doc.Payload,
	}, nil
}

// UpdatePoint updates a point's vector and/or payload.
func (s *Service) UpdatePoint(ctx context.Context, colName, id string, req UpdatePointRequest) (PointResult, error) {
	if s.store.ReadOnly() {
		return PointResult{}, ErrReadOnly
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return PointResult{}, fmt.Errorf("%w: point id is required", ErrInvalidInput)
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	rec, col, err := s.resolveVectorCollection(colName)
	if err != nil {
		return PointResult{}, err
	}
	if req.HasVector && len(req.Vector) != rec.VectorSize {
		return PointResult{}, fmt.Errorf("%w: vector length %d != collection vector_size %d", ErrInvalidInput, len(req.Vector), rec.VectorSize)
	}

	raw, err := doccodec.GetJSON(col, []byte(id))
	if err != nil {
		return PointResult{}, err
	}
	if len(raw) == 0 {
		return PointResult{}, fmt.Errorf("%w: point %q", ErrNotFound, id)
	}
	doc, err := decodePointDocument(raw, !req.HasVector)
	if err != nil {
		return PointResult{}, err
	}
	if req.HasVector {
		doc.Embedding = req.Vector
	}
	if req.HasPayload {
		if req.Payload == nil {
			doc.Payload = map[string]any{}
		} else {
			doc.Payload = req.Payload
		}
	}
	if doc.Payload == nil {
		doc.Payload = map[string]any{}
	}
	doc.ScopeKey, doc.UserID, doc.AgentID, doc.RunID, doc.ActorID = extractScopeFields(doc.Payload)
	doc.UpdatedAt = time.Now().Unix()

	encoded, err := jsoncodec.Marshal(doc)
	if err != nil {
		return PointResult{}, err
	}
	if _, _, err := doccodec.UpdateJSON(col, []byte(id), encoded); err != nil {
		return PointResult{}, err
	}
	s.markVectorDirty(rec.StorageName)
	if err := s.store.SyncDurable(); err != nil {
		return PointResult{}, err
	}
	return PointResult{
		ID:      doc.ID,
		Payload: doc.Payload,
	}, nil
}

// DeletePoint removes a single point by ID.
func (s *Service) DeletePoint(ctx context.Context, colName, id string) (bool, error) {
	if s.store.ReadOnly() {
		return false, ErrReadOnly
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("%w: point id is required", ErrInvalidInput)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	rec, col, err := s.resolveVectorCollection(colName)
	if err != nil {
		return false, err
	}
	deleted, err := col.DeleteDocument([]byte(id))
	if err != nil {
		return false, err
	}
	if deleted {
		s.markVectorDirty(rec.StorageName)
		if err := s.store.SyncDurable(); err != nil {
			return true, err
		}
	}
	return deleted, nil
}

// ListPoints returns points in a collection optionally filtered by payload metadata.
func (s *Service) ListPoints(ctx context.Context, colName string, req ListPointsRequest) ([]PointResult, error) {
	_, col, err := s.resolveVectorCollection(colName)
	if err != nil {
		return nil, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}

	// Fast path: narrow via native TreeDB secondary index when filters contain an exact string match.
	if idxName, idxVal, ok := selectPointSecondaryIndex(req.Filters); ok {
		ids, idxErr := col.FindByIndexValue(idxName, idxVal)
		if idxErr == nil {
			if len(ids) == 0 {
				return []PointResult{}, nil
			}
			return s.fetchFilteredPoints(ctx, col, ids, req.Filters, limit)
		}
	}

	// Scan IDs and batch-fetch projected documents excluding embedding.
	out := make([]PointResult, 0, min(limit, 128))
	const chunkSize = 256
	var chunk [][]byte
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	defer view.Close()
	fetchOpts := doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col)

	flushChunk := func() (bool, error) {
		if len(chunk) == 0 {
			return true, nil
		}
		resp, fErr := view.FetchDocumentsByID(chunk, fetchOpts)
		if fErr != nil {
			return false, fErr
		}
		if mErr := doccodec.MaterializeFetchResults(col, resp.Results); mErr != nil {
			return false, mErr
		}
		chunk = chunk[:0]
		for _, r := range resp.Results {
			if !r.Found {
				continue
			}
			doc, dErr := decodePointDocument(r.Document, false)
			if dErr != nil {
				continue
			}
			if !matchesFilters(doc.Payload, req.Filters) {
				continue
			}
			if doc.Payload == nil {
				doc.Payload = map[string]any{}
			}
			out = append(out, PointResult{
				ID:      doc.ID,
				Payload: doc.Payload,
			})
			if len(out) >= limit {
				return false, nil
			}
		}
		return true, nil
	}

	_, scanErr := col.ScanDocumentIDsFunc(math.MaxInt, func(id []byte) (bool, error) {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		chunk = append(chunk, append([]byte(nil), id...))
		if len(chunk) >= chunkSize {
			return flushChunk()
		}
		return true, nil
	})
	if scanErr != nil {
		return nil, scanErr
	}
	if len(out) < limit && len(chunk) > 0 {
		if _, err := flushChunk(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) fetchFilteredPoints(ctx context.Context, col *collections.Collection, ids [][]byte, filters map[string]any, limit int) ([]PointResult, error) {
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	defer view.Close()
	fetchOpts := doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col)

	out := make([]PointResult, 0, min(limit, len(ids)))
	const batchSize = 256
	for start := 0; start < len(ids) && len(out) < limit; start += batchSize {
		end := min(start+batchSize, len(ids))
		resp, err := view.FetchDocumentsByID(ids[start:end], fetchOpts)
		if err != nil {
			return nil, err
		}
		if err := doccodec.MaterializeFetchResults(col, resp.Results); err != nil {
			return nil, err
		}
		for _, r := range resp.Results {
			if !r.Found {
				continue
			}
			doc, dErr := decodePointDocument(r.Document, false)
			if dErr != nil {
				continue
			}
			if !matchesFilters(doc.Payload, filters) {
				continue
			}
			if doc.Payload == nil {
				doc.Payload = map[string]any{}
			}
			out = append(out, PointResult{
				ID:      doc.ID,
				Payload: doc.Payload,
			})
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func selectPointSecondaryIndex(filters map[string]any) (string, string, bool) {
	if len(filters) == 0 {
		return "", "", false
	}
	u, hasU := stringFromAny(filters["user_id"])
	a, hasA := stringFromAny(filters["agent_id"])
	r, hasR := stringFromAny(filters["run_id"])
	if hasU && hasA && hasR && u != "" && a != "" && r != "" {
		return "scope_key", buildPointScopeKey(u, a, r), true
	}
	if hasU && u != "" {
		return "user_id", u, true
	}
	if hasA && a != "" {
		return "agent_id", a, true
	}
	if hasR && r != "" {
		return "run_id", r, true
	}
	if act, hasAct := stringFromAny(filters["actor_id"]); hasAct && act != "" {
		return "actor_id", act, true
	}
	return "", "", false
}

func isSingleExactIndexedFilter(filters map[string]any, idxName string) bool {
	if idxName == "scope_key" {
		return len(filters) == 3
	}
	return len(filters) == 1
}

type ownedVectorHit struct {
	id    []byte
	score float64
}

func (s *Service) runFilteredSearcher(
	ctx context.Context,
	storageName string,
	col *collections.Collection,
	query []float32,
	topK, efSearch, rerankCands int,
	allowSet collections.SortedDocIDSet,
	quantized bool,
) ([]ownedVectorHit, error) {
	entry := s.getVectorSearcherEntry(storageName)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.evicted {
		return nil, collections.ErrVectorIndexSearchUnavailable
	}

	curTok, tokErr := col.CaptureStateToken()
	if entry.searcher != nil && (tokErr != nil || !curTok.Available() || !entry.token.Available() || entry.token != curTok) {
		_ = entry.searcher.Close()
		entry.searcher = nil
		entry.token = collections.CollectionStateToken{}
	}
	if entry.searcher == nil {
		searcher, err := col.OpenVectorIndexSearcher(collections.VectorIndexSearcherOptions{
			IndexName: store.VectorIndexName,
		})
		if err != nil {
			return nil, err
		}
		entry.searcher = searcher
		if tokErr == nil && curTok.Available() {
			entry.token = curTok
		}
	}
	ordFilter, err := entry.searcher.CompileOrdinalFilter(allowSet)
	if err != nil {
		_ = entry.searcher.Close()
		entry.searcher = nil
		entry.token = collections.CollectionStateToken{}
		return nil, err
	}
	opts := collections.VectorIndexSearcherSearchOptions{
		Query:     query,
		TopK:      topK,
		EfSearch:  efSearch,
		StatsMode: collections.VectorIndexSearchStatsModeProduction,
	}
	if quantized {
		if rerankCands < topK {
			rerankCands = topK
		}
		opts.QueryMode = collections.VectorIndexQueryModeQuantizedRerank
		opts.QuantizedIndexName = store.VectorQuantizedIndexName
		opts.QuantizedRerankCandidates = rerankCands
	} else {
		opts.QueryMode = collections.VectorIndexQueryModeExact
	}
	vResp, err := entry.searcher.SearchFiltered(ctx, opts, ordFilter)
	if err != nil {
		if errors.Is(err, collections.ErrVectorIndexSnapshotMismatch) || errors.Is(err, collections.ErrVectorIndexSearchUnavailable) {
			_ = entry.searcher.Close()
			entry.searcher = nil
			entry.token = collections.CollectionStateToken{}
		}
		return nil, err
	}
	hits := make([]ownedVectorHit, len(vResp.Results))
	for i, r := range vResp.Results {
		hits[i] = ownedVectorHit{
			id:    append([]byte(nil), r.ID...),
			score: r.Score,
		}
	}
	return hits, nil
}

func (s *Service) runVectorSearch(
	ctx context.Context,
	storageName string,
	col *collections.Collection,
	query []float32,
	topK, efSearch, rerankCands int,
	allowSet *collections.SortedDocIDSet,
	quantized bool,
) ([]ownedVectorHit, error) {
	if allowSet != nil && storageName != "" {
		hits, err := s.runFilteredSearcher(ctx, storageName, col, query, topK, efSearch, rerankCands, *allowSet, quantized)
		if err == nil {
			return hits, nil
		}
		// Fall through to SearchVectorIndexWithBuffer when online_delta is active
		// or searcher cannot compile ordinal filter.
	}
	vOpts := collections.VectorIndexSearchOptions{
		Context:       ctx,
		IndexName:     store.VectorIndexName,
		Query:         query,
		TopK:          topK,
		EfSearch:      efSearch,
		AllowedDocIDs: allowSet,
		StatsMode:     collections.VectorIndexSearchStatsModeProduction,
	}
	if quantized {
		if rerankCands < topK {
			rerankCands = topK
		}
		vOpts.QueryMode = collections.VectorIndexQueryModeQuantizedRerank
		vOpts.QuantizedIndexName = store.VectorQuantizedIndexName
		vOpts.QuantizedRerankCandidates = rerankCands
	} else {
		vOpts.QueryMode = collections.VectorIndexQueryModeExact
	}

	const maxAttempts = 2
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
		}
		buf := vectorSearchBufPool.Get().(*collections.VectorIndexSearchBuffer)
		buf.Reset()
		vResp, err := col.SearchVectorIndexWithBuffer(vOpts, buf)
		if err == nil {
			hits := make([]ownedVectorHit, len(vResp.Results))
			for i, r := range vResp.Results {
				hits[i] = ownedVectorHit{
					id:    append([]byte(nil), r.ID...),
					score: r.Score,
				}
			}
			buf.Reset()
			vectorSearchBufPool.Put(buf)
			return hits, nil
		}
		st := vResp.Stats
		buf.Reset()
		vectorSearchBufPool.Put(buf)
		lastErr = err
		if !isRetryablePreparedVectorErr(err, st) {
			return nil, err
		}
	}
	return nil, lastErr
}

// SearchPoints runs native TreeDB HNSW/SQ8 vector search with optional metadata filters.
func (s *Service) SearchPoints(ctx context.Context, colName string, req SearchPointsRequest) ([]PointResult, error) {
	rec, col, err := s.resolveVectorCollection(colName)
	if err != nil {
		return nil, err
	}
	if len(req.Vector) != rec.VectorSize {
		return nil, fmt.Errorf("%w: query vector length %d != collection vector_size %d", ErrInvalidInput, len(req.Vector), rec.VectorSize)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}

	// TreeDB's column_graph native HNSW index uses cosine similarity. For non-cosine
	// metrics (l2, dot), score candidates directly using the requested metric so
	// nearest neighbors are exact rather than cosine-biased.
	if rec.Metric != "cosine" {
		return s.exactFilteredVectorSearch(ctx, col, rec.Metric, req.Vector, req.Filters, limit)
	}

	// Lazily build/refresh the HNSW + scalar_u8 quantized index once on first search
	// after mutations (single-flight under writeMu).
	if s.isVectorDirty(rec.StorageName) && !s.store.ReadOnly() {
		isEmpty, ensureErr := s.ensureVectorIndexReady(ctx, rec.StorageName, col, false)
		if ensureErr != nil {
			return nil, ensureErr
		}
		if isEmpty {
			return []PointResult{}, nil
		}
	}

	hasFilters := len(req.Filters) > 0
	var allowSet *collections.SortedDocIDSet
	exactIndexedOnly := false
	if hasFilters {
		if idxName, idxVal, ok := selectPointSecondaryIndex(req.Filters); ok {
			if idxIDs, idxErr := col.FindByIndexValue(idxName, idxVal); idxErr == nil {
				if len(idxIDs) == 0 {
					return []PointResult{}, nil
				}
				sorted := collections.NewSortedDocIDSet(idxIDs)
				allowSet = &sorted
				exactIndexedOnly = isSingleExactIndexedFilter(req.Filters, idxName)
			}
		}
	}

	topK := limit
	if hasFilters && !exactIndexedOnly {
		topK = max(limit*8, 64)
		if allowSet != nil && topK > len(allowSet.IDs) {
			topK = len(allowSet.IDs)
		}
	}
	rerankCands := max(topK*4, 32)
	efSearch := max(rerankCands, 64)

	hits, vErr := s.runVectorSearch(ctx, rec.StorageName, col, req.Vector, topK, efSearch, rerankCands, allowSet, true)
	if vErr != nil {
		if errors.Is(vErr, collections.ErrVectorIndexSearchUnavailable) {
			if !s.store.ReadOnly() {
				isEmpty, ensureErr := s.ensureVectorIndexReady(ctx, rec.StorageName, col, true)
				if ensureErr == nil {
					if isEmpty {
						return []PointResult{}, nil
					}
					hits, vErr = s.runVectorSearch(ctx, rec.StorageName, col, req.Vector, topK, efSearch, rerankCands, allowSet, true)
				}
			} else if hasDoc, hErr := collectionHasAnyDoc(col); hErr == nil && !hasDoc {
				return []PointResult{}, nil
			}
			// Fallback to exact FP32 buffered HNSW if scalar_u8 quantized index is unavailable
			// (e.g. legacy collection opened from disk without quantized index).
			if errors.Is(vErr, collections.ErrVectorIndexSearchUnavailable) {
				hits, vErr = s.runVectorSearch(ctx, rec.StorageName, col, req.Vector, topK, efSearch, 0, allowSet, false)
			}
		}
		if vErr != nil {
			if allowSet != nil {
				return s.exactScoreIDs(ctx, col, rec.Metric, req.Vector, allowSet.IDs, req.Filters, limit)
			}
			// Exact fallback via secondary index or scan if read-only and base graph unavailable.
			return s.exactFilteredVectorSearch(ctx, col, rec.Metric, req.Vector, req.Filters, limit)
		}
	}

	if len(hits) == 0 {
		return []PointResult{}, nil
	}

	results, err := s.materializeVectorHits(ctx, col, rec.Metric, req.Vector, hits, req.Filters, limit)
	if err != nil {
		return nil, err
	}

	// If post-filtered HNSW candidates yielded fewer than limit hits (including when
	// materialization discarded an indexed candidate due to whitespace mismatch),
	// fall back to wider HNSW or exact scoring over the narrowed allow-set so
	// selective filters always achieve high recall.
	if hasFilters && len(results) < limit && (!exactIndexedOnly || len(results) < len(hits)) {
		if allowSet != nil && len(allowSet.IDs) <= 4096 {
			return s.exactScoreIDs(ctx, col, rec.Metric, req.Vector, allowSet.IDs, req.Filters, limit)
		}
		widerK := max(limit*32, 512)
		if allowSet != nil && widerK > len(allowSet.IDs) {
			widerK = len(allowSet.IDs)
		}
		if widerK > topK {
			widerRerank := max(widerK*2, 256)
			widerHits, vErr2 := s.runVectorSearch(ctx, rec.StorageName, col, req.Vector, widerK, max(widerRerank, 256), widerRerank, allowSet, true)
			if errors.Is(vErr2, collections.ErrVectorIndexSearchUnavailable) {
				widerHits, vErr2 = s.runVectorSearch(ctx, rec.StorageName, col, req.Vector, widerK, max(widerK*2, 256), 0, allowSet, false)
			}
			if vErr2 == nil && len(widerHits) > 0 {
				if widerRes, wErr := s.materializeVectorHits(ctx, col, rec.Metric, req.Vector, widerHits, req.Filters, limit); wErr == nil {
					results = widerRes
				}
			}
		}
		if len(results) < limit {
			if allowSet != nil {
				return s.exactScoreIDs(ctx, col, rec.Metric, req.Vector, allowSet.IDs, req.Filters, limit)
			}
			return s.exactFilteredVectorSearch(ctx, col, rec.Metric, req.Vector, req.Filters, limit)
		}
	}

	return results, nil
}

func (s *Service) materializeVectorHits(ctx context.Context, col *collections.Collection, metric string, query []float32, hits []ownedVectorHit, filters map[string]any, limit int) ([]PointResult, error) {
	ids := make([][]byte, len(hits))
	scores := make([]float64, len(hits))
	for i, h := range hits {
		ids[i] = h.id
		scores[i] = h.score
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	defer view.Close()

	needEmbedding := metric != "cosine"
	var fetchOpts collections.DocumentFetchOptions
	if needEmbedding {
		fetchOpts = collections.DocumentFetchOptions{Context: ctx}
	} else {
		fetchOpts = doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col)
	}
	resp, err := view.FetchDocumentsByID(ids, fetchOpts)
	if err != nil {
		return nil, err
	}
	if err := doccodec.MaterializeFetchResults(col, resp.Results); err != nil {
		return nil, err
	}

	out := make([]PointResult, 0, min(limit, len(hits)))
	for i, r := range resp.Results {
		if !r.Found {
			continue
		}
		doc, dErr := decodePointDocument(r.Document, needEmbedding)
		if dErr != nil {
			continue
		}
		if !matchesFilters(doc.Payload, filters) {
			continue
		}
		if doc.Payload == nil {
			doc.Payload = map[string]any{}
		}
		sc := scores[i]
		if needEmbedding && len(doc.Embedding) == len(query) {
			sc = computeVectorScore(query, doc.Embedding, metric)
		}
		scoreCopy := sc
		out = append(out, PointResult{
			ID:      doc.ID,
			Score:   &scoreCopy,
			Payload: doc.Payload,
		})
		if !needEmbedding && len(out) >= limit {
			break
		}
	}
	if needEmbedding {
		sort.Slice(out, func(i, j int) bool {
			return *out[i].Score > *out[j].Score
		})
		if len(out) > limit {
			out = out[:limit]
		}
	}
	return out, nil
}

func (s *Service) exactFilteredVectorSearch(ctx context.Context, col *collections.Collection, metric string, query []float32, filters map[string]any, limit int) ([]PointResult, error) {
	if idxName, idxVal, ok := selectPointSecondaryIndex(filters); ok {
		if ids, err := col.FindByIndexValue(idxName, idxVal); err == nil {
			return s.exactScoreIDs(ctx, col, metric, query, ids, filters, limit)
		}
	}
	var allIDs [][]byte
	_, err := col.ScanDocumentIDsFunc(math.MaxInt, func(id []byte) (bool, error) {
		allIDs = append(allIDs, append([]byte(nil), id...))
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return s.exactScoreIDs(ctx, col, metric, query, allIDs, filters, limit)
}

func (s *Service) exactScoreIDs(ctx context.Context, col *collections.Collection, metric string, query []float32, ids [][]byte, filters map[string]any, limit int) ([]PointResult, error) {
	if len(ids) == 0 {
		return []PointResult{}, nil
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	defer view.Close()

	scored := make([]PointResult, 0, min(len(ids), 256))
	const batchSize = 256
	for start := 0; start < len(ids); start += batchSize {
		end := min(start+batchSize, len(ids))
		resp, err := view.FetchDocumentsByID(ids[start:end], collections.DocumentFetchOptions{Context: ctx})
		if err != nil {
			return nil, err
		}
		if err := doccodec.MaterializeFetchResults(col, resp.Results); err != nil {
			return nil, err
		}
		for _, r := range resp.Results {
			if !r.Found {
				continue
			}
			doc, dErr := decodePointDocument(r.Document, true)
			if dErr != nil || len(doc.Embedding) != len(query) {
				continue
			}
			if !matchesFilters(doc.Payload, filters) {
				continue
			}
			if doc.Payload == nil {
				doc.Payload = map[string]any{}
			}
			sc := computeVectorScore(query, doc.Embedding, metric)
			scored = append(scored, PointResult{
				ID:      doc.ID,
				Score:   &sc,
				Payload: doc.Payload,
			})
		}
	}
	sort.Slice(scored, func(i, j int) bool {
		if *scored[i].Score != *scored[j].Score {
			return *scored[i].Score > *scored[j].Score
		}
		return scored[i].ID < scored[j].ID
	})
	if len(scored) > limit {
		scored = scored[:limit]
	}
	return scored, nil
}

func computeVectorScore(a, b []float32, metric string) float64 {
	switch metric {
	case "l2":
		var sum float64
		for i := range a {
			d := float64(a[i]) - float64(b[i])
			sum += d * d
		}
		return -math.Sqrt(sum)
	case "dot":
		var dot float64
		for i := range a {
			dot += float64(a[i]) * float64(b[i])
		}
		return dot
	default: // cosine
		var dot, na, nb float64
		for i := range a {
			fa, fb := float64(a[i]), float64(b[i])
			dot += fa * fb
			na += fa * fa
			nb += fb * fb
		}
		if na == 0 || nb == 0 {
			return 0
		}
		return dot / (math.Sqrt(na) * math.Sqrt(nb))
	}
}

// matchesFilters evaluates mem0 / Qdrant-style metadata filters against a payload map.
func matchesFilters(payload map[string]any, filters map[string]any) bool {
	if len(filters) == 0 {
		return true
	}
	for k, cond := range filters {
		switch k {
		case "AND":
			list, ok := cond.([]any)
			if !ok {
				return false
			}
			for _, item := range list {
				sub, ok := item.(map[string]any)
				if !ok || !matchesFilters(payload, sub) {
					return false
				}
			}
		case "OR":
			list, ok := cond.([]any)
			if !ok || len(list) == 0 {
				return false
			}
			matched := false
			for _, item := range list {
				sub, ok := item.(map[string]any)
				if ok && matchesFilters(payload, sub) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		case "NOT":
			switch sub := cond.(type) {
			case map[string]any:
				if matchesFilters(payload, sub) {
					return false
				}
			case []any:
				for _, item := range sub {
					if m, ok := item.(map[string]any); ok && matchesFilters(payload, m) {
						return false
					}
				}
			default:
				return false
			}
		default:
			val, exists := payload[k]
			if !matchFieldCondition(val, exists, cond) {
				return false
			}
		}
	}
	return true
}

func matchFieldCondition(val any, exists bool, cond any) bool {
	if opMap, isMap := cond.(map[string]any); isMap {
		for op, target := range opMap {
			switch op {
			case "eq":
				if !exists || !valuesEqual(val, target) {
					return false
				}
			case "ne":
				if exists && valuesEqual(val, target) {
					return false
				}
			case "gt", "gte", "lt", "lte":
				if !exists || !compareNumeric(val, target, op) {
					return false
				}
			case "in":
				if !exists || !valueInList(val, target) {
					return false
				}
			case "nin":
				if exists && valueInList(val, target) {
					return false
				}
			case "contains":
				if !exists || !valueContains(val, target) {
					return false
				}
			case "icontains":
				if !exists || !valueIContains(val, target) {
					return false
				}
			default:
				// Nested map equality fallback
				if !exists || !valuesEqual(val, cond) {
					return false
				}
				return true
			}
		}
		return true
	}
	if !exists {
		return cond == nil
	}
	return valuesEqual(val, cond)
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	default:
		return 0, false
	}
}

func valuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if fa, ok := toFloat64(a); ok {
		if fb, ok2 := toFloat64(b); ok2 {
			return fa == fb
		}
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	default:
		return fmt.Sprintf("%v", a) == fmt.Sprintf("%v", b)
	}
}

func compareNumeric(a, b any, op string) bool {
	fa, okA := toFloat64(a)
	fb, okB := toFloat64(b)
	if !okA || !okB {
		sa, okSA := a.(string)
		sb, okSB := b.(string)
		if !okSA || !okSB {
			return false
		}
		switch op {
		case "gt":
			return sa > sb
		case "gte":
			return sa >= sb
		case "lt":
			return sa < sb
		case "lte":
			return sa <= sb
		}
		return false
	}
	switch op {
	case "gt":
		return fa > fb
	case "gte":
		return fa >= fb
	case "lt":
		return fa < fb
	case "lte":
		return fa <= fb
	}
	return false
}

func valueInList(val any, listAny any) bool {
	list, ok := listAny.([]any)
	if !ok {
		return false
	}
	for _, item := range list {
		if valuesEqual(val, item) {
			return true
		}
	}
	return false
}

func valueContains(val, target any) bool {
	sv, okS := val.(string)
	st, okT := target.(string)
	if okS && okT {
		return strings.Contains(sv, st)
	}
	if list, ok := val.([]any); ok {
		for _, item := range list {
			if valuesEqual(item, target) {
				return true
			}
		}
	}
	return false
}

func valueIContains(val, target any) bool {
	sv, okS := val.(string)
	st, okT := target.(string)
	if okS && okT {
		return strings.Contains(strings.ToLower(sv), strings.ToLower(st))
	}
	return valueContains(val, target)
}

// ---- Graph Store methods (mem0_graph_edges) ----

func normalizeGraphFilters(filters map[string]any) (scope string, flat map[string]string, userID, agentID, runID string, err error) {
	if len(filters) == 0 {
		return "", nil, "", "", "", nil
	}
	flat = make(map[string]string, len(filters))
	keys := make([]string, 0, len(filters))
	for rawKey, v := range filters {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			return "", nil, "", "", "", fmt.Errorf("%w: graph filter key cannot be empty", ErrInvalidInput)
		}
		if v == nil {
			return "", nil, "", "", "", fmt.Errorf("%w: graph filter %q cannot be null", ErrInvalidInput, k)
		}
		var sv string
		if s, ok := v.(string); ok {
			sv = strings.TrimSpace(s)
		} else {
			sv = strings.TrimSpace(fmt.Sprintf("%v", v))
		}
		if sv == "" {
			return "", nil, "", "", "", fmt.Errorf("%w: graph filter %q cannot be empty", ErrInvalidInput, k)
		}
		flat[k] = sv
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		v := flat[k]
		parts[i] = fmt.Sprintf("%d:%s=%d:%s", len(k), k, len(v), v)
	}
	return strings.Join(parts, ";"), flat, flat["user_id"], flat["agent_id"], flat["run_id"], nil
}

func graphEdgeID(scope, srcLower, relLower, dstLower string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(scope))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(srcLower))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(relLower))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(dstLower))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func matchesEdgeFilters(doc GraphEdgeDocument, reqFilters map[string]string) bool {
	if len(reqFilters) == 0 {
		return true
	}
	for k, v := range reqFilters {
		if doc.Filters[k] != v {
			return false
		}
	}
	return true
}

func (s *Service) lookupEdgeIDsByFilters(scope string, flat map[string]string, userID, agentID, runID string) ([][]byte, bool, error) {
	if s.graphCol == nil {
		return nil, false, nil
	}
	if len(flat) == 0 {
		return nil, false, nil
	}
	// Use the broad native secondary index (user_id / agent_id / run_id) so partial
	// filters like {"user_id": "alice"} include both exact-scope edges and edges
	// with additional scope keys (e.g. {"user_id": "alice", "run_id": "r1"}).
	if userID != "" {
		ids, err := s.graphCol.FindByIndexValue("user_id", userID)
		if err == nil {
			return ids, true, nil
		}
	}
	if agentID != "" {
		ids, err := s.graphCol.FindByIndexValue("agent_id", agentID)
		if err == nil {
			return ids, true, nil
		}
	}
	if runID != "" {
		ids, err := s.graphCol.FindByIndexValue("run_id", runID)
		if err == nil {
			return ids, true, nil
		}
	}
	return nil, false, nil
}

// GraphAdd upserts directed relations into the native TreeDB mem0_graph_edges collection.
func (s *Service) GraphAdd(ctx context.Context, req GraphAddRequest) ([]GraphRelation, error) {
	if s.store.ReadOnly() {
		return nil, ErrReadOnly
	}
	if len(req.Relations) == 0 {
		return []GraphRelation{}, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	scope, flat, userID, agentID, runID, err := normalizeGraphFilters(req.Filters)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()

	seen := make(map[string]struct{}, len(req.Relations))
	docs := make([]GraphEdgeDocument, 0, len(req.Relations))
	allIDs := make([][]byte, 0, len(req.Relations))
	added := make([]GraphRelation, 0, len(req.Relations))

	for _, rel := range req.Relations {
		src := strings.TrimSpace(rel.Source)
		dst := strings.TrimSpace(rel.Destination)
		rname := strings.TrimSpace(rel.Relationship)
		if src == "" || dst == "" || rname == "" {
			continue
		}
		srcLower := strings.ToLower(src)
		dstLower := strings.ToLower(dst)
		relLower := strings.ToLower(rname)
		id := graphEdgeID(scope, srcLower, relLower, dstLower)
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		doc := GraphEdgeDocument{
			ID:               id,
			Scope:            scope,
			UserID:           userID,
			AgentID:          agentID,
			RunID:            runID,
			Filters:          flat,
			Source:           src,
			SourceLower:      srcLower,
			SourceType:       strings.TrimSpace(rel.SourceType),
			Relationship:     rname,
			Destination:      dst,
			DestinationLower: dstLower,
			DestinationType:  strings.TrimSpace(rel.DestinationType),
			ScopeSource:      scope + "\x00" + srcLower,
			ScopeDestination: scope + "\x00" + dstLower,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		docs = append(docs, doc)
		allIDs = append(allIDs, []byte(id))
		added = append(added, GraphRelation{
			Source:          doc.Source,
			Relationship:    doc.Relationship,
			Destination:     doc.Destination,
			SourceType:      doc.SourceType,
			DestinationType: doc.DestinationType,
		})
	}
	if len(docs) == 0 {
		return added, nil
	}

	view, err := s.graphCol.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	fetchResp, fetchErr := view.FetchDocumentsByID(allIDs, collections.DocumentFetchOptions{Context: ctx})
	_ = view.Close()
	if fetchErr != nil {
		return nil, fetchErr
	}

	var insertIDs, insertDocs [][]byte
	var updateIDs, updateDocs [][]byte
	for i, doc := range docs {
		encoded, err := jsoncodec.Marshal(doc)
		if err != nil {
			return nil, err
		}
		idBytes := allIDs[i]
		found := i < len(fetchResp.Results) && fetchResp.Results[i].Found
		if found {
			updateIDs = append(updateIDs, idBytes)
			updateDocs = append(updateDocs, encoded)
		} else {
			insertIDs = append(insertIDs, idBytes)
			insertDocs = append(insertDocs, encoded)
		}
	}

	if len(insertIDs) > 0 {
		if _, err := doccodec.InsertBatchJSON(s.graphCol, insertIDs, insertDocs); err != nil {
			return nil, fmt.Errorf("insert graph edges: %w", err)
		}
	}
	if len(updateIDs) > 0 {
		if _, err := doccodec.UpdateBatchJSON(s.graphCol, updateIDs, updateDocs); err != nil {
			return nil, fmt.Errorf("update graph edges: %w", err)
		}
	}
	if len(insertIDs) > 0 || len(updateIDs) > 0 {
		if err := s.store.SyncDurable(); err != nil {
			return nil, err
		}
	}
	return added, nil
}

func extractQueryTerms(query string) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	seen := map[string]struct{}{q: {}}
	terms := []string{q}
	fields := strings.FieldsFunc(q, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.')
	})
	for _, f := range fields {
		if len(f) < 2 {
			continue
		}
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		terms = append(terms, f)
	}
	return terms
}

// GraphSearch searches mem0_graph_edges using native secondary-index lookups on
// scope_source / scope_destination (or source / destination) with scoped scan fallback.
func (s *Service) GraphSearch(ctx context.Context, req GraphSearchRequest) ([]GraphRelation, error) {
	if s.graphCol == nil {
		return []GraphRelation{}, nil
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultGraphLimit
	}
	if limit > maxGraphLimit {
		limit = maxGraphLimit
	}

	scope, flat, userID, agentID, runID, err := normalizeGraphFilters(req.Filters)
	if err != nil {
		return nil, err
	}

	var lookupEntities []string
	seenEnt := make(map[string]struct{})
	for _, e := range req.Entities {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}
		if _, ok := seenEnt[e]; !ok {
			seenEnt[e] = struct{}{}
			lookupEntities = append(lookupEntities, e)
		}
	}
	queryTerms := extractQueryTerms(req.Query)
	if len(lookupEntities) == 0 && len(queryTerms) > 0 {
		lookupEntities = queryTerms
	}

	candIDSet := make(map[string]struct{})
	candIDs := make([][]byte, 0, 32)
	addIDs := func(ids [][]byte) {
		for _, id := range ids {
			key := string(id)
			if _, ok := candIDSet[key]; !ok {
				candIDSet[key] = struct{}{}
				candIDs = append(candIDs, append([]byte(nil), id...))
			}
		}
	}

	for _, ent := range lookupEntities {
		if ids, err := s.graphCol.FindByIndexValue("source", ent); err == nil {
			addIDs(ids)
		}
		if ids, err := s.graphCol.FindByIndexValue("destination", ent); err == nil {
			addIDs(ids)
		}
	}
	// When many entities match across tenants, intersect with a broad native scope index
	// (user_id / agent_id / run_id) before fetching documents, while preserving partial-filter completeness.
	if len(candIDs) > 128 && len(flat) > 0 {
		if scopeIDs, ok, err := s.lookupEdgeIDsByFilters(scope, flat, userID, agentID, runID); err == nil && ok {
			allowed := make(map[string]struct{}, len(scopeIDs))
			for _, id := range scopeIDs {
				allowed[string(id)] = struct{}{}
			}
			filtered := candIDs[:0]
			for _, id := range candIDs {
				if _, keep := allowed[string(id)]; keep {
					filtered = append(filtered, id)
				}
			}
			candIDs = filtered
		}
	}

	out := make([]GraphRelation, 0, min(limit, 64))
	outSeen := make(map[string]struct{})
	if len(candIDs) > 0 {
		docs, err := s.fetchGraphEdgeDocs(ctx, candIDs)
		if err != nil {
			return nil, err
		}
		for _, doc := range docs {
			if !matchesEdgeFilters(doc, flat) {
				continue
			}
			if _, dup := outSeen[doc.ID]; dup {
				continue
			}
			outSeen[doc.ID] = struct{}{}
			out = append(out, GraphRelation{
				Source:          doc.Source,
				Relationship:    doc.Relationship,
				Destination:     doc.Destination,
				SourceType:      doc.SourceType,
				DestinationType: doc.DestinationType,
			})
			if len(out) >= limit {
				break
			}
		}
	}

	// Scoped scan fallback when query text is provided and secondary-index exact entity lookups
	// yielded fewer results than limit (e.g., partial substring match on entity or relationship).
	if len(out) < limit && (len(queryTerms) > 0 || len(lookupEntities) == 0) {
		appendMatchingDocs := func(docs []GraphEdgeDocument) {
			for _, doc := range docs {
				if !matchesEdgeFilters(doc, flat) {
					continue
				}
				if _, dup := outSeen[doc.ID]; dup {
					continue
				}
				if len(queryTerms) > 0 && !edgeMatchesQueryTerms(doc, queryTerms) {
					continue
				}
				outSeen[doc.ID] = struct{}{}
				out = append(out, GraphRelation{
					Source:          doc.Source,
					Relationship:    doc.Relationship,
					Destination:     doc.Destination,
					SourceType:      doc.SourceType,
					DestinationType: doc.DestinationType,
				})
				if len(out) >= limit {
					return
				}
			}
		}

		scopeIDs, usedIdx, err := s.lookupEdgeIDsByFilters(scope, flat, userID, agentID, runID)
		if err != nil {
			return nil, err
		}
		if usedIdx {
			if len(scopeIDs) > 0 {
				docs, err := s.fetchGraphEdgeDocs(ctx, scopeIDs)
				if err != nil {
					return nil, err
				}
				appendMatchingDocs(docs)
			}
		} else {
			const batchSize = 256
			chunk := make([][]byte, 0, batchSize)
			flushChunk := func() (bool, error) {
				if len(chunk) == 0 {
					return true, nil
				}
				docs, fErr := s.fetchGraphEdgeDocs(ctx, chunk)
				if fErr != nil {
					return false, fErr
				}
				chunk = chunk[:0]
				appendMatchingDocs(docs)
				return len(out) < limit, nil
			}
			_, scanErr := s.graphCol.ScanDocumentIDsFunc(math.MaxInt, func(id []byte) (bool, error) {
				if ctx != nil && ctx.Err() != nil {
					return false, ctx.Err()
				}
				chunk = append(chunk, append([]byte(nil), id...))
				if len(chunk) >= batchSize {
					return flushChunk()
				}
				return true, nil
			})
			if scanErr != nil {
				return nil, scanErr
			}
			if len(out) < limit && len(chunk) > 0 {
				if _, err := flushChunk(); err != nil {
					return nil, err
				}
			}
		}
	}

	sortGraphRelations(out)
	return out, nil
}

func edgeMatchesQueryTerms(doc GraphEdgeDocument, terms []string) bool {
	relLower := strings.ToLower(doc.Relationship)
	for _, t := range terms {
		if strings.Contains(doc.SourceLower, t) || strings.Contains(doc.DestinationLower, t) || strings.Contains(relLower, t) {
			return true
		}
	}
	return false
}

// GraphGetAll returns all relations matching filters (up to limit).
func (s *Service) GraphGetAll(ctx context.Context, req GraphGetAllRequest) ([]GraphRelation, error) {
	if s.graphCol == nil {
		return []GraphRelation{}, nil
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultGraphLimit
	}
	if limit > maxGraphLimit {
		limit = maxGraphLimit
	}
	scope, flat, userID, agentID, runID, err := normalizeGraphFilters(req.Filters)
	if err != nil {
		return nil, err
	}

	ids, usedIdx, err := s.lookupEdgeIDsByFilters(scope, flat, userID, agentID, runID)
	if err != nil {
		return nil, err
	}
	if !usedIdx {
		_, err = s.graphCol.ScanDocumentIDsFunc(math.MaxInt, func(id []byte) (bool, error) {
			ids = append(ids, append([]byte(nil), id...))
			return true, nil
		})
		if err != nil {
			return nil, err
		}
	}
	if len(ids) == 0 {
		return []GraphRelation{}, nil
	}
	docs, err := s.fetchGraphEdgeDocs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]GraphRelation, 0, min(limit, len(docs)))
	for _, doc := range docs {
		if !matchesEdgeFilters(doc, flat) {
			continue
		}
		out = append(out, GraphRelation{
			Source:          doc.Source,
			Relationship:    doc.Relationship,
			Destination:     doc.Destination,
			SourceType:      doc.SourceType,
			DestinationType: doc.DestinationType,
		})
		if len(out) >= limit {
			break
		}
	}
	sortGraphRelations(out)
	return out, nil
}

// GraphDeleteAll deletes all relations matching filters and returns the deleted count.
func (s *Service) GraphDeleteAll(ctx context.Context, req GraphDeleteAllRequest) (int, error) {
	if s.store.ReadOnly() {
		return 0, ErrReadOnly
	}
	if s.graphCol == nil {
		return 0, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	scope, flat, userID, agentID, runID, err := normalizeGraphFilters(req.Filters)
	if err != nil {
		return 0, err
	}
	if len(flat) == 0 {
		deleted, err := clearCollectionDocs(s.graphCol)
		if err != nil {
			return deleted, err
		}
		if deleted > 0 {
			if err := s.store.SyncDurable(); err != nil {
				return deleted, err
			}
		}
		return deleted, nil
	}

	ids, usedIdx, err := s.lookupEdgeIDsByFilters(scope, flat, userID, agentID, runID)
	if err != nil {
		return 0, err
	}
	if !usedIdx {
		_, err = s.graphCol.ScanDocumentIDsFunc(math.MaxInt, func(id []byte) (bool, error) {
			ids = append(ids, append([]byte(nil), id...))
			return true, nil
		})
		if err != nil {
			return 0, err
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	docs, err := s.fetchGraphEdgeDocs(ctx, ids)
	if err != nil {
		return 0, err
	}
	toDelete := make([][]byte, 0, len(docs))
	for _, doc := range docs {
		if matchesEdgeFilters(doc, flat) {
			toDelete = append(toDelete, []byte(doc.ID))
		}
	}
	if len(toDelete) == 0 {
		return 0, nil
	}
	total := 0
	const batchSize = 4096
	for start := 0; start < len(toDelete); start += batchSize {
		end := min(start+batchSize, len(toDelete))
		n, err := s.graphCol.DeleteBatch(toDelete[start:end])
		if err != nil {
			return total, err
		}
		total += n
	}
	if total > 0 {
		if err := s.store.SyncDurable(); err != nil {
			return total, err
		}
	}
	return total, nil
}

func (s *Service) fetchGraphEdgeDocs(ctx context.Context, ids [][]byte) ([]GraphEdgeDocument, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	view, err := s.graphCol.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	defer view.Close()

	out := make([]GraphEdgeDocument, 0, len(ids))
	const batchSize = 256
	for start := 0; start < len(ids); start += batchSize {
		end := min(start+batchSize, len(ids))
		resp, err := view.FetchDocumentsByID(ids[start:end], collections.DocumentFetchOptions{Context: ctx})
		if err != nil {
			return nil, err
		}
		if err := doccodec.MaterializeFetchResults(s.graphCol, resp.Results); err != nil {
			return nil, err
		}
		for _, r := range resp.Results {
			if !r.Found {
				continue
			}
			doc, dErr := decodeGraphEdgeDocument(r.Document)
			if dErr != nil {
				continue
			}
			out = append(out, doc)
		}
	}
	return out, nil
}

func sortGraphRelations(rels []GraphRelation) {
	sort.Slice(rels, func(i, j int) bool {
		if rels[i].Source != rels[j].Source {
			return rels[i].Source < rels[j].Source
		}
		if rels[i].Relationship != rels[j].Relationship {
			return rels[i].Relationship < rels[j].Relationship
		}
		return rels[i].Destination < rels[j].Destination
	})
}
