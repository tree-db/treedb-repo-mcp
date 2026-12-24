package store

import (
	"slices"
	"testing"

	"treedb.dev/collections"
)

func TestSelectSoftBudgetCompactionIndexes_WarnThresholdFallback(t *testing.T) {
	cands := []softBudgetCompactionCandidate{
		{index: 0, colName: ColGHComments, liveParts: 12, mutationParts: 1, totalBytes: 1000},
		{index: 1, colName: ColRepoChunks, liveParts: 6, mutationParts: 0, totalBytes: 500},
	}

	// Ordinary pressure above soft budget (80) but within warning budget (96):
	// mixed-part collection with 1..7 mutation parts stays skipped.
	if got := selectSoftBudgetCompactionIndexes(cands, 90, true); len(got) != 0 {
		t.Fatalf("expected 0 candidates at projected=90 (<=96) with mut=1, got %v", got)
	}

	// Warning-threshold breach (>96): mixed-part collection with >=8 live parts
	// and 1..7 mutation parts is admitted to resolve the warning.
	gotWarn := selectSoftBudgetCompactionIndexes(cands, 102, true)
	if !slices.Equal(gotWarn, []int{0}) {
		t.Fatalf("expected mixed-part candidate [0] at projected=102 (>96), got %v", gotWarn)
	}

	// When a cheaper insert-only candidate already brings projected <= 96,
	// low-mutation candidate is still spared.
	candsWithInsertOnly := []softBudgetCompactionCandidate{
		{index: 0, colName: ColGHComments, liveParts: 12, mutationParts: 1, totalBytes: 1000},
		{index: 1, colName: ColGHItems, liveParts: 10, mutationParts: 0, totalBytes: 800},
	}
	gotMixed := selectSoftBudgetCompactionIndexes(candsWithInsertOnly, 100, true)
	if !slices.Equal(gotMixed, []int{1}) {
		t.Fatalf("expected only insert-only candidate [1] (saves 9 -> 91 <= 96), got %v", gotMixed)
	}

	// A 6-part collection is skipped at 96 projected segments (ordinary soft
	// budget requires >=8 live parts), but admitted at 100 projected segments
	// (>96 warning budget, where >=4 live parts are eligible).
	sixPartOnly := []softBudgetCompactionCandidate{
		{index: 0, colName: ColRepoChunks, liveParts: 6, mutationParts: 0, totalBytes: 500},
	}
	if got := selectSoftBudgetCompactionIndexes(sixPartOnly, 96, true); len(got) != 0 {
		t.Fatalf("expected 6-part candidate skipped at projected=96, got %v", got)
	}
	if got := selectSoftBudgetCompactionIndexes(sixPartOnly, 100, true); !slices.Equal(got, []int{0}) {
		t.Fatalf("expected 6-part candidate [0] selected at projected=100 (>96), got %v", got)
	}
	if got := softBudgetMinLiveParts(96, true); got != minPartsForSoftSegmentBudgetCompaction {
		t.Fatalf("softBudgetMinLiveParts(96)=%d want %d", got, minPartsForSoftSegmentBudgetCompaction)
	}
	if got := softBudgetMinLiveParts(100, true); got != minPartsForWarnSegmentBudgetCompaction {
		t.Fatalf("softBudgetMinLiveParts(100)=%d want %d", got, minPartsForWarnSegmentBudgetCompaction)
	}

	// Preflight soft-budget mutation eligibility must mirror the selector:
	// 1..7 mutation parts are skipped at ordinary soft-budget pressure (<=96)
	// and admitted only when DB-wide segments exceed the warning budget (>96).
	if softBudgetMutationEligible(1, 90, true) {
		t.Fatalf("expected preflight to reject mut=1 at dbSegs=90 (<=96)")
	}
	if !softBudgetMutationEligible(1, 97, true) {
		t.Fatalf("expected preflight to admit mut=1 at dbSegs=97 (>96)")
	}
	if !softBudgetMutationEligible(0, 90, true) {
		t.Fatalf("expected preflight to admit insert-only mut=0 at dbSegs=90 (>80)")
	}
	if !softBudgetMutationEligible(8, 90, true) {
		t.Fatalf("expected preflight to admit mut=8 at dbSegs=90 (>80)")
	}
}

func TestShouldForceVectorRebuildAfterCompact_InsertOnlyPreservesPolicy(t *testing.T) {
	// Active online delta below rebuild threshold with valid base graph.
	validWithSmallDelta := collections.VectorIndexStatus{
		BaseGraphGeneration: 3,
		OnlineDeltaActive:   true,
		OnlineDeltaVectors:  128,
		Loaded:              true,
		RebuildNeeded:       false,
	}

	insertOnly := collections.ColumnStoreCompactStats{
		Compacted:           true,
		PartsBefore:         10,
		PartsAfter:          1,
		MutationPartsBefore: 0,
	}
	forceInsertOnly := shouldForceVectorRebuildAfterCompact(insertOnly, true)
	if forceInsertOnly {
		t.Fatalf("insert-only compaction must not set forceColRebuild=true")
	}
	if should, reason := ShouldRebuildVectorIndexReason(validWithSmallDelta, 2000, forceInsertOnly); should {
		t.Fatalf("insert-only compaction with valid graph and small online delta unexpectedly triggered rebuild (%s)", reason)
	}

	// If the engine invalidated the base graph during insert-only merge, normal
	// policy still triggers the required rebuild.
	invalidated := collections.VectorIndexStatus{
		BaseGraphGeneration: 0,
		OnlineDeltaActive:   false,
		Loaded:              false,
		RebuildNeeded:       true,
	}
	if should, _ := ShouldRebuildVectorIndexReason(invalidated, 2000, forceInsertOnly); !should {
		t.Fatalf("expected RebuildNeeded=true to still trigger rebuild after insert-only compaction")
	}

	// Mutation rewrite forces rebuild.
	mutationRewrite := collections.ColumnStoreCompactStats{
		Compacted:           true,
		PartsBefore:         10,
		PartsAfter:          1,
		MutationPartsBefore: 8,
	}
	if !shouldForceVectorRebuildAfterCompact(mutationRewrite, true) {
		t.Fatalf("mutation compaction should set forceColRebuild=true")
	}
}
