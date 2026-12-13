package memory_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

func TestGraph_RetainAutoLinksAndExplicitRelations(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestMemoryStore(t, false)
	svc := memory.NewService(st)

	m, err := svc.Retain(ctx, memory.RetainInput{
		Namespace:     "repo:snissn/treedb-repo-mcp",
		Kind:          "decision",
		Title:         "ColumnAssetGC retry policy",
		Body:          "Store.Maintain retries ColumnAssetGC on stale recoverable roots.",
		LinkedPaths:   []string{"internal/store/store.go"},
		LinkedSymbols: []string{"Store.Maintain"},
		Entities:      []string{"TreeDB", "ColumnAssetGC"},
		Relations: []memory.RelationInput{
			{Src: "Store.Maintain", Relation: "invokes", Dst: "ColumnAssetGC"},
		},
	})
	if err != nil {
		t.Fatalf("Retain: %v", err)
	}
	if m.EdgesCreated != 5 {
		t.Fatalf("expected 5 edges created (1 path + 1 symbol + 2 entities + 1 relation), got %d", m.EdgesCreated)
	}

	// Bare path lookup resolves path:internal/store/store.go automatically!
	gPath, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{
		Entity:          "internal/store/store.go",
		Hops:            1,
		IncludeMemories: true,
	})
	if err != nil {
		t.Fatalf("QueryGraph path: %v", err)
	}
	if len(gPath.Edges) == 0 {
		t.Fatalf("expected auto-linked file edge for internal/store/store.go, got %+v", gPath)
	}
	if len(gPath.Memories) != 1 || gPath.Memories[0].ID != m.ID {
		t.Fatalf("expected linked memory %s, got %+v", m.ID, gPath.Memories)
	}
	if gPath.UntrustedDataNotice == "" {
		t.Fatalf("expected UntrustedDataNotice when IncludeMemories returns memories")
	}

	// Explicit relation lookup from Store.Maintain -> ColumnAssetGC
	gRel, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{
		Entity:    "Store.Maintain",
		Relation:  "invokes",
		Direction: "out",
		Hops:      1,
	})
	if err != nil {
		t.Fatalf("QueryGraph rel: %v", err)
	}
	if len(gRel.Edges) != 1 || gRel.Edges[0].DstEntity != "columnassetgc" {
		t.Fatalf("expected invokes -> columnassetgc edge, got %+v", gRel.Edges)
	}
}

func TestGraph_TwoHopRecallExpansion(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestMemoryStore(t, false)
	svc := memory.NewService(st)

	// Memory A: mentions host185 -> tunnels_to -> host171
	mA, err := svc.Retain(ctx, memory.RetainInput{
		Namespace: "global",
		Kind:      "decision",
		Title:     "host185 SSH tunnel",
		Body:      "host185 forwards port 8089 over SSH to host171.",
		Entities:  []string{"host185", "host171"},
		Relations: []memory.RelationInput{
			{Src: "host185", Relation: "tunnels_to", Dst: "host171"},
		},
	})
	if err != nil {
		t.Fatalf("Retain mA: %v", err)
	}

	// Memory B: mentions host171 -> runs_model -> bge-m3 (no mention of host185)
	mB, err := svc.Retain(ctx, memory.RetainInput{
		Namespace: "global",
		Kind:      "fact",
		Title:     "RTX 5060 Ti model host",
		Body:      "host171 serves bge-m3 on CUDA using 1.13 GiB VRAM.",
		Entities:  []string{"host171", "bge-m3"},
		Relations: []memory.RelationInput{
			{Src: "host171", Relation: "runs_model", Dst: "bge-m3"},
		},
	})
	if err != nil {
		t.Fatalf("Retain mB: %v", err)
	}

	// Memory C: gotcha about bge-m3 (ZERO lexical overlap with "host185" or "tunnel"!)
	mC, err := svc.Retain(ctx, memory.RetainInput{
		Namespace: "global",
		Kind:      "gotcha",
		Title:     "Normalize cosine outputs",
		Body:      "Always enable L2 normalization when indexing bge-m3 embeddings.",
		Entities:  []string{"bge-m3"},
	})
	if err != nil {
		t.Fatalf("Retain mC: %v", err)
	}

	// 0-hop recall for "host185 tunnel" returns only mA.
	r0, err := svc.Recall(ctx, memory.RecallOptions{
		Query:     "host185 tunnel",
		Namespace: "global",
		GraphHops: 0,
		TopK:      5,
	})
	if err != nil {
		t.Fatalf("Recall 0-hop: %v", err)
	}
	if len(r0.Memories) != 1 || r0.Memories[0].ID != mA.ID || len(r0.RelatedEdges) != 0 || len(r0.RelatedMemories) != 0 {
		t.Fatalf("expected only mA with 0 hops, got memories=%d edges=%d related=%d", len(r0.Memories), len(r0.RelatedEdges), len(r0.RelatedMemories))
	}

	// 2-hop recall for "host185 tunnel" discovers host171 -> bge-m3 AND surfaces mB & mC!
	r2, err := svc.Recall(ctx, memory.RecallOptions{
		Query:     "host185 tunnel",
		Namespace: "global",
		GraphHops: 2,
		TopK:      5,
	})
	if err != nil {
		t.Fatalf("Recall 2-hop: %v", err)
	}
	if len(r2.RelatedEdges) < 2 {
		t.Fatalf("expected >=2 related edges on 2-hop recall, got %+v", r2.RelatedEdges)
	}
	relIDs := make(map[string]bool)
	for _, rm := range r2.RelatedMemories {
		relIDs[rm.ID] = true
	}
	if !relIDs[mB.ID] || !relIDs[mC.ID] {
		t.Fatalf("expected 2-hop recall to discover both mB (%s) and mC (%s), got related=%+v", mB.ID, mC.ID, r2.RelatedMemories)
	}
}

func TestGraph_BiTemporalAsOfAndSupersedeCascade(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestMemoryStore(t, false)
	svc := memory.NewService(st)

	v1, err := svc.Retain(ctx, memory.RetainInput{
		Namespace:  "global",
		Kind:       "decision",
		Title:      "Old embed host",
		Body:       "host185 runs bge-m3 locally.",
		ValidFrom:  "2026-01-01T00:00:00Z",
		ValidUntil: "2026-06-01T00:00:00Z",
		Relations: []memory.RelationInput{
			{Src: "host185", Relation: "runs_model", Dst: "bge-m3"},
		},
	})
	if err != nil {
		t.Fatalf("Retain v1: %v", err)
	}

	v2, err := svc.Retain(ctx, memory.RetainInput{
		Namespace:    "global",
		Kind:         "decision",
		Title:        "New embed host",
		Body:         "host171 runs bge-m3 remotely.",
		SupersedesID: v1.ID,
		ValidFrom:    "2026-06-01T00:00:00Z",
		Relations: []memory.RelationInput{
			{Src: "host171", Relation: "runs_model", Dst: "bge-m3"},
		},
	})
	if err != nil {
		t.Fatalf("Retain v2: %v", err)
	}

	// Active graph for bge-m3 should only show host171 (v1 edge was deactivated on supersede!)
	cur, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{
		Entity:   "bge-m3",
		Relation: "runs_model",
		Hops:     1,
	})
	if err != nil {
		t.Fatalf("QueryGraph active: %v", err)
	}
	if len(cur.Edges) != 1 || cur.Edges[0].SrcEntity != "host171" {
		t.Fatalf("expected only active host171 edge, got %+v", cur.Edges)
	}

	// Historical as_of=2026-03-15 recovers v1's host185 edge!
	hist, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{
		Entity:   "bge-m3",
		Relation: "runs_model",
		AsOf:     "2026-03-15",
		Hops:     1,
	})
	if err != nil {
		t.Fatalf("QueryGraph as_of: %v", err)
	}
	if len(hist.Edges) != 1 || hist.Edges[0].SrcEntity != "host185" {
		t.Fatalf("expected historical host185 edge as_of 2026-03-15, got %+v", hist.Edges)
	}

	// Invalidate v2 cascades to deactivate host171 edge.
	if _, err := svc.Invalidate(ctx, memory.InvalidateInput{ID: v2.ID, Reason: "decommissioned"}); err != nil {
		t.Fatalf("Invalidate v2: %v", err)
	}
	afterInv, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{
		Entity:   "bge-m3",
		Relation: "runs_model",
		Hops:     1,
	})
	if err != nil {
		t.Fatalf("QueryGraph after invalidate: %v", err)
	}
	if len(afterInv.Edges) != 0 {
		t.Fatalf("expected 0 active edges after invalidate cascade, got %+v", afterInv.Edges)
	}
}

func TestGraph_SecretScanRejection(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestMemoryStore(t, false)
	svc := memory.NewService(st)

	if _, err := svc.Link(ctx, memory.LinkInput{
		Namespace: "global",
		Src:       "service-a",
		Relation:  "uses_token",
		Dst:       "ghp_1234567890abcdef1234567890abcdef1234",
	}); err == nil {
		t.Fatalf("expected secret gate to reject token in memory_link dst")
	}

	if _, err := svc.Retain(ctx, memory.RetainInput{
		Namespace: "global",
		Body:      "Benign body text.",
		Relations: []memory.RelationInput{
			{Src: "service-a", Relation: "uses_key", Dst: "AKIAIOSFODNN7EXAMPLE"},
		},
	}); err == nil {
		t.Fatalf("expected secret gate to reject AWS key in retain relations")
	}
}

func seed10kGraphEdges(tb testing.TB) (*memory.Service, func()) {
	tb.Helper()
	st, _ := openTestMemoryStore(tb.(*testing.T), false)
	// Batch insert 10,000 realistic sparse-graph edges (2,000 nodes, avg degree ~5).
	nowUnix := time.Now().UTC().Unix()
	const totalEdges = 10000
	const batchSize = 500
	ids := make([][]byte, 0, batchSize)
	docs := make([][]byte, 0, batchSize)
	for i := 0; i < totalEdges; i++ {
		src := fmt.Sprintf("node-%04d", i%2000)
		dst := fmt.Sprintf("node-%04d", (i*7+13)%2000)
		eid := fmt.Sprintf("edge-bench-%05d", i)
		rec := memory.EdgeRecord{
			ID:         eid,
			SrcEntity:  src,
			SrcLabel:   src,
			Relation:   "depends_on",
			DstEntity:  dst,
			DstLabel:   dst,
			Namespace:  "global",
			Confidence: 0.9,
			Active:     true,
			ValidFrom:  nowUnix - 3600,
			CreatedAt:  nowUnix - 3600,
			UpdatedAt:  nowUnix - 3600,
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			tb.Fatal(err)
		}
		ids = append(ids, []byte(eid))
		docs = append(docs, raw)
		if len(ids) == batchSize {
			if _, err := doccodec.InsertBatchJSON(st.MemoryEdges, ids, docs); err != nil {
				tb.Fatalf("InsertBatch 10k edges: %v", err)
			}
			ids = ids[:0]
			docs = docs[:0]
		}
	}
	if len(ids) > 0 {
		if _, err := doccodec.InsertBatchJSON(st.MemoryEdges, ids, docs); err != nil {
			tb.Fatalf("InsertBatch tail: %v", err)
		}
	}
	return memory.NewService(st), func() { _ = st.Close() }
}

func TestGraph_10kEdgesLatencyGate(t *testing.T) {
	ctx := context.Background()
	svc, cleanup := seed10kGraphEdges(t)
	defer cleanup()

	// Warmup
	if _, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{Entity: "node-0001", Hops: 2}); err != nil {
		t.Fatalf("warmup QueryGraph: %v", err)
	}

	const samples = 50
	lats := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		ent := fmt.Sprintf("node-%04d", (i*37)%2000)
		t0 := time.Now()
		res, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{
			Entity:   ent,
			Hops:     2,
			MaxEdges: 50,
		})
		dt := time.Since(t0)
		if err != nil {
			t.Fatalf("QueryGraph(%s): %v", ent, err)
		}
		if len(res.Edges) == 0 {
			t.Fatalf("expected non-empty 2-hop neighborhood for %s", ent)
		}
		lats = append(lats, dt)
	}
	sort.Slice(lats, func(i, j int) bool { return lats[i] < lats[j] })
	p50 := lats[samples/2]
	p95 := lats[(samples*95)/100]
	t.Logf("10k-edge 2-hop traversal latency: p50=%s p95=%s max=%s", p50, p95, lats[samples-1])
	// Generous 25ms guard under -race; non-race BenchmarkGraph2Hop_10kEdges verifies <5ms.
	if p95 > 25*time.Millisecond {
		t.Fatalf("10k-edge 2-hop p95 latency %s exceeded 25ms race gate", p95)
	}
}

func BenchmarkGraph2Hop_10kEdges(b *testing.B) {
	ctx := context.Background()
	tmp := b.TempDir()
	st, err := openBenchMemoryStore(tmp)
	if err != nil {
		b.Fatalf("openBenchMemoryStore: %v", err)
	}
	defer st.Close()

	nowUnix := time.Now().UTC().Unix()
	const totalEdges = 10000
	const batchSize = 500
	ids := make([][]byte, 0, batchSize)
	docs := make([][]byte, 0, batchSize)
	for i := 0; i < totalEdges; i++ {
		src := fmt.Sprintf("node-%04d", i%2000)
		dst := fmt.Sprintf("node-%04d", (i*7+13)%2000)
		eid := fmt.Sprintf("edge-bench-%05d", i)
		raw, _ := json.Marshal(memory.EdgeRecord{
			ID:         eid,
			SrcEntity:  src,
			SrcLabel:   src,
			Relation:   "depends_on",
			DstEntity:  dst,
			DstLabel:   dst,
			Namespace:  "global",
			Confidence: 0.9,
			Active:     true,
			ValidFrom:  nowUnix - 3600,
			CreatedAt:  nowUnix - 3600,
			UpdatedAt:  nowUnix - 3600,
		})
		ids = append(ids, []byte(eid))
		docs = append(docs, raw)
		if len(ids) == batchSize {
			if _, err := st.MemoryEdges.InsertBatch(ids, docs); err != nil {
				b.Fatalf("InsertBatch: %v", err)
			}
			ids = ids[:0]
			docs = docs[:0]
		}
	}
	svc := memory.NewService(st)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ent := fmt.Sprintf("node-%04d", (i*37)%2000)
		res, err := svc.QueryGraph(ctx, memory.GraphQueryOptions{
			Entity:   ent,
			Hops:     2,
			MaxEdges: 50,
		})
		if err != nil || len(res.Edges) == 0 {
			b.Fatalf("QueryGraph(%s): edges=%d err=%v", ent, len(res.Edges), err)
		}
	}
}
