package mcpserver

import (
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

func TestBuildReviewHunkWindows_CoalescesAndOrdersProdBeforeTests(t *testing.T) {
	changed := []search.ChangedFileSummary{
		{
			Path:   "pkg/foo_test.go",
			Status: "M",
			Hunks:  []search.DiffHunkRange{{StartLine: 10, EndLine: 15}},
		},
		{
			Path:   "pkg/deleted.go",
			Status: "D",
			Hunks:  []search.DiffHunkRange{{StartLine: 1, EndLine: 20}},
		},
		{
			Path:   "pkg/alpha.go",
			Status: "M",
			Hunks: []search.DiffHunkRange{
				{StartLine: 10, EndLine: 15},
				{StartLine: 25, EndLine: 30}, // within 15-line coalesce gap of 15+5=20
				{StartLine: 200, EndLine: 210},
			},
		},
		{
			Path:   "docs/spec.pdf",
			Status: "M",
			Hunks:  []search.DiffHunkRange{{StartLine: 1, EndLine: 5}},
		},
	}

	wins := buildReviewHunkWindows(changed)
	if len(wins) != 3 {
		t.Fatalf("expected 3 windows (2 prod coalesced + 1 test), got %d: %+v", len(wins), wins)
	}
	if wins[0].Path != "pkg/alpha.go" || wins[0].StartLine != 5 || wins[0].EndLine != 35 {
		t.Fatalf("wins[0] = %+v, want pkg/alpha.go:5-35", wins[0])
	}
	if wins[1].Path != "pkg/alpha.go" || wins[1].StartLine != 195 || wins[1].EndLine != 215 {
		t.Fatalf("wins[1] = %+v, want pkg/alpha.go:195-215", wins[1])
	}
	if wins[2].Path != "pkg/foo_test.go" || !wins[2].IsTest || wins[2].StartLine != 5 || wins[2].EndLine != 20 {
		t.Fatalf("wins[2] = %+v, want pkg/foo_test.go:5-20 (IsTest=true)", wins[2])
	}
}

func TestBuildReviewHunkWindows_SplitsLongHunkIntoConsecutiveWindows(t *testing.T) {
	changed := []search.ChangedFileSummary{
		{
			Path:   "pkg/new_large.go",
			Status: "A",
			Hunks:  []search.DiffHunkRange{{StartLine: 1, EndLine: 258}},
		},
	}
	wins := buildReviewHunkWindows(changed)
	if len(wins) != 3 {
		t.Fatalf("expected 3 windows covering 1..263, got %d: %+v", len(wins), wins)
	}
	if wins[0].StartLine != 1 || wins[0].EndLine != 120 {
		t.Fatalf("wins[0] = %+v, want 1..120", wins[0])
	}
	if wins[1].StartLine != 121 || wins[1].EndLine != 240 {
		t.Fatalf("wins[1] = %+v, want 121..240", wins[1])
	}
	if wins[2].StartLine != 241 || wins[2].EndLine != 263 {
		t.Fatalf("wins[2] = %+v, want 241..263", wins[2])
	}
}

func TestBuildReviewHunkWindows_OverlapTrimDoesNotSkipLines(t *testing.T) {
	files := []search.ChangedFileSummary{
		{
			Path:   "pkg/overlap.go",
			Status: "M",
			Hunks: []search.DiffHunkRange{
				{StartLine: 1, EndLine: 115},
				{StartLine: 120, EndLine: 300},
			},
		},
	}
	wins := buildReviewHunkWindows(files)
	if len(wins) != 3 {
		t.Fatalf("expected 3 contiguous windows, got %d: %+v", len(wins), wins)
	}
	want := [][2]int{{1, 120}, {121, 240}, {241, 305}}
	for i, w := range want {
		if wins[i].StartLine != w[0] || wins[i].EndLine != w[1] {
			t.Fatalf("window[%d] = %d-%d, want %d-%d", i, wins[i].StartLine, wins[i].EndLine, w[0], w[1])
		}
	}
}
