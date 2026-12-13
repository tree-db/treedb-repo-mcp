package memory_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestService_MaintainIfNeeded_CompactsFragmentedAgentMemories(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "global-memory")
	cfg := config.Config{
		DataDir: dataDir,
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 16,
		},
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	svc := memory.NewService(st)

	// Retain and invalidate several memories to generate typed-storage mutation
	// parts and text-v2 tombstones (mirroring live global-memory churn).
	var keepID string
	for i := 0; i < 6; i++ {
		rec, err := svc.Retain(ctx, memory.RetainInput{
			Namespace: "repo:snissn/gomap",
			Title:     fmt.Sprintf("Storage invariant %d", i),
			Body:      fmt.Sprintf("Durable compaction and column-asset reachability invariant number %d", i),
			Kind:      "invariant",
		})
		if err != nil {
			t.Fatalf("Retain(%d): %v", i, err)
		}
		if i < 4 {
			if _, err := svc.Invalidate(ctx, memory.InvalidateInput{
				ID:     rec.ID,
				Reason: "superseded in test",
			}); err != nil {
				t.Fatalf("Invalidate(%d): %v", i, err)
			}
		} else if keepID == "" {
			keepID = rec.ID
		}
	}

	snapBefore := st.InspectStorageHygiene(ctx)
	if !snapBefore.HasCompactDebt && snapBefore.ReclaimableColumnSegments == 0 {
		t.Fatalf("expected fragmented global-memory to report debt before MaintainIfNeeded, got %+v", snapBefore)
	}

	stats, err := svc.MaintainIfNeeded(ctx)
	if err != nil {
		t.Fatalf("MaintainIfNeeded: %v", err)
	}
	if !stats.Compacted {
		t.Fatalf("expected MaintainIfNeeded to compact fragmented global-memory, got %+v", stats)
	}

	snapAfter := st.InspectStorageHygiene(ctx)
	if snapAfter.ReclaimableColumnSegments != 0 || snapAfter.UnknownColumnSegments != 0 || snapAfter.IncompleteColumnReachability != 0 {
		t.Fatalf("expected clean column-asset hygiene after MaintainIfNeeded, got reclaimable=%d unknown=%d incomplete=%d",
			snapAfter.ReclaimableColumnSegments, snapAfter.UnknownColumnSegments, snapAfter.IncompleteColumnReachability)
	}
	if ts, ok := snapAfter.TypedStorageDebt[store.ColAgentMemories]; ok && ts.RemainingPartCompactionDebt {
		t.Fatalf("expected agent_memories part compaction debt cleared, got %+v", ts)
	}

	// Verify retained live memories remain recallable after compaction.
	res, err := svc.Recall(ctx, memory.RecallOptions{
		Namespace: "repo:snissn/gomap",
		Query:     "Durable compaction reachability invariant",
	})
	if err != nil {
		t.Fatalf("Recall after MaintainIfNeeded: %v", err)
	}
	found := false
	for _, m := range res.Memories {
		if m.ID == keepID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected live memory %q in Recall results after MaintainIfNeeded, got %+v", keepID, res.Memories)
	}

	// Second call on a clean store must be an idempotent no-op.
	stats2, err := svc.MaintainIfNeeded(ctx)
	if err != nil {
		t.Fatalf("second MaintainIfNeeded: %v", err)
	}
	if stats2.Compacted {
		t.Fatalf("expected second MaintainIfNeeded on clean store to be a no-op, got %+v", stats2)
	}
}
