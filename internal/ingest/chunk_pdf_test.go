package ingest

import (
	"fmt"
	"strings"
	"testing"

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
