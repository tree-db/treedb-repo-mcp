#!/usr/bin/env python3
"""
Reproducible Mixed-Format Document Retrieval & Footprint Benchmark
==================================================================
Pure-Python (stdlib only) deterministic corpus generator + end-to-end benchmark
harness for treedb-repo-mcp across all 6 rich document formats (.pdf, .docx,
.xlsx, .pptx, .html, .epub) plus .md and .tex cross-references.

Measures:
  1. Cold sync wall time, peak RSS, and TreeDB disk (WAL-excluded & total) vs raw corpus
  2. Unchanged resync wall time & peak RSS
  3. Portable pack (--emit-remote-layout=true): full archive, remote-range meta archive,
     segment count & bytes, and verify-pack integrity
  4. Live MCP (--profile=docs) & CLI retrieval quality (Recall@1, Recall@5, MRR) and
     p50/p95 latency across PDF, DOCX, XLSX, PPTX, HTML, EPUB, figure/table captions,
     exact phrase_search, O(1) get_file_context(outline=true), and doc_graph
     (summary, citations, cited_by, multi-hop path)
  5. Zero-server HTTP Range (--pack http://... --remote-range --profile=docs):
     cold Range requests/bytes/latency, warm repeat (0 Range requests) latency,
     0 full-archive downloads, and 0 local .log/.tca files
  6. Honest local baseline: pure-stdlib Python + SQLite FTS5 on the exact same
     corpus and ranked retrieval queries
"""

from __future__ import annotations

import argparse
import html as html_mod
import http.server
import json
import os
import platform
import re
import shutil
import socketserver
import sqlite3
import statistics
import subprocess
import sys
import tempfile
import threading
import time
import zipfile
from html.parser import HTMLParser
from pathlib import Path
from typing import Any
from xml.sax.saxutils import escape as xml_escape

FIXED_ZIP_DATE = (2026, 1, 15, 12, 0, 0)
FIXED_MTIME = 1768478400  # 2026-01-15T12:00:00Z


# ---------------------------------------------------------------------------
# Deterministic Pure-Python Document Builders (PDF, DOCX, XLSX, PPTX, HTML, EPUB)
# ---------------------------------------------------------------------------

def _pdf_escape(text: str) -> str:
    return text.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)")


def build_pdf_bytes(title: str, author: str, pages: list[list[str]]) -> bytes:
    """Build a valid multi-page PDF-1.4 document with Helvetica text streams."""
    objects: list[bytes] = []

    def add_obj(body: bytes) -> int:
        objects.append(body)
        return len(objects)

    # 1: Catalog, 2: Pages, 3: Font (placeholders updated below)
    catalog_id = add_obj(b"")
    pages_id = add_obj(b"")
    font_id = add_obj(b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
    info_id = add_obj(
        f"<< /Title ({_pdf_escape(title)}) /Author ({_pdf_escape(author)}) >>".encode("latin-1", "replace")
    )

    page_ids: list[int] = []
    for lines in pages:
        stream_lines = ["BT", "/F1 10 Tf", "50 760 Td", "13 TL"]
        first = True
        for raw_line in lines:
            # Wrap long lines so text stays well inside page width
            wrapped = _wrap_line(raw_line, 88)
            for seg in wrapped:
                esc = _pdf_escape(seg)
                if first:
                    stream_lines.append(f"({esc}) Tj")
                    first = False
                else:
                    stream_lines.append(f"T* ({esc}) Tj")
        stream_lines.append("ET")
        stream_data = ("\n".join(stream_lines) + "\n").encode("latin-1", "replace")
        content_id = add_obj(
            f"<< /Length {len(stream_data)} >>\nstream\n".encode("ascii")
            + stream_data
            + b"endstream"
        )
        page_id = add_obj(
            f"<< /Type /Page /Parent {pages_id} 0 R /MediaBox [0 0 612 792] "
            f"/Resources << /Font << /F1 {font_id} 0 R >> >> /Contents {content_id} 0 R >>".encode("ascii")
        )
        page_ids.append(page_id)

    kids = " ".join(f"{pid} 0 R" for pid in page_ids)
    objects[pages_id - 1] = f"<< /Type /Pages /Kids [{kids}] /Count {len(page_ids)} >>".encode("ascii")
    objects[catalog_id - 1] = f"<< /Type /Catalog /Pages {pages_id} 0 R >>".encode("ascii")

    out = bytearray(b"%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
    offsets: list[int] = [0]
    for idx, body in enumerate(objects, start=1):
        offsets.append(len(out))
        out.extend(f"{idx} 0 obj\n".encode("ascii"))
        out.extend(body)
        out.extend(b"\nendobj\n")

    xref_pos = len(out)
    out.extend(f"xref\n0 {len(objects) + 1}\n".encode("ascii"))
    out.extend(b"0000000000 65535 f \n")
    for off in offsets[1:]:
        out.extend(f"{off:010d} 00000 n \n".encode("ascii"))
    out.extend(
        f"trailer\n<< /Size {len(objects) + 1} /Root {catalog_id} 0 R /Info {info_id} 0 R >>\n"
        f"startxref\n{xref_pos}\n%%EOF\n".encode("ascii")
    )
    return bytes(out)


def _wrap_line(line: str, width: int) -> list[str]:
    if len(line) <= width:
        return [line]
    words = line.split(" ")
    out: list[str] = []
    cur: list[str] = []
    cur_len = 0
    for w in words:
        add = len(w) + (1 if cur else 0)
        if cur and cur_len + add > width:
            out.append(" ".join(cur))
            cur = [w]
            cur_len = len(w)
        else:
            cur.append(w)
            cur_len += add
    if cur:
        out.append(" ".join(cur))
    return out


def _write_deterministic_zip(path: Path, entries: list[tuple[str, bytes, int]]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(path, "w") as zf:
        for name, data, compress_type in entries:
            zi = zipfile.ZipInfo(filename=name, date_time=FIXED_ZIP_DATE)
            zi.compress_type = compress_type
            zi.external_attr = 0o644 << 16
            zf.writestr(zi, data)
    os.utime(path, (FIXED_MTIME, FIXED_MTIME))


def _ooxml_core_xml(title: str, author: str) -> bytes:
    return (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<cp:coreProperties xmlns:cp="http://schemas.openxmlformats.org/package/2006/metadata/core-properties" '
        'xmlns:dc="http://purl.org/dc/elements/1.1/">\n'
        f"  <dc:title>{xml_escape(title)}</dc:title>\n"
        f"  <dc:creator>{xml_escape(author)}</dc:creator>\n"
        "</cp:coreProperties>\n"
    ).encode("utf-8")


def write_docx(
    path: Path,
    title: str,
    author: str,
    sections: list[dict[str, Any]],
) -> None:
    """Write a valid multi-section OOXML .docx archive."""
    body_parts: list[str] = []
    for idx, sec in enumerate(sections):
        if idx > 0:
            body_parts.append('<w:p><w:r><w:br w:type="page"/></w:r></w:p>')
        heading = sec["heading"]
        body_parts.append(
            f'<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr>'
            f'<w:r><w:t>{xml_escape(heading)}</w:t></w:r></w:p>'
        )
        for para in sec.get("paragraphs", []):
            body_parts.append(f"<w:p><w:r><w:t>{xml_escape(para)}</w:t></w:r></w:p>")
        if sec.get("table"):
            rows_xml: list[str] = []
            for row in sec["table"]:
                cells_xml = "".join(
                    f"<w:tc><w:p><w:r><w:t>{xml_escape(str(cell))}</w:t></w:r></w:p></w:tc>"
                    for cell in row
                )
                rows_xml.append(f"<w:tr>{cells_xml}</w:tr>")
            body_parts.append(f"<w:tbl>{''.join(rows_xml)}</w:tbl>")

    document_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">\n'
        f"  <w:body>{''.join(body_parts)}</w:body>\n"
        "</w:document>\n"
    ).encode("utf-8")

    content_types = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">\n'
        '  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>\n'
        '  <Default Extension="xml" ContentType="application/xml"/>\n'
        '  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>\n'
        '  <Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>\n'
        "</Types>\n"
    ).encode("utf-8")

    rels = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>\n'
        '  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>\n'
        "</Relationships>\n"
    ).encode("utf-8")

    _write_deterministic_zip(
        path,
        [
            ("[Content_Types].xml", content_types, zipfile.ZIP_DEFLATED),
            ("_rels/.rels", rels, zipfile.ZIP_DEFLATED),
            ("docProps/core.xml", _ooxml_core_xml(title, author), zipfile.ZIP_DEFLATED),
            ("word/document.xml", document_xml, zipfile.ZIP_DEFLATED),
        ],
    )


def _col_letter(col_idx: int) -> str:
    out = ""
    n = col_idx + 1
    while n > 0:
        n, rem = divmod(n - 1, 26)
        out = chr(ord("A") + rem) + out
    return out


def write_xlsx(
    path: Path,
    title: str,
    author: str,
    sheets: list[tuple[str, list[list[Any]]]],
) -> None:
    """Write a valid multi-sheet OOXML .xlsx archive."""
    shared_strings: list[str] = []
    ss_index: dict[str, int] = {}

    def intern(s: str) -> int:
        if s not in ss_index:
            ss_index[s] = len(shared_strings)
            shared_strings.append(s)
        return ss_index[s]

    entries: list[tuple[str, bytes, int]] = []
    wb_sheets_xml: list[str] = []
    wb_rels_xml: list[str] = []
    ct_overrides: list[str] = []

    for s_idx, (sheet_name, rows) in enumerate(sheets, start=1):
        wb_sheets_xml.append(
            f'    <sheet name="{xml_escape(sheet_name)}" sheetId="{s_idx}" r:id="rId{s_idx}"/>'
        )
        wb_rels_xml.append(
            f'  <Relationship Id="rId{s_idx}" '
            'Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" '
            f'Target="worksheets/sheet{s_idx}.xml"/>'
        )
        ct_overrides.append(
            f'  <Override PartName="/xl/worksheets/sheet{s_idx}.xml" '
            'ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
        )
        row_xml_parts: list[str] = []
        for r_idx, row in enumerate(rows, start=1):
            cell_parts: list[str] = []
            for c_idx, val in enumerate(row):
                ref = f"{_col_letter(c_idx)}{r_idx}"
                if isinstance(val, (int, float)):
                    cell_parts.append(f'<c r="{ref}"><v>{val}</v></c>')
                else:
                    si = intern(str(val))
                    cell_parts.append(f'<c r="{ref}" t="s"><v>{si}</v></c>')
            row_xml_parts.append(f'<row r="{r_idx}">{"".join(cell_parts)}</row>')
        sheet_xml = (
            '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
            '<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">\n'
            f"  <sheetData>{''.join(row_xml_parts)}</sheetData>\n"
            "</worksheet>\n"
        ).encode("utf-8")
        entries.append((f"xl/worksheets/sheet{s_idx}.xml", sheet_xml, zipfile.ZIP_DEFLATED))

    sst_items = "".join(f"<si><t>{xml_escape(s)}</t></si>" for s in shared_strings)
    ss_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        f'<sst xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
        f'count="{len(shared_strings)}" uniqueCount="{len(shared_strings)}">'
        f"{sst_items}</sst>\n"
    ).encode("utf-8")

    wb_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
        'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">\n'
        "  <sheets>\n"
        + "\n".join(wb_sheets_xml)
        + "\n  </sheets>\n</workbook>\n"
    ).encode("utf-8")

    wb_rels = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        + "\n".join(wb_rels_xml)
        + f'\n  <Relationship Id="rId{len(sheets) + 1}" '
        'Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/sharedStrings" '
        'Target="sharedStrings.xml"/>\n'
        "</Relationships>\n"
    ).encode("utf-8")

    content_types = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">\n'
        '  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>\n'
        '  <Default Extension="xml" ContentType="application/xml"/>\n'
        '  <Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>\n'
        '  <Override PartName="/xl/sharedStrings.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sharedStrings+xml"/>\n'
        '  <Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>\n'
        + "\n".join(ct_overrides)
        + "\n</Types>\n"
    ).encode("utf-8")

    rels = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>\n'
        '  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>\n'
        "</Relationships>\n"
    ).encode("utf-8")

    full_entries = [
        ("[Content_Types].xml", content_types, zipfile.ZIP_DEFLATED),
        ("_rels/.rels", rels, zipfile.ZIP_DEFLATED),
        ("docProps/core.xml", _ooxml_core_xml(title, author), zipfile.ZIP_DEFLATED),
        ("xl/workbook.xml", wb_xml, zipfile.ZIP_DEFLATED),
        ("xl/_rels/workbook.xml.rels", wb_rels, zipfile.ZIP_DEFLATED),
        ("xl/sharedStrings.xml", ss_xml, zipfile.ZIP_DEFLATED),
    ] + entries
    _write_deterministic_zip(path, full_entries)


def write_pptx(
    path: Path,
    title: str,
    author: str,
    slides: list[dict[str, Any]],
) -> None:
    """Write a valid multi-slide OOXML .pptx archive with speaker notes."""
    sld_ids: list[str] = []
    pres_rels: list[str] = []
    ct_overrides: list[str] = []
    slide_entries: list[tuple[str, bytes, int]] = []

    for idx, sl in enumerate(slides, start=1):
        sld_ids.append(f'    <p:sldId id="{255 + idx}" r:id="rId{idx}"/>')
        pres_rels.append(
            f'  <Relationship Id="rId{idx}" '
            'Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" '
            f'Target="slides/slide{idx}.xml"/>'
        )
        ct_overrides.append(
            f'  <Override PartName="/ppt/slides/slide{idx}.xml" '
            'ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>'
        )

        bullet_xml = "".join(
            f"<a:p><a:r><a:t>{xml_escape(b)}</a:t></a:r></a:p>"
            for b in sl.get("bullets", [])
        )
        slide_xml = (
            '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
            '<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
            'xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">\n'
            "  <p:cSld><p:spTree>\n"
            '    <p:sp><p:nvSpPr><p:cNvPr id="2" name="Title"/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>'
            f'<p:txBody><a:p><a:r><a:t>{xml_escape(sl["title"])}</a:t></a:r></a:p></p:txBody></p:sp>\n'
            '    <p:sp><p:nvSpPr><p:cNvPr id="3" name="Content"/><p:nvPr><p:ph type="body"/></p:nvPr></p:nvSpPr>'
            f"<p:txBody>{bullet_xml}</p:txBody></p:sp>\n"
            "  </p:spTree></p:cSld>\n</p:sld>\n"
        ).encode("utf-8")
        slide_entries.append((f"ppt/slides/slide{idx}.xml", slide_xml, zipfile.ZIP_DEFLATED))

        if sl.get("notes"):
            ct_overrides.append(
                f'  <Override PartName="/ppt/notesSlides/notesSlide{idx}.xml" '
                'ContentType="application/vnd.openxmlformats-officedocument.presentationml.notesSlide+xml"/>'
            )
            slide_rels = (
                '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
                '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
                f'  <Relationship Id="rId1" '
                'Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" '
                f'Target="../notesSlides/notesSlide{idx}.xml"/>\n'
                "</Relationships>\n"
            ).encode("utf-8")
            notes_xml = (
                '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
                '<p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
                'xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">\n'
                "  <p:cSld><p:spTree><p:sp><p:txBody>"
                f'<a:p><a:r><a:t>{xml_escape(sl["notes"])}</a:t></a:r></a:p>'
                "</p:txBody></p:sp></p:spTree></p:cSld>\n</p:notes>\n"
            ).encode("utf-8")
            slide_entries.append((f"ppt/slides/_rels/slide{idx}.xml.rels", slide_rels, zipfile.ZIP_DEFLATED))
            slide_entries.append((f"ppt/notesSlides/notesSlide{idx}.xml", notes_xml, zipfile.ZIP_DEFLATED))

    pres_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" '
        'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">\n'
        "  <p:sldIdLst>\n" + "\n".join(sld_ids) + "\n  </p:sldIdLst>\n</p:presentation>\n"
    ).encode("utf-8")

    pres_rels_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        + "\n".join(pres_rels)
        + "\n</Relationships>\n"
    ).encode("utf-8")

    content_types = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">\n'
        '  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>\n'
        '  <Default Extension="xml" ContentType="application/xml"/>\n'
        '  <Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/>\n'
        '  <Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/>\n'
        + "\n".join(ct_overrides)
        + "\n</Types>\n"
    ).encode("utf-8")

    rels = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">\n'
        '  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="ppt/presentation.xml"/>\n'
        '  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties" Target="docProps/core.xml"/>\n'
        "</Relationships>\n"
    ).encode("utf-8")

    full_entries = [
        ("[Content_Types].xml", content_types, zipfile.ZIP_DEFLATED),
        ("_rels/.rels", rels, zipfile.ZIP_DEFLATED),
        ("docProps/core.xml", _ooxml_core_xml(title, author), zipfile.ZIP_DEFLATED),
        ("ppt/presentation.xml", pres_xml, zipfile.ZIP_DEFLATED),
        ("ppt/_rels/presentation.xml.rels", pres_rels_xml, zipfile.ZIP_DEFLATED),
    ] + slide_entries
    _write_deterministic_zip(path, full_entries)


def write_epub(
    path: Path,
    title: str,
    author: str,
    chapters: list[dict[str, Any]],
) -> None:
    """Write a valid EPUB 3 archive with Dublin Core metadata and XHTML chapters."""
    container_xml = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">\n'
        '  <rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles>\n'
        "</container>\n"
    ).encode("utf-8")

    manifest_items = ['    <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>']
    spine_items: list[str] = []
    nav_links: list[str] = []
    chapter_entries: list[tuple[str, bytes, int]] = []

    for idx, ch in enumerate(chapters, start=1):
        href = f"chap{idx}.xhtml"
        manifest_items.append(f'    <item id="c{idx}" href="{href}" media-type="application/xhtml+xml"/>')
        spine_items.append(f'    <itemref idref="c{idx}"/>')
        nav_links.append(f'      <li><a href="{href}">{xml_escape(ch["title"])}</a></li>')

        body_parts = [f"<h1>{xml_escape(ch['title'])}</h1>"]
        for para in ch.get("paragraphs", []):
            body_parts.append(f"<p>{xml_escape(para)}</p>")
        if ch.get("figure_caption"):
            body_parts.append(
                f"<figure><figcaption>{xml_escape(ch['figure_caption'])}</figcaption></figure>"
            )
        if ch.get("table_caption") and ch.get("table_rows"):
            rows_html = []
            for r_i, row in enumerate(ch["table_rows"]):
                tag = "th" if r_i == 0 else "td"
                cells = "".join(f"<{tag}>{xml_escape(str(c))}</{tag}>" for c in row)
                rows_html.append(f"<tr>{cells}</tr>")
            body_parts.append(
                f"<table><caption>{xml_escape(ch['table_caption'])}</caption>"
                f"{''.join(rows_html)}</table>"
            )

        chap_xhtml = (
            '<?xml version="1.0" encoding="UTF-8"?>\n'
            '<html xmlns="http://www.w3.org/1999/xhtml">\n'
            f"<head><title>{xml_escape(ch['title'])}</title></head>\n"
            f"<body>\n{''.join(body_parts)}\n</body>\n</html>\n"
        ).encode("utf-8")
        chapter_entries.append((f"OEBPS/{href}", chap_xhtml, zipfile.ZIP_DEFLATED))

    opf_xml = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="uid">\n'
        '  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">\n'
        f"    <dc:identifier id=\"uid\">urn:uuid:treedb-bench-{path.stem}</dc:identifier>\n"
        f"    <dc:title>{xml_escape(title)}</dc:title>\n"
        f"    <dc:creator>{xml_escape(author)}</dc:creator>\n"
        "    <dc:language>en</dc:language>\n"
        "  </metadata>\n"
        "  <manifest>\n" + "\n".join(manifest_items) + "\n  </manifest>\n"
        "  <spine>\n" + "\n".join(spine_items) + "\n  </spine>\n"
        "</package>\n"
    ).encode("utf-8")

    nav_xhtml = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">\n'
        f"<head><title>{xml_escape(title)}</title></head>\n"
        '<body><nav epub:type="toc"><ol>\n'
        + "\n".join(nav_links)
        + "\n</ol></nav></body>\n</html>\n"
    ).encode("utf-8")

    entries = [
        ("mimetype", b"application/epub+zip", zipfile.ZIP_STORED),
        ("META-INF/container.xml", container_xml, zipfile.ZIP_DEFLATED),
        ("OEBPS/content.opf", opf_xml, zipfile.ZIP_DEFLATED),
        ("OEBPS/nav.xhtml", nav_xhtml, zipfile.ZIP_DEFLATED),
    ] + chapter_entries
    _write_deterministic_zip(path, entries)


def write_text_file(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    os.utime(path, (FIXED_MTIME, FIXED_MTIME))


def write_bytes_file(path: Path, data: bytes) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    os.utime(path, (FIXED_MTIME, FIXED_MTIME))


# ---------------------------------------------------------------------------
# Deterministic Mixed-Format Corpus Generator (22 documents, ~102 units)
# ---------------------------------------------------------------------------

def _filler_paragraphs(topic: str, seed_idx: int, count: int = 3) -> list[str]:
    templates = [
        (
            "Operational measurements for {topic} (series {s}) demonstrate predictable "
            "tail-latency envelopes under mixed read-write workloads, with bounded page "
            "cache residency and deterministic checkpoint intervals across NVMe namespaces."
        ),
        (
            "During endurance validation of {topic} (batch {s}), background compaction "
            "workers maintained steady I/O budgets while preserving snapshot isolation "
            "for concurrent analytical scans and point-in-time verification probes."
        ),
        (
            "Cross-region replication audits for {topic} (profile {s}) verified checksum "
            "integrity on every immutable segment, confirming zero silent corruption "
            "and sub-millisecond metadata lookup after cold restarts."
        ),
        (
            "Capacity planners evaluating {topic} (run {s}) observed linear scaling in "
            "read throughput across independent shards when hot index pages remained "
            "pinned in page cache and cold payloads streamed on demand."
        ),
    ]
    return [templates[(seed_idx + i) % len(templates)].format(topic=topic, s=seed_idx + i + 1) for i in range(count)]


def generate_corpus(corpus_dir: Path) -> dict[str, Any]:
    """Generate a deterministic 22-document mixed-format corpus spanning 8 formats."""
    if corpus_dir.exists():
        shutil.rmtree(corpus_dir)
    corpus_dir.mkdir(parents=True, exist_ok=True)

    counts_by_ext: dict[str, int] = {}
    units_by_ext: dict[str, int] = {}

    def record(ext: str, units: int) -> None:
        counts_by_ext[ext] = counts_by_ext.get(ext, 0) + 1
        units_by_ext[ext] = units_by_ext.get(ext, 0) + units

    # --- 1. PDFs (4 files, 28 pages) ---
    pdf1_pages = [
        [
            "arXiv:2401.10412v1 [cs.DB] 15 Jan 2026",
            "Copy-On-Write B-Tree Compaction and Value-Log Separation in Modern Storage Engines",
            "Elena Rostova, Marcus Chen, Priya Nair",
            "1. Introduction",
            "Modern embedded storage engines balance random write amplification against point-lookup latency.",
            "We analyze deterministic shadow-page checkpoint commits combined with an append-only value log.",
            "Our design builds on HTTP caching semantics in RFC 9110 and structured telemetry framing.",
            *_filler_paragraphs("copy-on-write B-tree storage", 1, 2),
        ],
        [
            "2. Copy-On-Write Compaction Depth and Write Amplification",
            "In a copy-on-write B-tree, every modified leaf page triggers path-copying up to the root node.",
            "Controlling compaction depth reduces write amplification on leaf pages by up to 4.2x compared to naive",
            "in-place updates, while keeping deterministic shadow-page checkpoint commits atomic across power loss.",
            "Telemetry traces follow doi:10.1145/3589201.3589214.",
            "Figure 1: Write-amplification vs compaction depth across 4 KiB and 16 KiB leaf pages.",
            *_filler_paragraphs("leaf-page write amplification", 3, 3),
        ],
        [
            "3. Empirical Compaction Latency Percentiles",
            "We evaluate B-tree and LSM layouts under 80/20 mixed zipfian key distributions on NVMe drives.",
            "Table 1: Compaction latency percentiles across B-tree and LSM layouts (p50, p95, p99 in ms).",
            "Layout | p50 (ms) | p95 (ms) | p99 (ms) | Write Amp",
            "COW-BTree-VLog | 0.42 | 1.18 | 2.35 | 1.8x",
            "Tiered-LSM | 0.68 | 3.90 | 14.20 | 4.6x",
            "Leveled-LSM | 0.54 | 2.75 | 9.80 | 7.1x",
            *_filler_paragraphs("compaction latency evaluation", 6, 2),
        ],
        [
            "4. Value-Log Garbage Collection and Reachability",
            "Persistent value-log segments store large payloads outside the B-tree leaf pages to keep fanout high.",
            "Garbage collection scans live value pointers and rewrites sparse segments without blocking readers.",
            "See docs/rfc9110_http_caching.pdf for byte-range delivery of immutable value-log segments.",
            *_filler_paragraphs("value-log reachability GC", 9, 3),
        ],
        [
            "5. Prefix Compression on Leaf Pages",
            "Front-coding sorted keys inside 4 KiB leaf pages increases key density by 2.4x on hierarchical paths.",
            *_filler_paragraphs("leaf-page prefix compression", 12, 3),
        ],
        [
            "6. Crash Recovery and Checkpoint Durability",
            "Checkpoints flush dirty B-tree roots atomically via dual superblock alternation and fsync barriers.",
            *_filler_paragraphs("checkpoint durability", 15, 3),
        ],
        [
            "7. Related Work and Production Deployments",
            "We compare shadow-paged engines with log-structured merge trees across cloud object storage tiers.",
            *_filler_paragraphs("storage engine comparison", 18, 3),
        ],
        [
            "8. References",
            "[1] Fielding, R. et al. HTTP Semantics. RFC 9110, June 2022.",
            "[2] K. Okafor et al. Adaptive Telemetry Framing. doi:10.1145/3589201.3589214.",
            *_filler_paragraphs("storage bibliography", 21, 1),
        ],
    ]
    write_bytes_file(
        corpus_dir / "papers/arxiv_2401_10412_storage_engine.pdf",
        build_pdf_bytes(
            "Copy-On-Write B-Tree Compaction and Value-Log Separation",
            "Elena Rostova et al.",
            pdf1_pages,
        ),
    )
    record(".pdf", len(pdf1_pages))

    pdf2_pages = [
        [
            "arXiv:2405.08821v1 [cs.IR] 10 Feb 2026",
            "Hybrid Lexical and Vector Retrieval with Small-to-Big Chunking on Technical Corpora",
            "David Lin, Sofia Alvarez, Hannah Cho",
            "1. Introduction",
            "Technical document retrieval requires exact identifier matching alongside semantic recall.",
            "We build on the embedded storage engine architecture of arXiv:2401.10412 and telemetry traces from doi:10.1145/3589201.3589214.",
            *_filler_paragraphs("hybrid retrieval architecture", 25, 2),
        ],
        [
            "2. Small-to-Big Document Chunking",
            "Segmenting long PDFs into 1500-rune overlapping passages preserves fine-grained page citations.",
            *_filler_paragraphs("small-to-big chunking", 28, 3),
        ],
        [
            "3. Reciprocal Rank Fusion Across Lexical and Dense Retrievers",
            "Reciprocal rank fusion (RRF) merges BM25F lexical rankings with dense cosine similarity lists.",
            "Small-to-big chunking on technical corpora improves Recall@5 by 11.4 percentage points over fixed windows.",
            "Figure 2: Reciprocal rank fusion recall curve across chunk sizes from 800 to 3000 runes.",
            *_filler_paragraphs("reciprocal rank fusion", 31, 3),
        ],
        [
            "4. Benchmark Results on Technical Corpora",
            "Table 2: BM25 and hybrid MRR comparison on technical corpora across 5 document domains.",
            "Retriever | Recall@1 | Recall@5 | MRR@10 | p50 (ms)",
            "BM25-Only | 0.842 | 0.931 | 0.878 | 1.9",
            "Hybrid-RRF | 0.943 | 0.985 | 0.961 | 4.8",
            *_filler_paragraphs("hybrid MRR benchmarks", 34, 3),
        ],
        [
            "5. Bibliography Down-Weighting and Caption Anchoring",
            "Applying a 0.70 penalty to reference-section chunks eliminates 90% of bibliography collisions.",
            *_filler_paragraphs("bibliography down-weighting", 37, 3),
        ],
        [
            "6. Citation Graph Resolution",
            "Extracting canonical arXiv, DOI, and RFC identifiers enables bounded BFS traversal at query time.",
            *_filler_paragraphs("citation graph traversal", 40, 3),
        ],
        [
            "7. Operational Latency and Footprint",
            "Keeping index structures in a single embedded B-tree avoids external vector database daemons.",
            *_filler_paragraphs("embedded retrieval footprint", 43, 3),
        ],
        [
            "8. References",
            "[1] E. Rostova et al. Copy-On-Write B-Tree Compaction. arXiv:2401.10412.",
            "[2] K. Okafor et al. Adaptive Telemetry Framing. doi:10.1145/3589201.3589214.",
            *_filler_paragraphs("retrieval references", 46, 1),
        ],
    ]
    write_bytes_file(
        corpus_dir / "papers/arxiv_2405_08821_hybrid_retrieval.pdf",
        build_pdf_bytes(
            "Hybrid Lexical and Vector Retrieval with Small-to-Big Chunking",
            "David Lin et al.",
            pdf2_pages,
        ),
    )
    record(".pdf", len(pdf2_pages))

    pdf3_pages = [
        [
            "DOI: 10.1145/3589201.3589214",
            "Adaptive Telemetry Backpressure and Ring-Buffer Watermark Control",
            "Kwame Okafor, Mei-Ling Zhou",
            "1. Overview",
            "High-throughput observability agents drop spans when downstream collectors stall.",
            "This paper references HTTP transport semantics in RFC 9110 and storage buffering in arXiv:2401.10412.",
            *_filler_paragraphs("adaptive telemetry framing", 50, 2),
        ],
        [
            "2. Ring-Buffer Watermark State Machine",
            "Adaptive telemetry backpressure monitors ring-buffer watermark levels to shed low-priority debug events",
            "before critical error spans experience packet loss during collector failover.",
            "Figure 3: Adaptive telemetry backpressure state machine with hysteresis thresholds.",
            *_filler_paragraphs("ring-buffer backpressure", 53, 3),
        ],
        [
            "3. Watermark Thresholds and Packet Loss Measurements",
            "Table 3: Packet loss vs ring-buffer watermark thresholds under 120k events/sec burst load.",
            "High Watermark | Low Watermark | Error Span Loss | Debug Shed Rate",
            "75% | 50% | 0.00% | 18.4%",
            "90% | 80% | 1.42% | 6.1%",
            *_filler_paragraphs("packet loss evaluation", 56, 3),
        ],
        [
            "4. Lock-Free Producer Consumers",
            "Cache-line padded atomic head and tail indices eliminate false sharing across 32 worker cores.",
            *_filler_paragraphs("lock-free ring buffers", 59, 3),
        ],
        [
            "5. Production Deployment Lessons",
            "Staged rollouts confirmed zero collector OOM kills across three regional failover drills.",
            *_filler_paragraphs("telemetry rollout lessons", 62, 3),
        ],
        [
            "6. References",
            "[1] Fielding, R. HTTP Semantics. RFC 9110.",
            "[2] E. Rostova et al. Copy-On-Write B-Tree Compaction. arXiv:2401.10412.",
        ],
    ]
    write_bytes_file(
        corpus_dir / "papers/doi_telemetry_protocol.pdf",
        build_pdf_bytes(
            "Adaptive Telemetry Backpressure and Ring-Buffer Watermark Control",
            "Kwame Okafor, Mei-Ling Zhou",
            pdf3_pages,
        ),
    )
    record(".pdf", len(pdf3_pages))

    pdf4_pages = [
        [
            "Request for Comments: 9110",
            "HTTP Semantics: Conditional Caching and Byte-Range Partial Content",
            "R. Fielding, M. Nottingham, J. Reschke",
            "1. Introduction",
            "This specification defines HTTP semantics including caching validators and partial content delivery.",
            "Transport security relies on TLS 1.3 as specified in RFC 8446.",
            *_filler_paragraphs("HTTP semantics overview", 65, 2),
        ],
        [
            "2. Partial Content 206 and Byte-Range Requests",
            "Clients request aligned byte ranges using the Range header; servers reply with 206 Partial Content",
            "and a Content-Range header bounding the exact octet span. The If-Range conditional validator ensures",
            "byte-range slices match the current entity tag before coalescing partial blocks.",
            "Figure 4: HTTP Range conditional validation flow with If-Range and ETag matching.",
            *_filler_paragraphs("byte-range partial content", 68, 3),
        ],
        [
            "3. Cache-Control Directives and Status Codes",
            "Table 4: Cache-Control directives and partial-content status codes for CDN edge proxies.",
            "Directive | Status | Semantics",
            "immutable | 200/206 | Prevents redundant revalidation on content-addressed segments",
            "max-age=86400 | 206 | Permits shared edge caching of aligned byte blocks",
            *_filler_paragraphs("cache-control directives", 71, 3),
        ],
        [
            "4. Coalescing Concurrent Range Requests",
            "Origin shields coalesce overlapping Range requests into aligned 128 KiB upstream fetches.",
            *_filler_paragraphs("range request coalescing", 74, 3),
        ],
        [
            "5. Security Considerations",
            "Servers must bound multipart byte-range responses to prevent amplification denial-of-service.",
            *_filler_paragraphs("HTTP range security", 77, 3),
        ],
        [
            "6. Normative References",
            "[RFC8446] Rescorla, E. The Transport Layer Security (TLS) Protocol Version 1.3. RFC 8446.",
        ],
    ]
    write_bytes_file(
        corpus_dir / "docs/rfc9110_http_caching.pdf",
        build_pdf_bytes(
            "RFC 9110: HTTP Semantics and Partial Content",
            "Fielding, Nottingham, Reschke",
            pdf4_pages,
        ),
    )
    record(".pdf", len(pdf4_pages))

    # --- 2. DOCX (3 files, 18 sections/pages) ---
    write_docx(
        corpus_dir / "reports/q3_storage_audit.docx",
        "Q3 Regional NVMe Storage Performance Audit",
        "Platform Reliability Team",
        [
            {
                "heading": "1. Executive Summary",
                "paragraphs": [
                    "This Q3 audit evaluates regional NVMe IOPS and p99 tail latency across production storage clusters.",
                    "HTTP object-tier caching aligns with RFC 9110 and capacity projections are tracked in spreadsheets/cluster_capacity_2026.xlsx.",
                ] + _filler_paragraphs("regional NVMe audit", 80, 2),
            },
            {
                "heading": "2. Regional NVMe IOPS and Queue Depth Findings",
                "paragraphs": [
                    "Regional NVMe IOPS tail latency audit findings show that capping storage queue depth at 64",
                    "cuts p99 read latency by 38% while sustaining 410k random 4 KiB reads per node (see arXiv:2401.10412).",
                    "Table 5: Regional NVMe IOPS and p99 tail latency audit across us-east, eu-central, and ap-south.",
                ],
                "table": [
                    ["Region", "Queue Depth", "Random IOPS", "p99 Latency (ms)"],
                    ["us-east-1", "64", "412000", "1.45"],
                    ["eu-central-1", "64", "398000", "1.62"],
                    ["ap-south-1", "96", "371000", "2.84"],
                ],
            },
            {
                "heading": "3. Compaction Headroom and Wear Leveling",
                "paragraphs": _filler_paragraphs("NVMe wear leveling", 83, 3),
            },
            {
                "heading": "4. Snapshot Replication Overhead",
                "paragraphs": _filler_paragraphs("snapshot replication", 86, 3),
            },
            {
                "heading": "5. Remediation Action Items",
                "paragraphs": _filler_paragraphs("storage audit remediation", 89, 3),
            },
            {
                "heading": "6. Sign-Off and Next Review",
                "paragraphs": _filler_paragraphs("audit sign-off", 92, 2),
            },
        ],
    )
    record(".docx", 6)

    write_docx(
        corpus_dir / "reports/incident_postmortem_407.docx",
        "Incident 407 Postmortem: Telemetry Ring-Buffer Saturation",
        "Incident Response Group",
        [
            {
                "heading": "1. Incident Summary",
                "paragraphs": [
                    "Incident 407 occurred during a planned regional failover when telemetry ring-buffer saturation",
                    "delayed alert delivery for 4 minutes. Root-cause analysis follows doi:10.1145/3589201.3589214.",
                    "Related edge proxy changes are documented in decks/edge_cache_rollout.pptx.",
                ] + _filler_paragraphs("incident 407 overview", 95, 2),
            },
            {
                "heading": "2. Failover Mitigation Timeline",
                "paragraphs": [
                    "Failover ring-buffer saturation incident 407 mitigation timeline: operators lowered the high",
                    "watermark from 92% to 75%, restoring zero error-span loss within 90 seconds.",
                    "Figure 5: Timeline of ring-buffer saturation during failover and automated shedding recovery.",
                ] + _filler_paragraphs("incident 407 timeline", 98, 2),
            },
            {
                "heading": "3. Root Cause Analysis",
                "paragraphs": _filler_paragraphs("ring-buffer root cause", 101, 3),
            },
            {
                "heading": "4. Customer Impact Assessment",
                "paragraphs": _filler_paragraphs("incident impact", 104, 3),
            },
            {
                "heading": "5. Preventive Guardrails",
                "paragraphs": _filler_paragraphs("preventive guardrails", 107, 3),
            },
            {
                "heading": "6. Verification Drills",
                "paragraphs": _filler_paragraphs("failover verification", 110, 2),
            },
        ],
    )
    record(".docx", 6)

    write_docx(
        corpus_dir / "reports/security_hardening_policy.docx",
        "Zero-Trust mTLS Security Hardening Policy",
        "Security Architecture Office",
        [
            {
                "heading": "1. Scope and Principles",
                "paragraphs": [
                    "All service-to-service RPC traffic requires zero-trust mTLS with hardware-attested ephemeral workload certificates.",
                    "HTTP proxy boundaries must enforce RFC 9110 strict header validation and follow web/deployment_runbook.html.",
                ] + _filler_paragraphs("zero-trust policy", 113, 2),
            },
            {
                "heading": "2. Certificate Rotation Intervals and HSM Controls",
                "paragraphs": [
                    "Zero-trust mTLS certificate rotation intervals are anchored in a FIPS 140-3 hardware security module",
                    "issuing 4-hour leaf certificates with automatic 60-minute overlap windows.",
                    "Table 6: Zero-trust mTLS certificate rotation intervals by workload trust tier.",
                ],
                "table": [
                    ["Trust Tier", "Leaf TTL", "Rotation Window", "Key Store"],
                    ["Control Plane", "4 hours", "60 minutes", "Hardware Security Module"],
                    ["Data Plane", "12 hours", "2 hours", "TPM 2.0 Sealed"],
                    ["Batch Workers", "24 hours", "4 hours", "Workload Identity SPIFFE"],
                ],
            },
            {
                "heading": "3. Revocation and Emergency Break-Glass",
                "paragraphs": _filler_paragraphs("certificate revocation", 116, 3),
            },
            {
                "heading": "4. Audit Logging Requirements",
                "paragraphs": _filler_paragraphs("security audit logging", 119, 3),
            },
            {
                "heading": "5. Supply Chain Attestation",
                "paragraphs": _filler_paragraphs("artifact attestation", 122, 3),
            },
            {
                "heading": "6. Annual Review Cadence",
                "paragraphs": _filler_paragraphs("policy governance", 125, 2),
            },
        ],
    )
    record(".docx", 6)

    # --- 3. XLSX (3 files, 12 sheets) ---
    write_xlsx(
        corpus_dir / "spreadsheets/cluster_capacity_2026.xlsx",
        "2026 Storage Cluster Capacity Model",
        "Capacity Engineering",
        [
            (
                "Summary",
                [
                    ["cluster_id", "region", "quorum_headroom_tb", "nvme_endurance_dwpd", "cold_tier_zstd_ratio"],
                    ["prod-east-a", "us-east-1", 142.5, 3.0, 2.85],
                    ["prod-eu-b", "eu-central-1", 118.0, 3.0, 2.74],
                    ["prod-ap-c", "ap-south-1", 96.4, 2.5, 2.68],
                ],
            ),
            (
                "StorageNodes",
                [
                    ["node_sku", "nvme_drives", "usable_tb", "memory_gib", "notes"],
                    ["i4i.8xlarge", 4, 15.0, 256, "Primary COW B-tree shard referencing arXiv:2401.10412"],
                    ["i4i.16xlarge", 8, 30.0, 512, "High-density multi-tenant index node"],
                ],
            ),
            (
                "ReplicationBudgets",
                [
                    ["tier", "replication_factor", "wal_retention_hours", "snapshot_cadence_min"],
                    ["hot_index", 3, 24, 15],
                    ["warm_vlog", 3, 12, 60],
                    ["cold_pack", 2, 0, 1440],
                ],
            ),
            (
                "CostModel",
                [
                    ["component", "monthly_usd_per_tb", "compression_factor", "effective_usd_per_tb"],
                    ["local_nvme", 92.0, 1.0, 92.0],
                    ["object_range_pack", 23.0, 2.8, 8.21],
                ],
            ),
        ],
    )
    record(".xlsx", 4)

    write_xlsx(
        corpus_dir / "spreadsheets/benchmark_matrix.xlsx",
        "Document Retrieval Benchmark Matrix",
        "Search Performance Team",
        [
            (
                "IngestThroughput",
                [
                    ["engine", "docs_per_sec", "peak_rss_mib", "disk_amplification"],
                    ["treedb_embedded", 184.2, 74.5, 1.15],
                    ["sqlite_fts5", 132.0, 62.1, 1.65],
                ],
            ),
            (
                "QueryLatency",
                [
                    ["query_class", "p50_ms", "p95_ms", "p99_ms"],
                    ["lexical_search", 1.8, 3.4, 5.1],
                    ["outline_lookup", 0.3, 0.6, 0.9],
                    ["doc_graph_bfs", 0.7, 1.5, 2.4],
                ],
            ),
            (
                "MemoryFootprint",
                [
                    ["mode", "resident_mib", "cache_budget_mib", "notes"],
                    ["local_ro", 48.0, 32.0, "Zero-daemon single-process footprint"],
                    ["remote_range", 54.0, 64.0, "HTTP Range block cache per RFC 9110"],
                ],
            ),
            (
                "CompressionRatios",
                [
                    ["artifact", "raw_kib", "zstd_kib", "ratio"],
                    ["full_pack", 1024, 340, 3.01],
                    ["remote_meta", 1024, 48, 21.33],
                ],
            ),
        ],
    )
    record(".xlsx", 4)

    write_xlsx(
        corpus_dir / "spreadsheets/sla_error_budgets.xlsx",
        "Regional SLA Error Budgets and Burn Rates",
        "SRE Governance",
        [
            (
                "RegionalTargets",
                [
                    ["service", "slo_pct", "error_budget_minutes", "burn_rate_threshold", "escalation_tier_p1"],
                    ["doc-search-mcp", 99.95, 21.6, 14.4, "oncall-search-primary"],
                    ["range-pack-cdn", 99.99, 4.32, 10.0, "oncall-edge-primary"],
                    ["sync-ingester", 99.90, 43.2, 6.0, "oncall-storage-primary"],
                ],
            ),
            (
                "BurnRates",
                [
                    ["window_hours", "fast_burn_multiplier", "slow_burn_multiplier", "action"],
                    [1, 14.4, 6.0, "Page P1 immediately"],
                    [6, 6.0, 3.0, "Open incident ticket"],
                ],
            ),
            (
                "EscalationTiers",
                [
                    ["tier", "ack_sla_min", "mitigation_target_min", "owner"],
                    ["P1", 5, 30, "Primary SRE"],
                    ["P2", 30, 120, "Service Owner"],
                ],
            ),
            (
                "QuarterlyLedger",
                [
                    ["quarter", "consumed_budget_pct", "incidents", "reference"],
                    ["2026-Q1", 18.5, 1, "reports/incident_postmortem_407.docx"],
                    ["2026-Q2", 7.2, 0, "web/deployment_runbook.html"],
                ],
            ),
        ],
    )
    record(".xlsx", 4)

    # --- 4. PPTX (3 files, 18 slides) ---
    write_pptx(
        corpus_dir / "decks/edge_cache_rollout.pptx",
        "Edge Cache Range-Coalescing Rollout Plan",
        "Edge Infrastructure",
        [
            {
                "title": "Edge Cache Rollout Overview",
                "bullets": [
                    "Objective: serve immutable TreeDB value-log segments over HTTP 206 partial content.",
                    "Compliant with RFC 9110 conditional ETag validation and arXiv:2405.08821 retrieval packs.",
                ],
                "notes": "Presenter note: emphasize zero-server deployment directly from object storage.",
            },
            {
                "title": "Origin Shield Hit Ratio and Range Coalescing",
                "bullets": [
                    "Aligned 128 KiB block fetches boost origin shield hit ratio from 61% to 94.3%.",
                    "Range coalescing collapses concurrent cold queries into single upstream origin fetches.",
                ],
                "notes": "Origin shield hit ratio metrics validated during canary rollout phases.",
            },
            {
                "title": "Canary Rollout Phases",
                "bullets": [
                    "Phase 1: 5% traffic in us-east-1 with strict ETag mismatch alerting.",
                    "Phase 2: 25% global edge PoPs with persistent local range-block cache verification.",
                    "Phase 3: 100% production cutover with automatic fallback to full-archive mirror.",
                ],
                "notes": "Coordinate canary rollout phases with web/deployment_runbook.html.",
            },
            {
                "title": "Latency Telemetry and Guardrails",
                "bullets": [
                    "Cold query range fetch budget: <= 6 HTTP Range requests under 50 ms p95.",
                    "Warm repeat queries must register exactly 0 HTTP Range requests.",
                ],
                "notes": "Monitor burn rates against spreadsheets/sla_error_budgets.xlsx.",
            },
            {
                "title": "Security and Cache Poisoning Prevention",
                "bullets": [
                    "SHA-256 manifest verification precedes opening index.db metadata.",
                    "Immutable content-addressed segment filenames prevent stale range splicing.",
                ],
                "notes": "Audited against reports/security_hardening_policy.docx.",
            },
            {
                "title": "Next Quarter Milestones",
                "bullets": [
                    "Enable zstd dictionary prefetching for multi-repo research packs.",
                    "Automate weekly verification probes from CI runners.",
                ],
                "notes": "Wrap-up slide for engineering leadership review.",
            },
        ],
    )
    record(".pptx", 6)

    write_pptx(
        corpus_dir / "decks/storage_roadmap_h2.pptx",
        "H2 Embedded Storage Engine Roadmap",
        "Storage Systems Group",
        [
            {
                "title": "H2 Storage Roadmap Priorities",
                "bullets": [
                    "Advance copy-on-write B-tree compaction based on arXiv:2401.10412.",
                    "Target sub-millisecond read latency with minimal resident memory.",
                ],
                "notes": "Opening roadmap summary for H2 planning.",
            },
            {
                "title": "Leaf-Page Prefix Compression",
                "bullets": [
                    "Leaf-page prefix compression reduces index.db size by 41% on hierarchical corpus paths.",
                    "Zero-copy mmap snapshots allow read-only MCP workers to share OS page cache.",
                ],
                "notes": "Highlight leaf-page prefix compression and zero-copy mmap snapshots H2 roadmap goals.",
            },
            {
                "title": "Value-Log Compaction and Online Vacuum",
                "bullets": [
                    "Debt-gated idle maintenance reclaims unreferenced value-log segments automatically.",
                    "Zero write amplification during idle sync polls.",
                ],
                "notes": "Connect to Q3 NVMe audit findings in reports/q3_storage_audit.docx.",
            },
            {
                "title": "TemplateV1 Typed Collections",
                "bullets": [
                    "Indexed secondary keys for doc_outlines and doc_edges eliminate full-table scans.",
                    "Deterministic child IDs simplify incremental file updates and deletions.",
                ],
                "notes": "Explain why secondary indexes keep doc_graph sub-millisecond.",
            },
            {
                "title": "Cross-Platform CGO-Free Builds",
                "bullets": [
                    "Pure-Go rich document extractors ship inside a single static binary.",
                    "Identical behavior on macOS arm64 and Linux x86_64/arm64.",
                ],
                "notes": "Zero native shared library dependencies.",
            },
            {
                "title": "H2 Delivery Schedule",
                "bullets": [
                    "M1: Caption anchor indexing and doc_graph v1.",
                    "M2: Zero-server HTTP Range packs and reproducible mixed-format benchmarks.",
                ],
                "notes": "Final schedule alignment.",
            },
        ],
    )
    record(".pptx", 6)

    write_pptx(
        corpus_dir / "decks/retrieval_architecture_review.pptx",
        "Document Retrieval Architecture Review",
        "Applied Search Team",
        [
            {
                "title": "Unified Mixed-Format Ingestion Seam",
                "bullets": [
                    "Shared structured-document chunker handles PDF, DOCX, XLSX, PPTX, HTML, and EPUB.",
                    "Preserves headings, sheet names, slide numbers, and caption anchors.",
                ],
                "notes": "Architecture overview referencing arXiv:2405.08821.",
            },
            {
                "title": "O(1) Document Outlines and Caption Anchors",
                "bullets": [
                    "get_file_context(outline=true) reads a single TreeDB doc_outlines record.",
                    "Exposes TOC nodes, Figure/Table captions, and canonical doc_ids.",
                ],
                "notes": "Eliminates scanning full document text just to locate Figure 6 or Table 1.",
            },
            {
                "title": "Citation Graph Bounded BFS",
                "bullets": [
                    "doc_graph resolves arXiv, DOI, RFC, and relative path links at query time.",
                    "Streams summary, citations, cited_by, and shortest path in bounded RAM.",
                ],
                "notes": "Cross-references doi:10.1145/3589201.3589214.",
            },
            {
                "title": "Docs Profile Token Budget",
                "bullets": [
                    "--profile=docs exposes 6 focused tools under 6 KB of schema JSON.",
                    "Keeps agent context windows focused on document passages.",
                ],
                "notes": "Demonstrate lean MCP tool surface.",
            },
            {
                "title": "Hybrid Scoring Pipeline",
                "bullets": [
                    "BM25F lexical + exact phrase_search + optional local vector embeddings.",
                    "Bibliography down-weighting keeps main-body prose ranked first.",
                ],
                "notes": "Cite benchmark gains from arXiv:2405.08821.",
            },
            {
                "title": "Review Action Items",
                "bullets": [
                    "Publish reproducible mixed-format benchmark in benchmarks/doc-retrieval/.",
                    "Compare footprint and latency against SQLite FTS5 baseline.",
                ],
                "notes": "Closing slide.",
            },
        ],
    )
    record(".pptx", 6)

    # --- 5. HTML (3 files, 12 sections) ---
    write_text_file(
        corpus_dir / "web/deployment_runbook.html",
        """<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8"/>
  <title>Production Rolling Blue-Green Deployment Runbook</title>
  <meta name="author" content="Release Engineering"/>
</head>
<body>
  <h1>1. Rolling Blue-Green Deployment Overview</h1>
  <p>This runbook governs rolling blue-green deployment across availability zones for stateless MCP and CDN edge tiers. HTTP health checks conform to RFC 9110 and mTLS rules in reports/security_hardening_policy.docx.</p>
  <p>Operators verify manifest checksums before shifting traffic weight from the blue fleet to the green fleet.</p>

  <h2>2. Availability Zone State Transitions</h2>
  <p>Each availability zone drains active connections gracefully for 30 seconds before terminating legacy workers. Automated rollback triggers immediately if synthetic retrieval probes degrade.</p>
  <figure>
    <figcaption>Figure 6: Rolling blue-green deployment state transitions across availability zones.</figcaption>
  </figure>

  <h2>3. Health Probes and Circuit-Breaker Trip Thresholds</h2>
  <p>Load balancers enforce strict health probe intervals and circuit-breaker trip thresholds so a degraded zone never cascades failures to healthy replicas.</p>
  <table>
    <caption>Table 7: Health probe intervals and circuit-breaker trip thresholds.</caption>
    <thead><tr><th>Check</th><th>Interval</th><th>Trip Threshold</th><th>Recovery</th></tr></thead>
    <tbody>
      <tr><td>HTTP /readyz</td><td>5s</td><td>3 consecutive 5xx</td><td>2 consecutive 200</td></tr>
      <tr><td>MCP tools/list</td><td>10s</td><td>p95 &gt; 250ms</td><td>5 consecutive &lt; 100ms</td></tr>
      <tr><td>Range 206 probe</td><td>15s</td><td>2 checksum errors</td><td>Manual gate</td></tr>
    </tbody>
  </table>

  <h2>4. Post-Deployment Verification</h2>
  <p>Confirm zero error-budget burn spike in spreadsheets/sla_error_budgets.xlsx and archive deployment telemetry for 90 days.</p>
</body>
</html>
""",
    )
    record(".html", 4)

    write_text_file(
        corpus_dir / "web/api_gateway_reference.html",
        """<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8"/>
  <title>API Gateway Idempotency and Rate-Limiting Reference</title>
  <meta name="author" content="Core Networking Team"/>
</head>
<body>
  <h1>1. Gateway Request Lifecycle</h1>
  <p>The API gateway terminates TLS 1.3, validates RFC 9110 headers, and enforces tenant quotas before forwarding traffic to backend services.</p>

  <h2>2. Idempotency Key Ledger</h2>
  <p>Mutating endpoints require an Idempotency-Key header stored in a replicated idempotency key ledger for 24 hours. Duplicate retries return the original response payload and status code atomically.</p>

  <h2>3. Token-Bucket Rate Limiter and Burst Allowance</h2>
  <p>Each API credential receives a token-bucket rate limiter with configurable sustained refill rates and burst allowance. Requests exceeding the burst allowance receive HTTP 429 with a Retry-After header.</p>

  <h2>4. Partial Content 206 Passthrough</h2>
  <p>Immutable pack routes preserve Range and If-Range headers verbatim so edge caches serve aligned byte slices directly from object storage.</p>
</body>
</html>
""",
    )
    record(".html", 4)

    write_text_file(
        corpus_dir / "web/observability_playbook.html",
        """<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8"/>
  <title>Observability Exemplar Sampling and Alerting Playbook</title>
  <meta name="author" content="Observability Platform"/>
</head>
<body>
  <h1>1. Telemetry Pipeline Architecture</h1>
  <p>Distributed traces and Prometheus histograms flow through regional collectors governed by the backpressure state machine in doi:10.1145/3589201.3589214.</p>

  <h2>2. OpenTelemetry Exemplar Sampling</h2>
  <p>Latency histograms attach trace IDs as OpenTelemetry exemplars on p95 and p99 outlier buckets, enabling one-click drill-down from SLO dashboards to slow query spans.</p>

  <h2>3. Metric Cardinality Guardrails</h2>
  <p>Ingestion pipelines reject unbounded label values such as raw document paths or user UUIDs, capping active time series per cluster at 250,000.</p>

  <h2>4. Multi-Window Burn-Rate Alerts</h2>
  <p>Fast-burn alerts fire when 2% of the monthly error budget is consumed within 1 hour, routing immediately to the primary SRE rotation.</p>
</body>
</html>
""",
    )
    record(".html", 4)

    # --- 6. EPUB (2 files, 10 chapters) ---
    write_epub(
        corpus_dir / "books/distributed_storage_handbook.epub",
        "Distributed Storage Systems Handbook",
        "A. Morales & K. Lindqvist",
        [
            {
                "title": "Chapter 1: Foundations of Durable Storage",
                "paragraphs": [
                    "Durable storage engines combine append-only logs with indexed page structures to guarantee crash consistency.",
                    "Modern implementations pair shadow-paged B-trees with HTTP distribution standards like RFC 9110.",
                ] + _filler_paragraphs("durable storage foundations", 130, 2),
            },
            {
                "title": "Chapter 2: Copy-On-Write Shadow Paging",
                "paragraphs": [
                    "Copy-on-write shadow paging allocates fresh pages for every update and commits atomically by swapping the root pointer in the superblock.",
                    "Readers holding a previous root pointer observe an immutable snapshot without acquiring write locks (see arXiv:2401.10412).",
                ] + _filler_paragraphs("copy-on-write shadow paging", 133, 2),
                "figure_caption": "Figure 7: Copy-on-write shadow paging root pointer swap across dual superblocks.",
            },
            {
                "title": "Chapter 3: Raft Pre-Vote Elections and Consensus",
                "paragraphs": [
                    "Raft pre-vote elections prevent partitioned followers from incrementing term numbers and disrupting healthy leaders upon reconnection.",
                    "Combined with Merkle anti-entropy repair, clusters heal divergent replicas deterministically after network partitions.",
                ] + _filler_paragraphs("raft pre-vote consensus", 136, 2),
            },
            {
                "title": "Chapter 4: Merkle Anti-Entropy Repair",
                "paragraphs": [
                    "Hierarchical Merkle trees pinpoint divergent key ranges in O(log N) hash comparisons, minimizing cross-region repair bandwidth.",
                ] + _filler_paragraphs("merkle anti-entropy repair", 139, 2),
            },
            {
                "title": "Chapter 5: Compaction Scheduling and Tail Latency",
                "paragraphs": _filler_paragraphs("compaction scheduling", 142, 3),
            },
        ],
    )
    record(".epub", 5)

    write_epub(
        corpus_dir / "books/information_retrieval_primer.epub",
        "Information Retrieval and Ranking Primer",
        "S. Chakraborty",
        [
            {
                "title": "Chapter 1: Inverted Indexes and Tokenization",
                "paragraphs": [
                    "Inverted indexes map normalized terms to posting lists of document IDs, term frequencies, and positional offsets.",
                    "Hybrid search architectures such as arXiv:2405.08821 pair inverted indexes with dense semantic embeddings.",
                ] + _filler_paragraphs("inverted index tokenization", 145, 2),
            },
            {
                "title": "Chapter 2: BM25 Length Normalization and Hyperparameters",
                "paragraphs": [
                    "BM25 length normalization scales term frequency saturation using k1 and document-length damping using b.",
                    "Phrase proximity scoring boosts passages where query terms appear within a tight positional window.",
                ] + _filler_paragraphs("BM25 length normalization", 148, 2),
                "table_caption": "Table 8: BM25 k1 and b hyperparameter sensitivity across document lengths.",
                "table_rows": [
                    ["k1", "b", "Short Docs MRR", "Long Docs MRR"],
                    ["1.2", "0.75", "0.884", "0.861"],
                    ["1.5", "0.65", "0.892", "0.879"],
                    ["0.9", "0.40", "0.871", "0.848"],
                ],
            },
            {
                "title": "Chapter 3: Phrase Proximity Scoring",
                "paragraphs": [
                    "Exact phrase verification inspects positional postings or chunk text to eliminate false-positive bag-of-words matches.",
                ] + _filler_paragraphs("phrase proximity scoring", 151, 2),
            },
            {
                "title": "Chapter 4: Citation Graph Ranking",
                "paragraphs": [
                    "Directed citation graphs capture authoritative technical papers and trace provenance across multi-document corpora.",
                ] + _filler_paragraphs("citation graph ranking", 154, 2),
            },
            {
                "title": "Chapter 5: Offline Retrieval Evaluation Metrics",
                "paragraphs": [
                    "Recall@1, Recall@5, and Mean Reciprocal Rank (MRR) quantify both top-hit precision and candidate coverage.",
                ] + _filler_paragraphs("retrieval evaluation metrics", 157, 2),
            },
        ],
    )
    record(".epub", 5)

    # --- 7. Markdown & LaTeX cross-referencing files (4 files, 4 units) ---
    write_text_file(
        corpus_dir / "notes/architecture_overview.md",
        """# Mixed-Format Knowledge Corpus Architecture Overview

This index note links the primary technical papers, operational audits, and handbooks in the corpus:

- Storage engine compaction analysis: [Storage Engine Paper](../papers/arxiv_2401_10412_storage_engine.pdf) (`arXiv:2401.10412`)
- Hybrid retrieval and RRF evaluation: [Hybrid Retrieval Paper](../papers/arxiv_2405_08821_hybrid_retrieval.pdf) (`arXiv:2405.08821`)
- Q3 regional NVMe audit: [Q3 Storage Audit](../reports/q3_storage_audit.docx)
- Copy-on-write shadow paging handbook: [Distributed Storage Handbook](../books/distributed_storage_handbook.epub)
- HTTP partial-content semantics: `RFC 9110`
""",
    )
    record(".md", 1)

    write_text_file(
        corpus_dir / "notes/release_checklist.md",
        """# Production Release Checklist

Before promoting a new document index pack to production edge caches:

1. Verify rolling blue-green rollout steps in [Deployment Runbook](../web/deployment_runbook.html).
2. Confirm error-budget headroom in [SLA Error Budgets](../spreadsheets/sla_error_budgets.xlsx).
3. Review canary rollout phases in [Edge Cache Rollout](../decks/edge_cache_rollout.pptx).
4. Validate zero-trust certificate TTLs against [Security Hardening Policy](../reports/security_hardening_policy.docx).
""",
    )
    record(".md", 1)

    write_text_file(
        corpus_dir / "tex/survey_synthesis.tex",
        r"""\documentclass{article}
\title{Synthesis of Embedded Document Storage and Hybrid Retrieval}
\author{Research Systems Group}
\begin{document}
\maketitle
\section{Overview}
This synthesis connects hybrid retrieval (arXiv:2405.08821), adaptive telemetry backpressure
(doi:10.1145/3589201.3589214), and HTTP byte-range caching (RFC 9110).
For the underlying copy-on-write B-tree proofs see
\href{../papers/arxiv_2401_10412_storage_engine.pdf}{Storage Engine Paper}.
\end{document}
""",
    )
    record(".tex", 1)

    write_text_file(
        corpus_dir / "tex/appendix_proofs.tex",
        r"""\documentclass{article}
\title{Appendix: Write-Amplification Bounds and Graph Convergence}
\author{Research Systems Group}
\begin{document}
\maketitle
\section{Supporting Derivations}
This appendix extends \input{survey_synthesis} with formal bounds on shadow-page
compaction depth (arXiv:2401.10412) and bounded BFS citation traversal.
\end{document}
""",
    )
    record(".tex", 1)

    total_bytes = sum(p.stat().st_size for p in corpus_dir.rglob("*") if p.is_file())
    total_files = sum(counts_by_ext.values())
    total_units = sum(units_by_ext.values())
    return {
        "total_files": total_files,
        "total_units": total_units,
        "raw_bytes": total_bytes,
        "counts_by_ext": dict(sorted(counts_by_ext.items())),
        "units_by_ext": dict(sorted(units_by_ext.items())),
    }


# ---------------------------------------------------------------------------
# Process Timing & Peak RSS Measurement (/usr/bin/time -l on macOS, -v on Linux)
# ---------------------------------------------------------------------------

def run_timed_cmd(
    cmd: list[str],
    env: dict[str, str] | None = None,
    cwd: Path | None = None,
) -> dict[str, Any]:
    """Run a command wrapped in /usr/bin/time to capture wall time and peak RSS."""
    system = platform.system()
    time_bin = "/usr/bin/time"
    use_mac = system == "Darwin" and os.path.exists(time_bin)
    use_linux = system == "Linux" and os.path.exists(time_bin)

    if use_mac:
        wrapped = [time_bin, "-l"] + cmd
    elif use_linux:
        wrapped = [time_bin, "-v"] + cmd
    else:
        wrapped = cmd

    t0 = time.perf_counter()
    proc = subprocess.run(
        wrapped,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        env=env,
        cwd=str(cwd) if cwd else None,
        check=False,
    )
    wall_s = time.perf_counter() - t0
    if proc.returncode != 0:
        raise RuntimeError(
            f"Command failed (exit {proc.returncode}): {' '.join(cmd)}\n"
            f"STDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}"
        )

    peak_rss_bytes: int | None = None
    if use_mac:
        m = re.search(r"^\s*(\d+)\s+maximum resident set size\s*$", proc.stderr, re.MULTILINE)
        if m:
            peak_rss_bytes = int(m.group(1))
    elif use_linux:
        m = re.search(r"Maximum resident set size \(kbytes\):\s*(\d+)", proc.stderr)
        if m:
            peak_rss_bytes = int(m.group(1)) * 1024

    return {
        "wall_s": round(wall_s, 4),
        "wall_ms": round(wall_s * 1000.0, 2),
        "peak_rss_bytes": peak_rss_bytes,
        "peak_rss_mib": round(peak_rss_bytes / (1024 * 1024), 2) if peak_rss_bytes else None,
        "stdout": proc.stdout,
        "stderr": proc.stderr,
    }


def dir_size_bytes(root: Path, exclude_wal: bool = False) -> int:
    total = 0
    for dirpath, dirnames, filenames in os.walk(root):
        if exclude_wal:
            dirnames[:] = [d for d in dirnames if d != "wal"]
        for fn in filenames:
            fp = Path(dirpath) / fn
            try:
                total += fp.stat().st_size
            except OSError:
                pass
    return total


# ---------------------------------------------------------------------------
# Live MCP JSON-RPC Stdio Client
# ---------------------------------------------------------------------------

class MCPStdioSession:
    """Persistent line-delimited JSON-RPC stdio client for treedb-repo-mcp."""

    def __init__(self, cmd: list[str], cwd: Path | None = None, env: dict[str, str] | None = None):
        self.cmd = cmd
        self.proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
            cwd=str(cwd) if cwd else None,
            env=env,
        )
        self._req_id = 0

    def request(self, method: str, params: dict[str, Any] | None = None) -> tuple[dict[str, Any], float]:
        assert self.proc.stdin is not None and self.proc.stdout is not None
        self._req_id += 1
        payload: dict[str, Any] = {"jsonrpc": "2.0", "id": self._req_id, "method": method}
        if params is not None:
            payload["params"] = params
        line = json.dumps(payload, separators=(",", ":")) + "\n"
        t0 = time.perf_counter()
        self.proc.stdin.write(line)
        self.proc.stdin.flush()
        resp_line = self.proc.stdout.readline()
        elapsed_ms = (time.perf_counter() - t0) * 1000.0
        if not resp_line:
            stderr_out = self.proc.stderr.read() if self.proc.stderr else ""
            raise RuntimeError(f"MCP process exited unexpectedly on {method}.\nSTDERR:\n{stderr_out}")
        return json.loads(resp_line), elapsed_ms

    def call_tool(self, name: str, arguments: dict[str, Any]) -> tuple[str, float]:
        resp, elapsed_ms = self.request("tools/call", {"name": name, "arguments": arguments})
        if "error" in resp:
            raise RuntimeError(f"MCP JSON-RPC error for {name}: {resp['error']}")
        res = resp.get("result", {})
        if res.get("isError"):
            raise RuntimeError(f"MCP tool {name} returned isError=true: {res}")
        content = res.get("content", [])
        text = content[0].get("text", "") if content else ""
        return text, elapsed_ms

    def close(self) -> None:
        if self.proc.stdin:
            try:
                self.proc.stdin.close()
            except OSError:
                pass
        try:
            self.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            self.proc.kill()
            self.proc.wait(timeout=5)


def extract_ranked_hits_from_mcp_text(text: str) -> list[dict[str, Any]]:
    """Parse ranked hits (path, page metadata, text snippet) from MCP search / phrase_search output."""
    stripped = text.strip()
    if stripped.startswith("{") or stripped.startswith("["):
        try:
            obj = json.loads(stripped)
            hits = obj.get("hits") or obj.get("results") or []
            out: list[dict[str, Any]] = []
            for h in hits:
                p = h.get("path") or h.get("file_path") or ""
                if not p:
                    continue
                pages: set[int] = set()
                for k in ("page", "page_start", "page_end", "start_page", "end_page"):
                    v = h.get(k)
                    if isinstance(v, int) and v > 0:
                        pages.add(v)
                ps = h.get("page_start") or h.get("start_page")
                pe = h.get("page_end") or h.get("end_page")
                if isinstance(ps, int) and isinstance(pe, int) and 0 < ps <= pe:
                    pages.update(range(ps, pe + 1))
                snippet = " ".join(
                    str(h.get(k) or "")
                    for k in ("passage", "body", "snippet", "text", "content", "title", "heading", "caption", "label")
                )
                out.append({"path": p, "pages": sorted(pages), "text": snippet})
            if out:
                return out
        except json.JSONDecodeError:
            pass

    # Passage/compact markdown format: split around each corpus path occurrence
    path_re = re.compile(
        r"(?:papers|docs|reports|spreadsheets|decks|web|books|notes|tex)/"
        r"[A-Za-z0-9_.\-]+\.(?:pdf|docx|xlsx|pptx|html|htm|epub|md|tex)"
    )
    page_range_re = re.compile(r"\b(?:pp?\.?|pages?)\s*(\d+)(?:\s*[-–]\s*(\d+))?", re.IGNORECASE)
    matches = list(path_re.finditer(text))
    hits_out: list[dict[str, Any]] = []
    for idx, m in enumerate(matches):
        p = m.group(0)
        seg_start = m.start()
        seg_end = matches[idx + 1].start() if idx + 1 < len(matches) else len(text)
        block = text[seg_start:seg_end]
        pages_set: set[int] = set()
        for pm in page_range_re.finditer(block):
            a = int(pm.group(1))
            b = int(pm.group(2)) if pm.group(2) else a
            if 0 < a <= b <= 10000:
                pages_set.update(range(a, b + 1))
        hits_out.append({"path": p, "pages": sorted(pages_set), "text": block})
    return hits_out


def extract_ranked_paths_from_mcp_text(text: str) -> list[str]:
    """Parse deduplicated ranked file paths from treedb-repo-mcp search / phrase_search text output."""
    seen: list[str] = []
    for h in extract_ranked_hits_from_mcp_text(text):
        p = h["path"]
        if p not in seen:
            seen.append(p)
    return seen


def score_hit_ground_truth(hits: list[dict[str, Any]], q: dict[str, Any]) -> dict[str, Any]:
    """Evaluate optional expected_pages and expected_caption_label against full MCP hit metadata."""
    exp_paths = set(q.get("expected_paths") or [])
    extra: dict[str, Any] = {}
    exp_pages = q.get("expected_pages")
    if exp_pages:
        exp_page_set = {int(x) for x in exp_pages}
        hit_at_1 = False
        hit_at_5 = False
        for idx, h in enumerate(hits[:5], start=1):
            if h["path"] in exp_paths and (exp_page_set & set(h.get("pages") or [])):
                hit_at_5 = True
                if idx == 1:
                    hit_at_1 = True
                break
        extra["page_hit_at_1"] = hit_at_1
        extra["page_hit_at_5"] = hit_at_5

    exp_cap = q.get("expected_caption_label")
    if exp_cap:
        needle = str(exp_cap).lower()
        cap_at_1 = False
        cap_at_5 = False
        for idx, h in enumerate(hits[:5], start=1):
            if h["path"] in exp_paths and needle in str(h.get("text") or "").lower():
                cap_at_5 = True
                if idx == 1:
                    cap_at_1 = True
                break
        extra["caption_hit_at_1"] = cap_at_1
        extra["caption_hit_at_5"] = cap_at_5
    return extra


# ---------------------------------------------------------------------------
# Zero-Server HTTP Range Server (Pure Python stdlib)
# ---------------------------------------------------------------------------

class RangeMetrics:
    def __init__(self, forbidden_name: str):
        self.lock = threading.Lock()
        self.forbidden_name = forbidden_name
        self.range_requests = 0
        self.range_bytes = 0
        self.meta_requests = 0
        self.meta_bytes = 0
        self.full_archive_requests = 0

    def reset(self) -> None:
        with self.lock:
            self.range_requests = 0
            self.range_bytes = 0
            self.meta_requests = 0
            self.meta_bytes = 0
            self.full_archive_requests = 0


def start_range_http_server(root_dir: Path, forbidden_archive: str) -> tuple[socketserver.TCPServer, RangeMetrics, str]:
    metrics = RangeMetrics(forbidden_archive)

    class RangeHandler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def _resolve_file(self) -> tuple[Path | None, str]:
            rel = self.path.split("?", 1)[0].lstrip("/")
            if rel == metrics.forbidden_name:
                with metrics.lock:
                    metrics.full_archive_requests += 1
                self.send_error(403, "Full archive must not be downloaded in remote-range mode")
                return None, rel
            target = (root_dir / rel).resolve()
            if not str(target).startswith(str(root_dir.resolve())) or not target.is_file():
                self.send_error(404, "Not Found")
                return None, rel
            return target, rel

        def do_HEAD(self) -> None:  # noqa: N802
            target, _ = self._resolve_file()
            if target is None:
                return
            size = target.stat().st_size
            self.send_response(200)
            self.send_header("Accept-Ranges", "bytes")
            self.send_header("Content-Length", str(size))
            self.send_header("Content-Type", "application/octet-stream")
            self.end_headers()

        def do_GET(self) -> None:  # noqa: N802
            target, _ = self._resolve_file()
            if target is None:
                return
            size = target.stat().st_size
            range_hdr = self.headers.get("Range")
            if range_hdr and range_hdr.startswith("bytes="):
                spec = range_hdr[len("bytes="):].split(",", 1)[0].strip()
                start_s, end_s = spec.split("-", 1)
                if start_s == "":
                    length = int(end_s)
                    start = max(0, size - length)
                    end = size - 1
                else:
                    start = int(start_s)
                    end = int(end_s) if end_s else size - 1
                end = min(end, size - 1)
                if start < 0 or start > end or start >= size:
                    self.send_response(416)
                    self.send_header("Content-Range", f"bytes */{size}")
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                with target.open("rb") as f:
                    f.seek(start)
                    data = f.read(end - start + 1)
                with metrics.lock:
                    metrics.range_requests += 1
                    metrics.range_bytes += len(data)
                self.send_response(206)
                self.send_header("Accept-Ranges", "bytes")
                self.send_header("Content-Range", f"bytes {start}-{end}/{size}")
                self.send_header("Content-Length", str(len(data)))
                self.send_header("Content-Type", "application/octet-stream")
                self.end_headers()
                self.wfile.write(data)
                return

            data = target.read_bytes()
            with metrics.lock:
                metrics.meta_requests += 1
                metrics.meta_bytes += len(data)
            self.send_response(200)
            self.send_header("Accept-Ranges", "bytes")
            self.send_header("Content-Length", str(len(data)))
            self.send_header("Content-Type", "application/octet-stream")
            self.end_headers()
            self.wfile.write(data)

    class ThreadingHTTPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
        daemon_threads = True
        allow_reuse_address = True

    srv = ThreadingHTTPServer(("127.0.0.1", 0), RangeHandler)
    port = srv.server_address[1]
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    return srv, metrics, f"http://127.0.0.1:{port}/"


# ---------------------------------------------------------------------------
# Local Baseline: Pure-Stdlib Python + SQLite FTS5
# ---------------------------------------------------------------------------

class _HTMLTextExtractor(HTMLParser):
    def __init__(self) -> None:
        super().__init__()
        self.parts: list[str] = []

    def handle_data(self, data: str) -> None:
        s = data.strip()
        if s:
            self.parts.append(s)

    def get_text(self) -> str:
        return "\n".join(self.parts)


def _extract_text_stdlib(path: Path) -> str:
    ext = path.suffix.lower()
    if ext in (".md", ".tex", ".txt"):
        return path.read_text(encoding="utf-8", errors="replace")
    if ext in (".html", ".htm"):
        parser = _HTMLTextExtractor()
        parser.feed(path.read_text(encoding="utf-8", errors="replace"))
        return parser.get_text()
    if ext == ".pdf":
        pdftotext = shutil.which("pdftotext")
        if pdftotext:
            res = subprocess.run(
                [pdftotext, str(path), "-"],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                check=False,
            )
            if res.returncode == 0 and res.stdout.strip():
                return res.stdout
        # Fallback: extract parenthesized PDF text literals
        raw = path.read_bytes().decode("latin-1", errors="ignore")
        return "\n".join(re.findall(r"\(([^()]{3,})\)\s*Tj", raw))
    if ext == ".docx":
        with zipfile.ZipFile(path) as zf:
            xml_text = zf.read("word/document.xml").decode("utf-8", errors="replace")
        return "\n".join(html_mod.unescape(m) for m in re.findall(r"<w:t[^>]*>(.*?)</w:t>", xml_text, re.DOTALL))
    if ext == ".xlsx":
        out: list[str] = []
        with zipfile.ZipFile(path) as zf:
            shared: list[str] = []
            if "xl/sharedStrings.xml" in zf.namelist():
                ss_text = zf.read("xl/sharedStrings.xml").decode("utf-8", errors="replace")
                for si_body in re.findall(r"<si\b[^>]*>(.*?)</si>", ss_text, re.DOTALL):
                    parts = [html_mod.unescape(t) for t in re.findall(r"<t\b[^>]*>(.*?)</t>", si_body, re.DOTALL)]
                    shared.append("".join(parts))
            for name in sorted(zf.namelist()):
                if name.startswith("xl/worksheets/sheet") and name.endswith(".xml"):
                    ws_text = zf.read(name).decode("utf-8", errors="replace")
                    for attrs, body in re.findall(r"<c\b([^>]*)>(.*?)</c>", ws_text, re.DOTALL):
                        vm = re.search(r"<v\b[^>]*>(.*?)</v>", body, re.DOTALL)
                        if not vm:
                            continue
                        val = html_mod.unescape(vm.group(1)).strip()
                        if 't="s"' in attrs and val.isdigit() and int(val) < len(shared):
                            out.append(shared[int(val)])
                        else:
                            out.append(val)
        return " ".join(out)
    if ext == ".pptx":
        out = []
        with zipfile.ZipFile(path) as zf:
            for name in sorted(zf.namelist()):
                if (name.startswith("ppt/slides/slide") or name.startswith("ppt/notesSlides/notesSlide")) and name.endswith(".xml"):
                    sl_text = zf.read(name).decode("utf-8", errors="replace")
                    out.extend(html_mod.unescape(m) for m in re.findall(r"<a:t[^>]*>(.*?)</a:t>", sl_text, re.DOTALL))
        return "\n".join(out)
    if ext == ".epub":
        out = []
        with zipfile.ZipFile(path) as zf:
            for name in sorted(zf.namelist()):
                if name.endswith(".xhtml") or name.endswith(".html"):
                    parser = _HTMLTextExtractor()
                    parser.feed(zf.read(name).decode("utf-8", errors="replace"))
                    out.append(parser.get_text())
        return "\n".join(out)
    return ""


def _chunk_text(text: str, chunk_size: int = 1500, overlap: int = 220) -> list[str]:
    text = text.strip()
    if not text:
        return []
    if len(text) <= chunk_size:
        return [text]
    chunks: list[str] = []
    step = max(1, chunk_size - overlap)
    for start in range(0, len(text), step):
        seg = text[start:start + chunk_size].strip()
        if seg:
            chunks.append(seg)
        if start + chunk_size >= len(text):
            break
    return chunks


def sqlite_ingest_worker(corpus_dir: Path, db_path: Path) -> None:
    if db_path.exists():
        db_path.unlink()
    conn = sqlite3.connect(str(db_path))
    conn.execute("PRAGMA journal_mode=DELETE;")
    conn.execute("PRAGMA synchronous=NORMAL;")
    conn.execute("CREATE TABLE chunks (id INTEGER PRIMARY KEY, path TEXT NOT NULL, body TEXT NOT NULL);")
    conn.execute("CREATE VIRTUAL TABLE chunks_fts USING fts5(path, body, content='chunks', content_rowid='id');")

    files = sorted(p for p in corpus_dir.rglob("*") if p.is_file())
    rows: list[tuple[str, str]] = []
    for fp in files:
        rel = fp.relative_to(corpus_dir).as_posix()
        txt = _extract_text_stdlib(fp)
        for ch in _chunk_text(txt):
            rows.append((rel, ch))

    conn.executemany("INSERT INTO chunks(path, body) VALUES (?, ?);", rows)
    conn.execute("INSERT INTO chunks_fts(chunks_fts) VALUES('rebuild');")
    conn.commit()
    conn.close()


def _fts5_query_escape(query: str, exact_phrase: bool) -> str:
    if exact_phrase:
        cleaned = query.replace('"', " ").strip()
        return f'"{cleaned}"'
    tokens = re.findall(r"[A-Za-z0-9_]+", query)
    if not tokens:
        return '""'
    # Use OR over quoted tokens so FTS5 ranks documents by BM25 across multi-term queries
    return " OR ".join(f'"{t}"' for t in tokens)


def evaluate_sqlite_baseline(
    corpus_dir: Path,
    db_path: Path,
    queries: list[dict[str, Any]],
) -> dict[str, Any]:
    ingest_res = run_timed_cmd(
        [sys.executable, str(Path(__file__).resolve()), "--sqlite-ingest-worker", str(corpus_dir), str(db_path)]
    )
    db_bytes = db_path.stat().st_size

    conn = sqlite3.connect(str(db_path))
    per_query: list[dict[str, Any]] = []
    latencies_ms: list[float] = []
    by_cat: dict[str, list[dict[str, Any]]] = {}

    for q in queries:
        if q["tool"] not in ("search", "phrase_search"):
            continue
        exact = q["tool"] == "phrase_search"
        fts_q = _fts5_query_escape(q["query"], exact_phrase=exact)
        t0 = time.perf_counter()
        cur = conn.execute(
            "SELECT path, bm25(chunks_fts) AS score FROM chunks_fts WHERE chunks_fts MATCH ? ORDER BY score LIMIT 25;",
            (fts_q,),
        )
        rows = cur.fetchall()
        elapsed_ms = (time.perf_counter() - t0) * 1000.0
        latencies_ms.append(elapsed_ms)

        ranked: list[str] = []
        for path_val, _ in rows:
            if path_val not in ranked:
                ranked.append(path_val)
            if len(ranked) >= 5:
                break

        metrics = score_ranked(ranked, q["expected_paths"])
        rec = {
            "id": q["id"],
            "category": q["category"],
            "tool": q["tool"],
            "latency_ms": round(elapsed_ms, 3),
            "top_paths": ranked[:5],
            **metrics,
        }
        per_query.append(rec)
        by_cat.setdefault(q["category"], []).append(rec)

    conn.close()

    return {
        "ingest_wall_s": ingest_res["wall_s"],
        "ingest_wall_ms": ingest_res["wall_ms"],
        "ingest_peak_rss_bytes": ingest_res["peak_rss_bytes"],
        "ingest_peak_rss_mib": ingest_res["peak_rss_mib"],
        "db_bytes": db_bytes,
        "ranked_summary": summarize_ranked(per_query),
        "by_category": {cat: summarize_ranked(items) for cat, items in sorted(by_cat.items())},
        "unsupported_features": [
            "O(1) doc_outlines & Figure/Table caption anchors",
            "doc_graph citation extraction & bounded BFS traversal (summary/citations/cited_by/path)",
            "Zero-server HTTP Range remote packs (--emit-remote-layout + --remote-range)",
            "Native MCP stdio/HTTP server with --profile=docs token budget",
        ],
    }


# ---------------------------------------------------------------------------
# Evaluation Scoring Helpers
# ---------------------------------------------------------------------------

def score_ranked(ranked_paths: list[str], expected_paths: list[str]) -> dict[str, Any]:
    exp = set(expected_paths)
    rank: int | None = None
    for idx, p in enumerate(ranked_paths, start=1):
        if p in exp:
            rank = idx
            break
    return {
        "rank": rank,
        "recall_at_1": 1.0 if rank == 1 else 0.0,
        "recall_at_5": 1.0 if (rank is not None and rank <= 5) else 0.0,
        "mrr": (1.0 / rank) if rank is not None else 0.0,
    }


def percentile(values: list[float], p: float) -> float:
    if not values:
        return 0.0
    s = sorted(values)
    k = (len(s) - 1) * p
    lo = int(k)
    hi = min(lo + 1, len(s) - 1)
    frac = k - lo
    return s[lo] * (1.0 - frac) + s[hi] * frac


def summarize_ranked(items: list[dict[str, Any]]) -> dict[str, Any]:
    if not items:
        return {"count": 0, "recall_at_1": 0.0, "recall_at_5": 0.0, "mrr": 0.0, "p50_ms": 0.0, "p95_ms": 0.0}
    lats = [x["latency_ms"] for x in items]
    return {
        "count": len(items),
        "recall_at_1": round(sum(x["recall_at_1"] for x in items) / len(items), 4),
        "recall_at_5": round(sum(x["recall_at_5"] for x in items) / len(items), 4),
        "mrr": round(sum(x["mrr"] for x in items) / len(items), 4),
        "p50_ms": round(percentile(lats, 0.50), 2),
        "p95_ms": round(percentile(lats, 0.95), 2),
    }


# ---------------------------------------------------------------------------
# Main Benchmark Driver
# ---------------------------------------------------------------------------

def detect_environment(repo_root: Path) -> dict[str, Any]:
    try:
        git_sha = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=str(repo_root), text=True, stderr=subprocess.DEVNULL).strip()
    except Exception:
        git_sha = "unknown"
    go_ver = subprocess.check_output(["go", "version"], text=True).strip()
    pdf_extractor = "lit" if shutil.which("lit") else ("pdftotext" if shutil.which("pdftotext") else "none")
    cpu_brand = platform.processor() or platform.machine()
    ram_gib: float | None = None
    if platform.system() == "Darwin":
        try:
            cpu_brand = subprocess.check_output(["sysctl", "-n", "machdep.cpu.brand_string"], text=True).strip()
            mem_bytes = int(subprocess.check_output(["sysctl", "-n", "hw.memsize"], text=True).strip())
            ram_gib = round(mem_bytes / (1024 ** 3), 1)
        except Exception:
            pass
    elif platform.system() == "Linux":
        try:
            with open("/proc/meminfo", encoding="utf-8") as f:
                for line in f:
                    if line.startswith("MemTotal:"):
                        ram_gib = round(int(line.split()[1]) / (1024 ** 2), 1)
                        break
        except Exception:
            pass
    return {
        "git_sha": git_sha,
        "go_version": go_ver,
        "python_version": platform.python_version(),
        "os": f"{platform.system()}-{platform.release()}-{platform.machine()}",
        "cpu": cpu_brand,
        "ram_gib": ram_gib,
        "pdf_extractor": pdf_extractor,
    }


def run_okf_benchmark(
    args: argparse.Namespace,
    repo_root: Path,
    work_dir: Path,
    out_json_path: Path,
) -> int:
    env_info = detect_environment(repo_root)
    print(f"[okf-bench] repo={repo_root} head={env_info['git_sha'][:12]}")

    if args.binary:
        binary_path = Path(args.binary).resolve()
    else:
        binary_path = work_dir / "treedb-repo-mcp"
        build_env = os.environ.copy()
        build_env["GOWORK"] = "off"
        build_env["CGO_ENABLED"] = "0"
        print("[okf-bench] building treedb-repo-mcp (CGO_ENABLED=0)...")
        subprocess.run(
            ["go", "build", "-trimpath", "-o", str(binary_path), "./cmd/treedb-repo-mcp"],
            cwd=str(repo_root),
            env=build_env,
            check=True,
        )

    corpus_dir = work_dir / "okf-corpus"
    corpus_dir.mkdir(parents=True, exist_ok=True)
    acme_src = repo_root / "internal" / "okf" / "testdata" / "acme_retail"
    if not acme_src.is_dir():
        raise RuntimeError(f"acme_retail testdata not found at {acme_src}")
    acme_dst = corpus_dir / "acme_retail"
    shutil.copytree(acme_src, acme_dst)
    # Keep okf:fresh expectations calendar-independent by shifting fixed
    # stale_after dates in the copied benchmark corpus to today + 365 days.
    future_stale_after = time.strftime("%Y-%m-%dT00:00:00Z", time.gmtime(time.time() + 365 * 86400))
    for md_file in acme_dst.rglob("*.md"):
        content = md_file.read_text(encoding="utf-8", errors="replace")
        updated = re.sub(r"(?m)^(stale_after:\s*)2026-12-31T00:00:00Z\b", rf"\g<1>{future_stale_after}", content)
        if updated != content:
            md_file.write_text(updated, encoding="utf-8")

    mounted_bundles = ["acme_retail"]
    upstream_dir = Path(args.okf_upstream_dir).resolve() if args.okf_upstream_dir else None
    if upstream_dir and upstream_dir.is_dir():
        for name in ("ga4", "stackoverflow", "crypto_bitcoin"):
            src = upstream_dir / name
            if src.is_dir():
                shutil.copytree(src, corpus_dir / name)
                mounted_bundles.append(name)

    data_dir = work_dir / "okf-treedb-data"
    print(f"[okf-bench] syncing OKF bundles {mounted_bundles}...")
    cold_sync = run_timed_cmd(
        [str(binary_path), "sync", "--dir", str(corpus_dir), "--data-dir", str(data_dir), "--pdf-ocr", "off"]
    )
    treedb_wal_excl = dir_size_bytes(data_dir, exclude_wal=True)
    print(f"[okf-bench] cold sync: {cold_sync['wall_ms']}ms, WAL-excl={treedb_wal_excl:,} B")

    # Build raw unparsed Markdown SQLite FTS5 baseline for honest Recall@5 / MRR@10 lift comparison
    sqlite_db = work_dir / "okf_raw_fts5.sqlite"
    conn = sqlite3.connect(str(sqlite_db))
    conn.execute("CREATE VIRTUAL TABLE docs USING fts5(path, body)")
    raw_files = 0
    for p in sorted(corpus_dir.rglob("*.md")):
        if any(part.startswith(".") for part in p.relative_to(corpus_dir).parts):
            continue
        rel = p.relative_to(corpus_dir).as_posix()
        txt = p.read_text(encoding="utf-8", errors="replace")
        conn.execute("INSERT INTO docs(path, body) VALUES (?, ?)", (rel, txt))
        raw_files += 1
    conn.commit()

    def sqlite_search_raw(query: str, top_k: int = 10) -> list[str]:
        tokens = [t for t in re.findall(r"[A-Za-z0-9_]+", query) if t]
        if not tokens:
            return []
        fts_q = " OR ".join(f'"{t}"' for t in tokens)
        rows = conn.execute(
            "SELECT path FROM docs WHERE docs MATCH ? ORDER BY bm25(docs) LIMIT ?",
            (fts_q, top_k),
        ).fetchall()
        return [r[0] for r in rows]

    # >= 20 competency queries spanning type/tag scoping, deprecated-to-current ranking,
    # trust/freshness filtering, multi-hop lineage, and doc_graph(mode="okf").
    okf_ranked_queries: list[dict[str, Any]] = [
        {"id": "q01_type_attested", "cat": "type_tag", "query": 'okf:type="Attested Computation"', "raw_query": "Attested Computation", "expected": ["acme_retail/computations/revenue-ytd.md", "acme_retail/computations/gross-margin-period.md"]},
        {"id": "q02_type_metric", "cat": "type_tag", "query": "okf:type=Metric okf:bundle=acme_retail", "raw_query": "Metric", "expected": ["acme_retail/metrics/revenue.md", "acme_retail/metrics/gross-margin.md"]},
        {"id": "q03_type_policy", "cat": "type_tag", "query": "okf:type=Policy revenue recognition", "raw_query": "Policy revenue recognition", "expected": ["acme_retail/policies/revenue-recognition.md"]},
        {"id": "q04_type_table", "cat": "type_tag", "query": 'okf:type="BigQuery Table" orders', "raw_query": "BigQuery Table orders", "expected": ["acme_retail/tables/orders.md"]},
        {"id": "q05_type_skill", "cat": "type_tag", "query": "okf:type=Skill bigquery", "raw_query": "Skill bigquery", "expected": ["acme_retail/skills/run-on-bq.md"]},
        {"id": "q06_tag_headline", "cat": "type_tag", "query": "okf:tag=headline-metric okf:bundle=acme_retail", "raw_query": "headline metric", "expected": ["acme_retail/metrics/revenue.md", "acme_retail/metrics/gross-margin.md"]},
        {"id": "q07_tag_finance_margin", "cat": "type_tag", "query": "okf:tag=finance okf:tag=margin okf:status=stable", "raw_query": "finance margin stable", "expected": ["acme_retail/metrics/gross-margin.md"]},
        {"id": "q08_tag_revenue", "cat": "type_tag", "query": "okf:tag=revenue okf:type=Metric", "raw_query": "revenue metric", "expected": ["acme_retail/metrics/revenue.md"]},
        {"id": "q09_deprecated_ranking", "cat": "deprecation", "query": "gross margin", "raw_query": "gross margin", "expected": ["acme_retail/metrics/gross-margin.md"], "must_rank_first": "acme_retail/metrics/gross-margin.md"},
        {"id": "q10_deprecated_only", "cat": "deprecation", "query": "okf:status=deprecated gross margin", "raw_query": "deprecated gross margin", "expected": ["acme_retail/metrics/gross-margin-legacy.md"], "must_rank_first": "acme_retail/metrics/gross-margin-legacy.md"},
        {"id": "q11_status_current_alias", "cat": "deprecation", "query": "okf:status=current gross margin", "raw_query": "current gross margin", "expected": ["acme_retail/metrics/gross-margin.md"], "must_rank_first": "acme_retail/metrics/gross-margin.md"},
        {"id": "q12_status_any_legacy", "cat": "deprecation", "query": "okf:status=any product cost only legacy", "raw_query": "product cost only legacy", "expected": ["acme_retail/metrics/gross-margin-legacy.md"]},
        {"id": "q13_trust_human_metric", "cat": "trust_fresh", "query": "okf:trust=human okf:type=Metric okf:bundle=acme_retail", "raw_query": "human verified metric", "expected": ["acme_retail/metrics/revenue.md", "acme_retail/metrics/gross-margin.md"]},
        {"id": "q14_trust_human_fresh", "cat": "trust_fresh", "query": "okf:trust=human okf:fresh okf:type=Metric revenue", "raw_query": "human fresh revenue", "expected": ["acme_retail/metrics/revenue.md"]},
        {"id": "q15_fresh_policy", "cat": "trust_fresh", "query": "okf:fresh okf:type=Policy margin", "raw_query": "fresh policy margin", "expected": ["acme_retail/policies/margin-standard.md"]},
        {"id": "q16_attested_revenue_ytd", "cat": "type_tag", "query": 'okf:type="Attested Computation" revenue', "raw_query": "Attested Computation revenue", "expected": ["acme_retail/computations/revenue-ytd.md"], "must_rank_first": "acme_retail/computations/revenue-ytd.md"},
        {"id": "q17_attested_gross_margin", "cat": "type_tag", "query": 'okf:type="Attested Computation" margin', "raw_query": "Attested Computation margin", "expected": ["acme_retail/computations/gross-margin-period.md"], "must_rank_first": "acme_retail/computations/gross-margin-period.md"},
        {"id": "q18_bundle_scoped_orders", "cat": "type_tag", "query": 'okf:bundle=acme_retail okf:type="BigQuery Table" net_amount', "raw_query": "acme_retail BigQuery Table net_amount", "expected": ["acme_retail/tables/orders.md"]},
    ]
    if "ga4" in mounted_bundles:
        okf_ranked_queries.append({"id": "q19_upstream_ga4", "cat": "upstream", "query": "okf:bundle=ga4 event", "raw_query": "ga4 event", "expected_prefix": "ga4/"})
    if "stackoverflow" in mounted_bundles:
        okf_ranked_queries.append({"id": "q20_upstream_so", "cat": "upstream", "query": "okf:bundle=stackoverflow posts", "raw_query": "stackoverflow posts", "expected_prefix": "stackoverflow/"})
    if "crypto_bitcoin" in mounted_bundles:
        okf_ranked_queries.append({"id": "q21_upstream_btc", "cat": "upstream", "query": "okf:bundle=crypto_bitcoin transactions", "raw_query": "crypto_bitcoin transactions", "expected_prefix": "crypto_bitcoin/"})

    graph_queries: list[dict[str, Any]] = [
        {"id": "g01_path_attester", "mode": "path", "args": {"mode": "path", "path": "acme_retail/metrics/revenue.md", "target_path": "acme_retail/attesters/sql_equality.py", "depth": 4}, "min_hops": 2},
        {"id": "g02_path_policy", "mode": "path", "args": {"mode": "path", "path": "acme_retail/metrics/revenue.md", "target_path": "acme_retail/policies/revenue-recognition.md", "depth": 4}, "min_hops": 1},
        {"id": "g03_citations_revenue", "mode": "citations", "args": {"mode": "citations", "path": "acme_retail/metrics/revenue.md"}, "min_edges": 2},
        {"id": "g04_cited_by_orders", "mode": "cited_by", "args": {"mode": "cited_by", "path": "acme_retail/tables/orders.md"}, "min_edges": 1},
    ]

    session = MCPStdioSession(
        [str(binary_path), "mcp", "--dir", str(corpus_dir), "--data-dir", str(data_dir), "--profile=docs"]
    )
    try:
        _, init_ms = session.request("initialize", {"protocolVersion": "2025-03-26"})
        tools_resp, tools_ms = session.request("tools/list", {})
        tools_list_raw = json.dumps(tools_resp, separators=(",", ":")).encode("utf-8")
        tools_list_bytes = len(tools_list_raw)
        tools_names = [t["name"] for t in tools_resp.get("result", {}).get("tools", [])]

        treedb_ranked: list[dict[str, Any]] = []
        raw_ranked: list[dict[str, Any]] = []
        for q in okf_ranked_queries:
            txt, lat_ms = session.call_tool("search", {"query": q["query"], "top_k": 10, "response_mode": "locations"})
            payload = json.loads(txt)
            hits = payload.get("hits") or []
            paths = [h.get("path", "") for h in hits]

            t0 = time.perf_counter()
            raw_paths = sqlite_search_raw(q["raw_query"], top_k=10)
            raw_lat_ms = (time.perf_counter() - t0) * 1000.0

            def eval_paths(got_paths: list[str]) -> tuple[bool, bool, float]:
                if "expected_prefix" in q:
                    pref = q["expected_prefix"]
                    rank = next((i + 1 for i, p in enumerate(got_paths) if p.startswith(pref)), 0)
                else:
                    exp = set(q["expected"])
                    rank = next((i + 1 for i, p in enumerate(got_paths) if p in exp), 0)
                r1 = rank == 1
                if "must_rank_first" in q:
                    r1 = bool(got_paths) and got_paths[0] == q["must_rank_first"]
                    if not r1:
                        rank = next((i + 1 for i, p in enumerate(got_paths) if p == q["must_rank_first"]), 0)
                r5 = 1 <= rank <= 5
                rr = (1.0 / rank) if (1 <= rank <= 10) else 0.0
                return r1, r5, rr

            t_r1, t_r5, t_rr = eval_paths(paths)
            b_r1, b_r5, b_rr = eval_paths(raw_paths)
            treedb_ranked.append({"id": q["id"], "cat": q["cat"], "hit_at_1": t_r1, "hit_at_5": t_r5, "rr": t_rr, "latency_ms": round(lat_ms, 2), "top3": paths[:3]})
            raw_ranked.append({"id": q["id"], "cat": q["cat"], "hit_at_1": b_r1, "hit_at_5": b_r5, "rr": b_rr, "latency_ms": round(raw_lat_ms, 2), "top3": raw_paths[:3]})

        # Multi-hop & citation graph queries
        graph_out: list[dict[str, Any]] = []
        for gq in graph_queries:
            txt, lat_ms = session.call_tool("doc_graph", gq["args"])
            dg = json.loads(txt)
            if gq["mode"] == "path":
                hops = dg.get("path_hops") or []
                passed = bool(dg.get("found")) and len(hops) >= gq["min_hops"]
                graph_out.append({"id": gq["id"], "mode": gq["mode"], "passed": passed, "hops": len(hops), "latency_ms": round(lat_ms, 2)})
            else:
                edges = dg.get("edges") or []
                passed = len(edges) >= gq["min_edges"]
                graph_out.append({"id": gq["id"], "mode": gq["mode"], "passed": passed, "edges": len(edges), "latency_ms": round(lat_ms, 2)})

        # Warm doc_graph(mode="okf") latency (3 warmup + 20 measured calls)
        for _ in range(3):
            session.call_tool("doc_graph", {"mode": "okf", "top_k": 20})
        okf_graph_lats: list[float] = []
        last_okf_payload: dict[str, Any] = {}
        for _ in range(20):
            txt, lat_ms = session.call_tool("doc_graph", {"mode": "okf", "top_k": 20})
            okf_graph_lats.append(lat_ms)
            last_okf_payload = json.loads(txt)
    finally:
        session.close()
        conn.close()

    def summarize(items: list[dict[str, Any]]) -> dict[str, Any]:
        n = max(1, len(items))
        return {
            "count": len(items),
            "recall_at_1": round(sum(1 for x in items if x["hit_at_1"]) / n, 4),
            "recall_at_5": round(sum(1 for x in items if x["hit_at_5"]) / n, 4),
            "mrr_at_10": round(sum(x["rr"] for x in items) / n, 4),
            "p50_ms": round(percentile([x["latency_ms"] for x in items], 0.50), 2),
            "p95_ms": round(percentile([x["latency_ms"] for x in items], 0.95), 2),
        }

    t_sum = summarize(treedb_ranked)
    b_sum = summarize(raw_ranked)
    okf_p50 = round(percentile(okf_graph_lats, 0.50), 2)
    okf_p95 = round(percentile(okf_graph_lats, 0.95), 2)
    bundles_reported = last_okf_payload.get("okf_bundles") or []

    print(
        f"[okf-bench] MCP --profile=docs: tools={len(tools_names)} tools_list_bytes={tools_list_bytes} B | "
        f"doc_graph(mode=okf) p50={okf_p50}ms p95={okf_p95}ms bundles={len(bundles_reported)}"
    )
    print(
        f"[okf-bench] TreeDB OKF ({t_sum['count']}q): R@1={t_sum['recall_at_1']} R@5={t_sum['recall_at_5']} MRR@10={t_sum['mrr_at_10']} p50={t_sum['p50_ms']}ms | "
        f"Raw Markdown FTS5: R@1={b_sum['recall_at_1']} R@5={b_sum['recall_at_5']} MRR@10={b_sum['mrr_at_10']}"
    )
    print(
        f"[okf-bench] doc_graph lineage/citations: passed={sum(1 for x in graph_out if x['passed'])}/{len(graph_out)}"
    )

    results = {
        "benchmark": "okf-v0.3-retrieval",
        "environment": env_info,
        "bundles_mounted": mounted_bundles,
        "raw_md_files": raw_files,
        "cold_sync_ms": cold_sync["wall_ms"],
        "treedb_wal_excl_bytes": treedb_wal_excl,
        "mcp_docs_profile": {
            "tool_count": len(tools_names),
            "tools": tools_names,
            "tools_list_bytes": tools_list_bytes,
            "initialize_ms": round(init_ms, 2),
            "tools_list_ms": round(tools_ms, 2),
        },
        "treedb_okf_retrieval": t_sum,
        "raw_markdown_fts5_baseline": b_sum,
        "lift": {
            "recall_at_1_delta": round(t_sum["recall_at_1"] - b_sum["recall_at_1"], 4),
            "recall_at_5_delta": round(t_sum["recall_at_5"] - b_sum["recall_at_5"], 4),
            "mrr_at_10_delta": round(t_sum["mrr_at_10"] - b_sum["mrr_at_10"], 4),
        },
        "doc_graph_okf": {
            "warm_calls": len(okf_graph_lats),
            "p50_ms": okf_p50,
            "p95_ms": okf_p95,
            "bundles_count": len(bundles_reported),
            "bundles": [
                {
                    "bundle_root": b.get("bundle_root", ""),
                    "okf_version": b.get("okf_version", ""),
                    "conformant": b.get("conformant", False),
                    "concept_count": b.get("concept_count", 0),
                    "error_count": b.get("error_count", 0),
                    "warning_count": b.get("warning_count", 0),
                    "broken_link_count": b.get("broken_link_count", 0),
                }
                for b in bundles_reported
            ],
        },
        "doc_graph_lineage": graph_out,
        "ranked_queries_treedb": treedb_ranked,
        "ranked_queries_raw_fts5": raw_ranked,
    }
    out_json_path.parent.mkdir(parents=True, exist_ok=True)
    out_json_path.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
    print(f"[okf-bench] wrote {out_json_path}")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description="Reproducible mixed-format document retrieval benchmark.")
    parser.add_argument("--binary", default="", help="Optional prebuilt treedb-repo-mcp binary path.")
    parser.add_argument("--queries", default="", help="Path to queries.json (default: sibling queries.json).")
    parser.add_argument("--out-json", default="", help="Output results.json path (default: sibling results.json).")
    parser.add_argument("--work-dir", default="", help="Optional temp working directory.")
    parser.add_argument("--keep-temp", action="store_true", help="Keep temporary corpus/DB/pack directories.")
    parser.add_argument("--okf", action="store_true", help="Run OKF v0.3 retrieval, deprecation ranking, lineage, and doc_graph(mode=okf) benchmark.")
    parser.add_argument("--okf-upstream-dir", default="", help="Optional directory containing upstream OKF bundles (ga4, stackoverflow, crypto_bitcoin).")
    parser.add_argument("--sqlite-ingest-worker", nargs=2, metavar=("CORPUS", "DB"), help=argparse.SUPPRESS)
    args = parser.parse_args()

    if args.sqlite_ingest_worker:
        sqlite_ingest_worker(Path(args.sqlite_ingest_worker[0]), Path(args.sqlite_ingest_worker[1]))
        return 0

    bench_dir = Path(__file__).resolve().parent
    repo_root = bench_dir.parent.parent
    queries_path = Path(args.queries) if args.queries else (bench_dir / "queries.json")
    default_out_name = "results_okf.json" if args.okf else "results.json"
    out_json_path = Path(args.out_json) if args.out_json else (bench_dir / default_out_name)

    if args.okf:
        created_temp = False
        if args.work_dir:
            work_dir = Path(args.work_dir).resolve()
            work_dir.mkdir(parents=True, exist_ok=True)
            for stale_name in ("okf-corpus", "okf-treedb-data", "okf_raw_fts5.sqlite"):
                stale_path = work_dir / stale_name
                if stale_path.is_dir():
                    shutil.rmtree(stale_path)
                elif stale_path.exists():
                    stale_path.unlink()
        else:
            work_dir = Path(tempfile.mkdtemp(prefix="treedb_okf_bench_"))
            created_temp = True
        try:
            return run_okf_benchmark(args, repo_root, work_dir, out_json_path)
        finally:
            if created_temp and not args.keep_temp:
                shutil.rmtree(work_dir, ignore_errors=True)

    queries_doc = json.loads(queries_path.read_text(encoding="utf-8"))
    queries: list[dict[str, Any]] = queries_doc["queries"]

    created_temp = False
    if args.work_dir:
        work_dir = Path(args.work_dir).resolve()
        work_dir.mkdir(parents=True, exist_ok=True)
        # Always start cold measurements with fresh corpus, DB, pack, and cache state.
        for stale_name in ("corpus", "treedb-data", "pack-out", "remote-range-cache", "empty-cwd", "baseline_fts5.sqlite"):
            stale_path = work_dir / stale_name
            if stale_path.is_dir():
                shutil.rmtree(stale_path)
            elif stale_path.exists():
                stale_path.unlink()
    else:
        work_dir = Path(tempfile.mkdtemp(prefix="treedb_doc_bench_"))
        created_temp = True

    try:
        env_info = detect_environment(repo_root)
        print(f"[bench] repo={repo_root} head={env_info['git_sha'][:12]} pdf_extractor={env_info['pdf_extractor']}")

        # 0. Build treedb-repo-mcp (CGO_ENABLED=0) unless --binary provided
        if args.binary:
            binary_path = Path(args.binary).resolve()
        else:
            binary_path = work_dir / "treedb-repo-mcp"
            build_env = os.environ.copy()
            build_env["GOWORK"] = "off"
            build_env["CGO_ENABLED"] = "0"
            print("[bench] building treedb-repo-mcp (CGO_ENABLED=0)...")
            subprocess.run(
                ["go", "build", "-trimpath", "-o", str(binary_path), "./cmd/treedb-repo-mcp"],
                cwd=str(repo_root),
                env=build_env,
                check=True,
            )

        # 1. Generate deterministic mixed-format corpus
        corpus_dir = work_dir / "corpus"
        print("[bench] generating deterministic 22-document mixed-format corpus...")
        corpus_stats = generate_corpus(corpus_dir)
        print(
            f"[bench] corpus: {corpus_stats['total_files']} files, "
            f"{corpus_stats['total_units']} units, {corpus_stats['raw_bytes']:,} bytes"
        )

        # 2. Cold sync
        data_dir = work_dir / "treedb-data"
        print("[bench] running cold sync...")
        cold_sync = run_timed_cmd(
            [str(binary_path), "sync", "--dir", str(corpus_dir), "--data-dir", str(data_dir), "--pdf-ocr", "off"]
        )
        treedb_total_bytes = dir_size_bytes(data_dir, exclude_wal=False)
        treedb_wal_excl_bytes = dir_size_bytes(data_dir, exclude_wal=True)
        print(
            f"[bench] cold sync: {cold_sync['wall_s']}s, peak RSS={cold_sync['peak_rss_mib']} MiB, "
            f"WAL-excl={treedb_wal_excl_bytes:,} B (total={treedb_total_bytes:,} B)"
        )

        # 3. Unchanged resync
        print("[bench] running unchanged resync...")
        resync = run_timed_cmd(
            [str(binary_path), "sync", "--dir", str(corpus_dir), "--data-dir", str(data_dir), "--pdf-ocr", "off"]
        )
        print(f"[bench] unchanged resync: {resync['wall_ms']} ms, peak RSS={resync['peak_rss_mib']} MiB")

        # 4. Portable pack with --emit-remote-layout=true
        pack_dir = work_dir / "pack-out"
        print("[bench] building portable pack (--emit-remote-layout=true)...")
        pack_run = run_timed_cmd(
            [
                str(binary_path),
                "pack",
                "--dir",
                str(corpus_dir),
                "--data-dir",
                str(data_dir),
                "--out",
                str(pack_dir),
                "--emit-remote-layout=true",
                "--sync=false",
            ]
        )
        manifest = json.loads(pack_run["stdout"])
        verify_run = run_timed_cmd([str(binary_path), "verify-pack", "--dir", str(pack_dir)])
        verify_res = json.loads(verify_run["stdout"])
        if not verify_res.get("ok"):
            raise RuntimeError(f"verify-pack failed: {verify_res}")

        remote_segs = manifest.get("remote_segments", [])
        remote_seg_bytes = sum(int(s.get("bytes", 0)) for s in remote_segs)
        pack_metrics = {
            "wall_s": pack_run["wall_s"],
            "wall_ms": pack_run["wall_ms"],
            "archive_name": manifest["archive_name"],
            "full_archive_bytes": int(manifest["archive_bytes"]),
            "unpacked_bytes": int(manifest["unpacked_bytes"]),
            "remote_meta_archive_name": manifest["remote_index_archive_name"],
            "remote_meta_archive_bytes": int(manifest["remote_index_archive_bytes"]),
            "remote_segment_count": len(remote_segs),
            "remote_segment_total_bytes": remote_seg_bytes,
            "files_indexed": int(manifest.get("files_indexed", 0)),
            "chunks_indexed": int(manifest.get("chunks_indexed", 0)),
            "verify_ok": bool(verify_res.get("ok")),
            "remote_layout_verified": bool(verify_res.get("remote_layout_verified")),
        }
        print(
            f"[bench] pack: full={pack_metrics['full_archive_bytes']:,} B, "
            f"meta={pack_metrics['remote_meta_archive_bytes']:,} B, "
            f"segments={pack_metrics['remote_segment_count']} ({remote_seg_bytes:,} B)"
        )

        # 5. Live MCP (--profile=docs) retrieval quality & latency
        print("[bench] evaluating live MCP (--profile=docs) across 26 labeled queries...")
        session = MCPStdioSession(
            [str(binary_path), "mcp", "--readonly", "--dir", str(corpus_dir), "--data-dir", str(data_dir), "--profile=docs"]
        )
        try:
            init_resp, init_ms = session.request("initialize", {"protocolVersion": "2025-03-26"})
            tools_resp, tools_ms = session.request("tools/list")
            tools_list_raw = json.dumps(tools_resp, separators=(",", ":"))
            tools_names = [t["name"] for t in tools_resp.get("result", {}).get("tools", [])]

            ranked_results: list[dict[str, Any]] = []
            outline_results: list[dict[str, Any]] = []
            graph_results: list[dict[str, Any]] = []
            by_cat_ranked: dict[str, list[dict[str, Any]]] = {}

            for q in queries:
                tool = q["tool"]
                if tool == "search":
                    text, lat_ms = session.call_tool(
                        "search",
                        {"query": q["query"], "response_mode": "passage", "top_k": 5},
                    )
                    hits = extract_ranked_hits_from_mcp_text(text)
                    paths = []
                    for h in hits:
                        if h["path"] not in paths:
                            paths.append(h["path"])
                    sc = score_ranked(paths, q["expected_paths"])
                    gt = score_hit_ground_truth(hits, q)
                    rec = {
                        "id": q["id"],
                        "category": q["category"],
                        "tool": tool,
                        "latency_ms": round(lat_ms, 2),
                        "top_paths": paths[:5],
                        **sc,
                        **gt,
                    }
                    ranked_results.append(rec)
                    by_cat_ranked.setdefault(q["category"], []).append(rec)
                elif tool == "phrase_search":
                    text, lat_ms = session.call_tool(
                        "phrase_search",
                        {"phrase": q["query"], "top_k": 5},
                    )
                    hits = extract_ranked_hits_from_mcp_text(text)
                    paths = []
                    for h in hits:
                        if h["path"] not in paths:
                            paths.append(h["path"])
                    sc = score_ranked(paths, q["expected_paths"])
                    gt = score_hit_ground_truth(hits, q)
                    rec = {
                        "id": q["id"],
                        "category": q["category"],
                        "tool": tool,
                        "latency_ms": round(lat_ms, 2),
                        "top_paths": paths[:5],
                        **sc,
                        **gt,
                    }
                    ranked_results.append(rec)
                    by_cat_ranked.setdefault(q["category"], []).append(rec)
                elif tool == "get_file_context":
                    text, lat_ms = session.call_tool(
                        "get_file_context",
                        {"path": q["path"], "outline": True},
                    )
                    ctx = json.loads(text)
                    outline = ctx.get("outline") or {}
                    captions = outline.get("captions") or []
                    cap_labels = [c.get("label", "") for c in captions]
                    doc_ids = outline.get("doc_ids") or []
                    passed = (
                        int(outline.get("page_count", 0)) >= int(q.get("expected_min_pages", 1))
                        and all(lbl in cap_labels for lbl in q.get("expected_caption_labels", []))
                        and all(did in doc_ids for did in q.get("expected_doc_ids", []))
                    )
                    outline_results.append(
                        {
                            "id": q["id"],
                            "path": q["path"],
                            "latency_ms": round(lat_ms, 2),
                            "page_count": int(outline.get("page_count", 0)),
                            "captions_found": cap_labels,
                            "doc_ids": doc_ids,
                            "passed": passed,
                        }
                    )
                elif tool == "doc_graph":
                    dg_args: dict[str, Any] = {"mode": q["mode"]}
                    for k in ("path", "target", "target_path", "depth", "top_k"):
                        if k in q:
                            dg_args[k] = q[k]
                    text, lat_ms = session.call_tool("doc_graph", dg_args)
                    dg = json.loads(text)
                    passed = False
                    detail: dict[str, Any] = {}
                    if q["mode"] == "summary":
                        summary_obj = dg.get("summary") or {}
                        total_edges = int(dg.get("total_edges") or summary_obj.get("total_edges") or 0)
                        passed = total_edges >= int(q.get("expected_min_edges", 1))
                        detail = {
                            "total_edges": total_edges,
                            "top_cited_count": len(summary_obj.get("most_cited") or summary_obj.get("top_cited") or []),
                        }
                    elif q["mode"] == "citations":
                        targets = [e.get("target_key", "") for e in (dg.get("edges") or [])]
                        passed = all(t in targets for t in q.get("expected_targets", []))
                        detail = {"targets": targets}
                    elif q["mode"] == "cited_by":
                        sources = [e.get("source_path", "") for e in (dg.get("edges") or [])]
                        passed = all(s in sources for s in q.get("expected_sources", []))
                        detail = {"sources": sources}
                    elif q["mode"] == "path":
                        hops = dg.get("path_hops") or dg.get("path") or []
                        passed = len(hops) >= int(q.get("expected_min_hops", 1))
                        detail = {"hops": len(hops)}
                    graph_results.append(
                        {
                            "id": q["id"],
                            "mode": q["mode"],
                            "latency_ms": round(lat_ms, 2),
                            "passed": passed,
                            **detail,
                        }
                    )
        finally:
            session.close()

        # CLI cold-process query spot check (3 queries)
        cli_lats: list[float] = []
        for q in queries[:3]:
            cli_res = run_timed_cmd(
                [str(binary_path), "query", "--direct", "--dir", str(corpus_dir), "--data-dir", str(data_dir), q["query"]]
            )
            cli_lats.append(cli_res["wall_ms"])

        mcp_ranked_summary = summarize_ranked(ranked_results)
        outline_p50 = round(percentile([x["latency_ms"] for x in outline_results], 0.50), 2)
        graph_p50 = round(percentile([x["latency_ms"] for x in graph_results], 0.50), 2)
        print(
            f"[bench] MCP ranked ({mcp_ranked_summary['count']}q): "
            f"R@1={mcp_ranked_summary['recall_at_1']} R@5={mcp_ranked_summary['recall_at_5']} "
            f"MRR={mcp_ranked_summary['mrr']} p50={mcp_ranked_summary['p50_ms']}ms | "
            f"outline p50={outline_p50}ms | doc_graph p50={graph_p50}ms"
        )

        # 6. Zero-server HTTP Range benchmark (cold vs warm)
        print("[bench] running zero-server HTTP Range benchmark (cold vs warm)...")
        http_srv, range_metrics, base_url = start_range_http_server(pack_dir, manifest["archive_name"])
        empty_cwd = work_dir / "empty-cwd"
        empty_cwd.mkdir(parents=True, exist_ok=True)
        range_cache_dir = work_dir / "remote-range-cache"

        range_probe_calls = [
            ("search", {"query": "copy-on-write compaction depth write amplification leaf pages", "response_mode": "passage", "top_k": 5}),
            ("search", {"query": "quorum_headroom_tb nvme_endurance_dwpd cold_tier_zstd_ratio", "response_mode": "passage", "top_k": 5}),
            ("phrase_search", {"phrase": "deterministic shadow-page checkpoint commits", "top_k": 5}),
            ("get_file_context", {"path": "papers/arxiv_2401_10412_storage_engine.pdf", "outline": True}),
            ("doc_graph", {"mode": "cited_by", "target": "arXiv:2401.10412"}),
        ]

        def run_range_probe() -> dict[str, Any]:
            range_metrics.reset()
            t_start = time.perf_counter()
            sess = MCPStdioSession(
                [
                    str(binary_path),
                    "mcp",
                    "--pack",
                    base_url,
                    "--remote-range",
                    "--cache-dir",
                    str(range_cache_dir),
                    "--profile=docs",
                ],
                cwd=empty_cwd,
            )
            call_lats: list[float] = []
            try:
                sess.request("initialize", {"protocolVersion": "2025-03-26"})
                for name, arg_dict in range_probe_calls:
                    txt, lms = sess.call_tool(name, arg_dict)
                    if not txt.strip():
                        raise RuntimeError(f"Empty remote-range response for {name}")
                    call_lats.append(lms)
            finally:
                sess.close()
            total_ms = (time.perf_counter() - t_start) * 1000.0
            return {
                "total_wall_ms": round(total_ms, 2),
                "query_p50_ms": round(percentile(call_lats, 0.50), 2),
                "query_latencies_ms": [round(x, 2) for x in call_lats],
                "range_requests": range_metrics.range_requests,
                "range_bytes": range_metrics.range_bytes,
                "meta_requests": range_metrics.meta_requests,
                "meta_bytes": range_metrics.meta_bytes,
                "full_archive_requests": range_metrics.full_archive_requests,
            }

        try:
            cold_range = run_range_probe()
            warm_range = run_range_probe()
        finally:
            http_srv.shutdown()
            http_srv.server_close()

        local_seg_files = [
            str(p.relative_to(range_cache_dir))
            for p in range_cache_dir.rglob("*")
            if p.is_file() and p.suffix.lower() in (".log", ".tca")
        ]
        if local_seg_files:
            raise RuntimeError(f"Unexpected local .log/.tca files in remote-range cache: {local_seg_files}")
        if cold_range["full_archive_requests"] != 0 or warm_range["full_archive_requests"] != 0:
            raise RuntimeError("Full archive was unexpectedly requested during remote-range mode")
        if warm_range["range_requests"] != 0:
            raise RuntimeError(f"Expected 0 warm Range requests, got {warm_range['range_requests']}")

        print(
            f"[bench] remote-range cold: reqs={cold_range['range_requests']} "
            f"bytes={cold_range['range_bytes']:,} wall={cold_range['total_wall_ms']}ms | "
            f"warm: reqs={warm_range['range_requests']} bytes={warm_range['range_bytes']} "
            f"wall={warm_range['total_wall_ms']}ms | local_log_tca={len(local_seg_files)}"
        )

        # 7. Honest Local Baseline: Pure-Stdlib Python + SQLite FTS5
        print("[bench] running local SQLite FTS5 baseline...")
        sqlite_db = work_dir / "baseline_fts5.sqlite"
        sqlite_results = evaluate_sqlite_baseline(corpus_dir, sqlite_db, queries)
        print(
            f"[bench] SQLite FTS5: ingest={sqlite_results['ingest_wall_s']}s "
            f"RSS={sqlite_results['ingest_peak_rss_mib']} MiB DB={sqlite_results['db_bytes']:,} B | "
            f"R@1={sqlite_results['ranked_summary']['recall_at_1']} "
            f"R@5={sqlite_results['ranked_summary']['recall_at_5']} "
            f"MRR={sqlite_results['ranked_summary']['mrr']} "
            f"p50={sqlite_results['ranked_summary']['p50_ms']}ms"
        )

        results: dict[str, Any] = {
            "benchmark": "mixed-format-doc-retrieval",
            "version": "1.0",
            "environment": env_info,
            "corpus": corpus_stats,
            "treedb": {
                "cold_sync": {
                    "wall_s": cold_sync["wall_s"],
                    "wall_ms": cold_sync["wall_ms"],
                    "peak_rss_bytes": cold_sync["peak_rss_bytes"],
                    "peak_rss_mib": cold_sync["peak_rss_mib"],
                    "disk_wal_excluded_bytes": treedb_wal_excl_bytes,
                    "disk_total_bytes": treedb_total_bytes,
                    "disk_to_raw_ratio": round(treedb_wal_excl_bytes / max(1, corpus_stats["raw_bytes"]), 2),
                },
                "unchanged_resync": {
                    "wall_s": resync["wall_s"],
                    "wall_ms": resync["wall_ms"],
                    "peak_rss_bytes": resync["peak_rss_bytes"],
                    "peak_rss_mib": resync["peak_rss_mib"],
                },
                "portable_pack": pack_metrics,
                "mcp_docs_profile": {
                    "tool_count": len(tools_names),
                    "tools": tools_names,
                    "tools_list_bytes": len(tools_list_raw),
                    "initialize_ms": round(init_ms, 2),
                    "tools_list_ms": round(tools_ms, 2),
                },
                "retrieval": {
                    "ranked_summary": mcp_ranked_summary,
                    "by_category": {cat: summarize_ranked(items) for cat, items in sorted(by_cat_ranked.items())},
                    "page_ground_truth": {
                        "count": sum(1 for x in ranked_results if "page_hit_at_5" in x),
                        "hit_at_1": sum(1 for x in ranked_results if x.get("page_hit_at_1")),
                        "hit_at_5": sum(1 for x in ranked_results if x.get("page_hit_at_5")),
                    },
                    "caption_ground_truth": {
                        "count": sum(1 for x in ranked_results if "caption_hit_at_5" in x),
                        "hit_at_1": sum(1 for x in ranked_results if x.get("caption_hit_at_1")),
                        "hit_at_5": sum(1 for x in ranked_results if x.get("caption_hit_at_5")),
                    },
                    "outline": {
                        "count": len(outline_results),
                        "passed": sum(1 for x in outline_results if x["passed"]),
                        "p50_ms": outline_p50,
                        "queries": outline_results,
                    },
                    "doc_graph": {
                        "count": len(graph_results),
                        "passed": sum(1 for x in graph_results if x["passed"]),
                        "p50_ms": graph_p50,
                        "queries": graph_results,
                    },
                    "cli_cold_search_p50_ms": round(percentile(cli_lats, 0.50), 2),
                    "ranked_queries": ranked_results,
                },
                "remote_range": {
                    "probe_query_count": len(range_probe_calls),
                    "cold": cold_range,
                    "warm": warm_range,
                    "local_log_or_tca_files": len(local_seg_files),
                },
            },
            "sqlite_fts5_baseline": sqlite_results,
        }

        out_json_path.parent.mkdir(parents=True, exist_ok=True)
        out_json_path.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
        print(f"[bench] wrote {out_json_path}")
        return 0
    finally:
        if created_temp and not args.keep_temp:
            shutil.rmtree(work_dir, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
