package mcpserver

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestReviewPageBudget(t *testing.T) {
	p := reviewContextParams{View: "outline", BaseRef: strings.Repeat("a", 40), Ref: strings.Repeat("b", 40)}
	r := search.ReviewContextResponse{Snapshot: &search.ReviewSnapshot{BaseCommit: p.BaseRef, VerifiedCommit: p.Ref}, Impact: &search.ReviewImpact{Truncated: true, UntouchedTestFiles: []string{"f_test.go"}}, Memories: []search.ReviewMemorySummary{{ID: "1", Title: "test", Body: "invariant", StaleCodeWarning: true}}}
	for i := 0; i < 34; i++ {
		r.ChangedFiles = append(r.ChangedFiles, search.ChangedFileSummary{Path: "f.go", Status: "M", Hunks: []search.DiffHunkRange{{StartLine: i + 1, EndLine: i + 2}}})
		r.ChangedSymbols = append(r.ChangedSymbols, search.ChangedSymbolDelta{Path: "f.go", Name: "Name", StartLine: i + 1, SignatureChanged: true, HeadSig: strings.Repeat("界\n\"_", 180)})
	}
	old := len(jsonToolResult(r).Content[0].Text)
	read := func() reviewPage {
		t.Helper()
		got := reviewPageResult(r, p)
		raw := got.Content[0].Text
		if got.IsError || len(raw) > 16384 {
			t.Fatalf("failed %s size=%d %.160s", p.View, len(raw), raw)
		}
		var page reviewPage
		if err := json.Unmarshal([]byte(raw), &page); err != nil {
			t.Fatal(err)
		}
		if page.Impact == nil || !page.Impact.Truncated {
			t.Fatalf("%s lost impact truncation", p.View)
		}
		return page
	}
	o := read()
	size := len(jsonToolResult(o).Content[0].Text)
	t.Logf("legacy=%d outline=%d", old, size)
	if old <= 20480 || len(o.ChangedFiles) != 34 || len(o.ChangedSymbols) != 34 || !o.ChangedSymbols[0].SignatureChanged || o.ChangedSymbols[0].HeadSig != "" || !o.Impact.Truncated || o.Counts.Tests != 1 || o.Counts.StaleMemories != 1 || o.NextOffset != 0 || o.Snapshot.VerifiedCommit != p.Ref {
		t.Fatal("incomplete outline")
	}
	for _, view := range []string{"memories", "tests", "callers"} {
		p.View = view
		read()
	}
	p.View = "symbols"
	var n int
	for {
		pg := read()
		for _, s := range pg.ChangedSymbols {
			if s.StartLine != n+1 || s.HeadSig != r.ChangedSymbols[n].HeadSig {
				t.Fatal("changed entry")
			}
			n++
		}
		if pg.NextOffset == 0 {
			break
		}
		if pg.NextOffset != n || pg.NextOffset <= p.Offset || pg.PageToken == "" {
			t.Fatal("invalid cursor")
		}
		p.PageToken, p.Offset = pg.PageToken, pg.NextOffset
		r.ElapsedMs++
	}
	if n != 34 || p.Offset == 0 {
		t.Fatal("expected multiple pages")
	}
	r.Memories[0].Body = "changed"
	if !reviewPageResult(r, p).IsError {
		t.Fatal("stale continuation")
	}
	r.Memories[0].Body = "invariant"
	p.View = "outline"
	if !reviewPageResult(r, p).IsError {
		t.Fatal("cross-view continuation")
	}
	p.View = "symbols"
	p.Offset = 0
	p.PageToken = ""
	r.ChangedSymbols[0].HeadSig = strings.Repeat("x", 18000)
	if !reviewPageResult(r, p).IsError {
		t.Fatal("oversized record")
	}
}

func TestReviewOutlineAcrossSections(t *testing.T) {
	p := reviewContextParams{View: "outline", BaseRef: strings.Repeat("a", 40), Ref: strings.Repeat("b", 40)}
	r := search.ReviewContextResponse{Snapshot: &search.ReviewSnapshot{BaseCommit: p.BaseRef, VerifiedCommit: p.Ref}}
	for i := 0; i < 400; i++ {
		r.ChangedFiles = append(r.ChangedFiles, search.ChangedFileSummary{Path: strings.Repeat("文", 35), Status: "M", AddedLines: i + 1})
		r.Notes = append(r.Notes, strings.Repeat("x", 90))
	}
	r.ChangedSymbols = []search.ChangedSymbolDelta{{Name: "foo"}}
	r.Memories = []search.ReviewMemorySummary{{Title: "bar", StaleCodeWarning: true}}
	var nf, ns, nm, nn int
	for {
		got := reviewPageResult(r, p)
		var pg reviewPage
		if got.IsError || len(got.Content[0].Text) > 16384 || json.Unmarshal([]byte(got.Content[0].Text), &pg) != nil {
			t.Fatal("invalid page")
		}
		for _, f := range pg.ChangedFiles {
			nf++
			if f.AddedLines != nf {
				t.Fatal("bad order")
			}
		}
		ns += len(pg.ChangedSymbols)
		nm += len(pg.Memories)
		nn += len(pg.Notes)
		if pg.NextOffset == 0 {
			break
		}
		if pg.NextOffset <= p.Offset || pg.NextOffset != nf+ns+nm+nn {
			t.Fatal("bad offset")
		}
		p.Offset, p.PageToken = pg.NextOffset, pg.PageToken
	}
	if nf != 400 || ns != 1 || nm != 1 || nn != 400 {
		t.Fatalf("lost rows %d %d %d %d", nf, ns, nm, nn)
	}
}

func TestReviewPageDefersNextSourcePath(t *testing.T) {
	paths := []fileContextPathArg{{Path: "a.go", StartLine: 1, EndLine: 1}, {Path: "b.go", StartLine: 7, EndLine: 7}}
	reqs := []search.FileContextRequest{{StartLine: 1, EndLine: 1}, {StartLine: 7, EndLine: 7}}
	batch := search.BatchFileContextResponse{Files: []search.FileContextItem{
		{Path: "a.go", Status: "indexed", StartLine: 1, EndLine: 1, TotalLines: 1, Content: "abc"},
		{Path: "b.go", Status: "indexed", SourceDeferred: true, Error: "deferred"},
	}}
	got := packSourcePage(batch, paths, reqs, 4096)
	var page sourcePage
	if got.IsError || json.Unmarshal([]byte(got.Content[0].Text), &page) != nil || len(page.Files) != 1 || page.Files[0].Content != "abc" || page.Next == nil || page.Next.PathIndex != 1 || page.Next.StartLine != 7 {
		t.Fatalf("expected continuation to deferred path: %+v", got)
	}
}

func TestReviewPageOversizedPrefix(t *testing.T) {
	paths := []fileContextPathArg{{Path: "a.go", StartLine: 1, EndLine: 512}}
	reqs := []search.FileContextRequest{{StartLine: 1, EndLine: 512}}
	batch := search.BatchFileContextResponse{Files: []search.FileContextItem{
		{Path: "a.go", Status: "indexed", StartLine: 1, EndLine: 512, TotalLines: 512},
	}}
	huge := strings.Repeat("\"", 128<<10)
	batch.Files[0].Content = huge + strings.Repeat("\nx", 511)
	allocs := testing.AllocsPerRun(5, func() {
		if !packSourcePage(batch, paths, reqs, 4096).IsError {
			t.Fatal("oversized first line was accepted")
		}
	})
	t.Logf("oversized prefix allocations: %.1f", allocs)
	if allocs > 20 {
		t.Errorf("excessive oversized prefix allocations: %.1f", allocs)
	}
	batch.Files[0].Content = "ok\n" + huge + strings.Repeat("\nx", 510)
	got := packSourcePage(batch, paths, reqs, 4096)
	var page sourcePage
	if got.IsError || json.Unmarshal([]byte(got.Content[0].Text), &page) != nil || len(page.Files) != 1 || page.Files[0].Content != "ok" || page.Next == nil || page.Next.StartLine != 2 {
		t.Fatalf("lost fitting prefix: %+v", got)
	}
}

func TestReviewPageResult_OutlineSurfacesDeterministicSignalsWithinBudget(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	resp := search.ReviewContextResponse{
		Repo: "org/repo",
		Snapshot: &search.ReviewSnapshot{
			BaseCommit:     baseSHA,
			VerifiedCommit: headSHA,
			Drift:          false,
		},
		ChangedFiles: []search.ChangedFileSummary{{Path: "pkg/a.go", Status: "M"}},
		PackageGraphDelta: &search.PackageGraphDelta{
			AddedEdges: []search.PackageEdgeDelta{{}},
		},
		CIGates: &store.CITopologySummary{
			SchemaVersion: 1,
			Workflows:     []store.CIWorkflowSummary{{Name: "CI", }},
		},
		MissingCoChanges: []store.CoChangeHint{
			{File: "pkg/b.go", TriggeredBy: "pkg/a.go", CoChangeCount: 8, FileCount: 9, Probability: 0.89},
		},
		PotentialClones: []search.SemanticCloneHint{
			{AddedSymbol: "NewHelper", AddedPath: "pkg/a.go", AddedStartLine: 10, AddedEndLine: 25, MatchPath: "pkg/util.go", MatchStartLine: 1, MatchEndLine: 15},
		},
	}
	res := reviewPageResult(resp, reviewContextParams{View: "outline", BaseRef: baseSHA, Ref: headSHA})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	if len(res.Content[0].Text) > reviewPageLimit {
		t.Fatalf("outline page exceeded %d bytes: %d", reviewPageLimit, len(res.Content[0].Text))
	}
	var page reviewPage
	if err := json.Unmarshal([]byte(res.Content[0].Text), &page); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if page.PackageGraphDelta == nil || page.CIGates == nil || len(page.MissingCoChanges) != 1 || len(page.PotentialClones) != 1 {
		t.Fatalf("expected all 4 deterministic signals on outline page 0, got %+v", page)
	}
	if page.Counts.MissingCoChanges != 1 || page.Counts.PotentialClones != 1 {
		t.Fatalf("expected signal counts populated, got %+v", page.Counts)
	}
}
