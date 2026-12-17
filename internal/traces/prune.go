package traces

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// Prune runs two-tier sliding-window TTL maintenance on traces-db:
//   - Tier 1 (RawPayloadTTL, default 14d): strips heavy payload fields
//     (input_text, output_text, tool_args_json, tool_result_text, error_message,
//     attributes_json) on spans older than RawPayloadTTL while preserving typed
//     metadata/error_type/token/cost fields for long-term rollups.
//   - Tier 2 (MetadataTTL, default 90d): deletes expired SpanRecord documents
//     older than MetadataTTL.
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
	col := s.spansCollection()
	if s.closed || col == nil {
		return res, nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	col = s.spansCollection()
	if col == nil {
		return res, nil
	}

	bypassCtx := s.rlsBypassContext(ctx)
	metaCutoff := int64(0)
	if s.opts.MetadataTTL > 0 {
		metaCutoff = now.Add(-s.opts.MetadataTTL).UnixNano()
		var expiredIDs [][]byte
		var err error
		if s.opts.EnableEngineRLS {
			idSet, evalErr := col.EvaluateIndexPredicate(bypassCtx, collections.IndexedScalarPredicate{
				IndexName: "start_ns",
				Op:        collections.IndexedPredicateRange,
				Lower:     collections.IndexRangeBound{Unbounded: true},
				Upper:     collections.IndexRangeBound{Value: metaCutoff, Inclusive: false},
			})
			expiredIDs = idSet.IDs
			err = evalErr
		} else {
			expiredIDs, _, err = col.FindByIndexRange("start_ns", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Unbounded: true},
				Upper: collections.IndexRangeBound{Value: metaCutoff, Inclusive: false},
			})
		}
		if err != nil {
			return res, fmt.Errorf("traces: prune tier-2 scan: %w", err)
		}
		const delChunk = 512
		for off := 0; off < len(expiredIDs); off += delChunk {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			end := min(off+delChunk, len(expiredIDs))
			var n int
			if s.opts.EnableEngineRLS {
				n, err = col.DeleteBatchContext(bypassCtx, expiredIDs[off:end])
			} else {
				n, err = col.DeleteBatch(expiredIDs[off:end])
			}
			if err != nil {
				return res, fmt.Errorf("traces: prune tier-2 delete: %w", err)
			}
			if n > 0 {
				s.pruneMutationGen.Add(1)
			}
			res.DeletedSpans += n
		}
	}

	if s.opts.RawPayloadTTL > 0 {
		payloadCutoff := now.Add(-s.opts.RawPayloadTTL).UnixNano()
		if s.opts.MetadataTTL <= 0 || payloadCutoff > metaCutoff {
			lower := collections.IndexRangeBound{Unbounded: true}
			if s.opts.MetadataTTL > 0 {
				lower = collections.IndexRangeBound{Value: metaCutoff, Inclusive: true}
			}
			var candidateIDs [][]byte
			var err error
			if s.opts.EnableEngineRLS {
				idSet, evalErr := col.EvaluateIndexPredicate(bypassCtx, collections.IndexedScalarPredicate{
					IndexName: "start_ns",
					Op:        collections.IndexedPredicateRange,
					Lower:     lower,
					Upper:     collections.IndexRangeBound{Value: payloadCutoff, Inclusive: false},
				})
				candidateIDs = idSet.IDs
				err = evalErr
			} else {
				candidateIDs, _, err = col.FindByIndexRange("start_ns", collections.IndexRangeOptions{
					Lower: lower,
					Upper: collections.IndexRangeBound{Value: payloadCutoff, Inclusive: false},
				})
			}
			if err != nil {
				return res, fmt.Errorf("traces: prune tier-1 scan: %w", err)
			}
			if len(candidateIDs) > 0 {
				const updChunk = 256
				updIDs := make([][]byte, 0, updChunk)
				updDocs := make([][]byte, 0, updChunk)
				var rawBuf, scratch []byte

				flushUpdates := func() error {
					if len(updIDs) == 0 {
						return nil
					}
					if err := doccodec.UpdateBatchJSONContext(bypassCtx, col, updIDs, updDocs); err != nil {
						return fmt.Errorf("traces: prune tier-1 update: %w", err)
					}
					s.pruneMutationGen.Add(1)
					res.StrippedPayloads += len(updIDs)
					updIDs = updIDs[:0]
					updDocs = updDocs[:0]
					return nil
				}

				for idx := 0; idx < len(candidateIDs); {
					if err := ctx.Err(); err != nil {
						return res, err
					}
					// Scope doccodec.Reader (and its underlying TreeDB snapshot)
					// strictly to reading each batch so UpdateBatchJSONContext
					// never commits while a snapshot pins COW B+Tree freelist
					// reclamation.
					reader, err := doccodec.NewReader(col)
					if err != nil {
						return res, err
					}
					for ; idx < len(candidateIDs) && len(updIDs) < updChunk; idx++ {
						if err := ctx.Err(); err != nil {
							_ = reader.Close()
							return res, err
						}
						id := candidateIDs[idx]
						var doc []byte
						var found bool
						doc, rawBuf, found, err = reader.GetIntoJSONContext(bypassCtx, id, rawBuf)
						if err != nil {
							_ = reader.Close()
							return res, err
						}
						if !found || len(doc) == 0 {
							continue
						}
						var rec SpanRecord
						if err := decodeSpanRecordWithScratch(doc, &rec, &scratch); err != nil {
							_ = reader.Close()
							return res, err
						}
						if !hasStrippablePayload(&rec) {
							continue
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

						raw, err := marshalSpanForStorage(&rec)
						if err != nil {
							_ = reader.Close()
							return res, err
						}
						idCopy := make([]byte, len(id))
						copy(idCopy, id)
						updIDs = append(updIDs, idCopy)
						updDocs = append(updDocs, raw)
					}
					_ = reader.Close()
					if err := flushUpdates(); err != nil {
						return res, err
					}
				}
			}
		}
	}

	if res.StrippedPayloads > 0 || res.DeletedSpans > 0 || s.pruneMutationGen.Load() > s.pruneSyncedGen.Load() {
		if err := s.syncDurable(); err != nil {
			return res, fmt.Errorf("traces: prune sync: %w", err)
		}
	}
	return res, nil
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
		s.writeMu.Lock()
		col := s.spansCollection()
		if col == nil {
			s.writeMu.Unlock()
			return stats, nil
		}
		err := s.syncDurable()
		if err == nil {
			stats, err = col.ColumnStoreCompact(rlsCtx, collections.ColumnStoreCompactOptions{
				MergeInsertOnlyParts: true,
				TargetMergedPartRows: 16384,
			})
		}
		s.writeMu.Unlock()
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
		s.writeMu.Lock()
		err := s.syncDurable()
		if err == nil {
			stats, err = s.manager.MaintainTextIndexes(rlsCtx, opts)
		}
		s.writeMu.Unlock()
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

// CompactIfNeeded inspects traces-db compaction debt and runs full TreeDB
// storage compaction (including ValueLogGC / ValueLogRewrite / IndexVacuum /
// LeafGenerationGC) when policy debt is non-empty. It relies on TreeDB's
// online COW/MVCC compaction concurrency and never holds writeMu or syncMu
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
	// Never acquires writeMu so concurrent WriteSpans / Prune calls are never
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

	opts := collections.CompactStorageOptions{
		Mode:                                backenddb.CompactStorageFull,
		AllowStaleAuditSnapshot:             true,
		LeafPackForce:                       false,
		LeafPackMinExpectedReclaimBytes:     256 << 10,
		LeafPackMinExpectedReclaimRatioPPM:  250_000,
		ValueLogRewriteMinSegmentStaleRatio: 0.15,
		ValueLogRewriteMinSegmentStaleBytes: 1,
	}

	const maxAttempts = 8
	var leafGCErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		syncErr := s.syncDurable()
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
