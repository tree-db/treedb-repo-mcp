package search

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestExtractFocusedPassage_ExactLineNumbersAndUTF8(t *testing.T) {
	spec := store.TextAnalyzerSpec{
		Analyzer: store.TextAnalyzer,
		Options:  &collections.TextAnalyzerOptions{Stemmer: "english"},
	}

	// Multi-paragraph Markdown + Go code block starting at source line 100.
	lines := []string{
		"## Overview",
		"Introductory paragraph about storage engines and LSM trees.",
		"More intro details that are unrelated to the target function.",
		"",
		"func shrinkFolioList(zone int) int {",
		"\t// Reclaim cold folios from the LRU list.",
		"\treclaimed := zone * 2",
		"\treturn reclaimed",
		"}",
		"",
		"## Tail Notes",
		"Closing section about unrelated diagnostics and café ☕ unicode handling.",
	}
	body := strings.Join(lines, "\n")

	passage, startLine, endLine, sym := extractFocusedPassage(body, 100, "mm/vmscan.go", "shrinkFolioList reclaimed", spec, 300, nil)
	if sym != "" {
		t.Fatalf("expected empty symbol without enclosing hook, got %q", sym)
	}
	if startLine < 100 || endLine < startLine || endLine > 100+len(lines)-1 {
		t.Fatalf("invalid line range [%d, %d] for chunkStart=100 len=%d", startLine, endLine, len(lines))
	}
	wantSlice := strings.Join(lines[startLine-100:endLine-100+1], "\n")
	if passage != wantSlice {
		t.Fatalf("passage mismatch against exact source lines [%d..%d]:\ngot:\n%s\nwant:\n%s", startLine, endLine, passage, wantSlice)
	}
	if !strings.Contains(passage, "shrinkFolioList") {
		t.Fatalf("expected passage to contain matched symbol, got %q", passage)
	}

	// Enclosing AST span hook test: clamps cleanly to function span [104..108].
	enclosing := func(path string, line int) (int, int, string, bool) {
		if path == "mm/vmscan.go" && line >= 104 && line <= 108 {
			return 104, 108, "shrinkFolioList", true
		}
		return 0, 0, "", false
	}
	p2, s2, e2, sym2 := extractFocusedPassage(body, 100, "mm/vmscan.go", "reclaimed", spec, 500, enclosing)
	if sym2 != "shrinkFolioList" || s2 != 104 || e2 != 108 {
		t.Fatalf("expected AST-clamped span (104..108, shrinkFolioList), got (%d..%d, %q)", s2, e2, sym2)
	}
	if !strings.HasPrefix(p2, "func shrinkFolioList") || !strings.HasSuffix(p2, "}") {
		t.Fatalf("unexpected AST-clamped passage: %q", p2)
	}

	// Single-line multi-byte UTF-8 overflow clamping: never splits UTF-8 runes.
	longUTF8 := strings.Repeat("αβγδε ", 80) + "targetToken " + strings.Repeat("日本語テスト ", 80)
	pUTF8, sU, eU, _ := extractFocusedPassage(longUTF8, 42, "doc.md", "targetToken", spec, 150, nil)
	if !utf8.ValidString(pUTF8) {
		t.Fatalf("expected valid UTF-8 after clamping, got invalid string")
	}
	if gotRunes := utf8.RuneCountInString(pUTF8); gotRunes > 150 {
		t.Fatalf("expected <= 150 runes, got %d", gotRunes)
	}
	if !strings.Contains(pUTF8, "targetToken") {
		t.Fatalf("expected clamped UTF-8 passage to contain targetToken, got %q", pUTF8)
	}
	if sU != 42 || eU != 42 {
		t.Fatalf("expected line range 42..42 for single-line chunk, got %d..%d", sU, eU)
	}

	// GitHub / non-repo chunkStartLine <= 0 must return 0..0.
	pGH, sGH, eGH, _ := extractFocusedPassage(body, 0, "", "shrinkFolioList", spec, 300, nil)
	if pGH == "" || sGH != 0 || eGH != 0 {
		t.Fatalf("expected non-empty passage with 0..0 lines for chunkStartLine=0, got (%q, %d, %d)", pGH, sGH, eGH)
	}
	pNeg, sNeg, eNeg, _ := extractFocusedPassage(body, -5, "doc.md", "shrinkFolioList", spec, 300, nil)
	if pNeg == "" || sNeg != 0 || eNeg != 0 {
		t.Fatalf("expected non-empty passage with 0..0 lines for negative chunkStartLine, got (%q, %d, %d)", pNeg, sNeg, eNeg)
	}

	// Empty and blank/newline-only bodies must return ("", 0, 0, "").
	for _, blank := range []string{"", "\n", "\n\n", "   \r\n\t\r\n"} {
		pb, sb, eb, symb := extractFocusedPassage(blank, 10, "a.go", "foo", spec, 300, nil)
		if pb != "" || sb != 0 || eb != 0 || symb != "" {
			t.Fatalf("expected empty result for blank body %q, got (%q, %d, %d, %q)", blank, pb, sb, eb, symb)
		}
	}

	// CRLF (\r\n) bodies must not leave dangling trailing '\r' on passage lines.
	crlfBody := "line one\r\n\r\nfunc crlfTarget() {\r\n\treturn\r\n}\r\n\r\ntail\r\n"
	pCRLF, sCRLF, eCRLF, _ := extractFocusedPassage(crlfBody, 1, "win.go", "crlfTarget", spec, 200, nil)
	if strings.HasSuffix(pCRLF, "\r") || !strings.Contains(pCRLF, "crlfTarget") {
		t.Fatalf("unexpected CRLF passage: %q (lines %d..%d)", pCRLF, sCRLF, eCRLF)
	}

	// Out-of-range / non-enclosing EnclosingSpanFunc must not mislabel symbol or return unrelated span.
	badEnclosing := func(path string, line int) (int, int, string, bool) {
		return 100, 102, "wrongSymbol", true // does not enclose matchLine 104
	}
	pBad, sBad, eBad, symBad := extractFocusedPassage(body, 100, "mm/vmscan.go", "reclaimed", spec, 300, badEnclosing)
	if symBad != "" {
		t.Fatalf("expected empty symbol for non-enclosing span, got %q", symBad)
	}
	if !strings.Contains(pBad, "reclaimed") || sBad < 100 || eBad < sBad {
		t.Fatalf("expected fallback around matched line, got (%q, %d..%d)", pBad, sBad, eBad)
	}

	// Budget-aware window scoring: with max_passage_runes=120, an isolated early
	// "alpha" separated by a 300-rune unrelated line from "alpha beta" must pick
	// the dense "alpha beta" line instead of anchoring on the isolated "alpha".
	budgetBody := "alpha\n" + strings.Repeat("u", 300) + "\nalpha beta\n"
	pBudget, sBudget, eBudget, _ := extractFocusedPassage(budgetBody, 1, "budget.txt", "alpha beta", spec, 120, nil)
	if !strings.Contains(pBudget, "alpha") || !strings.Contains(pBudget, "beta") {
		t.Fatalf("expected budget-aware window to capture 'alpha beta', got %q (lines %d..%d)", pBudget, sBudget, eBudget)
	}
	if sBudget != 3 || eBudget != 3 {
		t.Fatalf("expected line 3..3 for dense 'alpha beta', got %d..%d", sBudget, eBudget)
	}

	// Multi-line dense block retention: when a multi-line window fits inside
	// max_passage_runes, both endpoints are retained in the extracted passage.
	multiBody := "alpha\n" + strings.Repeat("m", 40) + "\nbeta\n"
	pMulti, sMulti, eMulti, _ := extractFocusedPassage(multiBody, 10, "multi.txt", "alpha beta", spec, 160, nil)
	if !strings.Contains(pMulti, "alpha") || !strings.Contains(pMulti, "beta") || sMulti != 10 || eMulti != 12 {
		t.Fatalf("expected full multi-line dense block [10..12], got %q (%d..%d)", pMulti, sMulti, eMulti)
	}

	// No-match fallback on leading blank line followed by a long line (> maxRunes)
	// or leading spaces >= maxRunes must still return non-empty content instead of "".
	leadingBlankLong := "\n" + strings.Repeat("a", 200)
	pLeadBlank, sLB, eLB, _ := extractFocusedPassage(leadingBlankLong, 1, "long.txt", "unmatchedQueryTerm", spec, 120, nil)
	if strings.TrimSpace(pLeadBlank) == "" || sLB != 2 || eLB != 2 || utf8.RuneCountInString(pLeadBlank) > 120 {
		t.Fatalf("expected non-empty fallback passage on line 2, got (%q, %d..%d)", pLeadBlank, sLB, eLB)
	}
	leadingSpacesLong := strings.Repeat(" ", 140) + "meaningfulText"
	pLeadSpace, sLS, eLS, _ := extractFocusedPassage(leadingSpacesLong, 5, "spaces.txt", "unmatchedQueryTerm", spec, 120, nil)
	if !strings.Contains(pLeadSpace, "meaningfulText") || sLS != 5 || eLS != 5 || utf8.RuneCountInString(pLeadSpace) > 120 {
		t.Fatalf("expected non-empty fallback passage containing meaningfulText on line 5, got (%q, %d..%d)", pLeadSpace, sLS, eLS)
	}
}

func TestSearchResponseModes_PassageChunkCompactAndValidation(t *testing.T) {
	repoDir := t.TempDir()
	dataDir := t.TempDir()

	// Build a realistic multi-block source file (~2,600 bytes) so chunk vs passage payload delta is large.
	var sb strings.Builder
	sb.WriteString("package demo\n\n")
	for i := 0; i < 12; i++ {
		sb.WriteString("// helperBlock filler comments describing unrelated setup state and configuration defaults.\n")
		sb.WriteString("func helperFiller() int {\n\treturn 42\n}\n\n")
	}
	sb.WriteString("// balancePgdatWatermarks reclaims cold pages when zone free pages fall below low watermark.\n")
	sb.WriteString("func balancePgdatWatermarks(low int) bool {\n")
	sb.WriteString("\treturn low > 0\n")
	sb.WriteString("}\n\n")
	for i := 0; i < 12; i++ {
		sb.WriteString("// tailBlock trailing documentation and diagnostic helpers not relevant to reclaim.\n")
		sb.WriteString("func tailFiller() int {\n\treturn 7\n}\n\n")
	}
	src := sb.String()
	srcLines := strings.Split(src, "\n")
	if err := os.WriteFile(filepath.Join(repoDir, "reclaim.go"), []byte(src), 0o600); err != nil {
		t.Fatalf("write reclaim.go: %v", err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = false
	cfg.GitHubRepo = "acme/demo"

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	now := time.Now().UTC()
	ghItem := ingest.GitHubItem{
		Kind:      "issue",
		NodeID:    "I_101",
		Number:    101,
		Title:     "Zone watermark reclaim stalls under pressure",
		Body:      strings.Repeat("Background context paragraph.\n\n", 10) + "The balancePgdatWatermarks path stalls when low watermark drops.\n\n" + strings.Repeat("Trailing logs.\n\n", 10),
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/acme/demo/issues/101",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := ingest.AppendGitHubCache(cfg.GitHubCacheDir(), []ingest.GitHubItem{ghItem}); err != nil {
		t.Fatalf("AppendGitHubCache: %v", err)
	}
	if _, err := ingest.SyncGitHub(context.Background(), st, nil, true); err != nil {
		t.Fatalf("SyncGitHub: %v", err)
	}

	eng := NewEngine(st)
	ctx := context.Background()

	// 1. Invalid response_mode fails closed across all 3 search endpoints.
	if _, err := eng.SearchCode(ctx, CodeOptions{Query: "balancePgdatWatermarks", ResponseMode: "bogus"}); err == nil {
		t.Fatalf("expected error for invalid SearchCode response_mode")
	}
	if _, err := eng.SearchGitHub(ctx, GitHubOptions{Query: "balancePgdatWatermarks", ResponseMode: "bogus"}); err == nil {
		t.Fatalf("expected error for invalid SearchGitHub response_mode")
	}
	if _, err := eng.SearchUnified(ctx, UnifiedOptions{Query: "balancePgdatWatermarks", ResponseMode: "bogus"}); err == nil {
		t.Fatalf("expected error for invalid SearchUnified response_mode")
	}

	// 2. Default "compact" preserves backward-compatible snippet and omits body/passage.
	compactResp, err := eng.SearchCode(ctx, CodeOptions{Query: "balancePgdatWatermarks", TopK: 5})
	if err != nil || len(compactResp.Hits) == 0 {
		t.Fatalf("SearchCode compact failed: hits=%d err=%v", len(compactResp.Hits), err)
	}
	ch := compactResp.Hits[0]
	if ch.Snippet == "" || ch.Body != "" || ch.Passage != "" || ch.PassageStartLine != 0 || ch.PassageEndLine != 0 {
		t.Fatalf("unexpected compact hit fields: %+v", ch)
	}

	// 3. "chunk" mode returns full chunk body.
	chunkResp, err := eng.SearchCode(ctx, CodeOptions{Query: "balancePgdatWatermarks", ResponseMode: ResponseModeChunk, TopK: 5})
	if err != nil || len(chunkResp.Hits) == 0 {
		t.Fatalf("SearchCode chunk failed: hits=%d err=%v", len(chunkResp.Hits), err)
	}
	if !strings.Contains(chunkResp.Hits[0].Body, "func balancePgdatWatermarks") || chunkResp.Hits[0].Passage != "" {
		t.Fatalf("unexpected chunk hit: body_len=%d passage=%q", len(chunkResp.Hits[0].Body), chunkResp.Hits[0].Passage)
	}

	// 4. "passage" mode omits snippet/body/verbose fields, aligns lines exactly, and shrinks JSON >= 50% vs "chunk".
	passageResp, err := eng.SearchCode(ctx, CodeOptions{Query: "balancePgdatWatermarks", ResponseMode: ResponseModePassage, MaxPassageRunes: 350, TopK: 5})
	if err != nil || len(passageResp.Hits) == 0 {
		t.Fatalf("SearchCode passage failed: hits=%d err=%v", len(passageResp.Hits), err)
	}
	ph := passageResp.Hits[0]
	if ph.Passage == "" || !strings.Contains(ph.Passage, "balancePgdatWatermarks") {
		t.Fatalf("expected focused passage containing target, got %q", ph.Passage)
	}
	if ph.Snippet != "" || ph.Body != "" || len(ph.MatchedTerms) != 0 || len(ph.TextMatches) != 0 || ph.ChunkCount != 0 || ph.UpdatedAt != "" {
		t.Fatalf("expected verbose fields omitted in passage mode, got %+v", ph)
	}
	if passageResp.HybridStats != nil || passageResp.TextStats != nil {
		t.Fatalf("expected stats omitted in passage mode when explain=false")
	}
	if ph.PassageStartLine <= 0 || ph.PassageEndLine < ph.PassageStartLine || ph.PassageEndLine > len(srcLines) {
		t.Fatalf("invalid passage line bounds [%d..%d] for file lines=%d", ph.PassageStartLine, ph.PassageEndLine, len(srcLines))
	}
	wantExact := strings.Join(srcLines[ph.PassageStartLine-1:ph.PassageEndLine], "\n")
	if ph.Passage != wantExact {
		t.Fatalf("passage lines [%d..%d] do not match raw source:\ngot:\n%s\nwant:\n%s", ph.PassageStartLine, ph.PassageEndLine, ph.Passage, wantExact)
	}

	chunkJSON, _ := json.Marshal(chunkResp)
	passageJSON, _ := json.Marshal(passageResp)
	if len(passageJSON)*2 > len(chunkJSON) {
		t.Fatalf("expected passage JSON (%d B) to be <= 50%% of chunk JSON (%d B)", len(passageJSON), len(chunkJSON))
	}
	if strings.Contains(string(passageJSON), `"snippet"`) || strings.Contains(string(passageJSON), `"body"`) {
		t.Fatalf("expected snippet/body keys omitted from passage JSON: %s", string(passageJSON))
	}

	// 5. GitHub & Unified passage mode: passage populated, passage_start_line/end_line omitted on GitHub hits.
	ghResp, err := eng.SearchGitHub(ctx, GitHubOptions{Query: "balancePgdatWatermarks", ResponseMode: ResponseModePassage, MaxPassageRunes: 250, TopK: 5})
	if err != nil || len(ghResp.Hits) == 0 {
		t.Fatalf("SearchGitHub passage failed: hits=%d err=%v", len(ghResp.Hits), err)
	}
	ghHit := ghResp.Hits[0]
	if ghHit.Passage == "" || ghHit.PassageStartLine != 0 || ghHit.PassageEndLine != 0 || ghHit.Snippet != "" {
		t.Fatalf("unexpected GitHub passage hit: %+v", ghHit)
	}

	uniResp, err := eng.SearchUnified(ctx, UnifiedOptions{Query: "balancePgdatWatermarks", ResponseMode: ResponseModePassage, MaxPassageRunes: 300, TopK: 5})
	if err != nil || len(uniResp.Hits) < 2 {
		t.Fatalf("SearchUnified passage failed: hits=%d err=%v", len(uniResp.Hits), err)
	}
	for _, uh := range uniResp.Hits {
		if uh.Passage == "" || uh.Snippet != "" || uh.Body != "" {
			t.Fatalf("expected passage-only hit in unified search, got %+v", uh)
		}
	}

	// 6. Explain=true + response_mode="passage" preserves stats, Explain, and MatchedTerms while still omitting Snippet/Body.
	expResp, err := eng.SearchCode(ctx, CodeOptions{Query: "balancePgdatWatermarks", ResponseMode: ResponseModePassage, Explain: true, TopK: 5})
	if err != nil || len(expResp.Hits) == 0 {
		t.Fatalf("SearchCode passage+explain failed: hits=%d err=%v", len(expResp.Hits), err)
	}
	if expResp.Explain == nil || expResp.TextStats == nil {
		t.Fatalf("expected Explain and TextStats preserved in passage+explain mode")
	}
	eh := expResp.Hits[0]
	if eh.Passage == "" || eh.Snippet != "" || eh.Body != "" || len(eh.MatchedTerms) == 0 {
		t.Fatalf("expected passage + matched_terms without snippet/body in passage+explain mode, got %+v", eh)
	}

	// 7. Post-filters (PathPrefix, UpdatedAfter/UpdatedBefore) continue working in passage mode.
	pfResp, err := eng.SearchCode(ctx, CodeOptions{Query: "balancePgdatWatermarks", PathPrefix: "reclaim", ResponseMode: ResponseModePassage, TopK: 5})
	if err != nil || len(pfResp.Hits) != 1 {
		t.Fatalf("expected PathPrefix post-filter hit in passage mode, got len=%d err=%v", len(pfResp.Hits), err)
	}
	ghFiltResp, err := eng.SearchGitHub(ctx, GitHubOptions{
		Query:         "balancePgdatWatermarks",
		UpdatedAfter:  now.Add(-time.Hour).Format(time.RFC3339),
		UpdatedBefore: now.Add(time.Hour).Format(time.RFC3339),
		ResponseMode:  ResponseModePassage,
		TopK:          5,
	})
	if err != nil || len(ghFiltResp.Hits) != 1 {
		t.Fatalf("expected UpdatedAfter/Before filter hit in passage mode, got len=%d err=%v", len(ghFiltResp.Hits), err)
	}

	// 8. Concurrent SetEnclosingSpanFunc + SearchCode must be race-free under -race.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			if i%2 == 0 {
				eng.SetEnclosingSpanFunc(func(path string, line int) (int, int, string, bool) {
					return line, line + 2, "balancePgdatWatermarks", true
				})
			} else {
				eng.SetEnclosingSpanFunc(nil)
			}
		}
	}()
	for i := 0; i < 20; i++ {
		if _, err := eng.SearchCode(ctx, CodeOptions{Query: "balancePgdatWatermarks", ResponseMode: ResponseModePassage, TopK: 3}); err != nil {
			t.Fatalf("concurrent SearchCode failed: %v", err)
		}
	}
	<-done
}

func BenchmarkExtractFocusedPassage(b *testing.B) {
	spec := store.TextAnalyzerSpec{
		Analyzer: collections.TextAnalyzerCode,
		Options:  &collections.TextAnalyzerOptions{Stemmer: "english"},
	}
	var sb strings.Builder
	for i := 0; i < 40; i++ {
		sb.WriteString("static int helper_fn(struct folio *folio, struct scan_control *sc) {\n\treturn 0;\n}\n\n")
	}
	sb.WriteString("static unsigned long shrink_folio_list(struct list_head *folio_list, pg_data_t *pgdat) {\n\treturn reclaim_pages(pgdat);\n}\n\n")
	for i := 0; i < 40; i++ {
		sb.WriteString("static void tail_helper(void) {\n\treturn;\n}\n\n")
	}
	body := sb.String()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p, s, e, _ := extractFocusedPassage(body, 1000, "mm/vmscan.c", "shrink_folio_list reclaim_pages", spec, 900, nil)
		if p == "" || s == 0 || e == 0 {
			b.Fatal("empty passage")
		}
	}
}
