package ingest

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest/extract"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

func TestProtectedBlocksPDFMathCodeAndOversizedTables(t *testing.T) {
	// 1. Display math \[...\] and $$...$$ and small pipe/HTML tables stay intact when <= chunkSize.
	doc := strings.Repeat("Introductory prose explaining the model setup. ", 6) + "\n\n" +
		"\\[\nE = mc^2 + \\sum_{i=1}^{n} \\alpha_i x_i\n\\]\n\n" +
		strings.Repeat("Middle explanation between equations and tables. ", 5) + "\n\n" +
		"$$\n\\int_0^\\infty e^{-x^2}\\,dx = \\frac{\\sqrt{\\pi}}{2}\n$$\n\n" +
		"| Metric | Value |\n| --- | ---: |\n| MRR@10 | 0.84 |\n| R@5 | 0.96 |\n\n" +
		"Trailing summary paragraph."

	cfg := chunking.Config{
		Strategy:              chunking.StrategyRecursive,
		SizeUnit:              chunking.SizeUnitRunes,
		Size:                  320,
		Overlap:               40,
		Separators:            chunking.MarkdownSeparators(),
		SeparatorPlacement:    chunking.SeparatorPlacementStart,
		SnapOverlapToBoundary: true,
	}
	chunks, err := splitFormattedChunks("paper.pdf", doc, "pdf", cfg)
	if err != nil {
		t.Fatalf("splitFormattedChunks pdf: %v", err)
	}
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	foundBracketMath := false
	foundDollarMath := false
	foundPipeTable := false
	for _, ch := range chunks {
		if strings.Contains(ch.Text, `\[`) && strings.Contains(ch.Text, `\]`) {
			foundBracketMath = true
		}
		if strings.Contains(ch.Text, `$$`) && strings.Count(ch.Text, `$$`) == 2 {
			foundDollarMath = true
		}
		if strings.Contains(ch.Text, "| Metric | Value |") && strings.Contains(ch.Text, "| R@5 | 0.96 |") {
			foundPipeTable = true
		}
	}
	if !foundBracketMath || !foundDollarMath || !foundPipeTable {
		t.Fatalf("protected blocks were split: bracketMath=%v dollarMath=%v pipeTable=%v", foundBracketMath, foundDollarMath, foundPipeTable)
	}

	// 2. Oversized Markdown pipe table splits on row boundaries with verbatim source-aligned
	// Body (zero duplicated headers) and carries the repeated header in TableHeader / EmbedText.
	var mdTbl strings.Builder
	mdTbl.WriteString("Before table.\n\n| Model | Latency | Score |\n| --- | --- | --- |\n")
	for i := 1; i <= 16; i++ {
		fmt.Fprintf(&mdTbl, "| model-%02d | %dms | 0.%02d |\n", i, i*10, 70+i)
	}
	mdTbl.WriteString("\nAfter table.")
	mdDoc := &extract.ExtractedDoc{
		Title:            "MD Table Doc",
		PageCount:        1,
		ExtractorVersion: "mock-v1",
		Pages:            []extract.ExtractedPage{{PageNum: 1, Text: mdTbl.String()}},
	}
	mdRes, err := ChunkExtractedPDF("md_tbl.pdf", "md_tbl.pdf", mdDoc, config.Config{
		PDFChunkSizeRunes:    260,
		PDFChunkOverlapRunes: 30,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF oversized md table: %v", err)
	}
	mdLines := strings.Split(mdRes.FullText, "\n")
	tblChunks := 0
	var stitchedMDTbl strings.Builder
	for _, ch := range mdRes.Chunks {
		// Every chunk's Body must match exact source lines [StartLine..EndLine] (100% source-aligned).
		gotLines := strings.Split(strings.TrimSuffix(ch.Chunk.Text, "\n"), "\n")
		wantLines := mdLines[ch.StartLine-1 : ch.EndLine]
		if strings.Join(gotLines, "\n") != strings.Join(wantLines, "\n") {
			t.Fatalf("md chunk %d Body misaligned with source lines [%d..%d]:\ngot:\n%q\nwant:\n%q",
				ch.Chunk.Ordinal, ch.StartLine, ch.EndLine, strings.Join(gotLines, "\n"), strings.Join(wantLines, "\n"))
		}
		if strings.Contains(ch.Chunk.Text, "| model-") {
			tblChunks++
			stitchedMDTbl.WriteString(ch.Chunk.Text)
			if tblChunks > 1 && strings.Contains(ch.Chunk.Text, "| Model | Latency | Score |") {
				t.Fatalf("continuation pipe table chunk must NOT duplicate header in stored Body:\n%s", ch.Chunk.Text)
			}
			if !strings.Contains(string(ch.EmbedText), "| Model | Latency | Score |\n| --- | --- | --- |") {
				t.Fatalf("split pipe table chunk %d missing repeated header in EmbedText:\n%s", tblChunks, string(ch.EmbedText))
			}
		}
	}
	if tblChunks < 2 {
		t.Fatalf("expected oversized markdown table split into >=2 chunks, got %d", tblChunks)
	}
	if strings.Count(stitchedMDTbl.String(), "| Model | Latency | Score |") != 1 {
		t.Fatalf("stitched markdown table duplicated header:\n%s", stitchedMDTbl.String())
	}

	// 3. Oversized HTML <table> splits on </tr> boundaries with verbatim source-aligned Body
	// and flattened repeated <thead> in EmbedText on every continuation chunk.
	var htmlTbl strings.Builder
	htmlTbl.WriteString("Intro.\n\n<table>\n<thead><tr><th>System</th><th>Throughput</th></tr></thead>\n<tbody>\n")
	for i := 1; i <= 14; i++ {
		fmt.Fprintf(&htmlTbl, "<tr><td>engine-%02d</td><td>%d ops/s</td></tr>\n", i, i*1000)
	}
	htmlTbl.WriteString("</tbody>\n</table>\n\nOutro.")
	htmlDoc := &extract.ExtractedDoc{
		Title:            "HTML Table Doc",
		PageCount:        1,
		ExtractorVersion: "mock-v1",
		Pages:            []extract.ExtractedPage{{PageNum: 1, Text: htmlTbl.String()}},
	}
	htmlRes, err := ChunkExtractedPDF("html_tbl.pdf", "html_tbl.pdf", htmlDoc, config.Config{
		PDFChunkSizeRunes:    320,
		PDFChunkOverlapRunes: 30,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF oversized html table: %v", err)
	}
	htmlLines := strings.Split(htmlRes.FullText, "\n")
	htmlTblChunks := 0
	var stitchedHTMLTbl strings.Builder
	for _, ch := range htmlRes.Chunks {
		gotLines := strings.Split(strings.TrimSuffix(ch.Chunk.Text, "\n"), "\n")
		wantLines := htmlLines[ch.StartLine-1 : ch.EndLine]
		if strings.Join(gotLines, "\n") != strings.Join(wantLines, "\n") {
			t.Fatalf("html chunk %d Body misaligned with source lines [%d..%d]:\ngot:\n%q\nwant:\n%q",
				ch.Chunk.Ordinal, ch.StartLine, ch.EndLine, strings.Join(gotLines, "\n"), strings.Join(wantLines, "\n"))
		}
		if strings.Contains(ch.Chunk.Text, "engine-") {
			htmlTblChunks++
			stitchedHTMLTbl.WriteString(ch.Chunk.Text)
			if htmlTblChunks > 1 && strings.Contains(ch.Chunk.Text, "<thead>") {
				t.Fatalf("continuation HTML table chunk must NOT duplicate <thead> in stored Body:\n%s", ch.Chunk.Text)
			}
			emb := string(ch.EmbedText)
			if strings.Contains(emb, "<tr>") || strings.Contains(emb, "<td>") {
				t.Fatalf("HTML table EmbedText left raw tags:\n%s", emb)
			}
			if !strings.Contains(emb, "System | Throughput") {
				t.Fatalf("split HTML table chunk %d missing repeated header in EmbedText:\n%s", htmlTblChunks, emb)
			}
		}
	}
	if htmlTblChunks < 2 {
		t.Fatalf("expected oversized html table split into >=2 chunks, got %d", htmlTblChunks)
	}
	if strings.Count(stitchedHTMLTbl.String(), "<thead>") != 1 || strings.Count(stitchedHTMLTbl.String(), "</table>") != 1 {
		t.Fatalf("stitched HTML table lost structure or duplicated header/footer:\n%s", stitchedHTMLTbl.String())
	}
}

func TestChunkExtractedPDFSmallToBigBreadcrumbsEmbedAndReferences(t *testing.T) {
	doc := &extract.ExtractedDoc{
		Title:            "TreeDB Storage Engine Paper",
		Author:           "Jane Doe",
		PageCount:        4,
		ExtractorVersion: "mock-v1",
		Outline: []extract.OutlineNode{
			{Title: "Introduction", Level: 1, Page: 1},
			{Title: "Benchmarks", Level: 1, Page: 2},
			{Title: "Latency Breakdown", Level: 2, Page: 3},
			{Title: "References", Level: 1, Page: 4},
		},
		Pages: []extract.ExtractedPage{
			{
				PageNum:   1,
				PageLabel: "i",
				Text: "# Introduction\n\nTreeDB combines copy-on-write B+trees with persistent value logs.\n\n" +
					"## Architecture Overview\n\nOuter leaves live in compressed value-log frames.",
			},
			{
				PageNum:   2,
				PageLabel: "2",
				Text: "# Benchmarks\n\n<table><thead><tr><th>Engine</th><th>QPS &amp; P99</th></tr></thead>" +
					"<tbody><tr><td><b>TreeDB</b></td><td>125000 / 1.2ms</td></tr>" +
					"<tr><td>Baseline</td><td>42000 / 8.5ms</td></tr></tbody></table>",
			},
			{
				PageNum:   3,
				PageLabel: "3",
				OCRUsed:   true,
				Text:      "### Latency Breakdown\n\n" + strings.Repeat("Detailed tail latency observation across workloads. ", 45),
			},
			{
				PageNum:   4,
				PageLabel: "4",
				Text:      "## 7. References\n\n[1] Bayer and McCreight, Organization of Large Ordered Indexes, 1972.\n[2] O'Neil et al., The LSM-Tree, 1996.",
			},
		},
	}

	cfg := config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 220,
	}
	res, err := ChunkExtractedPDF("papers/treedb.pdf", "papers/treedb.pdf", doc, cfg)
	if err != nil {
		t.Fatalf("ChunkExtractedPDF: %v", err)
	}
	if res == nil || len(res.Chunks) < 5 {
		t.Fatalf("expected >=5 chunks (hard heading splits + multi-chunk page 3), got %d", len(res.Chunks))
	}

	// Verify hard-breaking on # / ## headings: Introduction and Architecture Overview must be separate chunks even though both are tiny!
	var introChunk, archChunk, tableChunk, refChunk *PDFChunk
	page3Chunks := 0
	for i := range res.Chunks {
		ch := &res.Chunks[i]
		if strings.Contains(ch.Chunk.Text, "copy-on-write B+trees") {
			introChunk = ch
		}
		if strings.Contains(ch.Chunk.Text, "Outer leaves live") {
			archChunk = ch
		}
		if strings.Contains(ch.Chunk.Text, "<table>") {
			tableChunk = ch
		}
		if ch.StartPage == 3 {
			page3Chunks++
		}
		if strings.Contains(ch.Chunk.Text, "Bayer and McCreight") {
			refChunk = ch
		}
	}
	if introChunk == nil || archChunk == nil {
		t.Fatalf("missing intro or arch chunks")
	}
	if introChunk.Chunk.ID == archChunk.Chunk.ID {
		t.Fatalf("expected hard-break between # Introduction and ## Architecture Overview")
	}
	if introChunk.StartPage != 1 || introChunk.EndPage != 1 || introChunk.PageLabel != "i" {
		t.Fatalf("intro page provenance mismatch: start=%d end=%d label=%q", introChunk.StartPage, introChunk.EndPage, introChunk.PageLabel)
	}
	if archChunk.Heading != "Introduction > Architecture Overview" {
		t.Fatalf("arch breadcrumb = %q, want %q", archChunk.Heading, "Introduction > Architecture Overview")
	}

	// Verify HTML table is preserved cleanly in Body, flattened in EmbedText, with contextual header.
	if tableChunk == nil {
		t.Fatalf("missing table chunk")
	}
	if !strings.Contains(tableChunk.Chunk.Text, "<table>") {
		t.Fatalf("stored body must preserve HTML table, got: %s", tableChunk.Chunk.Text)
	}
	embedStr := string(tableChunk.EmbedText)
	if strings.Contains(embedStr, "<table>") || strings.Contains(embedStr, "<td>") {
		t.Fatalf("EmbedText must flatten HTML table tags, got: %s", embedStr)
	}
	for _, want := range []string{
		"TreeDB Storage Engine Paper | Jane Doe | Benchmarks | Pages p2",
		"Engine | QPS & P99",
		"TreeDB | 125000 / 1.2ms",
	} {
		if !strings.Contains(embedStr, want) {
			t.Fatalf("EmbedText missing %q\ngot:\n%s", want, embedStr)
		}
	}

	// Verify small-to-big sizing splits page 3 (>2200 runes) into >=2 chunks under 1500/220.
	if page3Chunks < 2 {
		t.Fatalf("expected page 3 (>2200 runes) split into >=2 chunks under 1500/220, got %d", page3Chunks)
	}

	// Verify References tagging.
	if refChunk == nil || !refChunk.IsReferences {
		t.Fatalf("expected references chunk tagged IsReferences=true, got %+v", refChunk)
	}
	if introChunk.IsReferences || tableChunk.IsReferences {
		t.Fatalf("non-reference chunks must have IsReferences=false")
	}

	// Verify DocOutlineRecord + PageChunkMap coverage and JSON round-trip via DecodeDocOutlineRecord.
	if len(res.Outline.Pages) != 4 {
		t.Fatalf("outline pages = %d, want 4", len(res.Outline.Pages))
	}
	for i, pm := range res.Outline.Pages {
		if pm.PageNum != i+1 || len(pm.ChunkIDs) == 0 {
			t.Fatalf("page %d PageChunkMap invalid: %+v", i+1, pm)
		}
	}
	if !res.Outline.Pages[2].OCRUsed {
		t.Fatalf("expected page 3 OCRUsed=true in PageChunkMap")
	}
	encoded, err := jsoncodec.Marshal(res.Outline)
	if err != nil {
		t.Fatalf("Marshal DocOutlineRecord: %v", err)
	}
	var decoded DocOutlineRecord
	if err := DecodeDocOutlineRecord(encoded, &decoded); err != nil {
		t.Fatalf("DecodeDocOutlineRecord: %v", err)
	}
	if decoded.DocTitle != "TreeDB Storage Engine Paper" || len(decoded.Outline) != 4 || len(decoded.Pages) != 4 || len(decoded.Pages[2].ChunkIDs) < 2 {
		t.Fatalf("DocOutlineRecord decode mismatch: %+v", decoded)
	}
}

func TestOversizedHTMLTableCaptionFooterUnicodeAndUnclosedGuard(t *testing.T) {
	// 1. Oversized HTML table with <caption>, <tfoot>, and Unicode runes whose
	// strings.ToLower changes byte length ('İ' U+0130 expands, 'K' U+212A shrinks).
	var tbl strings.Builder
	tbl.WriteString("Lead text with \u0130stanbul and 300\u212A.\n\n")
	tbl.WriteString("<TABLE>\n<caption>Table 1: \u0130stanbul Thermal Readings (300\u212A)</caption>\n")
	tbl.WriteString("<THEAD><tr><th>Sensor</th><th>Temp (\u212A)</th></tr></THEAD>\n<TBODY>\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&tbl, "<TR><TD>\u0130-sensor-%02d</TD><TD>%d\u212A</TD></TR>\n", i, 290+i)
	}
	tbl.WriteString("</TBODY>\n<TFOOT><tr><td>Summary</td><td>Nominal</td></tr></TFOOT>\n</TABLE>\n\nAfter table.")

	unicodeDoc := &extract.ExtractedDoc{
		Title:            "Thermal Readings",
		PageCount:        1,
		ExtractorVersion: "mock-v1",
		Pages:            []extract.ExtractedPage{{PageNum: 1, Text: tbl.String()}},
	}
	uRes, err := ChunkExtractedPDF("unicode_tbl.pdf", "unicode_tbl.pdf", unicodeDoc, config.Config{
		PDFChunkSizeRunes:    340,
		PDFChunkOverlapRunes: 30,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF unicode html table: %v", err)
	}
	uLines := strings.Split(uRes.FullText, "\n")
	tblChunks := 0
	foundCaptionBody := 0
	foundFooterBody := 0
	var stitchedTbl strings.Builder
	for _, ch := range uRes.Chunks {
		gotLines := strings.Split(strings.TrimSuffix(ch.Chunk.Text, "\n"), "\n")
		wantLines := uLines[ch.StartLine-1 : ch.EndLine]
		if strings.Join(gotLines, "\n") != strings.Join(wantLines, "\n") {
			t.Fatalf("unicode chunk %d Body misaligned with source lines [%d..%d]:\ngot:\n%q\nwant:\n%q",
				ch.Chunk.Ordinal, ch.StartLine, ch.EndLine, strings.Join(gotLines, "\n"), strings.Join(wantLines, "\n"))
		}
		if strings.Contains(ch.Chunk.Text, "\u0130-sensor-") {
			tblChunks++
			stitchedTbl.WriteString(ch.Chunk.Text)
			if strings.Contains(ch.Chunk.Text, "<caption>Table 1: \u0130stanbul Thermal Readings (300\u212A)</caption>") {
				foundCaptionBody++
			}
			if strings.Contains(ch.Chunk.Text, "<TFOOT><tr><td>Summary</td><td>Nominal</td></tr></TFOOT>") {
				foundFooterBody++
			}
			emb := string(ch.EmbedText)
			if strings.Contains(strings.ToLower(emb), "<td") || strings.Contains(strings.ToLower(emb), "<tr") {
				t.Fatalf("unicode chunk %d EmbedText left raw HTML tags:\n%s", tblChunks, emb)
			}
			if !strings.Contains(emb, "Table 1: \u0130stanbul Thermal Readings (300\u212A)") {
				t.Fatalf("unicode chunk %d EmbedText missing repeated caption:\n%s", tblChunks, emb)
			}
			if !strings.Contains(emb, "Sensor | Temp (\u212A)") {
				t.Fatalf("unicode chunk %d EmbedText missing repeated header:\n%s", tblChunks, emb)
			}
		}
	}
	if tblChunks < 2 {
		t.Fatalf("expected >=2 split HTML table chunks, got %d", tblChunks)
	}
	if foundCaptionBody != 1 || foundFooterBody != 1 {
		t.Fatalf("expected caption and tfoot preserved exactly once in verbatim Bodies, got caption=%d footer=%d", foundCaptionBody, foundFooterBody)
	}
	if !strings.Contains(stitchedTbl.String(), "<TABLE>") || !strings.Contains(stitchedTbl.String(), "</TABLE>") {
		t.Fatalf("stitched unicode table missing outer tags:\n%s", stitchedTbl.String())
	}

	// FlattenHTMLTablesForEmbed must handle U+0130 'İ' and U+212A 'K' without byte-offset drift.
	flat := FlattenHTMLTablesForEmbed(tbl.String())
	if strings.Contains(strings.ToLower(flat), "<table") || strings.Contains(strings.ToLower(flat), "<td") {
		t.Fatalf("FlattenHTMLTablesForEmbed left raw table markup:\n%s", flat)
	}
	for _, want := range []string{
		"Lead text with \u0130stanbul and 300\u212A.",
		"Table 1: \u0130stanbul Thermal Readings (300\u212A)",
		"Sensor | Temp (\u212A)",
		"\u0130-sensor-01 | 291\u212A",
		"\u0130-sensor-12 | 302\u212A",
		"Summary | Nominal",
		"After table.",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("FlattenHTMLTablesForEmbed missing %q\ngot:\n%s", want, flat)
		}
	}

	// 2. Markdown (.md) parity: HTML tables and pipe tables are NOT protected/split for lang="markdown".
	if blks := findProtectedBlocks(tbl.String(), "markdown"); len(blks) != 0 {
		t.Fatalf("expected 0 protected blocks for HTML table in markdown, got %+v", blks)
	}
	pipeDoc := "| A | B |\n| --- | --- |\n| 1 | 2 |\n"
	if blks := findProtectedBlocks(pipeDoc, "markdown"); len(blks) != 0 {
		t.Fatalf("expected 0 protected blocks for pipe table in markdown, got %+v", blks)
	}
	if blks := findProtectedBlocks(pipeDoc, "pdf"); len(blks) != 1 {
		t.Fatalf("expected 1 protected block for pipe table in pdf, got %+v", blks)
	}

	// 3. Unclosed <table> must NOT swallow subsequent headings or content to EOF.
	unclosed := "# First Section\n\n<table>\n<tr><td>orphan cell</td></tr>\n\n# Second Section\n\nImportant trailing text."
	if blks := findProtectedBlocks(unclosed, "pdf"); len(blks) != 0 {
		t.Fatalf("unclosed <table> must not create a protected block, got %+v", blks)
	}
	secs := splitPDFSectionsByHeading(unclosed)
	if len(secs) != 2 {
		t.Fatalf("unclosed <table> must not suppress heading splits, got %d sections", len(secs))
	}
}

func TestChunkExtractedPDFSkipsEmptyIntermediatePage(t *testing.T) {
	doc := &extract.ExtractedDoc{
		Title:            "Sparse Pages Doc",
		PageCount:        3,
		ExtractorVersion: "mock-v1",
		Pages: []extract.ExtractedPage{
			{PageNum: 1, PageLabel: "1", Text: "# Chapter One\n\n" + strings.Repeat("alpha content on page one. ", 10)},
			{PageNum: 2, PageLabel: "2", Text: ""},
			{PageNum: 3, PageLabel: "3", Text: "# Chapter Two\n\n" + strings.Repeat("omega content on page three. ", 10)},
		},
	}
	res, err := ChunkExtractedPDF("sparse.pdf", "sparse.pdf", doc, config.Config{
		PDFChunkSizeRunes:    400,
		PDFChunkOverlapRunes: 50,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF sparse: %v", err)
	}
	if len(res.Chunks) != 2 {
		t.Fatalf("expected 2 chunks (page 1 and page 3), got %d", len(res.Chunks))
	}
	if res.Chunks[0].StartPage != 1 || res.Chunks[0].EndPage != 1 {
		t.Fatalf("chunk 0 pages = [%d,%d], want [1,1]", res.Chunks[0].StartPage, res.Chunks[0].EndPage)
	}
	if res.Chunks[1].StartPage != 3 || res.Chunks[1].EndPage != 3 {
		t.Fatalf("chunk 1 pages = [%d,%d], want [3,3]", res.Chunks[1].StartPage, res.Chunks[1].EndPage)
	}
	if len(res.Outline.Pages) != 3 {
		t.Fatalf("expected 3 PageChunkMap entries, got %d", len(res.Outline.Pages))
	}
	if len(res.Outline.Pages[1].ChunkIDs) != 0 {
		t.Fatalf("empty page 2 must have 0 ChunkIDs, got %v", res.Outline.Pages[1].ChunkIDs)
	}
	if len(res.Outline.Pages[0].ChunkIDs) != 1 || len(res.Outline.Pages[2].ChunkIDs) != 1 {
		t.Fatalf("unexpected non-empty page chunk maps: p1=%v p3=%v", res.Outline.Pages[0].ChunkIDs, res.Outline.Pages[2].ChunkIDs)
	}
}

func TestChunkExtractedPDFCodeRabbitRegressions(t *testing.T) {
	// 1. Malformed `<table` missing `>` before `</table>` (openTagEnd >= closeIdx) must not panic.
	malformedHTML := "<table class=\"x\" </table>" + strings.Repeat(" padding", 60)
	chunks := splitOversizedHTMLTable("malformed.pdf", malformedHTML, 0, 80)
	if len(chunks) != 1 || chunks[0].Chunk.Text != malformedHTML {
		t.Fatalf("malformed <table split = %d chunks, want 1 unsplit chunk", len(chunks))
	}

	// 2. Page 1 with `# Introduction` + `# References` and a page-1 `References` TOC bookmark:
	// `# Introduction` has an explicit non-references Markdown heading and must NOT be tagged IsReferences.
	doc := &extract.ExtractedDoc{
		Title:            "Short Note",
		PageCount:        1,
		ExtractorVersion: "mock-v1",
		Outline: []extract.OutlineNode{
			{Title: "Introduction", Level: 1, Page: 1},
			{Title: "References", Level: 1, Page: 1},
		},
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text: "# Introduction\n\nPrimary findings and methodology on page one.\n\n" +
					"# References\n\n[1] Smith et al. (2025).\n",
			},
		},
	}
	res, err := ChunkExtractedPDF("short.pdf", "short.pdf", doc, config.Config{
		PDFChunkSizeRunes:    800,
		PDFChunkOverlapRunes: 100,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF short note: %v", err)
	}
	if len(res.Chunks) != 2 {
		t.Fatalf("expected 2 section chunks on page 1, got %d", len(res.Chunks))
	}
	if res.Chunks[0].IsReferences {
		t.Fatalf("Introduction chunk on page 1 must NOT be tagged IsReferences=true (heading=%q)", res.Chunks[0].Heading)
	}
	if !res.Chunks[1].IsReferences {
		t.Fatalf("References chunk on page 1 MUST be tagged IsReferences=true (heading=%q)", res.Chunks[1].Heading)
	}

	// 3. IsReferencesHeading recognizes delimited letter & Roman numeral prefixes.
	for _, wantTrue := range []string{
		"7. References",
		"Section 8: References",
		"Appendix A: References",
		"Appendix A. Bibliography",
		"Appendix A References",
		"A. References",
		"A: Works Cited",
		"IV. Bibliography",
		"XII) References",
	} {
		if !IsReferencesHeading(wantTrue) {
			t.Fatalf("IsReferencesHeading(%q) = false, want true", wantTrue)
		}
	}
	for _, wantFalse := range []string{
		"Appendix A: Proofs",
		"I have references",
		"A References",
		"7. Introduction",
	} {
		if IsReferencesHeading(wantFalse) {
			t.Fatalf("IsReferencesHeading(%q) = true, want false", wantFalse)
		}
	}

	// 4. Adjacent prose before <table> and after </table> on the same line is preserved in EmbedText.
	inlineTableDoc := &extract.ExtractedDoc{
		Title:            "Inline Table",
		PageCount:        1,
		ExtractorVersion: "mock-v1",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text: "Lead prose before table. <table><tr><th>Metric</th><th>Value</th></tr>" +
					"<tr><td>Alpha</td><td>100</td></tr>" +
					"<tr><td>Beta</td><td>200</td></tr>" +
					"<tr><td>Gamma</td><td>300</td></tr></table> Trailing prose after table.",
			},
		},
	}
	// Test both unsplit (large maxSize) and split (small maxSize) cases.
	for _, tc := range []struct {
		name    string
		maxSize int
	}{
		{"unsplit", 1500},
		{"split", 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := ChunkExtractedPDF("inline.pdf", "inline.pdf", inlineTableDoc, config.Config{
				PDFChunkSizeRunes:    tc.maxSize,
				PDFChunkOverlapRunes: 20,
			})
			if err != nil {
				t.Fatalf("ChunkExtractedPDF %s: %v", tc.name, err)
			}
			if len(r.Chunks) == 0 {
				t.Fatalf("no chunks produced for %s", tc.name)
			}
			firstEmbed := string(r.Chunks[0].EmbedText)
			lastEmbed := string(r.Chunks[len(r.Chunks)-1].EmbedText)
			if !strings.Contains(firstEmbed, "Lead prose before table.") {
				t.Fatalf("%s first EmbedText dropped leading prose: %q", tc.name, firstEmbed)
			}
			if !strings.Contains(lastEmbed, "Trailing prose after table.") {
				t.Fatalf("%s last EmbedText dropped trailing prose: %q", tc.name, lastEmbed)
			}
			if !strings.Contains(firstEmbed, "Metric | Value") {
				t.Fatalf("%s first EmbedText missing flattened table header: %q", tc.name, firstEmbed)
			}
		})
	}
}

func TestChunkExtractedPDFPlainTextAcademicHeadingsTitleAndReferences(t *testing.T) {
	doc := &extract.ExtractedDoc{
		PageCount:        5,
		ExtractorVersion: "liteparse-v2.21.5",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text: "arXiv:2402.03300v3 [cs.CL] 27 Apr 2024\n\n" +
					"DeepSeekMath: Pushing the Limits of Mathematical\n" +
					"Reasoning in Open Language Models\n\n" +
					"Zhihong Shao1, Peiyi Wang1, Qihao Zhu1\n" +
					"1DeepSeek-AI\n" +
					"Abstract\n\n" +
					"Mathematical reasoning poses a challenge for language models.\n\n" +
					"1. Introduction                                                     1\n" +
					"2. Methods                                                          2\n",
			},
			{
				PageNum: 2,
				Text: "1. Introduction\n\n" +
					"We introduce GRPO for reinforcement learning [1, 2, 3].\n\n" +
					"1.1. Scaled Dot-Product Attention\n\n" +
					"Attention computes softmax over scaled dot products.\n",
			},
			{
				PageNum: 3,
				Text: "References\n\n" +
					"[1] Jimmy Lei Ba and Geoffrey E Hinton. Layer normalization. arXiv:1607.06450, 2016.\n" +
					"[2] Nitish Srivastava et al. Dropout: a simple way to prevent overfitting. JMLR, 2014.\n",
			},
			{
				PageNum: 4,
				Text: "A. Appendix\n\n" +
					"A.1. Analysis of Reinforcement Learning\n\n" +
					"Detailed gradient derivations for policy optimization.\n",
			},
		},
	}

	cfg := config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 220,
	}
	res, err := ChunkExtractedPDF("paper.pdf", "paper.pdf", doc, cfg)
	if err != nil {
		t.Fatalf("ChunkExtractedPDF plain-text: %v", err)
	}
	wantTitle := "DeepSeekMath: Pushing the Limits of Mathematical Reasoning in Open Language Models"
	if res.Title != wantTitle {
		t.Fatalf("Title = %q, want %q", res.Title, wantTitle)
	}

	var introCh, subCh, refCh, appCh *PDFChunk
	for i := range res.Chunks {
		ch := &res.Chunks[i]
		switch {
		case strings.Contains(ch.Chunk.Text, "We introduce GRPO"):
			introCh = ch
		case strings.Contains(ch.Chunk.Text, "Attention computes softmax"):
			subCh = ch
		case strings.Contains(ch.Chunk.Text, "Jimmy Lei Ba"):
			refCh = ch
		case strings.Contains(ch.Chunk.Text, "Detailed gradient derivations"):
			appCh = ch
		}
	}
	if introCh == nil || subCh == nil || refCh == nil || appCh == nil {
		t.Fatalf("missing expected plain-text PDF chunks (got %d total)", len(res.Chunks))
	}
	if introCh.Heading != "1. Introduction" || introCh.IsReferences {
		t.Fatalf("intro chunk: heading=%q isRefs=%v", introCh.Heading, introCh.IsReferences)
	}
	if subCh.Heading != "1. Introduction > 1.1. Scaled Dot-Product Attention" || subCh.IsReferences {
		t.Fatalf("sub chunk: heading=%q isRefs=%v", subCh.Heading, subCh.IsReferences)
	}
	if !strings.Contains(string(subCh.EmbedText), wantTitle+" | 1. Introduction > 1.1. Scaled Dot-Product Attention | Pages p2") {
		t.Fatalf("sub chunk EmbedText missing inferred title + section header:\n%s", string(subCh.EmbedText))
	}
	if !refCh.IsReferences || refCh.Heading != "References" {
		t.Fatalf("references chunk: heading=%q isRefs=%v, want References + true", refCh.Heading, refCh.IsReferences)
	}
	if appCh.IsReferences || !strings.Contains(appCh.Heading, "A. Appendix") {
		t.Fatalf("post-references appendix must clear IsReferences: heading=%q isRefs=%v", appCh.Heading, appCh.IsReferences)
	}

	// Verify unlabeled PRL-style bibliography detection without a "References" heading.
	prlDoc := &extract.ExtractedDoc{
		PageCount:        2,
		ExtractorVersion: "liteparse-v2.21.5",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text: "PRL 116, 061102 (2016) PHYSICAL REVIEW LETTERS\n" +
					"Observation of Gravitational Waves from a Binary Black Hole Merger\n" +
					"B. P. Abbott et al.\n\n" +
					strings.Repeat("The binary black hole inspiral signal was observed by LIGO [1, 2]. ", 28),
			},
			{
				PageNum: 2,
				Text: "[10] R. W. P. Drever, K. S. Thorne, and R. Weiss, LIGO Report, 1989.\n" +
					"[11] J. Hough et al., Interferometric gravitational wave detector, 1989.\n" +
					"[12] B. P. Abbott et al., Observation of Gravitational Waves, PRL 116, 2016.\n",
			},
		},
	}
	prlRes, err := ChunkExtractedPDF("ligo.pdf", "ligo.pdf", prlDoc, cfg)
	if err != nil {
		t.Fatalf("ChunkExtractedPDF PRL: %v", err)
	}
	if prlRes.Title != "Observation of Gravitational Waves from a Binary Black Hole Merger" {
		t.Fatalf("PRL Title = %q", prlRes.Title)
	}
	foundBody, foundPRLRef := false, false
	for _, ch := range prlRes.Chunks {
		if strings.Contains(ch.Chunk.Text, "inspiral signal") && !strings.Contains(ch.Chunk.Text, "[10]") {
			foundBody = true
			if ch.IsReferences {
				t.Fatalf("PRL main-body chunk falsely tagged IsReferences=true")
			}
		}
		if strings.Contains(ch.Chunk.Text, "R. W. P. Drever") {
			foundPRLRef = true
			if !ch.IsReferences {
				t.Fatalf("unlabeled PRL-style bibliography chunk must be tagged IsReferences=true")
			}
		}
	}
	if !foundBody || !foundPRLRef {
		t.Fatalf("PRL chunks missing: foundBody=%v foundPRLRef=%v", foundBody, foundPRLRef)
	}
}

func TestPDFPlainTextHeadingAndBibliographyGuards(t *testing.T) {
	// 1. Plain-text heading parser rejects numbered sentences, decimal metrics,
	// prose "Appendix ..." sentences, and dot-leader TOC entries, while keeping real headings.
	rejectLines := []string{
		"1. First we normalize the activations.",
		"1.5 Million parameters.",
		"1.5 Million parameters",
		"0.12 Average latency",
		"0.95 Precision",
		"1.05 Average score",
		"Appendix A proves the convergence bound.",
		"Appendix A proves the convergence bound",
		"1. Introduction ........ 4",
		"2.3 Methods . . . . 12",
		"3.1 Results...15",
	}
	for _, line := range rejectLines {
		if lvl, title, ok := parsePDFHeadingLine(line); ok {
			t.Fatalf("parsePDFHeadingLine(%q) = (%d, %q, true), want false", line, lvl, title)
		}
	}

	acceptLines := []struct {
		line string
		lvl  int
	}{
		{"1 Introduction", 1},
		{"1. Introduction", 1},
		{"3.2.1 Scaled Dot-Product Attention", 3},
		{"Appendix A", 1},
		{"Appendix A: Convergence Proofs", 1},
		{"Appendix: Additional Results", 1},
		{"A. Appendix", 1},
		{"A.1. Analysis of Reinforcement Learning", 2},
	}
	for _, tc := range acceptLines {
		if lvl, _, ok := parsePDFHeadingLine(tc.line); !ok || lvl != tc.lvl {
			t.Fatalf("parsePDFHeadingLine(%q) = (%d, _, %v), want lvl=%d ok=true", tc.line, lvl, ok, tc.lvl)
		}
	}

	// 2. Normal [1]/[2]/[3] numbered lists under an explicit non-reference heading (and standalone)
	// MUST NOT be tagged IsReferences=true, while real PRL-style references MUST be tagged IsReferences=true.
	guaranteesDoc := &extract.ExtractedDoc{
		PageCount:        2,
		ExtractorVersion: "liteparse-v2.21.5",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text: "Scaling Laws for GPT4\n" +
					"Łukasz Kowalski1\n\n" +
					"## 2. Protocol Guarantees\n\n" +
					"[1] Linearizability of single-key reads and writes across replicas.\n" +
					"[2] Crash durability with atomic WAL segment recovery.\n" +
					"[3] Bounded memory usage under concurrent compaction.\n\n" +
					"$$\n1 Introduction\n$$\n\n" +
					"<table><tr><td>2 Methods</td></tr></table>\n",
			},
			{
				PageNum: 2,
				Text: "Notes on AdS5\n\n" +
					"[1] Checksum verification on every page load.\n" +
					"[2] Snapshot isolation for long-running scans.\n" +
					"[3] Deterministic key ordering across epochs.\n",
			},
		},
	}
	res, err := ChunkExtractedPDF("guarantees.pdf", "guarantees.pdf", guaranteesDoc, config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 0,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF guarantees: %v", err)
	}
	if res.Title != "Scaling Laws for GPT4" {
		t.Fatalf("Title = %q, want %q (uppercase+digit must not be skipped as author)", res.Title, "Scaling Laws for GPT4")
	}
	for _, ch := range res.Chunks {
		if ch.IsReferences {
			t.Fatalf("normal numbered list chunk falsely tagged IsReferences=true: heading=%q text=%q", ch.Heading, ch.Chunk.Text)
		}
		if strings.Contains(ch.Heading, "1 Introduction") || strings.Contains(ch.Heading, "2 Methods") {
			t.Fatalf("heading leaked from inside math/HTML table block: %q", ch.Heading)
		}
	}
	if !isLikelyPDFAuthorLine("Łukasz Kowalski1") {
		t.Fatalf("expected non-ASCII author line 'Łukasz Kowalski1' to be detected as author")
	}
	if isLikelyPDFAuthorLine("Notes on AdS5") {
		t.Fatalf("expected 'Notes on AdS5' NOT to be misclassified as author line")
	}

	// 3. Subheadings nested under # References (e.g. ## Primary Sources -> "References > Primary Sources")
	// must stay tagged IsReferences=true, while a sibling # Appendix A exits references cleanly.
	nestedRefDoc := &extract.ExtractedDoc{
		Title:            "Nested Bibliography Paper",
		PageCount:        3,
		ExtractorVersion: "liteparse-v2.21.5",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text:    "# Introduction\n\nMain body prose before references.",
			},
			{
				PageNum: 2,
				Text: "# References\n\n" +
					"General reference preamble.\n\n" +
					"## Primary Sources\n\n" +
					"Archival primary source citation entry A (1985).\n\n" +
					"## Secondary Literature\n\n" +
					"Secondary literature monograph entry B (2019).\n",
			},
			{
				PageNum: 3,
				Text:    "# Appendix A\n\nProof details after bibliography.",
			},
		},
	}
	nestedRes, err := ChunkExtractedPDF("nested_refs.pdf", "nested_refs.pdf", nestedRefDoc, config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 220,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF nested_refs: %v", err)
	}
	var primaryCh, secondaryCh, appendixCh *PDFChunk
	for i := range nestedRes.Chunks {
		ch := &nestedRes.Chunks[i]
		switch {
		case strings.Contains(ch.Chunk.Text, "Archival primary source"):
			primaryCh = ch
		case strings.Contains(ch.Chunk.Text, "Secondary literature monograph"):
			secondaryCh = ch
		case strings.Contains(ch.Chunk.Text, "Proof details after bibliography"):
			appendixCh = ch
		}
	}
	if primaryCh == nil || secondaryCh == nil || appendixCh == nil {
		t.Fatalf("missing expected nested reference chunks (got %d)", len(nestedRes.Chunks))
	}
	if !primaryCh.IsReferences || primaryCh.Heading != "References > Primary Sources" {
		t.Fatalf("primary sources chunk: heading=%q isRefs=%v, want References > Primary Sources + true", primaryCh.Heading, primaryCh.IsReferences)
	}
	if !secondaryCh.IsReferences || secondaryCh.Heading != "References > Secondary Literature" {
		t.Fatalf("secondary literature chunk: heading=%q isRefs=%v, want References > Secondary Literature + true", secondaryCh.Heading, secondaryCh.IsReferences)
	}
	if appendixCh.IsReferences || appendixCh.Heading != "Appendix A" {
		t.Fatalf("sibling # Appendix A must exit references: heading=%q isRefs=%v", appendixCh.Heading, appendixCh.IsReferences)
	}
}

func TestChunkExtractedPDFPhase35Regressions(t *testing.T) {
	// 1. Numbered bibliography entries under References (including without trailing
	// period like "2. Jones, B. Second study (2020)") must NOT split into non-ref
	// sections, while a following "Appendix A" must exit references cleanly.
	numBibDoc := &extract.ExtractedDoc{
		Title:            "Numbered Bib Paper",
		PageCount:        3,
		ExtractorVersion: "liteparse-v2.21.5",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text:    "1 Introduction\n\nMain body prose before numbered bibliography.",
			},
			{
				PageNum: 2,
				Text: "References\n" +
					"1. Smith, A. First study (2019).\n" +
					"2. Jones, B. Second study (2020)\n" +
					"3. Plain Numbered Reference Entry\n",
			},
			{
				PageNum: 3,
				Text:    "Appendix A\nProof details after numbered bibliography.",
			},
		},
	}
	numBibRes, err := ChunkExtractedPDF("numbered_bib.pdf", "numbered_bib.pdf", numBibDoc, config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 220,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF numbered_bib: %v", err)
	}
	var jonesCh, plainEntryCh, appCh *PDFChunk
	for i := range numBibRes.Chunks {
		ch := &numBibRes.Chunks[i]
		if strings.Contains(ch.Chunk.Text, "Jones, B. Second study (2020)") {
			jonesCh = ch
		}
		if strings.Contains(ch.Chunk.Text, "Plain Numbered Reference Entry") {
			plainEntryCh = ch
		}
		if strings.Contains(ch.Chunk.Text, "Proof details after numbered bibliography") {
			appCh = ch
		}
	}
	if jonesCh == nil || plainEntryCh == nil || appCh == nil {
		t.Fatalf("missing expected chunks in numbered_bib (got %d)", len(numBibRes.Chunks))
	}
	if jonesCh != plainEntryCh {
		t.Fatalf("expected numbered bibliography entries to stay in the same References section without splitting")
	}
	if !jonesCh.IsReferences || jonesCh.Heading != "References" {
		t.Fatalf("numbered bibliography chunk: heading=%q isRefs=%v, want References + true", jonesCh.Heading, jonesCh.IsReferences)
	}
	if appCh.IsReferences || appCh.Heading != "Appendix A" {
		t.Fatalf("Appendix A must exit numbered references: heading=%q isRefs=%v", appCh.Heading, appCh.IsReferences)
	}
	if _, _, ok := parsePDFHeadingLine("2. Jones, B. Second study (2020)"); ok {
		t.Fatalf("parsePDFHeadingLine must reject numbered citation line with author initial/year")
	}

	// 2. Explicit Markdown ATX H1 within the 40-line fullText scan window (e.g.
	// on page 2 after a cover/preamble page 1) must win over inferPlainTextPDFTitle.
	coverH1Doc := &extract.ExtractedDoc{
		PageCount:        2,
		ExtractorVersion: "lightonocr-v1",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text:    "Technical Memorandum Series\nCover Sheet Preamble",
			},
			{
				PageNum: 2,
				Text:    "# True Markdown Document Title\n\nBody text starts on page 2.",
			},
		},
	}
	coverH1Res, err := ChunkExtractedPDF("cover_h1.pdf", "cover_h1.pdf", coverH1Doc, config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 220,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF cover_h1: %v", err)
	}
	if coverH1Res.Title != "True Markdown Document Title" {
		t.Fatalf("Title = %q, want %q", coverH1Res.Title, "True Markdown Document Title")
	}

	// 3. An unclosed <table> must NOT suppress subsequent headings in buildPDFHeadingIndex / headingAtPDF.
	unclosedTableDoc := &extract.ExtractedDoc{
		Title:            "Unclosed Table Paper",
		PageCount:        2,
		ExtractorVersion: "lightonocr-v1",
		Pages: []extract.ExtractedPage{
			{
				PageNum: 1,
				Text:    "# Overview\n\n<table><tr><td>Cell A</td></tr>\nSome unclosed table text.",
			},
			{
				PageNum: 2,
				Text:    "# Results\n\nExperimental results after unclosed table.",
			},
		},
	}
	unclosedRes, err := ChunkExtractedPDF("unclosed_table.pdf", "unclosed_table.pdf", unclosedTableDoc, config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 220,
	})
	if err != nil {
		t.Fatalf("ChunkExtractedPDF unclosed_table: %v", err)
	}
	foundResults := false
	for _, ch := range unclosedRes.Chunks {
		if strings.Contains(ch.Chunk.Text, "Experimental results after unclosed table") {
			foundResults = true
			if ch.Heading != "Results" {
				t.Fatalf("heading after unclosed <table> = %q, want %q", ch.Heading, "Results")
			}
		}
	}
	if !foundResults {
		t.Fatalf("missing Results chunk in unclosed_table test")
	}

	// 4. Bare-year timeline lists must NOT be misclassified as bibliography chunks,
	// while real headingless PRL bibliography chunks remain detected.
	timelineChunk := "[1] Opened the first site in 2019\n[2] Added a second site in 2020\n[3] Closed the pilot in 2021\n"
	if looksLikeBibliographyChunk(timelineChunk) {
		t.Fatalf("timeline list with bare years must not be classified as bibliography")
	}
	prlBibChunk := "[1] A. Einstein, Sitzungsber. K. Preuss. Akad. Wiss. 1, 688 (1916).\n" +
		"[2] B. P. Abbott et al. (LIGO Scientific Collaboration), Phys. Rev. Lett. 116, 061102 (2016).\n" +
		"[3] J. Aasi et al., Classical Quantum Gravity 32, 074001 (2015).\n"
	if !looksLikeBibliographyChunk(prlBibChunk) {
		t.Fatalf("real PRL bibliography chunk must still be classified as bibliography")
	}
}

func TestExtractCaptionAnchorsAndOutlineSurfacing(t *testing.T) {
	longDesc := strings.Repeat("αβγδε ", 50) // 300 runes (> 240 rune cap)
	pages := []extract.ExtractedPage{
		{
			PageNum: 1,
			Text: strings.Join([]string{
				"# 1 Introduction",
				"As shown in Figure 2, we reduce write amplification across leaf pages.",
				"Please see Table 1 for details on the baseline configuration.",
				"Figure 2, we also measured tail latency under steady load.",
				"Table 1 for details on memory usage.",
				"Figure 2 shows that throughput scales linearly.",
				"Figure 99",
				"Figure 2: Attention mechanism architecture across encoder layers",
				"Fig. 2. Duplicate repeat on the same page should be deduplicated",
				"Table 1 Benchmark comparison across storage engines",
				"```go",
				"Figure 7: Fake caption inside fenced code block",
				"```",
			}, "\n"),
		},
		{
			PageNum: 2,
			Text: strings.Join([]string{
				"# 2 Design",
				"Fig. 3a. Throughput scaling across worker pools",
				"FIG. 4 — Memory layout of leaf pages",
				"Figure 2: Continued view on page two stays distinct by page",
			}, "\n"),
		},
		{
			PageNum: 3,
			Text: strings.Join([]string{
				"# 3 Appendix",
				"Figure A.1 - Appendix proof diagram",
				"TABLE S2: Supplementary ablation results",
				"**Figure 5:** End-to-end latency histogram",
				"Figure 6: " + longDesc,
			}, "\n"),
		},
		{
			PageNum: 4,
			Text: strings.Join([]string{
				"# 4 HTML Normalized Captions",
				"Figure: Copy-on-write page allocation pipeline",
				"Figure: Copy-on-write page allocation pipeline",
				"Table: Throughput comparison across storage engines",
				"Figure: Write-ahead log recovery diagram",
			}, "\n"),
		},
	}

	got := ExtractCaptionAnchors(pages)
	want := []extract.CaptionAnchor{
		{Kind: "figure", Label: "Figure 2", Text: "Attention mechanism architecture across encoder layers", Page: 1},
		{Kind: "table", Label: "Table 1", Text: "Benchmark comparison across storage engines", Page: 1},
		{Kind: "figure", Label: "Figure 3a", Text: "Throughput scaling across worker pools", Page: 2},
		{Kind: "figure", Label: "Figure 4", Text: "Memory layout of leaf pages", Page: 2},
		{Kind: "figure", Label: "Figure 2", Text: "Continued view on page two stays distinct by page", Page: 2},
		{Kind: "figure", Label: "Figure A.1", Text: "Appendix proof diagram", Page: 3},
		{Kind: "table", Label: "Table S2", Text: "Supplementary ablation results", Page: 3},
		{Kind: "figure", Label: "Figure 5", Text: "End-to-end latency histogram", Page: 3},
		{Kind: "figure", Label: "Figure 6", Text: "", Page: 3}, // checked for rune length <= 240 below
		{Kind: "figure", Label: "Figure", Text: "Copy-on-write page allocation pipeline", Page: 4},
		{Kind: "table", Label: "Table", Text: "Throughput comparison across storage engines", Page: 4},
		{Kind: "figure", Label: "Figure", Text: "Write-ahead log recovery diagram", Page: 4},
	}
	if len(got) != len(want) {
		t.Fatalf("ExtractCaptionAnchors returned %d captions, want %d:\n%+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].Kind != want[i].Kind || got[i].Label != want[i].Label || got[i].Page != want[i].Page {
			t.Fatalf("caption[%d] = %+v, want kind=%q label=%q page=%d", i, got[i], want[i].Kind, want[i].Label, want[i].Page)
		}
		if want[i].Label == "Figure 6" {
			rc := utf8.RuneCountInString(got[i].Text)
			if rc == 0 || rc > 240 || !utf8.ValidString(got[i].Text) {
				t.Fatalf("Figure 6 text must be valid UTF-8 with 1..240 runes, got %d runes (%q)", rc, got[i].Text)
			}
			continue
		}
		if got[i].Text != want[i].Text {
			t.Fatalf("caption[%d].Text = %q, want %q", i, got[i].Text, want[i].Text)
		}
	}

	// Cap at 256 captions per document while preserving document order.
	var manyLines []string
	for i := 1; i <= 300; i++ {
		manyLines = append(manyLines, fmt.Sprintf("Figure %d: Synthetic caption number %d", i, i))
	}
	capped := ExtractCaptionAnchors([]extract.ExtractedPage{{PageNum: 1, Text: strings.Join(manyLines, "\n")}})
	if len(capped) != 256 {
		t.Fatalf("expected 256 caption cap, got %d", len(capped))
	}
	if capped[0].Label != "Figure 1" || capped[255].Label != "Figure 256" {
		t.Fatalf("caption cap broke document order: first=%+v last=%+v", capped[0], capped[255])
	}

	// ChunkStructuredDocument persists Captions on DocOutlineRecord and appends bounded
	// page-local Captions header ONLY to EmbedText without mutating raw chunk Body.
	doc := &extract.ExtractedDoc{
		Title:            "Caption Anchor Paper",
		Author:           "Ada Lovelace",
		PageCount:        len(pages),
		ExtractorVersion: "mock-v1",
		Pages:            pages,
	}
	cfg := config.Config{
		PDFChunkSizeRunes:    1500,
		PDFChunkOverlapRunes: 120,
	}
	res, err := ChunkStructuredDocument("papers/captions.pdf", "papers/captions.pdf", doc, cfg)
	if err != nil {
		t.Fatalf("ChunkStructuredDocument: %v", err)
	}
	if len(res.Outline.Captions) != len(want) {
		t.Fatalf("DocOutlineRecord.Captions len=%d, want %d", len(res.Outline.Captions), len(want))
	}

	// Round-trip DocOutlineRecord with Captions via DecodeDocOutlineRecord.
	encoded, err := jsoncodec.Marshal(res.Outline)
	if err != nil {
		t.Fatalf("jsoncodec.Marshal(Outline): %v", err)
	}
	var decoded DocOutlineRecord
	if err := DecodeDocOutlineRecord(encoded, &decoded); err != nil {
		t.Fatalf("DecodeDocOutlineRecord: %v", err)
	}
	if len(decoded.Captions) != len(res.Outline.Captions) {
		t.Fatalf("decoded Captions len=%d, want %d", len(decoded.Captions), len(res.Outline.Captions))
	}
	for i := range res.Outline.Captions {
		if decoded.Captions[i] != res.Outline.Captions[i] {
			t.Fatalf("decoded.Captions[%d] = %+v, want %+v", i, decoded.Captions[i], res.Outline.Captions[i])
		}
	}

	// Backward compatibility: legacy DocOutlineRecord JSON without "captions" decodes cleanly.
	legacyJSON := []byte(`{"path":"legacy.pdf","doc_title":"Legacy","page_count":1,"pages":[{"page_num":1,"chunk_ids":["c0"]}]}`)
	var legacyDecoded DocOutlineRecord
	if err := DecodeDocOutlineRecord(legacyJSON, &legacyDecoded); err != nil {
		t.Fatalf("DecodeDocOutlineRecord(legacy): %v", err)
	}
	if len(legacyDecoded.Captions) != 0 || legacyDecoded.DocTitle != "Legacy" {
		t.Fatalf("unexpected legacy decode: %+v", legacyDecoded)
	}

	// Verify page-local EmbedText caption header (<= 240 runes) and immutable Body.
	checkedPage1 := false
	checkedPage3 := false
	for _, ch := range res.Chunks {
		if strings.Contains(ch.Chunk.Text, "Captions: ") {
			t.Fatalf("raw chunk Body must NEVER be mutated with Captions header:\n%s", ch.Chunk.Text)
		}
		embedStr := string(ch.EmbedText)
		var capLine string
		for _, ln := range strings.Split(embedStr, "\n") {
			if strings.HasPrefix(ln, "Captions: ") {
				if capLine != "" {
					t.Fatalf("expected single Captions line in EmbedText, got multiple:\n%s", embedStr)
				}
				capLine = ln
			}
		}
		if capLine != "" && utf8.RuneCountInString(capLine) > 240 {
			t.Fatalf("Captions header line exceeded 240 runes (%d): %q", utf8.RuneCountInString(capLine), capLine)
		}
		if ch.StartPage == 1 && ch.EndPage == 1 {
			checkedPage1 = true
			if !strings.Contains(capLine, "Figure 2: Attention mechanism architecture") || !strings.Contains(capLine, "Table 1: Benchmark comparison") {
				t.Fatalf("page 1 EmbedText missing page-local captions: %q\nfull EmbedText:\n%s", capLine, embedStr)
			}
			if strings.Contains(capLine, "Figure A.1") || strings.Contains(capLine, "Table S2") {
				t.Fatalf("page 1 EmbedText leaked page 3 captions: %q", capLine)
			}
		}
		if ch.StartPage == 3 && ch.EndPage == 3 {
			checkedPage3 = true
			if !strings.Contains(capLine, "Figure A.1: Appendix proof diagram") || !strings.Contains(capLine, "Table S2: Supplementary ablation results") {
				t.Fatalf("page 3 EmbedText missing page-local captions: %q", capLine)
			}
			if strings.Contains(capLine, "Benchmark comparison") {
				t.Fatalf("page 3 EmbedText leaked page 1 captions: %q", capLine)
			}
		}
	}
	if !checkedPage1 || !checkedPage3 {
		t.Fatalf("expected chunks covering page 1 (%v) and page 3 (%v)", checkedPage1, checkedPage3)
	}

	// Verify ChunkConfigFingerprint bumps PDF to |pdf:v3: while leaving code fingerprint unchanged.
	codeCfg := config.Config{ChunkSizeRunes: 3000, ChunkOverlapRunes: 300}
	if gotFP := codeCfg.ChunkConfigFingerprint(); gotFP != "v2|start|snap:3000:300" {
		t.Fatalf("code-only ChunkConfigFingerprint = %q, want v2|start|snap:3000:300", gotFP)
	}
	pdfCfg := config.Config{ChunkSizeRunes: 3000, ChunkOverlapRunes: 300}
	pdfCfg.SetIndexPDFs(true)
	if gotFP := pdfCfg.ChunkConfigFingerprint(); gotFP != "v2|start|snap:3000:300|pdf:v3:1500:220" {
		t.Fatalf("PDF-enabled ChunkConfigFingerprint = %q, want v2|start|snap:3000:300|pdf:v3:1500:220", gotFP)
	}
}
