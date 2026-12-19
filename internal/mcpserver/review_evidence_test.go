package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func callEvidenceTool(t *testing.T, srv *Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	raw, err := srv.HandleMessage(context.Background(), payload)
	if err != nil {
		t.Fatalf("HandleMessage(%s): %v", name, err)
	}
	var env struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal response: %v\nraw=%s", err, string(raw))
	}
	if env.Error != nil {
		return env.Error.Message, true
	}
	if len(env.Result.Content) == 0 {
		return "", env.Result.IsError
	}
	return env.Result.Content[0].Text, env.Result.IsError
}

func scrubbedEvidenceGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
}

func runEvidenceGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = scrubbedEvidenceGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func gitExactLines(t *testing.T, repoDir, sha, relPath string) []string {
	t.Helper()
	cmd := exec.Command("git", "-C", repoDir, "--no-replace-objects", "cat-file", "blob", sha+":"+relPath)
	cmd.Env = scrubbedEvidenceGitEnv()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git cat-file %s:%s: %v", sha, relPath, err)
	}
	trimmed := strings.TrimSuffix(string(out), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func TestReviewEvidenceEndToEndProfileReview(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	runEvidenceGit(t, repo, "init", "-b", "main")

	// Base commit: SaveRecord(ctx, val) called by multiple callers including
	// an untouched caller, a multiline caller with non-ASCII comments,
	// two overlapping call sites in the same file, and a wrapper.
	write("core.go", strings.Join([]string{
		"package demo",
		"",
		"func SaveRecord(key string, val int) error {",
		"\treturn nil",
		"}",
		"",
	}, "\n"))
	write("wrapper.go", strings.Join([]string{
		"package demo",
		"",
		"// SaveDefault forwards default flags.",
		"func SaveDefault(key string) error {",
		"\treturn SaveRecord(key, 0)",
		"}",
		"",
	}, "\n"))
	write("overlap.go", strings.Join([]string{
		"package demo",
		"",
		"// 界 \"escaped\" \t 🌱 multiline + overlapping calls",
		"func RunBoth(k string) error {",
		"\t_ = SaveRecord(",
		"\t\tk+\"\\t界🌱\",",
		"\t\t42,",
		"\t)",
		"\treturn SaveRecord(k, 99)",
		"}",
		"",
	}, "\n"))
	write("untouched.go", strings.Join([]string{
		"package demo",
		"",
		"func LegacyEntry(k string) error {",
		"\treturn SaveDefault(k)",
		"}",
		"",
	}, "\n"))
	write("core_test.go", strings.Join([]string{
		"package demo",
		"",
		"import \"testing\"",
		"",
		"func TestSave(t *testing.T) {",
		"\t_ = SaveRecord(\"k\", 1)",
		"}",
		"",
	}, "\n"))
	runEvidenceGit(t, repo, "add", ".")
	runEvidenceGit(t, repo, "commit", "-m", "base")
	baseSHA := runEvidenceGit(t, repo, "rev-parse", "HEAD")

	// Index base commit.
	cfg, err := config.DefaultConfig(repo)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DisableGitHub = true
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Head commit: change SaveRecord signature to add strict bool, migrate wrapper
	// to pass literal false while overlap.go passes forwarded/explicit args.
	write("core.go", strings.Join([]string{
		"package demo",
		"",
		"func SaveRecord(key string, val int, strict bool) error {",
		"\treturn nil",
		"}",
		"",
	}, "\n"))
	write("wrapper.go", strings.Join([]string{
		"package demo",
		"",
		"// SaveDefault forwards default flags.",
		"func SaveDefault(key string) error {",
		"\treturn SaveRecord(key, 0, false)",
		"}",
		"",
	}, "\n"))
	write("overlap.go", strings.Join([]string{
		"package demo",
		"",
		"// 界 \"escaped\" \t 🌱 multiline + overlapping calls",
		"func RunBoth(k string, strict bool) error {",
		"\t_ = SaveRecord(",
		"\t\tk+\"\\t界🌱\",",
		"\t\t42,",
		"\t\tstrict,",
		"\t)",
		"\treturn SaveRecord(k, 99, true)",
		"}",
		"",
	}, "\n"))
	runEvidenceGit(t, repo, "add", ".")
	runEvidenceGit(t, repo, "commit", "-m", "head")
	headSHA := runEvidenceGit(t, repo, "rev-parse", "HEAD")

	// Single-repo server with ProfileReview.
	srv := New(st, nil)
	if err := srv.SetProfile(ProfileReview); err != nil {
		t.Fatalf("SetProfile(review): %v", err)
	}

	// 1. Check ProfileReview tools/list schema byte budget (<8500 B) and enum presence.
	listReq := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	rawList, err := srv.HandleMessage(ctx, []byte(listReq))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(rawList) >= 8500 {
		t.Fatalf("single-repo ProfileReview tools/list exceeded 8500 B: %d B", len(rawList))
	}
	if !strings.Contains(string(rawList), `"evidence"`) {
		t.Fatalf("tools/list missing evidence view enum: %s", string(rawList))
	}

	// 2. Call review_context(view="evidence") on ProfileReview.
	raw, isErr := callEvidenceTool(t, srv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
		"view":     "evidence",
	})
	if isErr {
		t.Fatalf("review_context(view=evidence) error: %s", raw)
	}
	if len(raw) > reviewPageLimit {
		t.Fatalf("evidence page exceeded 16384 bytes: %d", len(raw))
	}
	var page reviewEvidencePage
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatalf("unmarshal evidence page: %v\nraw=%s", err, raw)
	}
	if page.View != "evidence" || page.BaseRef != baseSHA || page.HeadRef != headSHA {
		t.Fatalf("unexpected header: view=%q base=%q head=%q", page.View, page.BaseRef, page.HeadRef)
	}
	if page.Snapshot == nil || page.Snapshot.Drift || page.Snapshot.VerifiedCommit != headSHA || page.Snapshot.BaseCommit != baseSHA {
		t.Fatalf("unexpected snapshot: %+v", page.Snapshot)
	}
	if len(page.Relations) < 3 {
		t.Fatalf("expected >= 3 ranked caller relations, got %d: %+v", len(page.Relations), page.Relations)
	}
	if len(page.Files) == 0 || len(page.Files) > maxEvidenceFilesPerPage {
		t.Fatalf("unexpected files count: %d", len(page.Files))
	}

	// Verify contrasting route kinds and overlap coalescing on overlap.go.
	seenRouteKinds := make(map[string]bool)
	overlapCount := 0
	overlapFileIdx := -1
	for _, rel := range page.Relations {
		if rel.FileIndex < 0 || rel.FileIndex >= len(page.Files) {
			t.Fatalf("relation %d has invalid file_index %d", rel.ID, rel.FileIndex)
		}
		if rel.RouteKind != "" {
			seenRouteKinds[rel.RouteKind] = true
		}
		if rel.Path == "overlap.go" {
			overlapCount++
			if overlapFileIdx == -1 {
				overlapFileIdx = rel.FileIndex
			} else if rel.FileIndex != overlapFileIdx {
				t.Fatalf("expected overlapping calls in overlap.go to coalesce into one file excerpt, got indices %d and %d", overlapFileIdx, rel.FileIndex)
			}
		}
	}
	if overlapCount < 2 {
		t.Fatalf("expected >= 2 relations in overlap.go, got %d", overlapCount)
	}
	if len(page.Files[overlapFileIdx].RelationIDs) < 2 {
		t.Fatalf("expected coalesced overlap.go file to retain >= 2 relation_ids, got %+v", page.Files[overlapFileIdx].RelationIDs)
	}
	if !seenRouteKinds["default_literal"] {
		t.Fatalf("expected default_literal route_kind among contrasting callers, got %v", seenRouteKinds)
	}

	// Independently verify every indexed file excerpt byte-for-byte against git cat-file.
	for i, f := range page.Files {
		if f.Ref != headSHA {
			t.Fatalf("file[%d] ref=%q, want %q", i, f.Ref, headSHA)
		}
		if f.Status != "indexed" {
			t.Fatalf("file[%d] (%s) unexpected status %q: %s", i, f.Path, f.Status, f.Reason)
		}
		gitLines := gitExactLines(t, repo, headSHA, f.Path)
		if f.StartLine < 1 || f.EndLine < f.StartLine || f.EndLine > len(gitLines) {
			t.Fatalf("file[%d] (%s) invalid range %d..%d (total %d)", i, f.Path, f.StartLine, f.EndLine, len(gitLines))
		}
		want := strings.Join(gitLines[f.StartLine-1:f.EndLine], "\n")
		if f.Content != want {
			t.Fatalf("file[%d] (%s:%d-%d) mismatch:\ngot:  %q\nwant: %q", i, f.Path, f.StartLine, f.EndLine, f.Content, want)
		}
	}

	// 3. Verify Git replacement protection (--no-replace-objects).
	oid := runEvidenceGit(t, repo, "rev-parse", headSHA+":wrapper.go")
	alt := runEvidenceGit(t, repo, "rev-parse", headSHA+":core.go")
	runEvidenceGit(t, repo, "replace", oid, alt)
	defer runEvidenceGit(t, repo, "replace", "-d", oid)
	rawRepl, isErr := callEvidenceTool(t, srv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
		"view":     "evidence",
	})
	if isErr {
		t.Fatalf("review_context with git replace error: %s", rawRepl)
	}
	var pageRepl reviewEvidencePage
	if err := json.Unmarshal([]byte(rawRepl), &pageRepl); err != nil {
		t.Fatal(err)
	}
	for _, f := range pageRepl.Files {
		if f.Path == "wrapper.go" && !strings.Contains(f.Content, "SaveDefault") {
			t.Fatalf("git replace poisoned wrapper.go excerpt: %q", f.Content)
		}
	}

	// 4. Verify outline and legacy unpaged views remain unchanged and do not leak evidence.
	rawOutline, isErr := callEvidenceTool(t, srv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
		"view":     "outline",
	})
	if isErr || len(rawOutline) > reviewPageLimit {
		t.Fatalf("outline failed: isErr=%v len=%d body=%s", isErr, len(rawOutline), rawOutline)
	}
	if strings.Contains(rawOutline, `"evidence_status"`) {
		t.Fatalf("outline leaked evidence fields: %s", rawOutline)
	}
	rawLegacy, isErr := callEvidenceTool(t, srv, "review_context", map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if isErr {
		t.Fatalf("legacy review_context failed: %s", rawLegacy)
	}
	if strings.Contains(rawLegacy, `"evidence":`) {
		t.Fatalf("legacy review_context should not include opt-in evidence: %s", rawLegacy)
	}

	// 5. Verify multi-repo routing and ProfileReview multi-repo schema budget (<9000 B).
	multiSrv, err := NewMulti([]RepoTarget{{Name: "demo", Store: st}}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	if err := multiSrv.SetProfile(ProfileReview); err != nil {
		t.Fatalf("multi SetProfile(review): %v", err)
	}
	rawMultiList, err := multiSrv.HandleMessage(ctx, []byte(listReq))
	if err != nil {
		t.Fatalf("multi tools/list: %v", err)
	}
	if len(rawMultiList) >= 9000 {
		t.Fatalf("multi-repo ProfileReview tools/list exceeded 9000 B: %d B", len(rawMultiList))
	}
	rawMulti, isErr := callEvidenceTool(t, multiSrv, "review_context", map[string]any{
		"repo":     "demo",
		"base_ref": baseSHA,
		"ref":      headSHA,
		"view":     "evidence",
	})
	if isErr {
		t.Fatalf("multi-repo review_context(view=evidence) error: %s", rawMulti)
	}
	var multiPage reviewEvidencePage
	if err := json.Unmarshal([]byte(rawMulti), &multiPage); err != nil {
		t.Fatal(err)
	}
	if multiPage.Repo != "demo" || multiPage.View != "evidence" {
		t.Fatalf("expected repo=demo, view=evidence, got repo=%q view=%q", multiPage.Repo, multiPage.View)
	}

	// 6. Reject non-full SHAs and invalid offset/token combinations.
	for _, bad := range []map[string]any{
		{"base_ref": "HEAD~1", "ref": headSHA, "view": "evidence"},
		{"base_ref": baseSHA, "ref": "HEAD", "view": "evidence"},
		{"base_ref": baseSHA, "ref": headSHA, "view": "evidence", "offset": 1},
		{"base_ref": baseSHA, "ref": headSHA, "view": "evidence", "offset": -1},
		{"base_ref": baseSHA, "ref": headSHA, "view": "evidence", "page_token": "stale"},
	} {
		if txt, failed := callEvidenceTool(t, srv, "review_context", bad); !failed {
			t.Fatalf("expected error for %v, got: %s", bad, txt)
		}
	}
}

func TestReviewEvidencePaginationBoundaryAndEdgeCases(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)

	makeResp := func(cands []search.ReviewEvidenceCandidate) search.ReviewContextResponse {
		return search.ReviewContextResponse{
			Repo: "demo",
			Snapshot: &search.ReviewSnapshot{
				BaseCommit:     baseSHA,
				VerifiedCommit: headSHA,
				Drift:          false,
			},
			Evidence: &search.ReviewEvidence{
				Status:          search.ReviewEvidenceStatusComplete,
				Candidates:      cands,
				TotalCandidates: len(cands),
				PageSize:        64,
				Work: search.ReviewEvidenceWork{
					Backend:           "native",
					MaxHops:           3,
					MaxSeeds:          32,
					MaxInspectedEdges: 128,
				},
			},
		}
	}

	t.Run("reject drift before exposure", func(t *testing.T) {
		resp := makeResp(nil)
		resp.Snapshot.Drift = true
		got := packReviewEvidencePage(context.Background(), resp, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA,
		}, nil, nil)
		if !got.IsError {
			t.Fatalf("expected drift=true to be rejected: %s", got.Content[0].Text)
		}
	})

	t.Run("deleted path links to base_ref without mixing base and head", func(t *testing.T) {
		resp := makeResp([]search.ReviewEvidenceCandidate{
			{
				Path: "removed.go", CallerName: "OldCaller", CalleeName: "Target",
				CallLine: 10, CallEndLine: 10, Relation: "former_target_caller", Hop: 1, SeedSymbol: "Target",
			},
		})
		resp.ChangedFiles = []search.ChangedFileSummary{{Path: "removed.go", Status: "D"}}
		fetchCalled := false
		fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
			fetchCalled = true
			return search.BatchFileContextResponse{}, nil
		}
		got := packReviewEvidencePage(context.Background(), resp, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA,
		}, fetchFn, nil)
		if got.IsError || fetchCalled {
			t.Fatalf("deleted path should not fetch head blob or error: isErr=%v fetchCalled=%v", got.IsError, fetchCalled)
		}
		var page reviewEvidencePage
		if err := json.Unmarshal([]byte(got.Content[0].Text), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Files) != 1 || page.Files[0].Status != "deleted" || page.Files[0].Content != "" ||
			!strings.Contains(page.Files[0].Reason, baseSHA) {
			t.Fatalf("expected deleted status with base_ref retrieval hint: %+v", page.Files)
		}
	})

	t.Run("unavailable and invalid UTF-8 never emit indexed status", func(t *testing.T) {
		resp := makeResp([]search.ReviewEvidenceCandidate{
			{Path: "invalid.go", CallerName: "C1", CalleeName: "T", CallLine: 2, Relation: "direct_caller", Hop: 1, SeedSymbol: "T"},
			{Path: "eof.go", CallerName: "C2", CalleeName: "T", CallLine: 99, Relation: "direct_caller", Hop: 1, SeedSymbol: "T"},
		})
		fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
			drift := false
			return search.BatchFileContextResponse{
				Snapshot: &search.SnapshotInfo{VerifiedCommit: ref, Drift: &drift},
				Files: []search.FileContextItem{
					{Path: "invalid.go", Status: "indexed", Error: "pinned source is not valid UTF-8"},
					{Path: "eof.go", Status: "indexed", Error: "source range starts beyond EOF"},
				},
			}, nil
		}
		got := packReviewEvidencePage(context.Background(), resp, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA,
		}, fetchFn, nil)
		if got.IsError {
			t.Fatalf("unexpected error: %s", got.Content[0].Text)
		}
		var page reviewEvidencePage
		if err := json.Unmarshal([]byte(got.Content[0].Text), &page); err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Files {
			if f.Status == "indexed" || f.Content != "" || f.Reason == "" {
				t.Fatalf("error file emitted success status or empty reason: %+v", f)
			}
		}
	})

	t.Run("giant single line returns oversized status and direct retrieval hint", func(t *testing.T) {
		resp := makeResp([]search.ReviewEvidenceCandidate{
			{Path: "giant.go", CallerName: "Huge", CalleeName: "T", CallLine: 2, CallEndLine: 2, Relation: "direct_caller", Hop: 1, SeedSymbol: "T"},
		})
		hugeLine := "// " + strings.Repeat("\"", 18000)
		fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
			drift := false
			req := reqs[0]
			lines := []string{"package giant", hugeLine, "func Huge() {}"}
			content := strings.Join(lines[req.StartLine-1:min(req.EndLine, len(lines))], "\n")
			return search.BatchFileContextResponse{
				Snapshot: &search.SnapshotInfo{VerifiedCommit: ref, Drift: &drift},
				Files: []search.FileContextItem{
					{
						Path: "giant.go", Status: "indexed",
						StartLine: req.StartLine, EndLine: min(req.EndLine, len(lines)), TotalLines: len(lines),
						Content: content,
					},
				},
			}, nil
		}
		got := packReviewEvidencePage(context.Background(), resp, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA,
		}, fetchFn, nil)
		if got.IsError || len(got.Content[0].Text) > reviewPageLimit {
			t.Fatalf("giant line should fit with oversized hint: isErr=%v len=%d", got.IsError, len(got.Content[0].Text))
		}
		var page reviewEvidencePage
		if err := json.Unmarshal([]byte(got.Content[0].Text), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Files) != 1 || page.Files[0].Status != "oversized" || page.Files[0].Content != "" ||
			!page.Files[0].Truncated || !page.Truncated || page.TruncationReason != "byte_budget" ||
			!strings.Contains(page.Files[0].Reason, "get_file_context") {
			t.Fatalf("unexpected giant line response: %+v", page)
		}
	})

	t.Run("multi-page pagination, 16-file batch cap, stale token, and diversity over width", func(t *testing.T) {
		var cands []search.ReviewEvidenceCandidate
		fileLines := make(map[string][]string)
		for i := 0; i < 24; i++ {
			p := fmt.Sprintf("pkg/file_%02d.go", i)
			cands = append(cands, search.ReviewEvidenceCandidate{
				Path: p, CallerName: fmt.Sprintf("Caller%02d", i), CalleeName: "Target",
				CallLine: 5, CallEndLine: 5, EnclosingStartLine: 3, EnclosingEndLine: 7,
				Relation: "direct_caller", RouteKind: "forwarded_expr", Hop: 1, SeedSymbol: "Target",
			})
			fileLines[p] = []string{
				"package pkg",
				"",
				fmt.Sprintf("// context %02d %s", i, strings.Repeat("界\"_", 140)),
				fmt.Sprintf("// context2 %02d %s", i, strings.Repeat("界\"_", 140)),
				fmt.Sprintf("\tTarget(%d) // 界🌱", i),
				fmt.Sprintf("// after1 %02d %s", i, strings.Repeat("界\"_", 140)),
				fmt.Sprintf("// after2 %02d %s", i, strings.Repeat("界\"_", 140)),
			}
		}
		resp := makeResp(cands)
		fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
			if len(reqs) > maxEvidenceFilesPerPage {
				t.Fatalf("fetch exceeded 16-file cap: %d", len(reqs))
			}
			drift := false
			items := make([]search.FileContextItem, len(reqs))
			for i, req := range reqs {
				lines := fileLines[req.Path]
				end := min(req.EndLine, len(lines))
				items[i] = search.FileContextItem{
					Path: req.Path, Status: "indexed",
					StartLine: req.StartLine, EndLine: end, TotalLines: len(lines),
					Content: strings.Join(lines[req.StartLine-1:end], "\n"),
				}
			}
			return search.BatchFileContextResponse{
				Snapshot: &search.SnapshotInfo{VerifiedCommit: ref, Drift: &drift},
				Files:    items,
			}, nil
		}

		params := reviewContextParams{View: "evidence", BaseRef: baseSHA, Ref: headSHA}
		var seen []int
		pages := 0
		var lastToken string
		var lastNext int
		for {
			pages++
			if pages > 10 {
				t.Fatal("pagination did not terminate")
			}
			got := packReviewEvidencePage(context.Background(), resp, params, fetchFn, nil)
			if got.IsError || len(got.Content[0].Text) > reviewPageLimit {
				t.Fatalf("page %d invalid: isErr=%v len=%d", pages, got.IsError, len(got.Content[0].Text))
			}
			var pg reviewEvidencePage
			if err := json.Unmarshal([]byte(got.Content[0].Text), &pg); err != nil {
				t.Fatal(err)
			}
			// Analysis was complete; pagination must not set truncated=true.
			if pg.EvidenceStatus != search.ReviewEvidenceStatusComplete || pg.Truncated {
				t.Fatalf("page %d conflated pagination with analysis truncation: status=%s truncated=%v reason=%q",
					pages, pg.EvidenceStatus, pg.Truncated, pg.TruncationReason)
			}
			for _, rel := range pg.Relations {
				seen = append(seen, rel.ID)
				f := pg.Files[rel.FileIndex]
				if f.Status != "indexed" || !strings.Contains(f.Content, fmt.Sprintf("Target(%d)", rel.ID)) {
					t.Fatalf("relation %d missing exact call line in file excerpt: %+v", rel.ID, f)
				}
			}
			if pg.NextOffset == 0 {
				break
			}
			if pg.NextOffset <= params.Offset || pg.PageToken == "" {
				t.Fatalf("invalid pagination cursor: offset=%d next=%d token=%q", params.Offset, pg.NextOffset, pg.PageToken)
			}
			lastToken = pg.PageToken
			lastNext = pg.NextOffset
			params.Offset = pg.NextOffset
			params.PageToken = pg.PageToken
		}
		if pages < 2 || len(seen) != len(cands) {
			t.Fatalf("expected multi-page full reconstruction of %d relations, got %d pages / %d relations", len(cands), pages, len(seen))
		}
		for i, id := range seen {
			if id != i {
				t.Fatalf("out-of-order relation at %d: got %d", i, id)
			}
		}

		// Stale token after evidence mutation must be rejected.
		resp.Evidence.Candidates[0].RouteKind = "default_literal"
		stale := packReviewEvidencePage(context.Background(), resp, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA, Offset: lastNext, PageToken: lastToken,
		}, fetchFn, nil)
		if !stale.IsError {
			t.Fatalf("expected stale page_token to be rejected")
		}
		// Mismatched query param with valid token must be rejected.
		resp.Evidence.Candidates[0].RouteKind = "forwarded_expr"
		includeTests := false
		mismatch := packReviewEvidencePage(context.Background(), resp, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA, Offset: lastNext, PageToken: lastToken, IncludeTests: &includeTests,
		}, fetchFn, nil)
		if !mismatch.IsError {
			t.Fatalf("expected mismatched query page_token to be rejected")
		}

		// Simulate engine-sliced continuation pages (ev.Offset > 0 with identical OrderedDigest)
		// to prove page_token stays consistent across sliced engine responses.
		slicedResp0 := makeResp(cands[:16])
		slicedResp0.Evidence.TotalCandidates = len(cands)
		slicedResp0.Evidence.Offset = 0
		slicedResp0.Evidence.OrderedDigest = "fixed-full-ordered-digest"
		sPage0Res := packReviewEvidencePage(context.Background(), slicedResp0, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA, Offset: 0,
		}, fetchFn, nil)
		if sPage0Res.IsError {
			t.Fatalf("sliced page 0 failed: %s", sPage0Res.Content[0].Text)
		}
		var sPage0 reviewEvidencePage
		if err := json.Unmarshal([]byte(sPage0Res.Content[0].Text), &sPage0); err != nil {
			t.Fatalf("decode sliced page 0: %v", err)
		}
		if sPage0.NextOffset == 0 || sPage0.PageToken == "" {
			t.Fatalf("expected continuation on sliced page 0, got next=%d token=%q", sPage0.NextOffset, sPage0.PageToken)
		}
		slicedResp1 := makeResp(cands[sPage0.NextOffset:])
		slicedResp1.Evidence.TotalCandidates = len(cands)
		slicedResp1.Evidence.Offset = sPage0.NextOffset
		slicedResp1.Evidence.OrderedDigest = "fixed-full-ordered-digest"
		sPage1Res := packReviewEvidencePage(context.Background(), slicedResp1, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA, Offset: sPage0.NextOffset, PageToken: sPage0.PageToken,
		}, fetchFn, nil)
		if sPage1Res.IsError {
			t.Fatalf("sliced continuation page 1 failed: %s", sPage1Res.Content[0].Text)
		}
		// Mutated OrderedDigest on continuation must fail closed.
		slicedResp1.Evidence.OrderedDigest = "mutated-ordered-digest"
		sPage1Mut := packReviewEvidencePage(context.Background(), slicedResp1, reviewContextParams{
			View: "evidence", BaseRef: baseSHA, Ref: headSHA, Offset: sPage0.NextOffset, PageToken: sPage0.PageToken,
		}, fetchFn, nil)
		if !sPage1Mut.IsError {
			t.Fatalf("expected mutated OrderedDigest continuation to be rejected")
		}
	})

	t.Run("exact 16384-byte boundary acceptance", func(t *testing.T) {
		cand := search.ReviewEvidenceCandidate{
			Path: "exact.go", CallerName: "Exact", CalleeName: "T",
			CallLine: 1, CallEndLine: 1, Relation: "direct_caller", Hop: 1, SeedSymbol: "T",
		}
		resp := makeResp([]search.ReviewEvidenceCandidate{cand})
		measure := func(pad int) (toolCallResult, int) {
			line := "x" + strings.Repeat("a", pad)
			fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
				drift := false
				return search.BatchFileContextResponse{
					Snapshot: &search.SnapshotInfo{VerifiedCommit: ref, Drift: &drift},
					Files: []search.FileContextItem{
						{Path: "exact.go", Status: "indexed", StartLine: 1, EndLine: 1, TotalLines: 1, Content: line},
					},
				}, nil
			}
			got := packReviewEvidencePage(context.Background(), resp, reviewContextParams{
				View: "evidence", BaseRef: baseSHA, Ref: headSHA,
			}, fetchFn, nil)
			return got, len(got.Content[0].Text)
		}
		_, baseLen := measure(0)
		exactPad := reviewPageLimit - baseLen
		gotExact, exactLen := measure(exactPad)
		if gotExact.IsError || exactLen != reviewPageLimit {
			t.Fatalf("expected exact %d bytes, got len=%d isErr=%v", reviewPageLimit, exactLen, gotExact.IsError)
		}
		var exactPage reviewEvidencePage
		if err := json.Unmarshal([]byte(gotExact.Content[0].Text), &exactPage); err != nil {
			t.Fatal(err)
		}
		if exactPage.Files[0].Status != "indexed" {
			t.Fatalf("exact 16384-byte page should stay indexed, got %q", exactPage.Files[0].Status)
		}

		// One byte over must transition to oversized non-success status within 16384 bytes.
		gotOver, overLen := measure(exactPad + 1)
		if gotOver.IsError || overLen > reviewPageLimit {
			t.Fatalf("one-byte-over should downgrade cleanly within cap: len=%d isErr=%v", overLen, gotOver.IsError)
		}
		var overPage reviewEvidencePage
		if err := json.Unmarshal([]byte(gotOver.Content[0].Text), &overPage); err != nil {
			t.Fatal(err)
		}
		if overPage.Files[0].Status != "oversized" {
			t.Fatalf("one-byte-over must not emit indexed status, got %q", overPage.Files[0].Status)
		}
	})
}

func BenchmarkReviewEvidencePage(b *testing.B) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)

	cands := make([]search.ReviewEvidenceCandidate, 32)
	fileLines := make(map[string][]string, 16)
	for i := 0; i < 32; i++ {
		p := fmt.Sprintf("pkg/mod_%02d.go", i%16)
		line := 4 + (i/16)*4
		cands[i] = search.ReviewEvidenceCandidate{
			Path:                p,
			CallerName:          fmt.Sprintf("Caller%02d", i),
			CallerQualifiedName: fmt.Sprintf("pkg.Caller%02d", i),
			CalleeName:          "SaveRecord",
			CalleeQualifiedName: "pkg.SaveRecord",
			CallLine:            line,
			CallEndLine:         line + 1,
			EnclosingStartLine:  line - 2,
			EnclosingEndLine:    line + 3,
			Relation:            "wrapper_forwarder",
			RouteKind:           "default_literal",
			Hop:                 1,
			SeedSymbol:          "SaveRecord",
			CallSpan:            &search.ReviewEvidenceSpan{Path: p, StartLine: line, EndLine: line + 1, StartCol: 2, EndCol: 28},
			Arguments: []search.ReviewEvidenceArgExpr{
				{Index: 0, Kind: "ident", Expr: "key", Location: search.ReviewEvidenceSpan{Path: p, StartLine: line, EndLine: line, StartCol: 13, EndCol: 16}},
				{Index: 1, Kind: "literal", Expr: "false", IsBoolLit: true, IsZeroLit: true, Location: search.ReviewEvidenceSpan{Path: p, StartLine: line + 1, EndLine: line + 1, StartCol: 2, EndCol: 7}},
			},
		}
		if _, ok := fileLines[p]; !ok {
			fileLines[p] = []string{
				"package pkg",
				"",
				"func CallerA(key string) error {",
				"\treturn SaveRecord(key,",
				"\t\tfalse)",
				"}",
				"func CallerB(key string) error {",
				"\treturn SaveRecord(key,",
				"\t\ttrue)",
				"}",
				"",
				"// end",
			}
		}
	}

	resp := search.ReviewContextResponse{
		Repo: "bench",
		Snapshot: &search.ReviewSnapshot{
			BaseCommit:     baseSHA,
			VerifiedCommit: headSHA,
			Drift:          false,
		},
		Evidence: &search.ReviewEvidence{
			Status:          search.ReviewEvidenceStatusComplete,
			Candidates:      cands,
			TotalCandidates: len(cands),
			PageSize:        64,
			Work: search.ReviewEvidenceWork{
				Backend:           "native",
				MaxHops:           3,
				MaxSeeds:          32,
				MaxInspectedEdges: 128,
			},
		},
	}

	fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
		drift := false
		items := make([]search.FileContextItem, len(reqs))
		for i, req := range reqs {
			lines := fileLines[req.Path]
			end := min(req.EndLine, len(lines))
			items[i] = search.FileContextItem{
				Path:       req.Path,
				Status:     "indexed",
				StartLine:  req.StartLine,
				EndLine:    end,
				TotalLines: len(lines),
				Content:    strings.Join(lines[req.StartLine-1:end], "\n"),
			}
		}
		return search.BatchFileContextResponse{
			Snapshot: &search.SnapshotInfo{VerifiedCommit: ref, Drift: &drift},
			Files:    items,
		}, nil
	}

	params := reviewContextParams{View: "evidence", BaseRef: baseSHA, Ref: headSHA}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := packReviewEvidencePage(context.Background(), resp, params, fetchFn, nil)
		if got.IsError || len(got.Content[0].Text) > reviewPageLimit {
			b.Fatalf("benchmark page failed: isErr=%v len=%d", got.IsError, len(got.Content[0].Text))
		}
	}
}

func TestReviewEvidenceCompactWireRelationEncoding(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	resp := search.ReviewContextResponse{
		Repo: "tree-db/demo",
		Snapshot: &search.ReviewSnapshot{
			BaseCommit:     baseSHA,
			VerifiedCommit: headSHA,
			Drift:          false,
		},
		Evidence: &search.ReviewEvidence{
			Status: search.ReviewEvidenceStatusComplete,
			Candidates: []search.ReviewEvidenceCandidate{
				{
					Path:                "pkg/a.go",
					CallerName:          "WrapShort",
					CallerQualifiedName: "WrapShort",
					CalleeName:          "BuildWithOpts",
					CalleeQualifiedName: "BuildWithOpts",
					CallLine:            10,
					CallEndLine:         10,
					Relation:            "former_target_caller",
					RouteKind:           "default_literal",
					Hop:                 1,
					SeedSymbol:          "BuildWithOpts",
					Route: []search.ReviewEvidenceRouteStep{
						{
							CallerName: "WrapShort", CallerQualifiedName: "WrapShort",
							CalleeName: "BuildWithOpts", CalleeQualifiedName: "BuildWithOpts",
							Path: "pkg/a.go", CallLine: 10, CallEndLine: 10,
							EnclosingStartLine: 7, EnclosingEndLine: 12,
						},
					},
					Arguments: []search.ReviewEvidenceArgExpr{
						{Index: 0, Kind: "ident", Expr: "p", Location: search.ReviewEvidenceSpan{Path: "pkg/a.go", StartLine: 10, EndLine: 10, StartCol: 15, EndCol: 16}},
						{Index: 1, Kind: "literal", Expr: "nil", IsNilLit: true, IsZeroLit: true, Location: search.ReviewEvidenceSpan{Path: "pkg/a.go", StartLine: 10, EndLine: 10, StartCol: 18, EndCol: 21}},
						{Index: 2, Kind: "literal", Expr: "false", IsBoolLit: true, IsZeroLit: true, Location: search.ReviewEvidenceSpan{Path: "pkg/a.go", StartLine: 11, EndLine: 11, StartCol: 2, EndCol: 7}},
					},
				},
				{
					Path:                "pkg/b.go",
					CallerName:          "Outer",
					CallerQualifiedName: "Outer",
					CalleeName:          "WrapShort",
					CalleeQualifiedName: "WrapShort",
					CallLine:            20,
					CallEndLine:         21,
					Relation:            "former_target_caller",
					RouteKind:           "forwarded_expr",
					Hop:                 2,
					SeedSymbol:          "BuildWithOpts",
					Route: []search.ReviewEvidenceRouteStep{
						{CallerName: "Outer", CallerQualifiedName: "Outer", CalleeName: "WrapShort", CalleeQualifiedName: "WrapShort", Path: "pkg/b_test.go", CallLine: 20, CallEndLine: 21, IsTest: true},
						{CallerName: "WrapShort", CallerQualifiedName: "WrapShort", CalleeName: "BuildWithOpts", CalleeQualifiedName: "BuildWithOpts", Path: "pkg/a.go", CallLine: 10, CallEndLine: 10},
					},
				},
			},
			TotalCandidates: 2,
			PageSize:        64,
		},
	}
	fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
		drift := false
		items := make([]search.FileContextItem, len(reqs))
		for i, req := range reqs {
			lines := make([]string, req.EndLine)
			for j := range lines {
				lines[j] = fmt.Sprintf("line %d", j+1)
			}
			items[i] = search.FileContextItem{
				Path: req.Path, Status: "indexed", StartLine: req.StartLine, EndLine: req.EndLine, TotalLines: len(lines),
				Content: strings.Join(lines[req.StartLine-1:req.EndLine], "\n"),
			}
		}
		return search.BatchFileContextResponse{Snapshot: &search.SnapshotInfo{VerifiedCommit: ref, Drift: &drift}, Files: items}, nil
	}
	got := packReviewEvidencePage(context.Background(), resp, reviewContextParams{View: "evidence", BaseRef: baseSHA, Ref: headSHA}, fetchFn, nil)
	if got.IsError {
		t.Fatalf("unexpected error: %s", got.Content[0].Text)
	}
	var page struct {
		Relations []reviewEvidenceRelation `json:"relations"`
	}
	if err := json.Unmarshal([]byte(got.Content[0].Text), &page); err != nil {
		t.Fatalf("unmarshal page: %v", err)
	}
	if len(page.Relations) != 2 {
		t.Fatalf("expected 2 relations, got %d", len(page.Relations))
	}
	r0 := page.Relations[0]
	if len(r0.Route) != 0 {
		t.Fatalf("expected redundant hop-1 route to be omitted, got %+v", r0.Route)
	}
	if r0.CallEndLine != 0 {
		t.Fatalf("expected single-line call_end_line to be omitted, got %d", r0.CallEndLine)
	}
	if r0.EnclosingStartLine != 7 || r0.EnclosingEndLine != 12 {
		t.Fatalf("expected enclosing bounds (7..12) to be preserved when singleton route is omitted, got %d..%d", r0.EnclosingStartLine, r0.EnclosingEndLine)
	}
	if r0.Arguments[0].Location != nil || r0.Arguments[1].Location != nil {
		t.Fatalf("expected same-line argument locations to be omitted, got %+v", r0.Arguments)
	}
	if r0.Arguments[0].StartCol != 15 || r0.Arguments[0].EndCol != 16 || r0.Arguments[1].StartCol != 18 || r0.Arguments[1].EndCol != 21 {
		t.Fatalf("expected same-line argument columns to be preserved, got %+v", r0.Arguments)
	}
	if !r0.Arguments[1].IsNilLit || !r0.Arguments[1].IsZeroLit {
		t.Fatalf("expected is_nil_lit and is_zero_lit to be preserved for nil arg, got %+v", r0.Arguments[1])
	}
	if r0.Arguments[2].Location == nil || r0.Arguments[2].Location.StartLine != 11 {
		t.Fatalf("expected multi-line argument location to be preserved, got %+v", r0.Arguments[2])
	}
	r1 := page.Relations[1]
	if len(r1.Route) != 2 || r1.CallEndLine != 21 {
		t.Fatalf("expected multi-hop route and multi-line call_end_line to be preserved, got route=%d end=%d", len(r1.Route), r1.CallEndLine)
	}
	if r1.Route[0].CallerQualifiedName != "" || r1.Route[0].CalleeQualifiedName != "" {
		t.Fatalf("expected duplicate route qualified names to be omitted, got %+v", r1.Route[0])
	}
	if !r1.Route[0].IsTest {
		t.Fatalf("expected route[0].is_test=true to be preserved, got %+v", r1.Route[0])
	}
}

func TestReviewEvidenceDistantEnclosingSignatureAttached(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	resp := search.ReviewContextResponse{
		Repo: "tree-db/demo",
		Snapshot: &search.ReviewSnapshot{
			BaseCommit:     baseSHA,
			VerifiedCommit: headSHA,
			Drift:          false,
		},
		Evidence: &search.ReviewEvidence{
			Status: search.ReviewEvidenceStatusComplete,
			Candidates: []search.ReviewEvidenceCandidate{
				{
					Path:               "pkg/long.go",
					CallerName:         "LongCaller",
					CalleeName:         "Target",
					CallLine:           50,
					CallEndLine:        50,
					EnclosingStartLine: 10,
					EnclosingEndLine:   60,
					Relation:           "former_target_caller",
					Hop:                1,
					SeedSymbol:         "Target",
				},
			},
			TotalCandidates: 1,
			PageSize:        64,
		},
	}
	var sigFetchCalls int
	fetchFn := func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
		drift := false
		lines := make([]string, 70)
		for i := range lines {
			lines[i] = fmt.Sprintf("line %d", i+1)
		}
		lines[9] = "func LongCaller(ctx context.Context, opts Options) error {"
		lines[49] = "\treturn Target(ctx, false)"
		items := make([]search.FileContextItem, len(reqs))
		for i, req := range reqs {
			if req.StartLine == 10 && req.EndLine == 10 {
				sigFetchCalls++
				if !req.ExactSource {
					t.Errorf("expected ExactSource=true on signature fetch, got false")
				}
			}
			items[i] = search.FileContextItem{
				Path: req.Path, Status: "indexed", StartLine: req.StartLine, EndLine: req.EndLine, TotalLines: len(lines),
				Content: strings.Join(lines[req.StartLine-1:req.EndLine], "\n"),
			}
		}
		return search.BatchFileContextResponse{Snapshot: &search.SnapshotInfo{VerifiedCommit: ref, Drift: &drift}, Files: items}, nil
	}
	got := packReviewEvidencePage(context.Background(), resp, reviewContextParams{View: "evidence", BaseRef: baseSHA, Ref: headSHA}, fetchFn, nil)
	if got.IsError {
		t.Fatalf("unexpected error: %s", got.Content[0].Text)
	}
	if sigFetchCalls != 1 {
		t.Fatalf("expected exactly 1 signature fetch call, got %d", sigFetchCalls)
	}
	var page struct {
		Relations []reviewEvidenceRelation `json:"relations"`
	}
	if err := json.Unmarshal([]byte(got.Content[0].Text), &page); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(page.Relations) != 1 || page.Relations[0].EnclosingSignature != "func LongCaller(ctx context.Context, opts Options) error {" {
		t.Fatalf("expected distant enclosing_signature to be attached, got %+v", page.Relations)
	}
}
