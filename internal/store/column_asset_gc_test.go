package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections"
	backenddb "github.com/snissn/gomap/TreeDB/db"
	"github.com/snissn/treedb-repo-mcp/internal/config"
)

func TestShouldRetryColumnAssetGC(t *testing.T) {
	invalidCandidateErr := errors.New("invalid root publication candidate")
	cases := []struct {
		name  string
		stats collections.ColumnAssetGCStats
		err   error
		want  bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "pure recoverable root set stale",
			err:  backenddb.ErrRecoverableRootSetStale,
			want: true,
		},
		{
			name: "pure plan stale",
			err:  collections.ErrColumnAssetGCPlanStale,
			want: true,
		},
		{
			name: "wrapped plan stale",
			err:  fmt.Errorf("%w: committed root changed for collection=\"agent_memories\"", collections.ErrColumnAssetGCPlanStale),
			want: true,
		},
		{
			name: "joined plan stale and recoverable root set stale",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, backenddb.ErrRecoverableRootSetStale),
			want: true,
		},
		{
			name: "joined plan stale, recoverable root set stale, and invalid root publication candidate",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.Join(backenddb.ErrRecoverableRootSetStale, invalidCandidateErr)),
			want: true,
		},
		{
			name:  "partial deletion with pure stale plan allows fresh-plan retry",
			stats: collections.ColumnAssetGCStats{SegmentsDeleted: 1},
			err:   errors.Join(collections.ErrColumnAssetGCPlanStale, errors.Join(backenddb.ErrRecoverableRootSetStale, invalidCandidateErr)),
			want:  true,
		},
		{
			name:  "partial deletion with joined sync OS error blocks retry",
			stats: collections.ColumnAssetGCStats{SegmentsDeleted: 1},
			err:   errors.Join(collections.ErrColumnAssetGCPlanStale, &os.PathError{Op: "sync", Path: "/tmp/segments", Err: syscall.EIO}),
			want:  false,
		},
		{
			name: "standalone invalid root publication candidate without stale sentinel blocks retry",
			err:  invalidCandidateErr,
			want: false,
		},
		{
			name: "joined unknown error blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.New("unexpected gc failure")),
			want: false,
		},
		{
			name: "wrapped joined unknown error blocks retry",
			err:  fmt.Errorf("gc: %w", errors.Join(collections.ErrColumnAssetGCPlanStale, errors.New("unexpected gc failure"))),
			want: false,
		},
		{
			name: "joined commit ambiguous blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, collections.ErrCommitAmbiguous),
			want: false,
		},
		{
			name: "joined reachability incomplete blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, collections.ErrColumnAssetReachabilityIncomplete),
			want: false,
		},
		{
			name: "joined closed blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, backenddb.ErrClosed),
			want: false,
		},
		{
			name: "joined read-only blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, backenddb.ErrReadOnly),
			want: false,
		},
		{
			name: "joined recovery required blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, backenddb.ErrRecoveryRequired),
			want: false,
		},
		{
			name: "joined context canceled blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, context.Canceled),
			want: false,
		},
		{
			name: "joined os.PathError sync error blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, &os.PathError{Op: "sync", Path: "/tmp/segments", Err: syscall.EIO}),
			want: false,
		},
		{
			name: "joined syscall.Errno blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, syscall.EIO),
			want: false,
		},
		{
			name: "joined os.ErrClosed blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, os.ErrClosed),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldRetryColumnAssetGC(tc.stats, tc.err); got != tc.want {
				t.Fatalf("shouldRetryColumnAssetGC(%+v, %v) = %t, want %t", tc.stats, tc.err, got, tc.want)
			}
		})
	}
}

func TestIsRetryableMaintainError(t *testing.T) {
	invalidCandidateErr := errors.New("invalid root publication candidate")
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "joined plan stale and recoverable root set stale from CompactStorage",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, backenddb.ErrRecoverableRootSetStale),
			want: true,
		},
		{
			name: "joined plan stale, recoverable root set stale, and invalid candidate",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.Join(backenddb.ErrRecoverableRootSetStale, invalidCandidateErr)),
			want: true,
		},
		{
			name: "compact storage audit stale",
			err:  backenddb.ErrCompactStorageAuditStale,
			want: true,
		},
		{
			name: "manifest progress concurrent schema modification",
			err:  errors.New(`collections: concurrent schema modification detected for "agent_memories" [stage=root_descriptor_system_delta diff=manifest_progress]`),
			want: true,
		},
		{
			name: "ErrConcurrentMutation",
			err:  collections.ErrConcurrentMutation,
			want: true,
		},
		{
			name: "joined unknown error with plan stale blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, errors.New("unexpected maintain error")),
			want: false,
		},
		{
			name: "joined OS sync error blocks retry",
			err:  errors.Join(collections.ErrColumnAssetGCPlanStale, &os.PathError{Op: "sync", Path: "/tmp/seg", Err: syscall.EIO}),
			want: false,
		},
		{
			name: "joined ErrCommitAmbiguous blocks retry",
			err:  errors.Join(backenddb.ErrRecoverableRootSetStale, collections.ErrCommitAmbiguous),
			want: false,
		},
		{
			name: "joined ErrColumnAssetReachabilityIncomplete blocks retry",
			err:  errors.Join(backenddb.ErrCompactStorageAuditStale, collections.ErrColumnAssetReachabilityIncomplete),
			want: false,
		},
		{
			name: "joined ErrClosed blocks retry",
			err:  errors.Join(backenddb.ErrCompactStorageAuditStale, backenddb.ErrClosed),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRetryableMaintainError(tc.err); got != tc.want {
				t.Fatalf("isRetryableMaintainError(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestCanEvacuateUnknownColumnSegments(t *testing.T) {
	validUnknown := collections.ColumnAssetReachabilitySegmentEntry{
		FileID:         1,
		Status:         collections.ColumnAssetReachabilitySegmentUnknown,
		ProtectedBytes: 512,
		UnknownBytes:   64,
	}
	cases := []struct {
		name string
		plan collections.ColumnAssetReachabilityPlan
		want bool
	}{
		{
			name: "eligible single canonical unknown segment with protected bytes",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{
					{FileID: 2, Status: collections.ColumnAssetReachabilitySegmentProtected, ProtectedBytes: 1024},
					validUnknown,
				},
			},
			want: true,
		},
		{
			name: "complete plan returns false",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       true,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "zero unknown segments returns false",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 0},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "foreign non-canonical segment (FileID 0) fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{
					{FileID: 0, Status: collections.ColumnAssetReachabilitySegmentUnknown, ProtectedBytes: 512, UnknownBytes: 64},
				},
			},
			want: false,
		},
		{
			name: "unreferenced unknown segment (ProtectedBytes 0) fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{
					{FileID: 1, Status: collections.ColumnAssetReachabilitySegmentUnknown, ProtectedBytes: 0, UnknownBytes: 64},
				},
			},
			want: false,
		},
		{
			name: "missing segment fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1, Missing: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "uncertain refs fail closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Refs:           collections.ColumnAssetReachabilityRefStats{Uncertain: 1},
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "out-of-bounds refs fail closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1, OutOfBoundsRefs: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "quarantine segment mismatch fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 1, QuarantineSegmentMismatches: 1},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "unconvertible pins fail closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:        false,
				Segments:        collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
				MappedResources: collections.ColumnAssetReachabilityMappedResourceStats{UnconvertiblePins: 1},
				SegmentEntries:  []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
		{
			name: "missing segment entries fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete: false,
				Segments: collections.ColumnAssetReachabilitySegmentStats{Unknown: 1},
			},
			want: false,
		},
		{
			name: "mismatched unknown entry count fails closed",
			plan: collections.ColumnAssetReachabilityPlan{
				Complete:       false,
				Segments:       collections.ColumnAssetReachabilitySegmentStats{Unknown: 2},
				SegmentEntries: []collections.ColumnAssetReachabilitySegmentEntry{validUnknown},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canEvacuateUnknownColumnSegments(tc.plan); got != tc.want {
				t.Fatalf("canEvacuateUnknownColumnSegments() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestStore_RebuildVectorIndexesContext_HealsUnknownSegmentsAndFailsClosedOnForeignFile(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{
		DataDir: filepath.Join(t.TempDir(), "gh-store"),
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 16,
		},
	}
	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	insertGHItem := func(id, title, body string) {
		t.Helper()
		doc := []byte(fmt.Sprintf(`{"id":%q,"kind":"issue","number":1,"state":"open","title":%q,"body":%q,"author":"alice"}`, id, title, body))
		vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte(title + "\n" + body)})
		if err != nil {
			t.Fatalf("EmbedTexts(%s): %v", id, err)
		}
		if err := st.InsertBatchWithVectors(st.GHItems, [][]byte{[]byte(id)}, [][]byte{doc}, vecs); err != nil {
			t.Fatalf("InsertBatchWithVectors(%s): %v", id, err)
		}
	}

	segDir := filepath.Join(cfg.DBDir(), "column_assets", ColGHItems, "column-assets", "assets", "segments")
	seg000001 := filepath.Join(segDir, "segment-000001.tca")

	// Seed initial docs, build vector index, and compact so segment-000001.tca is clean/evacuated.
	for i := 0; i < 4; i++ {
		insertGHItem(fmt.Sprintf("issue:%d", i), fmt.Sprintf("Issue %d", i), fmt.Sprintf("initial body %d", i))
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("initial ForceRebuildVectorIndexesContext: %v", err)
	}
	if _, err := st.Maintain(ctx, false, true); err != nil {
		t.Fatalf("initial Maintain: %v", err)
	}

	// (a) Unpublished trailing bytes on canonical segment-000001.tca:
	// Insert an incremental doc so segment-000001.tca holds a live ref, then
	// append unpublished trailing bytes and verify ForceRebuildVectorIndexesContext
	// heals it cleanly via TruncateUnpublishedTails: true.
	insertGHItem("issue:tail", "Tail Issue", "incremental body before unpublished tail")
	f, err := os.OpenFile(seg000001, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open %s for tail append: %v", seg000001, err)
	}
	if _, err := f.Write([]byte("unpublished-trailing-append-bytes-from-interrupted-write")); err != nil {
		_ = f.Close()
		t.Fatalf("append unpublished tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", seg000001, err)
	}
	dryTail, err := st.GHItems.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true})
	if err != nil {
		t.Fatalf("dry-run after tail append: %v", err)
	}
	if dryTail.Plan.Complete || dryTail.Plan.Segments.Unknown != 1 {
		t.Fatalf("expected unknown_segments=1 after tail append, got complete=%t segments=%+v", dryTail.Plan.Complete, dryTail.Plan.Segments)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext should heal unpublished tail: %v", err)
	}
	snap := st.InspectStorageHygiene(ctx)
	if snap.UnknownColumnSegments != 0 || snap.IncompleteColumnReachability != 0 || snap.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected clean hygiene after tail heal, got unknown=%d incomplete=%d reclaimable=%d",
			snap.UnknownColumnSegments, snap.IncompleteColumnReachability, snap.ReclaimableColumnSegments)
	}
	if raw, err := st.GHItems.Get([]byte("issue:tail")); err != nil || len(raw) == 0 {
		t.Fatalf("expected issue:tail readable after tail heal, len=%d err=%v", len(raw), err)
	}

	// (b) Pre-poisoned dead prefix in canonical segment-000001.tca (cannot be
	// fixed by tail truncation alone because live ref starts at offset > 0):
	// First force-evacuate segment-000001.tca so it is absent, write dead prefix
	// bytes into segment-000001.tca, then insert a live doc after that dead prefix.
	if _, err := st.GHItems.ColumnStoreCompact(ctx, collections.ColumnStoreCompactOptions{Force: true}); err != nil {
		t.Fatalf("ColumnStoreCompact(Force) before dead-prefix test: %v", err)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext before dead-prefix test: %v", err)
	}
	if _, err := os.Stat(seg000001); !os.IsNotExist(err) {
		t.Fatalf("expected %s absent after forced evacuation, got err=%v", seg000001, err)
	}
	if err := os.WriteFile(seg000001, []byte("dead-prefix-bytes-from-prior-generation-0123456789"), 0o600); err != nil {
		t.Fatalf("write dead prefix to %s: %v", seg000001, err)
	}
	insertGHItem("issue:prefix", "Prefix Issue", "live doc appended after dead prefix in segment-000001")
	dryPrefix, err := st.GHItems.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true, SegmentDetails: true})
	if err != nil {
		t.Fatalf("dry-run after dead prefix: %v", err)
	}
	if dryPrefix.Plan.Complete || dryPrefix.Plan.Segments.Unknown != 1 {
		t.Fatalf("expected unknown_segments=1 after dead prefix, got complete=%t segments=%+v", dryPrefix.Plan.Complete, dryPrefix.Plan.Segments)
	}
	if err := st.ForceRebuildVectorIndexesContext(ctx, st.GHItems); err != nil {
		t.Fatalf("ForceRebuildVectorIndexesContext should evacuate & heal dead-prefix segment-000001: %v", err)
	}
	if _, err := os.Stat(seg000001); !os.IsNotExist(err) {
		t.Fatalf("expected %s deleted after evacuation self-heal, got err=%v", seg000001, err)
	}
	snap = st.InspectStorageHygiene(ctx)
	if snap.UnknownColumnSegments != 0 || snap.IncompleteColumnReachability != 0 || snap.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected clean hygiene after dead-prefix heal, got unknown=%d incomplete=%d reclaimable=%d",
			snap.UnknownColumnSegments, snap.IncompleteColumnReachability, snap.ReclaimableColumnSegments)
	}
	if raw, err := st.GHItems.Get([]byte("issue:prefix")); err != nil || len(raw) == 0 {
		t.Fatalf("expected issue:prefix readable after evacuation heal, len=%d err=%v", len(raw), err)
	}
	qVec, err := st.EmbedTexts(ctx, [][]byte{[]byte("Prefix Issue\nlive doc appended after dead prefix")})
	if err != nil {
		t.Fatalf("EmbedTexts query: %v", err)
	}
	vRes, err := st.GHItems.SearchVectorIndex(collections.VectorIndexSearchOptions{
		IndexName:          VectorIndexName,
		Query:              qVec[0],
		TopK:               3,
		EfSearch:           16,
		QueryMode:          collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName: VectorQuantizedIndexName,
	})
	if err != nil || len(vRes.Results) == 0 {
		t.Fatalf("expected vector search working after evacuation heal, results=%d err=%v", len(vRes.Results), err)
	}

	// (c) Fail-closed negative control: foreign non-canonical file MUST NOT be
	// deleted or silently ignored.
	foreignPath := filepath.Join(segDir, "unknown-injected.tca")
	if err := os.WriteFile(foreignPath, []byte("foreign-untracked-file"), 0o600); err != nil {
		t.Fatalf("write foreign file: %v", err)
	}
	err = st.ForceRebuildVectorIndexesContext(ctx, st.GHItems)
	if !errors.Is(err, collections.ErrColumnAssetReachabilityIncomplete) {
		t.Fatalf("expected ErrColumnAssetReachabilityIncomplete for foreign file, got %v", err)
	}
	if _, statErr := os.Stat(foreignPath); statErr != nil {
		t.Fatalf("foreign file %s must remain untouched on fail-closed error: %v", foreignPath, statErr)
	}
}
