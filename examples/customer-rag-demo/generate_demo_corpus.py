#!/usr/bin/env python3
"""Generate a self-contained private B2B sales tenant workspace for TreeDB RAG demo.

Uses only Python 3 standard library (no external dependencies) to create:
  - crm_accounts.sql                 (PostgreSQL dump with CREATE TABLE + INSERT + COPY)
  - docs/battlecard_vs_rivaldb.docx  (OOXML Word battlecard with headings + comparison table)
  - docs/q4_enterprise_pricing.xlsx  (OOXML Excel workbook with Tiers & Discounts sheets)
  - docs/rfp_security_compliance.pdf (Multi-page PDF 1.4 with /Outlines + Figure/Table captions)
  - docs/call_transcript_globex.md   (Markdown call transcript cross-referencing PDF & battlecard)
"""

import argparse
import os
import zipfile
from pathlib import Path
from xml.sax.saxutils import escape


CRM_SQL = """\
-- PostgreSQL database dump (synthetic B2B sales tenant: acme-sales-tenant)
SET statement_timeout = 0;
SET standard_conforming_strings = on;

CREATE TABLE public.accounts (
    account_id text NOT NULL,
    company_name text NOT NULL,
    segment text NOT NULL,
    stage text NOT NULL,
    arr_usd integer NOT NULL,
    seat_count integer NOT NULL,
    region text NOT NULL,
    owner text NOT NULL,
    renewal_quarter text NOT NULL,
    primary_competitor text NOT NULL
);

INSERT INTO public.accounts (account_id, company_name, segment, stage, arr_usd, seat_count, region, owner, renewal_quarter, primary_competitor) VALUES
    ('acct-globex', 'Globex Financial Systems', 'Enterprise', 'Procurement', 420000, 350, 'US-East', 'maya.lin', '2026-Q4', 'RivalDB Cloud'),
    ('acct-initech', 'Initech Logistics Group', 'Enterprise', 'Security-Review', 285000, 220, 'US-West', 'david.cho', '2026-Q4', 'LegacySearch ES'),
    ('acct-soylent', 'Soylent BioLabs', 'Mid-Market', 'Technical-Eval', 145000, 110, 'EU-Central', 'elena.rossi', '2027-Q1', 'RivalDB Cloud'),
    ('acct-umbrella', 'Umbrella Health Systems', 'Enterprise', 'Closed-Won', 610000, 500, 'US-East', 'maya.lin', '2027-Q2', 'PineVector'),
    ('acct-hooli', 'Hooli Cloud Platforms', 'Enterprise', 'Negotiation', 540000, 420, 'US-West', 'david.cho', '2026-Q4', 'RivalDB Cloud'),
    ('acct-stark', 'Stark Aerospace Telemetry', 'Enterprise', 'Technical-Eval', 390000, 280, 'US-East', 'samir.patel', '2027-Q1', 'LegacySearch ES'),
    ('acct-wayne', 'Wayne Capital Partners', 'Mid-Market', 'Closed-Won', 180000, 140, 'US-East', 'elena.rossi', '2027-Q1', 'PineVector'),
    ('acct-cyberdyne', 'Cyberdyne Robotics GmbH', 'Enterprise', 'Security-Review', 475000, 360, 'EU-Central', 'samir.patel', '2026-Q4', 'RivalDB Cloud'),
    ('acct-acme', 'Acme Industries LLC', 'Enterprise', 'Renewal-Review', 520000, 380, 'US-East', 'maya.lin', '2026-Q4', 'RivalDB Cloud');

COPY public.accounts (account_id, company_name, segment, stage, arr_usd, seat_count, region, owner, renewal_quarter, primary_competitor) FROM stdin;
acct-massive\tMassive Dynamic Media\tMid-Market\tDiscovery\t95000\t75\tUS-West\tdavid.cho\t2027-Q2\tPineVector
acct-aperture\tAperture Semiconductor\tEnterprise\tProcurement\t510000\t400\tEU-Central\tmaya.lin\t2026-Q4\tRivalDB Cloud
\\.
"""


def write_docx(path: Path) -> None:
    """Write a minimal valid OOXML .docx battlecard."""
    paragraphs = [
        ("Heading1", "Competitive Battlecard: TreeDB Tenant MCP vs RivalDB Cloud"),
        ("Normal", "Updated for Q4 Enterprise Deals (Globex Financial, Hooli Cloud, Aperture Semiconductor)."),
        ("Heading2", "1. Why Engineering & Security Teams Reject RivalDB Cloud"),
        ("Normal", "RivalDB Cloud requires shipping private customer SQL dumps and PDFs to a multi-tenant SaaS cluster with per-GB vector hosting fees and mandatory VPC peering."),
        ("Normal", "By contrast, TreeDB compiles each customer tenant into a single encrypted, self-contained local database or static HTTP Range pack with zero always-on cluster tax."),
        ("Heading2", "2. Exact Differentiators for Procurement"),
        ("Normal", "Differentiator code: ZERO-SAAS-EGRESS. Every query executes inside the customer VPC or directly from static S3/R2 object storage via HTTP Range requests."),
        ("Normal", "Latency proof: Sub-5ms BM25F + structured query_facts filtering on a single Go binary (CGO_ENABLED=0) with no JVM heap tuning."),
        ("Normal", "See rfp_security_compliance.pdf Section 2 (SOC 2 Type II and Customer-Managed Keys) and q4_enterprise_pricing.xlsx (Enterprise Tier 3 volume discounts)."),
    ]

    table_rows = [
        ["Capability", "TreeDB Tenant MCP", "RivalDB Cloud"],
        ["Data Residency", "100% customer VPC or air-gapped binary", "Vendor SaaS control plane required"],
        ["Structured SQL + Docs", "Native --facts SQL/XLSX + PDF/DOCX BM25F", "Separate vector + SQL glue pipeline"],
        ["Cold Tenant Storage Cost", "$0 idle compute (static HTTP Range pack)", "$1,800/mo minimum per active cluster"],
        ["Audit & Reproducibility", "Deterministic SHA-256 pack manifest", "Mutable remote index state"],
    ]

    body_parts = []
    for style, text in paragraphs:
        body_parts.append(
            f'<w:p><w:pPr><w:pStyle w:val="{escape(style)}"/></w:pPr>'
            f'<w:r><w:t xml:space="preserve">{escape(text)}</w:t></w:r></w:p>'
        )

    tbl_xml = ["<w:tbl>"]
    for row in table_rows:
        tbl_xml.append("<w:tr>")
        for cell in row:
            tbl_xml.append(
                f'<w:tc><w:p><w:r><w:t xml:space="preserve">{escape(cell)}</w:t></w:r></w:p></w:tc>'
            )
        tbl_xml.append("</w:tr>")
    tbl_xml.append("</w:tbl>")
    body_parts.append("".join(tbl_xml))

    doc_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">'
        "<w:body>"
        + "".join(body_parts)
        + "</w:body></w:document>"
    )

    content_types = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">'
        '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
        '<Default Extension="xml" ContentType="application/xml"/>'
        '<Override PartName="/word/document.xml" '
        'ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>'
        "</Types>"
    )

    rels = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
        '<Relationship Id="rId1" '
        'Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" '
        'Target="word/document.xml"/>'
        "</Relationships>"
    )

    with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        zf.writestr("[Content_Types].xml", content_types)
        zf.writestr("_rels/.rels", rels)
        zf.writestr("word/document.xml", doc_xml)


def _col_letter(idx: int) -> str:
    letters = []
    idx += 1
    while idx:
        idx, rem = divmod(idx - 1, 26)
        letters.append(chr(65 + rem))
    return "".join(reversed(letters))


def _sheet_xml(rows: list[list[object]]) -> str:
    row_xml = []
    for r_idx, row in enumerate(rows, start=1):
        cells = []
        for c_idx, val in enumerate(row):
            ref = f"{_col_letter(c_idx)}{r_idx}"
            if isinstance(val, (int, float)):
                cells.append(f'<c r="{ref}"><v>{val}</v></c>')
            else:
                cells.append(f'<c r="{ref}" t="inlineStr"><is><t>{escape(str(val))}</t></is></c>')
        row_xml.append(f'<row r="{r_idx}">{"".join(cells)}</row>')
    return (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">'
        f'<sheetData>{"".join(row_xml)}</sheetData></worksheet>'
    )


def write_xlsx(path: Path) -> None:
    """Write a minimal valid OOXML .xlsx workbook with two worksheets."""
    tiers_rows = [
        ["tier_code", "tier_name", "min_seats", "annual_list_usd", "sla_uptime", "deployment_mode"],
        ["TIER-1", "Growth", 50, 96000, "99.9%", "Single-Tenant Binary"],
        ["TIER-2", "Enterprise Core", 200, 280000, "99.95%", "VPC + HTTP Range Pack"],
        ["TIER-3", "Enterprise Global", 350, 460000, "99.99%", "Multi-Region VPC + CMK"],
        ["TIER-4", "Sovereign Air-Gap", 500, 620000, "99.99%", "Offline Signed Pack"],
    ]
    discounts_rows = [
        ["policy_code", "condition", "max_discount_pct", "approver_role", "notes"],
        ["DISC-Q4-MULTI", "3-year commitment >= 300 seats", 18, "VP Sales", "Applies to Globex and Aperture Q4 renewals"],
        ["DISC-RIVAL-BUYOUT", "Verified RivalDB Cloud migration", 22, "CRO", "Includes 90-day parallel HTTP Range shadow period"],
        ["DISC-ANNUAL-PREPAY", "Upfront annual wire Net-30", 8, "Regional Director", "Stackable with DISC-Q4-MULTI up to 24% cap"],
    ]

    workbook_xml = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" '
        'xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">'
        '<sheets>'
        '<sheet name="PricingTiers" sheetId="1" r:id="rId1"/>'
        '<sheet name="DiscountRules" sheetId="2" r:id="rId2"/>'
        '</sheets></workbook>'
    )
    wb_rels = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
        '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>'
        '<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet2.xml"/>'
        '</Relationships>'
    )
    root_rels = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">'
        '<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>'
        '</Relationships>'
    )
    content_types = (
        '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>'
        '<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">'
        '<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
        '<Default Extension="xml" ContentType="application/xml"/>'
        '<Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>'
        '<Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
        '<Override PartName="/xl/worksheets/sheet2.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>'
        '</Types>'
    )

    with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        zf.writestr("[Content_Types].xml", content_types)
        zf.writestr("_rels/.rels", root_rels)
        zf.writestr("xl/workbook.xml", workbook_xml)
        zf.writestr("xl/_rels/workbook.xml.rels", wb_rels)
        zf.writestr("xl/worksheets/sheet1.xml", _sheet_xml(tiers_rows))
        zf.writestr("xl/worksheets/sheet2.xml", _sheet_xml(discounts_rows))


def _pdf_escape(s: str) -> str:
    return s.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)")


def write_pdf(path: Path) -> None:
    """Write a valid 3-page PDF 1.4 document with /Outlines bookmarks and caption anchors."""
    pages_content = [
        (
            "1. Executive Security Architecture",
            [
                "RFP Security and Compliance Questionnaire Response (v2026.4)",
                "1. Executive Security Architecture",
                "TreeDB Tenant MCP deploys inside customer-owned infrastructure with zero vendor SaaS egress.",
                "All tenant packs are immutable, SHA-256 verified archives served over local disk or private S3 HTTP Range.",
                "Figure 1: Single-Tenant Isolation Boundary showing customer VPC, KMS envelope key, and read-only MCP worker.",
                "Cross-reference: see Section 2 for SOC 2 Type II controls and Table 1 on Page 2 for retention SLAs.",
            ],
        ),
        (
            "2. SOC 2 Type II and Customer-Managed Keys",
            [
                "2. SOC 2 Type II and Customer-Managed Keys (CMK)",
                "Control ID: SEC-CMK-409. Customer-managed AWS KMS and GCP Cloud KMS keys encrypt every tenant volume at rest.",
                "Zero third-party LLM providers receive raw CRM rows during indexing when local embeddings or lexical-only mode is enabled.",
                "Table 1: Compliance Attestations and Audit Cadence (SOC 2 Type II, ISO 27001, HIPAA BAA, GDPR DPA).",
                "Audit log exports include deterministic SHA-256 manifest hashes for every tenant pack refresh.",
                "Refer back to Figure 1 on Page 1 for the VPC isolation boundary and Section 3 for incident response timelines.",
            ],
        ),
        (
            "3. Incident Response and Air-Gapped Deployment",
            [
                "3. Incident Response and Air-Gapped Deployment",
                "Critical security patch SLA: 24 hours for CVSS >= 9.0, 7 days for CVSS >= 7.0.",
                "Air-gapped customers verify offline release packs via treedb-repo-mcp verify-pack --dir <pack-dir>.",
                "Contact security-team@acme-treedb.example for signed SBOM bundles and penetration test summaries.",
                "See Table 1 on Page 2 for full compliance matrix and battlecard_vs_rivaldb.docx for procurement comparison.",
            ],
        ),
    ]

    # Object numbering:
    # 1: Catalog
    # 2: Pages
    # 3: Font (Helvetica)
    # 4: Outlines root
    # 5, 6, 7: Page 1..3
    # 8, 9, 10: Content stream 1..3
    # 11, 12, 13: Outline items 1..3
    objs: dict[int, bytes] = {}
    objs[1] = b"<< /Type /Catalog /Pages 2 0 R /Outlines 4 0 R >>"
    objs[2] = b"<< /Type /Pages /Kids [5 0 R 6 0 R 7 0 R] /Count 3 >>"
    objs[3] = b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"
    objs[4] = b"<< /Type /Outlines /First 11 0 R /Last 13 0 R /Count 3 >>"

    for idx, (title, lines) in enumerate(pages_content):
        page_id = 5 + idx
        stream_id = 8 + idx
        outline_id = 11 + idx

        text_ops = ["BT", "/F1 11 Tf", "50 740 Td", "18 TL"]
        for li, line in enumerate(lines):
            esc = _pdf_escape(line)
            if li == 0:
                text_ops.append(f"({esc}) Tj")
            else:
                text_ops.append(f"T* ({esc}) Tj")
        text_ops.append("ET")
        stream_bytes = ("\n".join(text_ops) + "\n").encode("latin-1")

        objs[page_id] = (
            f"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] "
            f"/Resources << /Font << /F1 3 0 R >> >> /Contents {stream_id} 0 R >>"
        ).encode("ascii")
        objs[stream_id] = (
            f"<< /Length {len(stream_bytes)} >>\nstream\n".encode("ascii")
            + stream_bytes
            + b"endstream"
        )

        prev_ref = f" /Prev {outline_id - 1} 0 R" if idx > 0 else ""
        next_ref = f" /Next {outline_id + 1} 0 R" if idx < len(pages_content) - 1 else ""
        objs[outline_id] = (
            f"<< /Title ({_pdf_escape(title)}) /Parent 4 0 R{prev_ref}{next_ref} "
            f"/Dest [{page_id} 0 R /XYZ 0 792 0] >>"
        ).encode("ascii")

    out = bytearray(b"%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
    offsets: dict[int, int] = {}
    max_id = max(objs)
    for oid in range(1, max_id + 1):
        offsets[oid] = len(out)
        out.extend(f"{oid} 0 obj\n".encode("ascii"))
        out.extend(objs[oid])
        out.extend(b"\nendobj\n")

    xref_pos = len(out)
    out.extend(f"xref\n0 {max_id + 1}\n".encode("ascii"))
    out.extend(b"0000000000 65535 f \n")
    for oid in range(1, max_id + 1):
        out.extend(f"{offsets[oid]:010d} 00000 n \n".encode("ascii"))

    out.extend(
        f"trailer\n<< /Size {max_id + 1} /Root 1 0 R >>\nstartxref\n{xref_pos}\n%%EOF\n".encode("ascii")
    )
    path.write_bytes(bytes(out))


CALL_TRANSCRIPT_MD = """\
# Executive Call Transcript: Globex Financial Systems (`acct-globex`)

- **Date:** 2026-10-14
- **Account Owner:** maya.lin
- **Stage:** Procurement ($420,000 ARR, 350 seats, 2026-Q4 close)
- **Competitor:** RivalDB Cloud

## Key Objections & Agreed Resolutions

1. **Data Residency & KMS Encryption:** Globex CISO insisted on zero third-party SaaS egress and customer-managed AWS KMS keys (`SEC-CMK-409`). We walked through [rfp_security_compliance.pdf](./rfp_security_compliance.pdf) Section 2 (Page 2) and Figure 1 (Page 1).
2. **RivalDB Cloud Migration Buyout:** Procurement requested the `DISC-RIVAL-BUYOUT` 22% migration discount plus a 90-day shadow evaluation using a static HTTP Range pack. See [q4_enterprise_pricing.xlsx](./q4_enterprise_pricing.xlsx) (`DiscountRules` sheet) and [battlecard_vs_rivaldb.docx](./battlecard_vs_rivaldb.docx).
3. **Structured CRM + Unstructured Docs in One MCP:** Globex RevOps wants Claude Code and Codex agents to filter accounts by `arr_usd >= 400000` AND pull exact compliance clauses without maintaining two databases.

## Next Steps

- Deliver signed TreeDB tenant pack (`--emit-remote-layout=true`) to Globex InfoSec by Friday.
- Confirm VP Sales + CRO sign-off on `DISC-RIVAL-BUYOUT` (22% cap) for 350 seats (`TIER-3`).
- Track active order form `CNT-GLOBEX-2026`, renewal milestone `REN-GLOBEX-2026Q4`, tier `Ent+`, executive sponsor Marcus Vance, and security ticket `TKT-4502` (CMK envelope audit).
"""

ACME_RENEWAL_BRIEF_MD = """\
# Renewal & Executive Account Brief: Acme Corp (`acct-acme`)

- **Legal Entity:** Acme Industries LLC (commonly referred to as Acme Corp or ACME)
- **Contract ID:** `CNT-ACME-2026`
- **Renewal Window:** `REN-ACME-2026Q4` ($520,000 ARR, 380 seats)
- **Subscribed Tier:** Enterprise Plus (billing shorthand: `Ent+`, mapped to `TIER-3`)
- **Executive Sponsor:** Priya Nair (VP Engineering)

## Active Escalations & Commercial Context

1. **Support Escalation (`TKT-4419` / `Ticket #4419`):** ACME opened `TKT-4419` regarding automated KMS key rotation verification on offline HTTP Range packs. Engineering confirmed fix parity with [rfp_security_compliance.pdf](./rfp_security_compliance.pdf) (`SEC-CMK-409`).
2. **Tier Alignment (`Enterprise Plus` / `Ent+`):** Acme Corp is renewing under `CNT-ACME-2026` on the `Ent+` (`Enterprise Plus`) packaging tier with 380 seats and multi-region VPC deployment. See [q4_enterprise_pricing.xlsx](./q4_enterprise_pricing.xlsx).
3. **Executive Alignment:** Priya Nair sponsored the Q4 renewal (`REN-ACME-2026Q4`) for Acme Industries LLC after reviewing [battlecard_vs_rivaldb.docx](./battlecard_vs_rivaldb.docx).
4. **Portfolio Note (Cross-Account Benchmark):** Unlike Globex (which is still in initial procurement), ACME already passed SOC 2 legal sign-off and only requires closing `TKT-4419` before countersigning `REN-ACME-2026Q4`.
"""


def main() -> None:
    parser = argparse.ArgumentParser(description="Generate synthetic private B2B sales RAG corpus.")
    parser.add_argument("--out", required=True, help="Output directory for generated workspace")
    args = parser.parse_args()

    out_dir = Path(args.out).resolve()
    docs_dir = out_dir / "docs"
    docs_dir.mkdir(parents=True, exist_ok=True)

    (out_dir / "crm_accounts.sql").write_text(CRM_SQL, encoding="utf-8")
    write_docx(docs_dir / "battlecard_vs_rivaldb.docx")
    write_xlsx(docs_dir / "q4_enterprise_pricing.xlsx")
    write_pdf(docs_dir / "rfp_security_compliance.pdf")
    (docs_dir / "call_transcript_globex.md").write_text(CALL_TRANSCRIPT_MD, encoding="utf-8")
    (docs_dir / "acme_renewal_brief.md").write_text(ACME_RENEWAL_BRIEF_MD, encoding="utf-8")

    print(f"Generated sales tenant corpus in {out_dir}:")
    for p in sorted(out_dir.rglob("*")):
        if p.is_file():
            print(f"  - {p.relative_to(out_dir)} ({p.stat().st_size} bytes)")


if __name__ == "__main__":
    main()
