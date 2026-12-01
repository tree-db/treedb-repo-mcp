package search

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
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

func TestSliceRunesAroundSpan_WordAndSentenceSnapping(t *testing.T) {
	spec := store.TextAnalyzerSpec{
		Analyzer: store.TextAnalyzer,
		Options:  &collections.TextAnalyzerOptions{Stemmer: "english"},
	}

	// Long single-line unwrapped Markdown paragraph (~1,600 runes).
	body := strings.Repeat("Background architectural notes explain how the storage engine batches writes cleanly across segments. ", 6) +
		"Previous sentence closes right before the key section. " +
		"This focused sentence highlights cosmological_horizon_anchor and its exact boundary semantics in detail. " +
		"Followup sentence adds extra context for readers inspecting the passage. " +
		strings.Repeat("Trailing narrative discusses orthogonal compaction heuristics and background scheduling policies. ", 6)

	p, sLine, eLine, _ := extractFocusedPassage(body, 12, "docs/theory.md", "cosmological_horizon_anchor", spec, 240, nil)
	if sLine != 12 || eLine != 12 {
		t.Fatalf("expected single-line range 12..12, got %d..%d", sLine, eLine)
	}
	if !strings.HasPrefix(p, "… ") || !strings.HasSuffix(p, " …") {
		t.Fatalf("expected leading and trailing ellipsis markers, got %q", p)
	}
	if !strings.Contains(p, "cosmological_horizon_anchor") {
		t.Fatalf("expected passage to preserve match anchor, got %q", p)
	}
	if gotRunes := utf8.RuneCountInString(p); gotRunes > 240 {
		t.Fatalf("expected <= 240 runes including ellipses, got %d", gotRunes)
	}
	if len(p) > 240*2 {
		t.Fatalf("expected <= 480 bytes including ellipses, got %d", len(p))
	}

	inner := strings.TrimSuffix(strings.TrimPrefix(p, "… "), " …")
	idx := strings.Index(body, inner)
	if idx <= 0 {
		t.Fatalf("expected inner passage to be a strict interior substring of body; idx=%d inner=%q", idx, inner)
	}
	prevRune, _ := utf8.DecodeLastRuneInString(body[:idx])
	if !unicode.IsSpace(prevRune) {
		t.Fatalf("mid-word cut at start: char before inner is %q in %q", prevRune, p)
	}
	endIdx := idx + len(inner)
	if endIdx < len(body) {
		nextRune, _ := utf8.DecodeRuneInString(body[endIdx:])
		if !unicode.IsSpace(nextRune) {
			t.Fatalf("mid-word cut at end: char after inner is %q in %q", nextRune, p)
		}
	}

	// Match near start of line: no leading ellipsis, clean trailing ellipsis.
	pStart := sliceRunesAroundSpan(body, 0, 20, 120)
	if strings.HasPrefix(pStart, "… ") {
		t.Fatalf("unexpected leading ellipsis when match is at start: %q", pStart)
	}
	if !strings.HasSuffix(pStart, " …") {
		t.Fatalf("expected trailing ellipsis when truncated at end: %q", pStart)
	}
	if utf8.RuneCountInString(pStart) > 120 || len(pStart) > 240 {
		t.Fatalf("budget exceeded for start slice: runes=%d bytes=%d", utf8.RuneCountInString(pStart), len(pStart))
	}

	// Match near end of line: leading ellipsis, no trailing ellipsis.
	pEnd := sliceRunesAroundSpan(body, len(body)-25, len(body), 120)
	if !strings.HasPrefix(pEnd, "… ") {
		t.Fatalf("expected leading ellipsis when truncated at start: %q", pEnd)
	}
	if strings.HasSuffix(pEnd, " …") {
		t.Fatalf("unexpected trailing ellipsis when match is at end: %q", pEnd)
	}
	if utf8.RuneCountInString(pEnd) > 120 || len(pEnd) > 240 {
		t.Fatalf("budget exceeded for end slice: runes=%d bytes=%d", utf8.RuneCountInString(pEnd), len(pEnd))
	}

	// Regression: when a match anchor fits exactly inside max_passage_runes=120
	// ("alpha " + 109*"x" + " beta" = 120 runes) on a longer line, ellipsis reservation
	// must drop markers rather than shrinking the window and dropping "beta".
	exactAnchorLine := "leading context words " + "alpha " + strings.Repeat("x", 109) + " beta" + " trailing context words"
	pExact, sEx, eEx, _ := extractFocusedPassage(exactAnchorLine, 3, "tight.md", "alpha beta", spec, 120, nil)
	if sEx != 3 || eEx != 3 {
		t.Fatalf("expected line range 3..3, got %d..%d", sEx, eEx)
	}
	if !strings.Contains(pExact, "alpha") || !strings.Contains(pExact, "beta") {
		t.Fatalf("expected both alpha and beta to survive intact within 120 runes, got %q", pExact)
	}
	if gotRunes := utf8.RuneCountInString(pExact); gotRunes > 120 {
		t.Fatalf("expected <= 120 runes, got %d (%q)", gotRunes, pExact)
	}
	if len(pExact) > 240 {
		t.Fatalf("expected <= 240 bytes, got %d", len(pExact))
	}
}

func TestSliceRunesAroundSpan_MinifiedNoWhitespaceFallback(t *testing.T) {
	spec := store.TextAnalyzerSpec{
		Analyzer: store.TextAnalyzer,
		Options:  &collections.TextAnalyzerOptions{Stemmer: "english"},
	}

	minified := strings.Repeat("abcdefghij0123456789", 20) + "targetAnchorToken" + strings.Repeat("klmnopqrst9876543210", 20)
	p, sLine, eLine, _ := extractFocusedPassage(minified, 1, "bundle.min.js", "targetAnchorToken", spec, 160, nil)
	if sLine != 1 || eLine != 1 {
		t.Fatalf("expected line range 1..1, got %d..%d", sLine, eLine)
	}
	if !utf8.ValidString(p) {
		t.Fatalf("expected valid UTF-8 for minified fallback")
	}
	if !strings.HasPrefix(p, "… ") || !strings.HasSuffix(p, " …") {
		t.Fatalf("expected ellipsis markers on truncated minified line, got %q", p)
	}
	if !strings.Contains(p, "targetAnchorToken") {
		t.Fatalf("expected minified fallback to preserve match anchor, got %q", p)
	}
	if gotRunes := utf8.RuneCountInString(p); gotRunes > 160 {
		t.Fatalf("expected <= 160 runes, got %d", gotRunes)
	}
	if len(p) > 320 {
		t.Fatalf("expected <= 320 bytes, got %d", len(p))
	}
}

func TestExtractFocusedPassage_MultiByteUnicodeByteCap(t *testing.T) {
	spec := store.TextAnalyzerSpec{
		Analyzer: store.TextAnalyzer,
		Options:  &collections.TextAnalyzerOptions{Stemmer: "english"},
	}

	// Single-line multi-byte Unicode math paragraph (3-byte math operators + spaces).
	// Each "∑∫∂∇∞≤≥∈∀ " token is 10 runes and 28 UTF-8 bytes (~2.8 bytes/rune).
	mathToken := "∑∫∂∇∞≤≥∈∀ "
	// Case A: totalRunes (275) <= maxRunes (300), but totalBytes (~730) > maxRunes*2 (600).
	singleShortRunesHeavyBytes := strings.Repeat(mathToken, 13) + "einsteinTensor " + strings.Repeat(mathToken, 13)
	pA, sA, eA, _ := extractFocusedPassage(singleShortRunesHeavyBytes, 7, "math.md", "einsteinTensor", spec, 300, nil)
	if sA != 7 || eA != 7 {
		t.Fatalf("Case A: expected line 7..7, got %d..%d", sA, eA)
	}
	if !utf8.ValidString(pA) || !strings.Contains(pA, "einsteinTensor") {
		t.Fatalf("Case A: invalid or missing anchor: %q", pA)
	}
	if len(pA) > 300*2 {
		t.Fatalf("Case A: expected len(pA) <= 600 bytes, got %d bytes (%d runes)", len(pA), utf8.RuneCountInString(pA))
	}
	if utf8.RuneCountInString(pA) > 300 {
		t.Fatalf("Case A: expected <= 300 runes, got %d", utf8.RuneCountInString(pA))
	}
	innerA := strings.TrimSuffix(strings.TrimPrefix(pA, "… "), " …")
	idxA := strings.Index(singleShortRunesHeavyBytes, innerA)
	if idxA > 0 {
		prevR, _ := utf8.DecodeLastRuneInString(singleShortRunesHeavyBytes[:idxA])
		if !unicode.IsSpace(prevR) {
			t.Fatalf("Case A: mid-word cut at start: prev=%q passage=%q", prevR, pA)
		}
	}
	if idxA >= 0 && idxA+len(innerA) < len(singleShortRunesHeavyBytes) {
		nextR, _ := utf8.DecodeRuneInString(singleShortRunesHeavyBytes[idxA+len(innerA):])
		if !unicode.IsSpace(nextR) {
			t.Fatalf("Case A: mid-word cut at end: next=%q passage=%q", nextR, pA)
		}
	}

	// Case B: multi-line math document where total runes fit in maxRunes=400,
	// but total UTF-8 bytes (~1,100) exceed maxBytes=800.
	mathLines := make([]string, 0, 11)
	for i := 0; i < 5; i++ {
		mathLines = append(mathLines, strings.Repeat(mathToken, 3)+"∑∫∂∇")
	}
	mathLines = append(mathLines, "∑∫∂∇ einsteinTensor ∑∫∂∇")
	for i := 0; i < 5; i++ {
		mathLines = append(mathLines, strings.Repeat(mathToken, 3)+"≤≥∈∀")
	}
	multiMath := strings.Join(mathLines, "\n")
	pM, sM, eM, _ := extractFocusedPassage(multiMath, 20, "math_multi.md", "einsteinTensor", spec, 400, nil)
	if !utf8.ValidString(pM) || !strings.Contains(pM, "einsteinTensor") {
		t.Fatalf("Case B: invalid or missing anchor: %q", pM)
	}
	if len(pM) > 400*2 {
		t.Fatalf("Case B: expected multi-line len <= 800 bytes, got %d bytes (%d runes)", len(pM), utf8.RuneCountInString(pM))
	}
	if sM < 20 || eM < sM || eM > 20+len(mathLines)-1 {
		t.Fatalf("Case B: invalid line range %d..%d", sM, eM)
	}
	wantMulti := strings.Join(mathLines[sM-20:eM-20+1], "\n")
	if pM != wantMulti {
		t.Fatalf("Case B: multi-line passage does not align with source lines [%d..%d]", sM, eM)
	}

	// Case C: enclosing-symbol fast return must also obey maxBytes=maxRunes*2.
	enclosingAll := func(path string, line int) (int, int, string, bool) {
		return 20, 20 + len(mathLines) - 1, "MathBlock", true
	}
	pEnc, _, _, symEnc := extractFocusedPassage(multiMath, 20, "math_multi.md", "einsteinTensor", spec, 400, enclosingAll)
	if symEnc != "MathBlock" {
		t.Fatalf("Case C: expected symbol MathBlock, got %q", symEnc)
	}
	if len(pEnc) > 400*2 {
		t.Fatalf("Case C: enclosing-symbol path exceeded byte cap: got %d > 800", len(pEnc))
	}
	if !strings.Contains(pEnc, "einsteinTensor") {
		t.Fatalf("Case C: enclosing-symbol path dropped anchor: %q", pEnc)
	}
}

func TestEffectiveMaxPassageRunes_AdaptiveAndOverlayGuard(t *testing.T) {
	cases := []struct {
		requested int
		topK      int
		want      int
	}{
		{0, 1, 900},
		{0, 3, 900},
		{0, 5, 900},
		{0, 6, 866},
		{0, 8, 650},
		{0, 10, 520},
		{0, 12, 450},
		{0, 50, 450},
		{900, 8, 900},
		{900, 20, 900},
		{50, 8, 120},
		{5000, 8, 4000},
	}
	for _, tc := range cases {
		if got := effectiveMaxPassageRunes(tc.requested, tc.topK); got != tc.want {
			t.Errorf("effectiveMaxPassageRunes(%d, %d) = %d, want %d", tc.requested, tc.topK, got, tc.want)
		}
	}

	// End-to-end Engine verification: adaptive scaling for topK=8, explicit override,
	// and guard against internalFetchTopK (used by ref=<sha> overlays) clamping topK=3.
	repoDir := t.TempDir()
	dataDir := t.TempDir()
	longDoc := strings.Repeat("Introductory context sentences about adaptive passage budgeting and inline rendering. ", 12) +
		"The adaptiveTargetToken sits near the middle of a long paragraph so passage budget differences are observable. " +
		strings.Repeat("Subsequent explanation sentences provide additional details beyond the target anchor. ", 12)
	if err := os.WriteFile(filepath.Join(repoDir, "notes.md"), []byte(longDoc), 0o600); err != nil {
		t.Fatalf("write notes.md: %v", err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := NewEngine(st)
	ctx := context.Background()

	// requested=0, topK=8 -> scaled to 650 runes (<= 1,300 bytes).
	resp8, err := eng.SearchCode(ctx, CodeOptions{
		Query:        "adaptiveTargetToken",
		ResponseMode: ResponseModePassage,
		TopK:         8,
	})
	if err != nil || len(resp8.Hits) == 0 {
		t.Fatalf("SearchCode topK=8 failed: hits=%d err=%v", len(resp8.Hits), err)
	}
	p8 := resp8.Hits[0].Passage
	if r8 := utf8.RuneCountInString(p8); r8 > 650 || r8 < 450 {
		t.Fatalf("expected topK=8 adaptive passage in [450..650] runes, got %d runes (%q)", r8, p8)
	}
	if len(p8) > 650*2 {
		t.Fatalf("expected topK=8 passage <= 1300 bytes, got %d", len(p8))
	}

	// Explicit max_passage_runes=900 with topK=8 is honored verbatim (> 650 runes, <= 900 runes).
	respExplicit, err := eng.SearchCode(ctx, CodeOptions{
		Query:           "adaptiveTargetToken",
		ResponseMode:    ResponseModePassage,
		TopK:            8,
		MaxPassageRunes: 900,
	})
	if err != nil || len(respExplicit.Hits) == 0 {
		t.Fatalf("SearchCode explicit 900 failed: hits=%d err=%v", len(respExplicit.Hits), err)
	}
	pExp := respExplicit.Hits[0].Passage
	if rExp := utf8.RuneCountInString(pExp); rExp <= 650 || rExp > 900 {
		t.Fatalf("expected explicit max_passage_runes=900 to produce (650..900] runes, got %d", rExp)
	}

	// Guard: requested=0, topK=3 with inflated internalFetchTopK=2000 (as set under ref=<sha> overlays)
	// must NOT clamp the passage budget to 450 runes; it must stay at 900 runes.
	respOverlay, err := eng.searchCodeWithVec(ctx, CodeOptions{
		Query:             "adaptiveTargetToken",
		ResponseMode:      ResponseModePassage,
		TopK:              3,
		internalFetchTopK: 2000,
	}, nil, false, nil)
	if err != nil || len(respOverlay.Hits) == 0 {
		t.Fatalf("searchCodeWithVec overlay guard failed: hits=%d err=%v", len(respOverlay.Hits), err)
	}
	pOv := respOverlay.Hits[0].Passage
	if rOv := utf8.RuneCountInString(pOv); rOv <= 650 || rOv > 900 {
		t.Fatalf("expected topK=3 with internalFetchTopK=2000 to stay at 900-rune budget ((650..900] runes), got %d", rOv)
	}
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

func TestStitchChunkContents_RepeatedBoundaryLinesAndSeparatorPlacement(t *testing.T) {
	cases := []struct {
		name   string
		chunks []FileChunkView
		want   string
	}{
		{
			name: "codex_p2_repeated_boundary_line_1_line_overlap_with_trailing_nl",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 3, Body: "a\nx\nx\n"},
				{StartLine: 3, EndLine: 5, Body: "x\nx\nz\n"},
			},
			want: "a\nx\nx\nx\nz\n",
		},
		{
			name: "repeated_boundary_line_1_line_overlap_no_trailing_nl_on_prev",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 3, Body: "a\nx\nx"},
				{StartLine: 3, EndLine: 5, Body: "x\nx\nz\n"},
			},
			want: "a\nx\nx\nx\nz\n",
		},
		{
			name: "repeated_blank_lines_at_1_line_overlap_boundary",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 3, Body: "a\n\n\n"},
				{StartLine: 3, EndLine: 5, Body: "\n\nz\n"},
			},
			want: "a\n\n\n\nz\n",
		},
		{
			name: "separator_placement_start_cut_no_content_overlap",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 3, Body: "a\nx\nx"},
				{StartLine: 3, EndLine: 5, Body: "\nx\nz\n"},
			},
			want: "a\nx\nx\nx\nz\n",
		},
		{
			name: "separator_placement_start_cut_when_prev_already_ends_with_nl",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 2, Body: "a\nx\n"},
				{StartLine: 2, EndLine: 4, Body: "\ny\nz\n"},
			},
			want: "a\nx\ny\nz\n",
		},
		{
			name: "separator_placement_start_overlap_repeated_lines",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 3, Body: "a\nx\nx"},
				{StartLine: 2, EndLine: 5, Body: "\nx\nx\nz\n"},
			},
			want: "a\nx\nx\nx\nz\n",
		},
		{
			name: "separator_placement_start_overlap_before_blank_line",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 2, Body: "a\n\n"},
				{StartLine: 1, EndLine: 4, Body: "\n\nx\nz\n"},
			},
			want: "a\n\nx\nz\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stitchChunkContents(tc.chunks)
			if got != tc.want {
				t.Fatalf("stitchChunkContents mismatch:\ngot:  %q\nwant: %q", got, tc.want)
			}
		})
	}

	// End-to-end round-trip through chunkOverlayText (SeparatorPlacementStart) on repeated boundary lines.
	docs := []string{
		"head\n" + strings.Repeat("dup_line\n", 18) + "tail\n",
		"head\n\n\n" + strings.Repeat("same_token\n", 14) + "\n\ntail_end",
	}
	for i, doc := range docs {
		cfg := config.Config{ChunkSizeRunes: 48, ChunkOverlapRunes: 16}
		raw := chunkOverlayText(cfg, "markdown", doc)
		if len(raw) < 2 {
			t.Fatalf("doc[%d]: expected >= 2 chunks, got %d", i, len(raw))
		}
		views := make([]FileChunkView, 0, len(raw))
		for ord, c := range raw {
			views = append(views, FileChunkView{
				StartLine:    c.startLine,
				EndLine:      c.endLine,
				ChunkOrdinal: ord,
				Body:         c.text,
			})
		}
		if got := stitchChunkContents(views); got != doc {
			t.Fatalf("doc[%d] chunkOverlayText round-trip mismatch:\ngot:  %q\nwant: %q", i, got, doc)
		}
	}
}

func TestStitchChunkContents_IntraLineSplits(t *testing.T) {
	cases := []struct {
		name   string
		chunks []FileChunkView
		want   string
	}{
		{
			name: "codex_p2_overlapping_same_single_line",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 1, Body: "abcdef"},
				{StartLine: 1, EndLine: 1, Body: "efghij"},
			},
			want: "abcdefghij",
		},
		{
			name: "non_overlapping_same_single_line",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 1, Body: "abcdef"},
				{StartLine: 1, EndLine: 1, Body: "ghij"},
			},
			want: "abcdefghij",
		},
		{
			name: "three_overlapping_chunks_same_line",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 1, Body: "abcd"},
				{StartLine: 1, EndLine: 1, Body: "cdef"},
				{StartLine: 1, EndLine: 1, Body: "efgh"},
			},
			want: "abcdefgh",
		},
		{
			name: "utf8_overlapping_same_line",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 1, Body: "αβγδ"},
				{StartLine: 1, EndLine: 1, Body: "γδεζ"},
			},
			want: "αβγδεζ",
		},
		{
			name: "multiline_chunk_ending_midline_then_overlapping_continuation",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 2, Body: "line1\nabcdef"},
				{StartLine: 2, EndLine: 3, Body: "efghij\nline3\n"},
			},
			want: "line1\nabcdefghij\nline3\n",
		},
		{
			name: "multiline_chunk_ending_midline_then_non_overlapping_continuation",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 2, Body: "line1\nabcdef"},
				{StartLine: 2, EndLine: 3, Body: "ghij\nline3\n"},
			},
			want: "line1\nabcdefghij\nline3\n",
		},
		{
			name: "prev_prefix_contained_in_next_on_same_line",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 1, Body: "abcdef"},
				{StartLine: 1, EndLine: 2, Body: "abcdefghij\nline2\n"},
			},
			want: "abcdefghij\nline2\n",
		},
		{
			name: "exact_duplicate_single_line_chunk",
			chunks: []FileChunkView{
				{StartLine: 1, EndLine: 1, Body: "abcdef"},
				{StartLine: 1, EndLine: 1, Body: "abcdef"},
			},
			want: "abcdef",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stitchChunkContents(tc.chunks)
			if got != tc.want {
				t.Fatalf("stitchChunkContents mismatch:\ngot:  %q\nwant: %q", got, tc.want)
			}
		})
	}

	// Real chunkOverlayText round-trip for a single ultra-long non-periodic line (with and without overlap).
	var longSB strings.Builder
	for j := 0; j < 24; j++ {
		longSB.WriteString("seg")
		longSB.WriteByte(byte('A' + j))
		longSB.WriteString("_0123456789_")
	}
	longLine := longSB.String()
	for _, overlap := range []int{0, 12} {
		cfg := config.Config{ChunkSizeRunes: 40, ChunkOverlapRunes: overlap}
		raw := chunkOverlayText(cfg, "text", longLine)
		if len(raw) < 2 {
			t.Fatalf("overlap=%d: expected >= 2 chunks, got %d", overlap, len(raw))
		}
		views := make([]FileChunkView, 0, len(raw))
		for ord, c := range raw {
			views = append(views, FileChunkView{
				StartLine:    c.startLine,
				EndLine:      c.endLine,
				ChunkOrdinal: ord,
				Body:         c.text,
			})
		}
		if got := stitchChunkContents(views); got != longLine {
			t.Fatalf("overlap=%d chunkOverlayText single-line round-trip mismatch:\ngot:  %q\nwant: %q", overlap, got, longLine)
		}
	}
}
