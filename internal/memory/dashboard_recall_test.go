package memory

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func dashboardMemory(tb testing.TB, compat bool, count int, tied bool) *Service {
	tb.Helper()
	st, err := store.OpenForMemory(config.Config{DataDir: tb.TempDir()}, false, compat)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = st.Close() })
	svc := NewService(st)
	for i := count; i > 0; i-- {
		rec := MemoryRecord{ID: fmt.Sprintf("row-%05d", i), Kind: "fact", Active: true, Title: "Read path", Body: strings.Repeat("test workload ", 32), UpdatedAt: int64(i), VerificationStatus: "test_verified", Namespace: "repo:owner/project"}
		if tied && i > 10 {
			rec.UpdatedAt = int64(count)
		}
		if i%20 == 0 {
			rec.Tier = "handoff"
			rec.Active = i%40 == 0
		}
		if i%17 == 0 {
			rec.VerificationStatus = "unverified"
		}
		if err := svc.persistMemoryLocked(context.Background(), rec, false); err != nil {
			tb.Fatal(err)
		}
	}
	return svc
}

func TestDashboardMemoryPage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		compat, tied bool
	}{
		{"ordered", false, false}, {"ties", false, true}, {"legacy indexes", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const n = 320
			svc := dashboardMemory(t, tc.compat, n, tc.tied)
			page := recentActivePage(context.Background(), svc.store.AgentMemories, 100, func(rec MemoryRecord) bool { return rec.Active && rec.Tier != "handoff" })
			if wantPage := !tc.compat && !tc.tied; (len(page) == 100) != wantPage {
				t.Fatalf("probe returned %d records, want successful page %t", len(page), wantPage)
			}
			var expected []string
			for i := 1; i <= n; i++ {
				j := n - i + 1
				if tc.tied {
					j = i
					if j <= 10 {
						continue
					}
				}
				if j%20 != 0 && j%17 != 0 {
					expected = append(expected, fmt.Sprintf("row-%05d", j))
				}
			}
			opts := RecallOptions{TopK: 100, ExcludeHandoffs: true, VerificationStatus: "test_verified"}
			for attempt := 1; attempt <= 2; attempt++ {
				got, err := svc.Recall(context.Background(), opts)
				if err != nil || len(got.Memories) != 100 {
					t.Fatalf("got %d: %v", len(got.Memories), err)
				}
				for i, m := range got.Memories {
					if m.ID != expected[i] || m.AccessCount != int64(attempt) {
						t.Fatalf("position %d got %s count %d want %s count %d", i, m.ID, m.AccessCount, expected[i], attempt)
					}
				}
			}
			if count, _ := svc.getAccess(expected[100], 0, 0); count != 0 {
				t.Fatalf("off-page result counted %d times", count)
			}
			handoffs, err := svc.Recall(context.Background(), RecallOptions{TopK: 100, Tier: "handoff", IncludeInactive: true})
			if err != nil || len(handoffs.Memories) != n/20 {
				t.Fatalf("handoffs %d: %v", len(handoffs.Memories), err)
			}
			for _, m := range handoffs.Memories {
				if m.Tier != "handoff" || m.AccessCount != 1 {
					t.Fatalf("unexpected handoff %s", m.ID)
				}
			}
			sparse, err := svc.Recall(context.Background(), RecallOptions{ExcludeHandoffs: true, VerificationStatus: "unverified", TopK: 100})
			if err != nil || len(sparse.Memories) != n/17 {
				t.Fatalf("sparse fallback got %d: %v", len(sparse.Memories), err)
			}
			filtered, err := svc.Recall(context.Background(), RecallOptions{Namespace: "repo:other/project", TopK: 5})
			if err != nil || len(filtered.Memories) != 0 {
				t.Fatalf("namespace filter: %v, %v", filtered.Memories, err)
			}
		})
	}
}

func BenchmarkDashboardRecall(b *testing.B) {
	for _, tied := range []bool{false, true} {
		svc := dashboardMemory(b, false, 1400, tied)
		opts := RecallOptions{TopK: 100, ExcludeHandoffs: true}
		run := func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				page, err := svc.Recall(context.Background(), opts)
				if err != nil || len(page.Memories) == 0 {
					b.Fatal(err)
				}
			}
		}
		if tied {
			b.Run("timestamp-ties", run)
			continue
		}
		b.Run("active", run)
		opts = RecallOptions{TopK: 100, Tier: "handoff", IncludeInactive: true}
		b.Run("handoffs", run)
	}
}
