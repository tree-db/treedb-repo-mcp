package extract

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestZip(t testing.TB, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func makeSampleDOCX(t testing.TB) []byte {
	t.Helper()
	return buildTestZip(t, map[string]string{
		"docProps/core.xml": `<?xml version="1.0" encoding="UTF-8"?>
<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <dc:title>Architecture Spec</dc:title>
  <dc:creator>Ada Lovelace</dc:creator>
</cp:coreProperties>`,
		"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading1"/></w:pPr>
      <w:r><w:t>Introduction</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>TreeDB uses copy-on-write B+Trees for deterministic snapshots.</w:t></w:r>
    </w:p>
    <w:tbl>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Metric</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>Value</w:t></w:r></w:p></w:tc>
      </w:tr>
      <w:tr>
        <w:tc><w:p><w:r><w:t>Throughput</w:t></w:r></w:p></w:tc>
        <w:tc><w:p><w:r><w:t>1.2M ops/s</w:t></w:r></w:p></w:tc>
      </w:tr>
    </w:tbl>
    <w:p><w:r><w:br w:type="page"/></w:r></w:p>
    <w:p>
      <w:pPr><w:pStyle w:val="Heading2"/></w:pPr>
      <w:r><w:t>Storage Layout</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>Value-log segments persist large payloads independently.</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:lastRenderedPageBreak/><w:t>Final appendix note on page three.</w:t></w:r>
    </w:p>
  </w:body>
</w:document>`,
	})
}

func makeSampleXLSX(t testing.TB) []byte {
	t.Helper()
	return buildTestZip(t, map[string]string{
		"docProps/core.xml": `<?xml version="1.0" encoding="UTF-8"?>
<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <dc:title>Quarterly Metrics</dc:title>
  <dc:creator>Grace Hopper</dc:creator>
</cp:coreProperties>`,
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="Revenue" sheetId="1" r:id="rId1"/>
    <sheet name="Latency" sheetId="2" r:id="rId2"/>
  </sheets>
</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/>
</Relationships>`,
		"xl/sharedStrings.xml": `<?xml version="1.0" encoding="UTF-8"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="5" uniqueCount="5">
  <si><t>Quarter</t></si>
  <si><t>ARR</t></si>
  <si><r><t>Q1 </t></r><r><t>2026</t></r></si>
  <si><t>Endpoint</t></si>
  <si><t>p99_ms</t></si>
</sst>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1">
      <c r="A1" t="s"><v>0</v></c>
      <c r="B1" t="s"><v>1</v></c>
    </row>
    <row r="2">
      <c r="A2" t="s"><v></v></c>
    </row>
    <row r="3">
      <c r="A3" t="s"><v>2</v></c>
      <c r="B3"><v>425000</v></c>
    </row>
  </sheetData>
</worksheet>`,
		"xl/worksheets/sheet2.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1">
      <c r="A1" t="s"><v>3</v></c>
      <c r="B1" t="s"><v>4</v></c>
      <c r="C1" t="inlineStr"><is><t>Healthy</t></is></c>
    </row>
    <row r="2">
      <c r="A2" t="str"><v>/mcp/search</v></c>
      <c r="B2"><v>4.2</v></c>
      <c r="C2" t="b"><v>1</v></c>
    </row>
  </sheetData>
</worksheet>`,
	})
}

func makeSamplePPTX(t testing.TB) []byte {
	t.Helper()
	return buildTestZip(t, map[string]string{
		"docProps/core.xml": `<?xml version="1.0" encoding="UTF-8"?>
<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <dc:title>Q3 Systems Deck</dc:title>
  <dc:creator>Alan Turing</dc:creator>
</cp:coreProperties>`,
		"ppt/presentation.xml": `<?xml version="1.0" encoding="UTF-8"?>
<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <p:sldIdLst>
    <p:sldId id="256" r:id="rId1"/>
    <p:sldId id="257" r:id="rId2"/>
  </p:sldIdLst>
</p:presentation>`,
		"ppt/_rels/presentation.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide2.xml"/>
</Relationships>`,
		"ppt/slides/slide1.xml": `<?xml version="1.0" encoding="UTF-8"?>
<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree>
    <p:sp>
      <p:nvSpPr><p:nvPr><p:ph type="ctrTitle"/></p:nvPr></p:nvSpPr>
      <p:txBody><a:p><a:r><a:t>Zero-Copy Storage</a:t></a:r></a:p></p:txBody>
    </p:sp>
    <p:sp>
      <p:nvSpPr><p:nvPr/></p:nvSpPr>
      <p:txBody><a:p><a:r><a:t>Sub-millisecond B+Tree lookup latency.</a:t></a:r></a:p></p:txBody>
    </p:sp>
  </p:spTree></p:cSld>
</p:sld>`,
		"ppt/slides/_rels/slide1.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rIdN1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/notesSlide1.xml"/>
</Relationships>`,
		"ppt/notesSlides/notesSlide1.xml": `<?xml version="1.0" encoding="UTF-8"?>
<p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree>
    <p:sp>
      <p:nvSpPr><p:nvPr><p:ph type="body"/></p:nvPr></p:nvSpPr>
      <p:txBody><a:p><a:r><a:t>Mention benchmark_notes_alpha during Q&amp;A.</a:t></a:r></a:p></p:txBody>
    </p:sp>
  </p:spTree></p:cSld>
</p:notes>`,
		"ppt/slides/slide2.xml": `<?xml version="1.0" encoding="UTF-8"?>
<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
  <p:cSld><p:spTree>
    <p:sp>
      <p:nvSpPr><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>
      <p:txBody><a:p><a:r><a:t>Next Milestones</a:t></a:r></a:p></p:txBody>
    </p:sp>
    <p:sp>
      <p:nvSpPr><p:nvPr/></p:nvSpPr>
      <p:txBody><a:p><a:r><a:t>Ship pure-Go rich document extractors.</a:t></a:r></a:p></p:txBody>
    </p:sp>
  </p:spTree></p:cSld>
</p:sld>`,
	})
}

func makeSampleHTML() []byte {
	return []byte(`<!DOCTYPE html>
<html>
<head>
  <title>TreeDB Design &amp; Benchmarks</title>
  <meta name="author" content="Barbara Liskov">
  <style>.hidden { display: none; } .secret_css_token { color: red; }</style>
  <script>var secret_js_token = "a < b && c > d";</script>
</head>
<body>
  <noscript>secret_noscript_token</noscript>
  <svg><text>secret_svg_token</text></svg>
  <template><p>secret_template_token</p></template>
  <h1>System Overview</h1>
  <p>Hybrid BM25F &amp; vector search with zero external deps &mdash; fast &amp; compact.</p>
  <h2>Benchmark Summary</h2>
  <table>
    <caption>Latency comparison across storage engines</caption>
    <thead><tr><th>Engine</th><th>P99</th></tr></thead>
    <tbody><tr><td>TreeDB</td><td>2.1ms</td></tr></tbody>
  </table>
  <figure>
    <img src="arch.png" alt="Diagram"/>
    <figcaption>Copy-on-write page allocation pipeline</figcaption>
  </figure>
  <h3>Conclusion</h3>
  <p>Deterministic recovery holds across crashes.</p>
</body>
</html>`)
}

func makeSampleEPUB(t testing.TB) []byte {
	t.Helper()
	return buildTestZip(t, map[string]string{
		"mimetype": "application/epub+zip",
		"META-INF/container.xml": `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`,
		"OEBPS/content.opf": `<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>Distributed Storage Handbook</dc:title>
    <dc:creator>Leslie Lamport</dc:creator>
  </metadata>
  <manifest>
    <item id="ch1" href="chap1.xhtml" media-type="application/xhtml+xml"/>
    <item id="ch2" href="chap2.xhtml" media-type="application/xhtml+xml"/>
  </manifest>
  <spine>
    <itemref idref="ch1"/>
    <itemref idref="ch2"/>
  </spine>
</package>`,
		"OEBPS/chap1.xhtml": `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Consensus Basics</title><script>epub_hidden_script()</script></head>
<body>
  <h1>Chapter 1: Consensus Basics</h1>
  <p>State machine replication guarantees linearizability.</p>
  <figure><figcaption>Paxos message flow</figcaption></figure>
</body></html>`,
		"OEBPS/chap2.xhtml": `<?xml version="1.0" encoding="UTF-8"?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Durability</title></head>
<body>
  <h1>Chapter 2: Durability</h1>
  <table><caption>WAL sync modes</caption><tr><th>Mode</th><th>Safety</th></tr><tr><td>Strict</td><td>fsync</td></tr></table>
</body></html>`,
	})
}

func TestRichDocExtractorDOCX(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "spec.docx")
	if err := os.WriteFile(p, makeSampleDOCX(t), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract DOCX: %v", err)
	}
	if doc.Title != "Architecture Spec" || doc.Author != "Ada Lovelace" {
		t.Fatalf("unexpected DOCX meta: title=%q author=%q", doc.Title, doc.Author)
	}
	if doc.ExtractionQuality != "richdoc_ok" || doc.ExtractorVersion != RichDocExtractorVersion {
		t.Fatalf("unexpected DOCX quality/version: quality=%q ver=%q", doc.ExtractionQuality, doc.ExtractorVersion)
	}
	if len(doc.Pages) != 3 || doc.PageCount != 3 {
		t.Fatalf("expected 3 logical DOCX pages, got %d (PageCount=%d): %+v", len(doc.Pages), doc.PageCount, doc.Pages)
	}
	if !strings.Contains(doc.Pages[0].Text, "# Introduction") || !strings.Contains(doc.Pages[0].Text, "| Metric | Value |") || !strings.Contains(doc.Pages[0].Text, "| Throughput | 1.2M ops/s |") {
		t.Fatalf("DOCX page 1 missing heading or markdown table:\n%s", doc.Pages[0].Text)
	}
	if !strings.Contains(doc.Pages[1].Text, "## Storage Layout") || !strings.Contains(doc.Pages[2].Text, "page three") {
		t.Fatalf("unexpected DOCX pages 2..3:\np2=%s\np3=%s", doc.Pages[1].Text, doc.Pages[2].Text)
	}
	if len(doc.Outline) != 2 || doc.Outline[0].Title != "Introduction" || doc.Outline[0].Level != 1 || doc.Outline[0].Page != 1 ||
		doc.Outline[1].Title != "Storage Layout" || doc.Outline[1].Level != 2 || doc.Outline[1].Page != 2 {
		t.Fatalf("unexpected DOCX outline: %+v", doc.Outline)
	}
}

func TestRichDocExtractorXLSX(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "metrics.xlsx")
	if err := os.WriteFile(p, makeSampleXLSX(t), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract XLSX: %v", err)
	}
	if doc.Title != "Quarterly Metrics" || doc.Author != "Grace Hopper" {
		t.Fatalf("unexpected XLSX meta: title=%q author=%q", doc.Title, doc.Author)
	}
	if len(doc.Pages) != 2 {
		t.Fatalf("expected 2 XLSX sheets, got %d", len(doc.Pages))
	}
	if doc.Pages[0].PageLabel != "Revenue" || !strings.Contains(doc.Pages[0].Text, "| Quarter | ARR |") || !strings.Contains(doc.Pages[0].Text, "| Q1 2026 | 425000 |") {
		t.Fatalf("unexpected sheet 1: %+v", doc.Pages[0])
	}
	// Empty row 2 must be pruned (no empty `|  |  |` row).
	if strings.Contains(doc.Pages[0].Text, "|  |") {
		t.Fatalf("expected empty row pruned in sheet 1:\n%s", doc.Pages[0].Text)
	}
	if doc.Pages[1].PageLabel != "Latency" || !strings.Contains(doc.Pages[1].Text, "| /mcp/search | 4.2 | TRUE |") {
		t.Fatalf("unexpected sheet 2: %+v", doc.Pages[1])
	}
	if len(doc.Outline) != 2 || doc.Outline[0].Title != "Revenue" || doc.Outline[1].Title != "Latency" || doc.Outline[1].Page != 2 {
		t.Fatalf("unexpected XLSX outline: %+v", doc.Outline)
	}
}

func TestRichDocExtractorPPTX(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "deck.pptx")
	if err := os.WriteFile(p, makeSamplePPTX(t), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract PPTX: %v", err)
	}
	if doc.Title != "Q3 Systems Deck" || doc.Author != "Alan Turing" {
		t.Fatalf("unexpected PPTX meta: title=%q author=%q", doc.Title, doc.Author)
	}
	if len(doc.Pages) != 2 {
		t.Fatalf("expected 2 slides, got %d", len(doc.Pages))
	}
	if doc.Pages[0].PageLabel != "Slide 1" || !strings.Contains(doc.Pages[0].Text, "Zero-Copy Storage") || !strings.Contains(doc.Pages[0].Text, "benchmark_notes_alpha during Q&A.") {
		t.Fatalf("unexpected slide 1: %+v", doc.Pages[0])
	}
	if doc.Pages[1].PageLabel != "Slide 2" || !strings.Contains(doc.Pages[1].Text, "Next Milestones") {
		t.Fatalf("unexpected slide 2: %+v", doc.Pages[1])
	}
	if len(doc.Outline) != 2 || doc.Outline[0].Title != "Zero-Copy Storage" || doc.Outline[1].Title != "Next Milestones" {
		t.Fatalf("unexpected PPTX outline: %+v", doc.Outline)
	}
}

func TestRichDocExtractorHTMLAndCaptions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "design.html")
	if err := os.WriteFile(p, makeSampleHTML(), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract HTML: %v", err)
	}
	if doc.Title != "TreeDB Design & Benchmarks" || doc.Author != "Barbara Liskov" {
		t.Fatalf("unexpected HTML meta: title=%q author=%q", doc.Title, doc.Author)
	}
	if len(doc.Pages) != 1 {
		t.Fatalf("expected 1 HTML page, got %d", len(doc.Pages))
	}
	txt := doc.Pages[0].Text
	for _, forbidden := range []string{"secret_css_token", "secret_js_token", "secret_noscript_token", "secret_svg_token", "secret_template_token"} {
		if strings.Contains(txt, forbidden) {
			t.Fatalf("HTML extractor leaked stripped element %q:\n%s", forbidden, txt)
		}
	}
	if !strings.Contains(txt, "| Engine | P99 |") || !strings.Contains(txt, "| TreeDB | 2.1ms |") {
		t.Fatalf("HTML extractor missing markdown table:\n%s", txt)
	}
	// Caption handoff for B2 (#219): clean line-start Table: ... and Figure: ... lines.
	hasTableCaption := false
	hasFigureCaption := false
	for _, line := range strings.Split(txt, "\n") {
		if strings.HasPrefix(line, "Table: Latency comparison across storage engines") {
			hasTableCaption = true
		}
		if strings.HasPrefix(line, "Figure: Copy-on-write page allocation pipeline") {
			hasFigureCaption = true
		}
	}
	if !hasTableCaption || !hasFigureCaption {
		t.Fatalf("HTML extractor missing line-start Table:/Figure: captions (table=%v figure=%v):\n%s", hasTableCaption, hasFigureCaption, txt)
	}
	if len(doc.Outline) != 3 || doc.Outline[0].Title != "System Overview" || doc.Outline[0].Level != 1 ||
		doc.Outline[1].Title != "Benchmark Summary" || doc.Outline[1].Level != 2 ||
		doc.Outline[2].Title != "Conclusion" || doc.Outline[2].Level != 3 {
		t.Fatalf("unexpected HTML outline: %+v", doc.Outline)
	}
}

func TestRichDocExtractorEPUB(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "handbook.epub")
	if err := os.WriteFile(p, makeSampleEPUB(t), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract EPUB: %v", err)
	}
	if doc.Title != "Distributed Storage Handbook" || doc.Author != "Leslie Lamport" {
		t.Fatalf("unexpected EPUB meta: title=%q author=%q", doc.Title, doc.Author)
	}
	if len(doc.Pages) != 2 {
		t.Fatalf("expected 2 EPUB chapters, got %d", len(doc.Pages))
	}
	if strings.Contains(doc.Pages[0].Text, "epub_hidden_script") {
		t.Fatalf("EPUB chapter 1 leaked script:\n%s", doc.Pages[0].Text)
	}
	if !strings.Contains(doc.Pages[0].Text, "Figure: Paxos message flow") {
		t.Fatalf("EPUB chapter 1 missing Figure: caption:\n%s", doc.Pages[0].Text)
	}
	if !strings.Contains(doc.Pages[1].Text, "Table: WAL sync modes") || !strings.Contains(doc.Pages[1].Text, "| Strict | fsync |") {
		t.Fatalf("EPUB chapter 2 missing Table: caption or table:\n%s", doc.Pages[1].Text)
	}
	if len(doc.Outline) < 2 || doc.Outline[0].Page != 1 || doc.Outline[1].Page != 2 {
		t.Fatalf("unexpected EPUB outline: %+v", doc.Outline)
	}
}

func TestRichDocExtractorSecurityCapsCorruptEncryptedEmptyAndPanic(t *testing.T) {
	dir := t.TempDir()
	ext := NewRichDocExtractor()

	// 1. Corrupt ZIP / non-ZIP .docx -> ErrCorruptRichDoc
	corruptPath := filepath.Join(dir, "bad.docx")
	if err := os.WriteFile(corruptPath, []byte("not a valid zip archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SafeExtract(context.Background(), ext, corruptPath, ExtractOptions{}); !errors.Is(err, ErrCorruptRichDoc) {
		t.Fatalf("corrupt docx err = %v, want ErrCorruptRichDoc", err)
	}

	// 2. Malformed XML inside DOCX -> ErrCorruptRichDoc
	badXMLPath := filepath.Join(dir, "badxml.docx")
	if err := os.WriteFile(badXMLPath, buildTestZip(t, map[string]string{
		"word/document.xml": `<w:document><w:body><w:p><w:r><w:t>truncated`,
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SafeExtract(context.Background(), ext, badXMLPath, ExtractOptions{}); !errors.Is(err, ErrCorruptRichDoc) {
		t.Fatalf("bad XML docx err = %v, want ErrCorruptRichDoc", err)
	}

	// 3. Encrypted OLE2 Office container -> ErrEncryptedRichDoc
	ole2Enc := append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, []byte("E\x00n\x00c\x00r\x00y\x00p\x00t\x00e\x00d\x00P\x00a\x00c\x00k\x00a\x00g\x00e\x00")...)
	encPath := filepath.Join(dir, "secret.docx")
	if err := os.WriteFile(encPath, ole2Enc, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SafeExtract(context.Background(), ext, encPath, ExtractOptions{}); !errors.Is(err, ErrEncryptedRichDoc) {
		t.Fatalf("encrypted OLE2 docx err = %v, want ErrEncryptedRichDoc", err)
	}

	// 4. Encrypted ZIP entry flag bit 0 -> ErrEncryptedRichDoc
	encZipBytes := makeSampleDOCX(t)
	// Set general purpose bit flag bit 0 on the first local file header AND central directory header.
	for i := 0; i+8 < len(encZipBytes); i++ {
		if binary.LittleEndian.Uint32(encZipBytes[i:i+4]) == 0x04034b50 {
			encZipBytes[i+6] |= 0x01
		}
		if binary.LittleEndian.Uint32(encZipBytes[i:i+4]) == 0x02014b50 {
			encZipBytes[i+8] |= 0x01
		}
	}
	encZipPath := filepath.Join(dir, "enczip.docx")
	if err := os.WriteFile(encZipPath, encZipBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SafeExtract(context.Background(), ext, encZipPath, ExtractOptions{}); !errors.Is(err, ErrEncryptedRichDoc) {
		t.Fatalf("encrypted zip docx err = %v, want ErrEncryptedRichDoc", err)
	}

	// 5. Encrypted EPUB (META-INF/encryption.xml encrypting XHTML) -> ErrEncryptedRichDoc
	drmEpubPath := filepath.Join(dir, "drm.epub")
	if err := os.WriteFile(drmEpubPath, buildTestZip(t, map[string]string{
		"META-INF/encryption.xml": `<encryption xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><EncryptedData xmlns="http://www.w3.org/2001/04/xmlenc#"><EncryptionMethod Algorithm="http://www.w3.org/2001/04/xmlenc#aes128-cbc"/><CipherData><CipherReference URI="OEBPS/chap1.xhtml"/></CipherData></EncryptedData></encryption>`,
		"META-INF/container.xml":  `<container><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`,
		"OEBPS/content.opf":       `<package><manifest><item id="c1" href="chap1.xhtml"/></manifest><spine><itemref idref="c1"/></spine></package>`,
		"OEBPS/chap1.xhtml":       `<html><body>ciphertext</body></html>`,
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SafeExtract(context.Background(), ext, drmEpubPath, ExtractOptions{}); !errors.Is(err, ErrEncryptedRichDoc) {
		t.Fatalf("DRM epub err = %v, want ErrEncryptedRichDoc", err)
	}

	// 6. Empty rich doc (script-only HTML) -> ErrEmptyRichDoc
	emptyHTMLPath := filepath.Join(dir, "empty.html")
	if err := os.WriteFile(emptyHTMLPath, []byte(`<html><head><script>console.log("x")</script></head><body>   </body></html>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SafeExtract(context.Background(), ext, emptyHTMLPath, ExtractOptions{}); !errors.Is(err, ErrEmptyRichDoc) {
		t.Fatalf("empty html err = %v, want ErrEmptyRichDoc", err)
	}

	// 7. Zip-bomb: entry count exceeded -> ErrRichDocLimitExceeded
	manyFiles := make(map[string]string, 10)
	manyFiles["word/document.xml"] = `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>ok</w:t></w:r></w:p></w:body></w:document>`
	for i := 0; i < 8; i++ {
		manyFiles[fmt.Sprintf("extra/f%d.txt", i)] = "x"
	}
	manyPath := filepath.Join(dir, "many.docx")
	if err := os.WriteFile(manyPath, buildTestZip(t, manyFiles), 0o600); err != nil {
		t.Fatal(err)
	}
	cappedCountExt := &RichDocExtractor{MaxZipEntries: 5}
	if _, err := SafeExtract(context.Background(), cappedCountExt, manyPath, ExtractOptions{}); !errors.Is(err, ErrRichDocLimitExceeded) {
		t.Fatalf("zip entry count cap err = %v, want ErrRichDocLimitExceeded", err)
	}

	// 8. Zip-bomb: decompressed single-entry byte cap exceeded -> ErrRichDocLimitExceeded
	bigBody := strings.Repeat("A", 64*1024)
	bombPath := filepath.Join(dir, "bomb.docx")
	if err := os.WriteFile(bombPath, buildTestZip(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>` + bigBody + `</w:t></w:r></w:p></w:body></w:document>`,
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	cappedBytesExt := &RichDocExtractor{MaxZipEntryBytes: 4096}
	if _, err := SafeExtract(context.Background(), cappedBytesExt, bombPath, ExtractOptions{}); !errors.Is(err, ErrRichDocLimitExceeded) {
		t.Fatalf("zip decompressed entry cap err = %v, want ErrRichDocLimitExceeded", err)
	}

	// 9. Input file size cap exceeded -> ErrRichDocLimitExceeded
	cappedInputExt := &RichDocExtractor{MaxInputBytes: 16}
	if _, err := SafeExtract(context.Background(), cappedInputExt, emptyHTMLPath, ExtractOptions{}); !errors.Is(err, ErrRichDocLimitExceeded) {
		t.Fatalf("input byte cap err = %v, want ErrRichDocLimitExceeded", err)
	}

	// 10. Panic safety through SafeExtract
	panicExt := panicTestRichDocExtractor{}
	if _, err := SafeExtract(context.Background(), panicExt, emptyHTMLPath, ExtractOptions{}); err == nil {
		t.Fatalf("expected SafeExtract to recover panic into error")
	}
}

func TestRichDocExtractorXLSXSharedStringExpansionBounded(t *testing.T) {
	// Synthetic XLSX referencing a 16 KiB shared string across 5,000 rows
	// (80 MiB uncompressed if expanded before budget checks) must stop cleanly
	// at MaxExtractedBytes=4096 without materializing the full table.
	bigVal := strings.Repeat("Q", 16*1024)
	var sheetBuilder strings.Builder
	sheetBuilder.WriteString(`<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	sheetBuilder.WriteString(`<row r="1"><c r="A1" t="s"><v>0</v></c><c r="B1" t="s"><v>1</v></c></row>`)
	for r := 2; r <= 5000; r++ {
		fmt.Fprintf(&sheetBuilder, `<row r="%d"><c r="A%d" t="s"><v>2</v></c><c r="B%d" t="s"><v>2</v></c></row>`, r, r, r)
	}
	sheetBuilder.WriteString(`</sheetData></worksheet>`)

	xlsxBytes := buildTestZip(t, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Huge" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/sharedStrings.xml":       `<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><si><t>ColA</t></si><si><t>ColB</t></si><si><t>` + bigVal + `</t></si></sst>`,
		"xl/worksheets/sheet1.xml":   sheetBuilder.String(),
	})

	p := filepath.Join(t.TempDir(), "shared_string_bomb.xlsx")
	if err := os.WriteFile(p, xlsxBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{MaxExtractedBytes: 4096})
	if err != nil {
		t.Fatalf("Extract bounded XLSX: %v", err)
	}
	if !doc.Truncated {
		t.Fatalf("expected doc.Truncated=true for shared-string expansion past 4096 bytes")
	}
	if len(doc.Pages) != 1 || len(doc.Pages[0].Text) == 0 || len(doc.Pages[0].Text) > 4096 {
		t.Fatalf("expected 1 bounded page (<=4096 bytes), got pages=%d len=%d", len(doc.Pages), len(doc.Pages[0].Text))
	}
	if !strings.Contains(doc.Pages[0].Text, "ColA") {
		t.Fatalf("expected header row preserved before truncation, got: %q", doc.Pages[0].Text)
	}
}

func TestRichDocExtractorXLSXSparseColumnPaddingBounded(t *testing.T) {
	// 5,000 sparse rows each placing a 1-char value in column IV (col 255)
	// would allocate ~5000*256 padded cells if empty column padding were not
	// charged against MaxExtractedBytes before extending curRow.
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)
	for r := 1; r <= 5000; r++ {
		fmt.Fprintf(&sb, `<row r="%d"><c r="IV%d" t="inlineStr"><is><t>x</t></is></c></row>`, r, r)
	}
	sb.WriteString(`</sheetData></worksheet>`)

	xlsxBytes := buildTestZip(t, map[string]string{
		"xl/workbook.xml":            `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets><sheet name="Sparse" sheetId="1" r:id="rId1"/></sheets></workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="worksheets/sheet1.xml"/></Relationships>`,
		"xl/worksheets/sheet1.xml":   sb.String(),
	})

	p := filepath.Join(t.TempDir(), "sparse_iv.xlsx")
	if err := os.WriteFile(p, xlsxBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{MaxExtractedBytes: 4096})
	if err != nil {
		t.Fatalf("Extract sparse XLSX (4096): %v", err)
	}
	if !doc.Truncated {
		t.Fatalf("expected doc.Truncated=true for sparse IV sheet")
	}
	if len(doc.Pages) != 1 || len(doc.Pages[0].Text) == 0 || len(doc.Pages[0].Text) > 4096 {
		t.Fatalf("expected bounded non-empty page (<=4096 bytes), got pages=%d len=%d", len(doc.Pages), len(doc.Pages[0].Text))
	}

	// Even when budget (100 bytes) is smaller than 255 padded columns (765 bytes),
	// extraction stays strictly bounded and emits non-empty truncated text.
	docTiny, err := SafeExtract(context.Background(), ext, p, ExtractOptions{MaxExtractedBytes: 100})
	if err != nil {
		t.Fatalf("Extract sparse XLSX (100): %v", err)
	}
	if !docTiny.Truncated || len(docTiny.Pages) != 1 || len(docTiny.Pages[0].Text) == 0 || len(docTiny.Pages[0].Text) > 100 {
		t.Fatalf("unexpected tiny sparse XLSX result: trunc=%v pages=%d len=%d", docTiny.Truncated, len(docTiny.Pages), len(docTiny.Pages[0].Text))
	}
}

func TestRichDocExtractorTruncatedSingleLargeTableFlushesPrefix(t *testing.T) {
	dir := t.TempDir()
	ext := NewRichDocExtractor()

	// 1. HTML single large table (20 ten-char cells) under MaxExtractedBytes=100.
	var htmlTbl strings.Builder
	htmlTbl.WriteString(`<html><body><table>`)
	for r := 0; r < 10; r++ {
		htmlTbl.WriteString(`<tr><td>0123456789</td><td>abcdefghij</td></tr>`)
	}
	htmlTbl.WriteString(`</table></body></html>`)
	htmlPath := filepath.Join(dir, "big_table.html")
	if err := os.WriteFile(htmlPath, []byte(htmlTbl.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. DOCX single large table (20 ten-char cells) under MaxExtractedBytes=100.
	var docxTbl strings.Builder
	docxTbl.WriteString(`<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:tbl>`)
	for r := 0; r < 10; r++ {
		docxTbl.WriteString(`<w:tr><w:tc><w:p><w:r><w:t>0123456789</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>abcdefghij</w:t></w:r></w:p></w:tc></w:tr>`)
	}
	docxTbl.WriteString(`</w:tbl></w:body></w:document>`)
	docxPath := filepath.Join(dir, "big_table.docx")
	if err := os.WriteFile(docxPath, buildTestZip(t, map[string]string{
		"word/document.xml": docxTbl.String(),
	}), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. PPTX single large table (20 ten-char cells) under MaxExtractedBytes=100.
	var pptxTbl strings.Builder
	pptxTbl.WriteString(`<?xml version="1.0" encoding="UTF-8"?><p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:graphicFrame><a:graphic><a:graphicData><a:tbl>`)
	for r := 0; r < 10; r++ {
		pptxTbl.WriteString(`<a:tr><a:tc><a:txBody><a:p><a:r><a:t>0123456789</a:t></a:r></a:p></a:txBody></a:tc><a:tc><a:txBody><a:p><a:r><a:t>abcdefghij</a:t></a:r></a:p></a:txBody></a:tc></a:tr>`)
	}
	pptxTbl.WriteString(`</a:tbl></a:graphicData></a:graphic></p:graphicFrame></p:spTree></p:cSld></p:sld>`)
	pptxPath := filepath.Join(dir, "big_table.pptx")
	if err := os.WriteFile(pptxPath, buildTestZip(t, map[string]string{
		"ppt/presentation.xml":            `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst></p:presentation>`,
		"ppt/_rels/presentation.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Target="slides/slide1.xml"/></Relationships>`,
		"ppt/slides/slide1.xml":           pptxTbl.String(),
	}), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, p := range map[string]string{
		"HTML": htmlPath,
		"DOCX": docxPath,
		"PPTX": pptxPath,
	} {
		doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{MaxExtractedBytes: 100})
		if err != nil {
			t.Fatalf("%s truncated table should flush bounded prefix (no ErrEmptyRichDoc): %v", name, err)
		}
		if !doc.Truncated {
			t.Fatalf("%s expected doc.Truncated=true", name)
		}
		if len(doc.Pages) != 1 || len(doc.Pages[0].Text) == 0 || len(doc.Pages[0].Text) > 100 {
			t.Fatalf("%s expected non-empty bounded page (<=100 bytes), got pages=%d len=%d text=%q", name, len(doc.Pages), len(doc.Pages[0].Text), doc.Pages[0].Text)
		}
		if !strings.Contains(doc.Pages[0].Text, "0123456789") {
			t.Fatalf("%s expected flushed table prefix to contain first cell, got %q", name, doc.Pages[0].Text)
		}
	}
}

type panicTestRichDocExtractor struct{}

func (panicTestRichDocExtractor) Name() string    { return "panic-richdoc" }
func (panicTestRichDocExtractor) Version() string { return "panic-v1" }
func (panicTestRichDocExtractor) Extract(context.Context, string, ExtractOptions) (*ExtractedDoc, error) {
	panic("simulated parser panic")
}

func TestRichDocExtractorDOCXDisabledPageBreakBefore(t *testing.T) {
	docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:r><w:t>First paragraph on page one</w:t></w:r></w:p>
    <w:p><w:pPr><w:pageBreakBefore w:val="0"/></w:pPr><w:r><w:t>Second paragraph val zero</w:t></w:r></w:p>
    <w:p><w:pPr><w:pageBreakBefore w:val="false"/></w:pPr><w:r><w:t>Third paragraph val false</w:t></w:r></w:p>
    <w:p><w:pPr><w:pageBreakBefore w:val="OFF"/></w:pPr><w:r><w:t>Fourth paragraph val off</w:t></w:r></w:p>
    <w:p><w:pPr><w:pageBreakBefore/></w:pPr><w:r><w:t>Fifth paragraph starts page two</w:t></w:r></w:p>
  </w:body>
</w:document>`
	raw := buildTestZip(t, map[string]string{
		"word/document.xml": docXML,
	})
	p := filepath.Join(t.TempDir(), "breaks.docx")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{MaxPages: 1})
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(doc.Pages) != 1 {
		t.Fatalf("expected 1 page under MaxPages=1, got %d", len(doc.Pages))
	}
	for _, want := range []string{"First paragraph", "Second paragraph val zero", "Third paragraph val false", "Fourth paragraph val off"} {
		if !strings.Contains(doc.Pages[0].Text, want) {
			t.Fatalf("page 1 missing %q (disabled pageBreakBefore split page): %q", want, doc.Pages[0].Text)
		}
	}
	if strings.Contains(doc.Pages[0].Text, "Fifth paragraph starts page two") {
		t.Fatalf("enabled <w:pageBreakBefore/> should start page 2, got on page 1: %q", doc.Pages[0].Text)
	}
	if !doc.Truncated {
		t.Fatalf("expected Truncated=true when enabled pageBreakBefore overflows MaxPages=1")
	}

	// Verify 2-page DOCX with heading on page 2 under MaxPages=1 sets Truncated=true
	// and never leaks out-of-range OutlineNode.Page > PageCount.
	docXML2 := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Page One Heading</w:t></w:r></w:p>
    <w:p><w:r><w:t>Body on page one.</w:t></w:r></w:p>
    <w:p><w:pPr><w:pageBreakBefore/><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Page Two Heading</w:t></w:r></w:p>
    <w:p><w:r><w:t>Body on page two.</w:t></w:r></w:p>
  </w:body>
</w:document>`
	p2 := filepath.Join(t.TempDir(), "overflow.docx")
	if err := os.WriteFile(p2, buildTestZip(t, map[string]string{"word/document.xml": docXML2}), 0o600); err != nil {
		t.Fatal(err)
	}
	doc2, err := SafeExtract(context.Background(), ext, p2, ExtractOptions{MaxPages: 1})
	if err != nil {
		t.Fatalf("Extract overflow docx: %v", err)
	}
	if doc2.PageCount != 1 || !doc2.Truncated {
		t.Fatalf("expected PageCount=1 Truncated=true, got PageCount=%d Truncated=%v", doc2.PageCount, doc2.Truncated)
	}
	for _, n := range doc2.Outline {
		if n.Page > doc2.PageCount || n.Page < 1 {
			t.Fatalf("out-of-range OutlineNode %+v for PageCount=%d", n, doc2.PageCount)
		}
	}
	if len(doc2.Outline) != 1 || doc2.Outline[0].Title != "Page One Heading" {
		t.Fatalf("expected only Page One Heading in outline, got %+v", doc2.Outline)
	}
}

func TestRichDocExtractorDOCXNestedTextboxPreservesOuterParagraph(t *testing.T) {
	docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:r><w:t>Before textbox</w:t></w:r>
      <w:r><w:pict><w:txbxContent><w:p><w:r><w:t>Inside textbox</w:t></w:r></w:p></w:txbxContent></w:pict></w:r>
      <w:r><w:t>After textbox</w:t></w:r>
    </w:p>
  </w:body>
</w:document>`
	raw := buildTestZip(t, map[string]string{
		"word/document.xml": docXML,
	})
	p := filepath.Join(t.TempDir(), "textbox.docx")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ext := NewRichDocExtractor()
	doc, err := SafeExtract(context.Background(), ext, p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract textbox docx: %v", err)
	}
	got := doc.Pages[0].Text
	for _, want := range []string{"Before textbox", "Inside textbox", "After textbox"} {
		if !strings.Contains(got, want) {
			t.Fatalf("textbox docx missing %q: %q", want, got)
		}
	}
}

func TestRichDocExtractorDOCXCarriageReturnPreservesSeparation(t *testing.T) {
	docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
  <w:body>
    <w:p>
      <w:r><w:t>Revenue</w:t><w:cr/><w:t>Forecast</w:t></w:r>
    </w:p>
    <w:p>
      <w:r><w:t>risk</w:t><w:noBreakHyphen/><w:t>adjusted</w:t><w:ptab/><w:t>metric</w:t></w:r>
    </w:p>
  </w:body>
</w:document>`
	p := filepath.Join(t.TempDir(), "cr.docx")
	if err := os.WriteFile(p, buildTestZip(t, map[string]string{"word/document.xml": docXML}), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := SafeExtract(context.Background(), NewRichDocExtractor(), p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract cr docx: %v", err)
	}
	got := doc.Pages[0].Text
	if strings.Contains(got, "RevenueForecast") || strings.Contains(got, "riskadjusted") {
		t.Fatalf("expected <w:cr/> and <w:noBreakHyphen/> to separate words, got: %q", got)
	}
	if !strings.Contains(got, "Revenue\nForecast") {
		t.Fatalf("expected Revenue\\nForecast, got: %q", got)
	}
	if !strings.Contains(got, "risk-adjusted metric") {
		t.Fatalf("expected risk-adjusted metric, got: %q", got)
	}
}

func TestRichDocExtractorOOXMLAlternateContentSelectsSingleBranch(t *testing.T) {
	docXML := `<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"
            xmlns:mc="http://schemas.openxmlformats.org/markup-compatibility/2006"
            xmlns:wps="http://schemas.microsoft.com/office/word/2010/wordprocessingShape">
  <w:body>
    <w:p>
      <w:r>
        <mc:AlternateContent>
          <mc:Choice Requires="wps">
            <w:drawing><wps:txbx><w:txbxContent><w:p><w:r><w:t>Searchable textbox</w:t></w:r></w:p></w:txbxContent></wps:txbx></w:drawing>
          </mc:Choice>
          <mc:Fallback>
            <w:pict><w:txbxContent><w:p><w:r><w:t>Searchable textbox</w:t></w:r></w:p></w:txbxContent></w:pict>
          </mc:Fallback>
        </mc:AlternateContent>
      </w:r>
    </w:p>
    <w:p>
      <w:r>
        <mc:AlternateContent>
          <mc:Fallback>
            <w:pict><w:txbxContent><w:p><w:r><w:t>Fallback only box</w:t></w:r></w:p></w:txbxContent></w:pict>
          </mc:Fallback>
        </mc:AlternateContent>
      </w:r>
    </w:p>
  </w:body>
</w:document>`
	p := filepath.Join(t.TempDir(), "altcontent.docx")
	if err := os.WriteFile(p, buildTestZip(t, map[string]string{"word/document.xml": docXML}), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := SafeExtract(context.Background(), NewRichDocExtractor(), p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract altcontent docx: %v", err)
	}
	got := doc.Pages[0].Text
	if cnt := strings.Count(got, "Searchable textbox"); cnt != 1 {
		t.Fatalf("expected exactly 1 occurrence of Searchable textbox, got %d in %q", cnt, got)
	}
	if cnt := strings.Count(got, "Fallback only box"); cnt != 1 {
		t.Fatalf("expected Fallback only box to be extracted when no Choice exists, got %d in %q", cnt, got)
	}
}

func TestRichDocExtractorHTMLImplicitCellsBudgetAndBlockSeparators(t *testing.T) {
	ext := NewRichDocExtractor()

	// 1. Implicitly closed <td> cells must charge tableBytes and stop cleanly at MaxExtractedBytes.
	var sb strings.Builder
	sb.WriteString("<html><body><table><tr>")
	for i := 0; i < 10000; i++ {
		sb.WriteString("<td>0123456789")
	}
	sb.WriteString("</table></body></html>")
	p1 := filepath.Join(t.TempDir(), "implicit.html")
	if err := os.WriteFile(p1, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	doc1, err := SafeExtract(context.Background(), ext, p1, ExtractOptions{MaxExtractedBytes: 100})
	if err != nil {
		t.Fatalf("Extract implicit cells: %v", err)
	}
	if !doc1.Truncated {
		t.Fatalf("expected Truncated=true on 10000 implicit cells under 100B budget")
	}
	if len(doc1.Pages) == 0 || len(doc1.Pages[0].Text) == 0 || len(doc1.Pages[0].Text) > 100 {
		t.Fatalf("expected non-empty bounded output <= 100B, got len=%d", len(doc1.Pages[0].Text))
	}

	// 2. Adjacent block elements inside table cells must preserve word separation.
	p2 := filepath.Join(t.TempDir(), "cellblocks.html")
	htmlCells := "<html><body><table><tr><td><p>Revenue</p><p>Forecast</p></td><td><div>Alpha</div><div>Beta</div></td></tr></table></body></html>"
	if err := os.WriteFile(p2, []byte(htmlCells), 0o600); err != nil {
		t.Fatal(err)
	}
	doc2, err := SafeExtract(context.Background(), ext, p2, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract cell blocks: %v", err)
	}
	got := doc2.Pages[0].Text
	if !strings.Contains(got, "Revenue Forecast") || !strings.Contains(got, "Alpha Beta") {
		t.Fatalf("expected block boundaries inside cells to separate words, got: %q", got)
	}
	if strings.Contains(got, "RevenueForecast") || strings.Contains(got, "AlphaBeta") {
		t.Fatalf("unexpected concatenated cell words: %q", got)
	}
}

func TestRichDocExtractorHTMLBoundedLongParagraphAndLiteralLessThan(t *testing.T) {
	ext := NewRichDocExtractor()

	// 1. Huge paragraph under tiny 100B budget must stay bounded and fast without buffering megabytes.
	bigPara := "<html><body><p>" + strings.Repeat("a ", 500_000) + "</p></body></html>"
	p1 := filepath.Join(t.TempDir(), "bigpara.html")
	if err := os.WriteFile(p1, []byte(bigPara), 0o600); err != nil {
		t.Fatal(err)
	}
	doc1, err := SafeExtract(context.Background(), ext, p1, ExtractOptions{MaxExtractedBytes: 100})
	if err != nil {
		t.Fatalf("Extract big paragraph: %v", err)
	}
	if !doc1.Truncated {
		t.Fatalf("expected Truncated=true on 1MB paragraph under 100B budget")
	}
	if len(doc1.Pages) == 0 || len(doc1.Pages[0].Text) == 0 || len(doc1.Pages[0].Text) > 100 {
		t.Fatalf("expected non-empty output <= 100B, got len=%d", len(doc1.Pages[0].Text))
	}

	// 2. Literal '<' in prose (e.g. "2 < 3") must be preserved verbatim, not eaten as a tag.
	p2 := filepath.Join(t.TempDir(), "lessthan.html")
	htmlLT := "<html><body><p>For 2 < 3, keep the smaller value. Also x<5 holds.</p></body></html>"
	if err := os.WriteFile(p2, []byte(htmlLT), 0o600); err != nil {
		t.Fatal(err)
	}
	doc2, err := SafeExtract(context.Background(), ext, p2, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract literal <: %v", err)
	}
	if doc2.Truncated {
		t.Fatalf("expected Truncated=false")
	}
	got := doc2.Pages[0].Text
	if !strings.Contains(got, "For 2 < 3, keep the smaller value.") || !strings.Contains(got, "x<5 holds.") {
		t.Fatalf("literal '<' lost or mangled: %q", got)
	}

	// 3. Unicode whitespace (&nbsp;) at inline tag boundaries and <br> inside headings/title/captions.
	p3 := filepath.Join(t.TempDir(), "nbsp_br.html")
	htmlNbsp := "<html><head><title>Doc<br>Title</title></head><body><h1>First<br>Second</h1><p>Hello&nbsp;<b>world</b></p><figure><figcaption>Cap<br>One</figcaption></figure></body></html>"
	if err := os.WriteFile(p3, []byte(htmlNbsp), 0o600); err != nil {
		t.Fatal(err)
	}
	doc3, err := SafeExtract(context.Background(), ext, p3, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract nbsp/br: %v", err)
	}
	if doc3.Title != "Doc Title" {
		t.Fatalf("Title = %q, want %q", doc3.Title, "Doc Title")
	}
	if len(doc3.Outline) == 0 || doc3.Outline[0].Title != "First Second" {
		t.Fatalf("Outline[0] = %+v, want First Second", doc3.Outline)
	}
	got3 := doc3.Pages[0].Text
	if !strings.Contains(got3, "Hello world") || !strings.Contains(got3, "# First Second") || !strings.Contains(got3, "Cap One") {
		t.Fatalf("nbsp or <br> handling broken: %q", got3)
	}

	// 4. Truncated single <h1> or <pre> block and repeated <br> in <pre> must commit bounded prefix.
	p4 := filepath.Join(t.TempDir(), "trunc_h1_pre.html")
	if err := os.WriteFile(p4, []byte("<html><body><h1>"+strings.Repeat("H", 200)+"</h1></body></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc4, err := SafeExtract(context.Background(), ext, p4, ExtractOptions{MaxExtractedBytes: 60})
	if err != nil || !doc4.Truncated || len(doc4.Pages) == 0 || len(doc4.Pages[0].Text) == 0 {
		t.Fatalf("truncated <h1> failed: doc=%+v err=%v", doc4, err)
	}

	p5 := filepath.Join(t.TempDir(), "pre_br.html")
	if err := os.WriteFile(p5, []byte("<html><body><pre>start"+strings.Repeat("<br>", 10000)+"end</pre></body></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc5, err := SafeExtract(context.Background(), ext, p5, ExtractOptions{MaxExtractedBytes: 80})
	if err != nil || !doc5.Truncated || len(doc5.Pages) == 0 || !strings.Contains(doc5.Pages[0].Text, "start") {
		t.Fatalf("repeated <br> in <pre> failed: doc=%+v err=%v", doc5, err)
	}

	// 5. Leading whitespace/entities exceeding raw slice limit must still decode
	// searchable content cleanly without returning ErrEmptyRichDoc or split entities.
	p6 := filepath.Join(t.TempDir(), "leading_ws.html")
	wsHTML := "<html><body><p>" + strings.Repeat(" ", 1000) + strings.Repeat("&nbsp;", 200) + "Searchable &amp; complete</p></body></html>"
	if err := os.WriteFile(p6, []byte(wsHTML), 0o600); err != nil {
		t.Fatal(err)
	}
	doc6, err := SafeExtract(context.Background(), ext, p6, ExtractOptions{MaxExtractedBytes: 100})
	if err != nil {
		t.Fatalf("Extract leading whitespace html: %v", err)
	}
	if doc6.Truncated {
		t.Fatalf("expected Truncated=false when normalized output fits budget, got text=%q", doc6.Pages[0].Text)
	}
	if len(doc6.Pages) == 0 || !strings.Contains(doc6.Pages[0].Text, "Searchable & complete") {
		t.Fatalf("expected Searchable & complete, got: %+v", doc6.Pages)
	}

	// 6. Entity-heavy text sliced at chunk boundary must not leak partial literal entities.
	p7 := filepath.Join(t.TempDir(), "entities_chunk.html")
	entHTML := "<html><body><p>" + strings.Repeat("&amp;x ", 400) + "</p></body></html>"
	if err := os.WriteFile(p7, []byte(entHTML), 0o600); err != nil {
		t.Fatal(err)
	}
	doc7, err := SafeExtract(context.Background(), ext, p7, ExtractOptions{MaxExtractedBytes: 120})
	if err != nil {
		t.Fatalf("Extract entity-heavy html: %v", err)
	}
	if !doc7.Truncated || len(doc7.Pages) == 0 || len(doc7.Pages[0].Text) > 120 {
		t.Fatalf("expected bounded truncated entity output, got doc=%+v", doc7)
	}
	if strings.Contains(doc7.Pages[0].Text, "&am") || strings.Contains(doc7.Pages[0].Text, "amp;") {
		t.Fatalf("partial entity leaked into output: %q", doc7.Pages[0].Text)
	}
}

func TestRichDocExtractorXLSXColumnsBeyondIVPreserved(t *testing.T) {
	sheetXML := `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1">
      <c r="A1" t="inlineStr"><is><t>ColA</t></is></c>
      <c r="IW1" t="inlineStr"><is><t>ColIW</t></is></c>
      <c r="XFD1" t="inlineStr"><is><t>ColXFD</t></is></c>
    </row>
  </sheetData>
</worksheet>`
	wbXML := `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets><sheet name="Wide" sheetId="1" r:id="rId1"/></sheets>
</workbook>`
	relsXML := `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Target="worksheets/sheet1.xml"/>
</Relationships>`
	p := filepath.Join(t.TempDir(), "wide.xlsx")
	raw := buildTestZip(t, map[string]string{
		"xl/workbook.xml":            wbXML,
		"xl/_rels/workbook.xml.rels": relsXML,
		"xl/worksheets/sheet1.xml":   sheetXML,
	})
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := SafeExtract(context.Background(), NewRichDocExtractor(), p, ExtractOptions{})
	if err != nil {
		t.Fatalf("Extract wide xlsx: %v", err)
	}
	if doc.Truncated {
		t.Fatalf("expected Truncated=false on wide 3-cell xlsx")
	}
	got := doc.Pages[0].Text
	for _, want := range []string{"ColA", "ColIW", "ColXFD"} {
		if !strings.Contains(got, want) {
			t.Fatalf("wide xlsx missing %q: %q", want, got)
		}
	}
}

func BenchmarkExtractRichDocs(b *testing.B) {
	dir := b.TempDir()
	fixtures := []struct {
		name string
		ext  string
		data []byte
	}{
		{name: "DOCX", ext: ".docx", data: makeSampleDOCX(b)},
		{name: "XLSX", ext: ".xlsx", data: makeSampleXLSX(b)},
		{name: "PPTX", ext: ".pptx", data: makeSamplePPTX(b)},
		{name: "HTML", ext: ".html", data: makeSampleHTML()},
		{name: "EPUB", ext: ".epub", data: makeSampleEPUB(b)},
	}
	ext := NewRichDocExtractor()
	ctx := context.Background()
	for _, fx := range fixtures {
		p := filepath.Join(dir, "bench"+fx.ext)
		if err := os.WriteFile(p, fx.data, 0o600); err != nil {
			b.Fatal(err)
		}
		b.Run(fx.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(fx.data)))
			for i := 0; i < b.N; i++ {
				doc, err := SafeExtract(ctx, ext, p, ExtractOptions{})
				if err != nil {
					b.Fatalf("Extract %s: %v", fx.name, err)
				}
				if doc == nil || len(doc.Pages) == 0 {
					b.Fatalf("Extract %s returned empty doc", fx.name)
				}
			}
		})
	}
}

func TestExtractXLSXSheets_ColumnAlignmentAndBounds(t *testing.T) {
	raw := buildTestZip(t, map[string]string{
		"xl/workbook.xml": `<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets>
    <sheet name="Metrics" sheetId="1" r:id="rId1"/>
  </sheets>
</workbook>`,
		"xl/_rels/workbook.xml.rels": `<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
</Relationships>`,
		"xl/sharedStrings.xml": `<?xml version="1.0" encoding="UTF-8"?>
<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" count="4" uniqueCount="4">
  <si><t>id</t></si>
  <si><t>note</t></si>
  <si><t>score</t></si>
  <si><t>svc-a</t></si>
</sst>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">
  <sheetData>
    <row r="1">
      <c r="A1" t="s"><v>0</v></c>
      <c r="B1" t="s"><v>1</v></c>
      <c r="C1" t="s"><v>2</v></c>
      <c r="XFD1"><v>ignored_extreme_col</v></c>
    </row>
    <row r="2">
      <c r="A2" t="s"><v>3</v></c>
      <c r="C2"><v>98.5</v></c>
    </row>
  </sheetData>
</worksheet>`,
	})
	p := filepath.Join(t.TempDir(), "aligned.xlsx")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sheets, err := ExtractXLSXSheets(context.Background(), p, 0)
	if err != nil {
		t.Fatalf("ExtractXLSXSheets: %v", err)
	}
	if len(sheets) != 1 || sheets[0].Name != "Metrics" {
		t.Fatalf("unexpected sheets: %+v", sheets)
	}
	rows := sheets[0].Rows
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d: %+v", len(rows), rows)
	}
	if len(rows[0]) != 3 || rows[0][0] != "id" || rows[0][1] != "note" || rows[0][2] != "score" {
		t.Fatalf("unexpected header row: %+v", rows[0])
	}
	if len(rows[1]) != 3 || rows[1][0] != "svc-a" || rows[1][1] != "" || rows[1][2] != "98.5" {
		t.Fatalf("expected middle blank cell preserved for alignment, got %+v", rows[1])
	}
}
