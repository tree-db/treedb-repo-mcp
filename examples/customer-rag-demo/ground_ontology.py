#!/usr/bin/env python3
"""Two-Tier Ontology-Grounded RAG Ingestion Pipeline (pure Python 3 stdlib).

Tier 1 (Default, 100% offline, $0 LLM cost):
  Deterministically extracts structured SQL rows and unstructured DOCX/XLSX/PDF/MD
  excerpts, resolves all entity aliases through ontology.json into canonical IDs
  (e.g. "Acme Corp" / "ACME" / "Acme Industries LLC" -> cust:acme;
  "Enterprise Plus" / "Ent+" -> tier:enterprise_plus), validates every triple against
  closed entity_types and relation_types domain/range constraints, and attaches full
  source provenance (source_file, evidence_span, confidence, extraction_tier).

Tier 2 (Optional, --llm-url <openai-compat-url>):
  Sends unstructured document excerpts to any OpenAI-compatible /v1/chat/completions
  endpoint using a strict constrained-JSON-schema prompt derived from ontology.json.
  Every returned triple is validated against the closed ontology (rejecting unknown
  entity/edge types, domain/range violations, and unresolved aliases). Falls back
  cleanly to Tier-1 if --llm-url is omitted or unavailable.
"""

from __future__ import annotations

import argparse
import html
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
import zipfile
from pathlib import Path
from typing import Any


def _norm(text: str) -> str:
    return re.sub(r"\s+", " ", text.strip()).lower()


class OntologyIndex:
    """Closed ontology schema + canonical alias table + strict triple validator."""

    def __init__(self, raw: dict[str, Any]) -> None:
        self.raw = raw
        self.version: str = raw.get("version", "1.0")
        self.namespace: str = raw.get("namespace", "sales_ontology")
        self.entity_types: dict[str, dict[str, Any]] = raw.get("entity_types", {})
        self.relation_types: dict[str, dict[str, Any]] = raw.get("relation_types", {})
        self.aliases_raw: dict[str, dict[str, Any]] = raw.get("aliases", {})

        # Map normalized alias -> canonical entry
        self._alias_map: dict[str, dict[str, str]] = {}
        # Map canonical_id -> canonical entry
        self._canonical_map: dict[str, dict[str, str]] = {}
        # Map canonical_id -> sorted list of surface aliases
        self._canonical_aliases: dict[str, list[str]] = {}

        for surface, entry in self.aliases_raw.items():
            cid = entry["canonical_id"]
            etype = entry["type"]
            cname = entry.get("canonical_name", surface)
            if etype not in self.entity_types:
                raise ValueError(f"Alias {surface!r} references unknown entity type {etype!r}")
            rec = {"canonical_id": cid, "type": etype, "canonical_name": cname}
            self._alias_map[_norm(surface)] = rec
            self._alias_map[_norm(cid)] = rec
            self._canonical_map[cid] = rec
            self._canonical_aliases.setdefault(cid, [])
            if surface not in self._canonical_aliases[cid]:
                self._canonical_aliases[cid].append(surface)

        # Longest-first surface aliases for deterministic substring scanning.
        self._sorted_surfaces: list[tuple[str, dict[str, str]]] = sorted(
            ((surface, self._alias_map[_norm(surface)]) for surface in self.aliases_raw),
            key=lambda kv: len(kv[0]),
            reverse=True,
        )

    def resolve_alias(self, surface: str) -> dict[str, str] | None:
        if not surface or not isinstance(surface, str):
            return None
        return self._alias_map.get(_norm(surface))

    def aliases_for(self, canonical_id: str) -> list[str]:
        return sorted(self._canonical_aliases.get(canonical_id, []))

    def find_mentions(self, text: str) -> list[tuple[str, dict[str, str]]]:
        """Find all canonical ontology entity mentions in text (longest alias first)."""
        found: list[tuple[str, dict[str, str]]] = []
        seen_ids: set[str] = set()
        for surface, rec in self._sorted_surfaces:
            # Word-boundary-aware match that also handles symbols like "Ent+" or "Ticket #4419".
            pattern = r"(?<![A-Za-z0-9_])" + re.escape(surface) + r"(?![A-Za-z0-9_])"
            if re.search(pattern, text, flags=re.IGNORECASE):
                if rec["canonical_id"] not in seen_ids:
                    seen_ids.add(rec["canonical_id"])
                    found.append((surface, rec))
        return found

    def validate_triple(
        self,
        src: str,
        relation: str,
        dst: str,
        src_type: str | None = None,
        dst_type: str | None = None,
    ) -> tuple[bool, dict[str, Any] | None, str]:
        """Strictly validate a candidate triple against the closed ontology schema."""
        rel_spec = self.relation_types.get(relation)
        if not rel_spec:
            return False, None, f"unknown relation type: {relation!r}"

        src_rec = self.resolve_alias(src)
        if not src_rec:
            return False, None, f"unresolved source alias: {src!r}"
        dst_rec = self.resolve_alias(dst)
        if not dst_rec:
            return False, None, f"unresolved target alias: {dst!r}"

        if src_type and src_type not in self.entity_types:
            return False, None, f"unknown source entity type: {src_type!r}"
        if dst_type and dst_type not in self.entity_types:
            return False, None, f"unknown target entity type: {dst_type!r}"
        if src_type and src_type != src_rec["type"]:
            return False, None, f"source type mismatch: claimed {src_type!r}, ontology has {src_rec['type']!r}"
        if dst_type and dst_type != dst_rec["type"]:
            return False, None, f"target type mismatch: claimed {dst_type!r}, ontology has {dst_rec['type']!r}"

        expected_domain = rel_spec["domain"]
        expected_range = rel_spec["range"]
        if src_rec["type"] != expected_domain:
            return (
                False,
                None,
                f"domain violation for {relation}: expected {expected_domain}, got {src_rec['type']} ({src_rec['canonical_id']})",
            )
        if dst_rec["type"] != expected_range:
            return (
                False,
                None,
                f"range violation for {relation}: expected {expected_range}, got {dst_rec['type']} ({dst_rec['canonical_id']})",
            )

        return (
            True,
            {
                "src": src_rec["canonical_id"],
                "src_type": src_rec["type"],
                "src_name": src_rec["canonical_name"],
                "relation": relation,
                "dst": dst_rec["canonical_id"],
                "dst_type": dst_rec["type"],
                "dst_name": dst_rec["canonical_name"],
            },
            "",
        )

    def json_schema_for_llm(self) -> dict[str, Any]:
        """Build a strict OpenAI-compatible JSON schema constraining Tier-2 extraction."""
        return {
            "name": "ontology_grounded_triples",
            "strict": True,
            "schema": {
                "type": "object",
                "additionalProperties": False,
                "required": ["triples"],
                "properties": {
                    "triples": {
                        "type": "array",
                        "items": {
                            "type": "object",
                            "additionalProperties": False,
                            "required": [
                                "src",
                                "src_type",
                                "relation",
                                "dst",
                                "dst_type",
                                "evidence_span",
                                "confidence",
                            ],
                            "properties": {
                                "src": {"type": "string"},
                                "src_type": {"type": "string", "enum": sorted(self.entity_types.keys())},
                                "relation": {"type": "string", "enum": sorted(self.relation_types.keys())},
                                "dst": {"type": "string"},
                                "dst_type": {"type": "string", "enum": sorted(self.entity_types.keys())},
                                "evidence_span": {"type": "string"},
                                "confidence": {"type": "number", "minimum": 0.0, "maximum": 1.0},
                            },
                        },
                    }
                },
            },
        }


def _read_docx_lines(path: Path) -> list[str]:
    lines: list[str] = []
    with zipfile.ZipFile(path, "r") as zf:
        xml_text = zf.read("word/document.xml").decode("utf-8", errors="ignore")
    for p_body in re.findall(r"<w:p\b[^>]*>(.*?)</w:p>", xml_text, flags=re.DOTALL):
        parts = [html.unescape(t) for t in re.findall(r"<w:t\b[^>]*>(.*?)</w:t>", p_body, flags=re.DOTALL)]
        txt = "".join(parts).strip()
        if txt:
            lines.append(txt)
    return lines


def _read_xlsx_lines(path: Path) -> list[str]:
    lines: list[str] = []
    with zipfile.ZipFile(path, "r") as zf:
        for name in sorted(zf.namelist()):
            if name.startswith("xl/worksheets/sheet") and name.endswith(".xml"):
                xml_text = zf.read(name).decode("utf-8", errors="ignore")
                for row_body in re.findall(r"<row\b[^>]*>(.*?)</row>", xml_text, flags=re.DOTALL):
                    vals: list[str] = []
                    for cell_body in re.findall(r"<c\b[^>]*>(.*?)</c>", row_body, flags=re.DOTALL):
                        t_m = re.search(r"<t\b[^>]*>(.*?)</t>", cell_body, flags=re.DOTALL)
                        v_m = re.search(r"<v\b[^>]*>(.*?)</v>", cell_body, flags=re.DOTALL)
                        if t_m and t_m.group(1):
                            vals.append(html.unescape(t_m.group(1)).strip())
                        elif v_m and v_m.group(1):
                            vals.append(html.unescape(v_m.group(1)).strip())
                    if vals:
                        lines.append(" | ".join(vals))
    return lines


def _read_pdf_lines(path: Path) -> list[str]:
    raw = path.read_bytes().decode("latin-1", errors="ignore")
    # Extract literal PDF text operator strings "(...) Tj", handling escaped parentheses.
    matches = re.findall(r"\(((?:\\.|[^\\()])*)\)\s*Tj", raw)
    return [
        m.replace(r"\(", "(").replace(r"\)", ")").replace(r"\\", "\\").strip()
        for m in matches
        if m.strip()
    ]


def _parse_crm_sql_rows(sql_text: str) -> list[dict[str, str]]:
    rows: list[dict[str, str]] = []
    # Match INSERT tuples: ('acct-...', 'Company', 'Segment', 'Stage', 123, 45, 'Region', 'Owner', '2026-Q4', 'Comp')
    insert_re = re.compile(
        r"\(\s*'([^']+)'\s*,\s*'([^']+)'\s*,\s*'([^']+)'\s*,\s*'([^']+)'\s*,\s*(\d+)\s*,\s*(\d+)\s*,\s*'([^']+)'\s*,\s*'([^']+)'\s*,\s*'([^']+)'\s*,\s*'([^']+)'\s*\)"
    )
    for m in insert_re.finditer(sql_text):
        rows.append(
            {
                "account_id": m.group(1),
                "company_name": m.group(2),
                "segment": m.group(3),
                "stage": m.group(4),
                "arr_usd": m.group(5),
                "seat_count": m.group(6),
                "region": m.group(7),
                "owner": m.group(8),
                "renewal_quarter": m.group(9),
                "primary_competitor": m.group(10),
                "raw_span": m.group(0),
            }
        )

    # Match COPY FROM stdin tab-separated rows
    in_copy = False
    for line in sql_text.splitlines():
        if line.startswith("COPY public.accounts"):
            in_copy = True
            continue
        if in_copy:
            if line.strip() == r"\.":
                in_copy = False
                continue
            parts = line.split("\t")
            if len(parts) >= 10:
                rows.append(
                    {
                        "account_id": parts[0],
                        "company_name": parts[1],
                        "segment": parts[2],
                        "stage": parts[3],
                        "arr_usd": parts[4],
                        "seat_count": parts[5],
                        "region": parts[6],
                        "owner": parts[7],
                        "renewal_quarter": parts[8],
                        "primary_competitor": parts[9],
                        "raw_span": line.strip(),
                    }
                )
    return rows


# Map target entity type -> canonical relation from Customer
_TYPE_TO_RELATION = {
    "Contract": "HAS_CONTRACT",
    "Renewal": "HAS_RENEWAL",
    "ProductTier": "SUBSCRIBES_TO",
    "SupportTicket": "OPENED_TICKET",
    "ExecSponsor": "SPONSORED_BY",
}


def extract_tier1(
    corpus_dir: Path, ontology: OntologyIndex
) -> tuple[dict[str, dict[str, Any]], list[dict[str, Any]], list[dict[str, str]]]:
    """Deterministic Tier-1 grounding across SQL + MD/DOCX/XLSX/PDF workspace."""
    nodes: dict[str, dict[str, Any]] = {}
    triples_by_key: dict[tuple[str, str, str], dict[str, Any]] = {}
    doc_excerpts: list[dict[str, str]] = []

    def register_node(rec: dict[str, str], surface: str, source_file: str) -> None:
        cid = rec["canonical_id"]
        node = nodes.setdefault(
            cid,
            {
                "canonical_id": cid,
                "type": rec["type"],
                "canonical_name": rec["canonical_name"],
                "aliases_seen": [],
                "source_files": [],
            },
        )
        if surface and surface not in node["aliases_seen"]:
            node["aliases_seen"].append(surface)
        if source_file not in node["source_files"]:
            node["source_files"].append(source_file)

    def add_triple(
        src_rec: dict[str, str],
        relation: str,
        dst_rec: dict[str, str],
        source_file: str,
        evidence_span: str,
        confidence: float,
        extraction_tier: str = "tier1_deterministic",
    ) -> None:
        ok, norm_t, _ = ontology.validate_triple(
            src_rec["canonical_id"], relation, dst_rec["canonical_id"]
        )
        if not ok or norm_t is None:
            return
        key = (norm_t["src"], norm_t["relation"], norm_t["dst"])
        existing = triples_by_key.get(key)
        entry = {
            **norm_t,
            "source_file": source_file,
            "evidence_span": evidence_span[:240],
            "confidence": confidence,
            "extraction_tier": extraction_tier,
        }
        if existing is None or confidence > existing["confidence"]:
            triples_by_key[key] = entry

    # 1. Ground PostgreSQL CRM rows
    sql_path = corpus_dir / "crm_accounts.sql"
    if sql_path.is_file():
        sql_text = sql_path.read_text(encoding="utf-8", errors="ignore")
        for row in _parse_crm_sql_rows(sql_text):
            cust = ontology.resolve_alias(row["account_id"]) or ontology.resolve_alias(row["company_name"])
            if not cust or cust["type"] != "Customer":
                continue
            register_node(cust, row["account_id"], "crm_accounts.sql")
            register_node(cust, row["company_name"], "crm_accounts.sql")

            # Deterministically link known renewal window if registered in ontology
            short = cust["canonical_id"].split(":", 1)[1].upper()
            q_compact = row["renewal_quarter"].replace("-", "").upper()
            ren_alias = f"REN-{short}-{q_compact}"
            ren = ontology.resolve_alias(ren_alias)
            if ren and ren["type"] == "Renewal":
                register_node(ren, ren_alias, "crm_accounts.sql")
                add_triple(
                    cust,
                    "HAS_RENEWAL",
                    ren,
                    source_file="crm_accounts.sql",
                    evidence_span=f"{row['account_id']} ({row['company_name']}): arr_usd={row['arr_usd']}, renewal_quarter={row['renewal_quarter']}",
                    confidence=1.0,
                )

    # 2. Ground unstructured documents (.md, .docx, .xlsx, .pdf)
    for path in sorted(corpus_dir.rglob("*")):
        if not path.is_file() or path.name == "crm_accounts.sql":
            continue
        rel_path = str(path.relative_to(corpus_dir))
        if path.suffix == ".md":
            lines = [ln.strip() for ln in path.read_text(encoding="utf-8", errors="ignore").splitlines() if ln.strip()]
        elif path.suffix == ".docx":
            lines = _read_docx_lines(path)
        elif path.suffix == ".xlsx":
            lines = _read_xlsx_lines(path)
        elif path.suffix == ".pdf":
            lines = _read_pdf_lines(path)
        else:
            continue

        if not lines:
            continue
        doc_excerpts.append({"source_file": rel_path, "text": "\n".join(lines[:30])})

        # Determine primary document-level Customer subject from the first heading/title line,
        # ONLY if the heading unambiguously names a single unique Customer (skip joint headings).
        doc_primary_customer: dict[str, str] | None = None
        heading_customers: dict[str, dict[str, str]] = {}
        for surface, rec in ontology.find_mentions(lines[0]):
            if rec["type"] == "Customer":
                heading_customers[rec["canonical_id"]] = rec
                register_node(rec, surface, rel_path)
        if len(heading_customers) == 1:
            doc_primary_customer = next(iter(heading_customers.values()))

        for line in lines:
            mentions = ontology.find_mentions(line)
            if not mentions:
                continue

            # Register every seen alias on its canonical node (even across comparative mentions).
            for surface, rec in mentions:
                register_node(rec, surface, rel_path)

            # Determine active customer subject for this line:
            # 1. An explicit single Customer mentioned on the line ALWAYS takes precedence
            #    over the document heading.
            # 2. If multiple Customers appear in a contrastive "Unlike X, Y ..." clause,
            #    pick the unique Customer appearing in the main clause AFTER the comma
            #    (never blindly defaulting to doc_primary_customer); skip if ambiguous.
            # 3. Only fall back to doc_primary_customer when the line names no Customer.
            seen_cust_ids: dict[str, dict[str, str]] = {}
            for _, rec in mentions:
                if rec["type"] == "Customer":
                    seen_cust_ids[rec["canonical_id"]] = rec
            unique_line_customers = list(seen_cust_ids.values())
            subject_customer: dict[str, str] | None = None
            target_mentions = mentions
            if len(unique_line_customers) == 1:
                subject_customer = unique_line_customers[0]
            elif len(unique_line_customers) > 1:
                m_unlike = re.search(r"(?i)\bunlike\b[^,]*,\s*(.+)$", line)
                if m_unlike:
                    main_clause = m_unlike.group(1)
                    main_mentions = ontology.find_mentions(main_clause)
                    main_custs = {
                        rec["canonical_id"]: rec
                        for _, rec in main_mentions
                        if rec["type"] == "Customer"
                    }
                    if len(main_custs) == 1:
                        subject_customer = next(iter(main_custs.values()))
                        target_mentions = main_mentions
            elif doc_primary_customer is not None:
                subject_customer = doc_primary_customer

            if subject_customer is None:
                continue

            lower_line = line.lower()
            is_tier_negated = any(
                neg in lower_line
                for neg in (
                    "rejected",
                    "declined",
                    "will not subscribe",
                    "did not subscribe",
                    "not subscribed",
                    "opted out",
                )
            )
            for _, target_rec in target_mentions:
                if target_rec["type"] == "Customer":
                    continue
                rel = _TYPE_TO_RELATION.get(target_rec["type"])
                if not rel:
                    continue
                if rel == "SUBSCRIBES_TO" and is_tier_negated:
                    continue
                add_triple(
                    subject_customer,
                    rel,
                    target_rec,
                    source_file=rel_path,
                    evidence_span=line,
                    confidence=0.96,
                )

    return nodes, list(triples_by_key.values()), doc_excerpts


def extract_tier2_llm(
    excerpts: list[dict[str, str]],
    ontology: OntologyIndex,
    llm_url: str,
    llm_model: str,
    api_key: str = "",
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """Optional Tier-2 constrained-JSON-schema extraction via any OpenAI-compatible endpoint."""
    endpoint = llm_url.rstrip("/")
    if not endpoint.endswith("/chat/completions"):
        endpoint = endpoint + "/chat/completions"

    schema = ontology.json_schema_for_llm()
    alias_summary = {k: v["canonical_id"] for k, v in ontology.aliases_raw.items()}

    accepted: list[dict[str, Any]] = []
    rejected: list[dict[str, Any]] = []

    for excerpt in excerpts:
        source_file = excerpt["source_file"]
        system_prompt = (
            "You are an ontology-constrained information extractor. "
            "Extract ONLY triples whose entity types, relation types, domain/range constraints, "
            "and canonical aliases strictly conform to the provided ontology.json schema. "
            f"Allowed entity_types: {sorted(ontology.entity_types.keys())}. "
            f"Allowed relation_types: {json.dumps(ontology.relation_types)}. "
            f"Canonical alias table: {json.dumps(alias_summary)}."
        )
        payload = {
            "model": llm_model,
            "temperature": 0.0,
            "response_format": {
                "type": "json_schema",
                "json_schema": schema,
            },
            "messages": [
                {"role": "system", "content": system_prompt},
                {
                    "role": "user",
                    "content": f"Source file: {source_file}\n\nExtract grounded ontology triples:\n{excerpt['text']}",
                },
            ],
        }
        headers = {"Content-Type": "application/json"}
        if api_key:
            headers["Authorization"] = f"Bearer {api_key}"

        req = urllib.request.Request(
            endpoint,
            data=json.dumps(payload).encode("utf-8"),
            headers=headers,
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=20) as resp:
                resp_data = json.loads(resp.read().decode("utf-8"))
        except (urllib.error.URLError, TimeoutError, json.JSONDecodeError) as exc:
            print(
                f"WARN: Tier-2 LLM endpoint unreachable/invalid for {source_file} ({exc}); falling back cleanly to Tier-1.",
                file=sys.stderr,
            )
            return accepted, rejected

        choices = resp_data.get("choices") if isinstance(resp_data, dict) else None
        if not isinstance(choices, list) or not choices or not isinstance(choices[0], dict):
            rejected.append({"source_file": source_file, "raw": resp_data, "reason": "missing or empty choices"})
            continue
        message = choices[0].get("message")
        content = message.get("content") if isinstance(message, dict) else None
        if content is None:
            rejected.append({"source_file": source_file, "raw": None, "reason": "null message content"})
            continue
        try:
            parsed = json.loads(content) if isinstance(content, str) else content
        except json.JSONDecodeError as exc:
            rejected.append({"source_file": source_file, "raw": content, "reason": f"invalid JSON: {exc}"})
            continue
        if not isinstance(parsed, dict) or not isinstance(parsed.get("triples", []), list):
            rejected.append({"source_file": source_file, "raw": parsed, "reason": "invalid triples payload"})
            continue

        norm_excerpt = " ".join(excerpt["text"].split()).lower()
        for cand in parsed.get("triples", []):
            if not isinstance(cand, dict):
                rejected.append({"source_file": source_file, "candidate": cand, "reason": "non-object triple"})
                continue
            ok, norm_t, reason = ontology.validate_triple(
                cand.get("src", ""),
                cand.get("relation", ""),
                cand.get("dst", ""),
                src_type=cand.get("src_type"),
                dst_type=cand.get("dst_type"),
            )
            if not ok or norm_t is None:
                rejected.append({"source_file": source_file, "candidate": cand, "reason": reason})
                continue
            evidence_span = str(cand.get("evidence_span", "")).strip()
            norm_evidence = " ".join(evidence_span.split()).lower()
            if not norm_evidence or norm_evidence not in norm_excerpt:
                rejected.append(
                    {
                        "source_file": source_file,
                        "candidate": cand,
                        "reason": "evidence_span empty or not found in cited excerpt",
                    }
                )
                continue
            try:
                conf = float(cand.get("confidence", 0.85))
            except (TypeError, ValueError):
                rejected.append({"source_file": source_file, "candidate": cand, "reason": "non-numeric confidence"})
                continue
            if not (0.0 < conf <= 1.0):
                rejected.append(
                    {
                        "source_file": source_file,
                        "candidate": cand,
                        "reason": f"confidence {conf} outside (0, 1]",
                    }
                )
                continue
            accepted.append(
                {
                    **norm_t,
                    "source_file": source_file,
                    "evidence_span": evidence_span[:240],
                    "confidence": conf,
                    "extraction_tier": "tier2_llm_validated",
                }
            )

    return accepted, rejected


def ingest_into_mcp(mcp_url: str, namespace: str, nodes: dict[str, dict[str, Any]], triples: list[dict[str, Any]]) -> dict[str, int]:
    """Persist grounded canonical entities & typed edges into TreeDB MCP (memory_retain + memory_link)."""
    req_id = 100

    def call_tool(name: str, arguments: dict[str, Any]) -> dict[str, Any]:
        nonlocal req_id
        req_id += 1
        body = json.dumps(
            {
                "jsonrpc": "2.0",
                "id": req_id,
                "method": "tools/call",
                "params": {"name": name, "arguments": arguments},
            }
        ).encode("utf-8")
        req = urllib.request.Request(
            mcp_url,
            data=body,
            headers={"Content-Type": "application/json", "Accept": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=20) as resp:
            payload = json.loads(resp.read().decode("utf-8"))
        if "error" in payload:
            raise RuntimeError(f"MCP error in {name}: {payload['error']}")
        res = payload.get("result", {})
        if res.get("isError"):
            raise RuntimeError(f"MCP tool error in {name}: {res}")
        text = "\n".join(c.get("text", "") for c in res.get("content", []) if c.get("type") == "text")
        return json.loads(text) if text.strip().startswith("{") else {"raw": text}

    # Group triples by source canonical customer so each retained memory holds full provenance.
    by_src: dict[str, list[dict[str, Any]]] = {}
    for t in triples:
        by_src.setdefault(t["src"], []).append(t)

    retained_count = 0
    linked_count = 0
    mem_id_by_src: dict[str, str] = {}

    for cid, node in sorted(nodes.items()):
        if node["type"] != "Customer":
            continue
        src_triples = by_src.get(cid, [])
        aliases_str = ", ".join(node["aliases_seen"])
        lines = [
            f"Canonical Entity: {cid} ({node['canonical_name']}, type={node['type']})",
            f"Unified Aliases: {aliases_str}",
            f"Source Files: {', '.join(node['source_files'])}",
            "Grounded Ontology Relations:",
        ]
        entities = [cid]
        for t in src_triples:
            entities.append(t["dst"])
            lines.append(
                f"- {t['src']} -[{t['relation']}]-> {t['dst']} "
                f"(source_file={t['source_file']}, extraction_tier={t['extraction_tier']}, "
                f"confidence={t['confidence']:.2f}, evidence_span={t['evidence_span']!r})"
            )
        mv = call_tool(
            "memory_retain",
            {
                "namespace": namespace,
                "kind": "fact",
                "title": f"Ontology Grounding: {node['canonical_name']} ({cid})",
                "body": "\n".join(lines),
                "tags": ["ontology-grounded", cid, node["type"]],
                "entities": sorted(set(entities)),
                "confidence": 0.98,
            },
        )
        mem_id_by_src[cid] = mv.get("id", "")
        retained_count += 1

    for t in triples:
        call_tool(
            "memory_link",
            {
                "namespace": namespace,
                "src": t["src"],
                "relation": t["relation"],
                "dst": t["dst"],
                "confidence": t["confidence"],
                "memory_id": mem_id_by_src.get(t["src"], ""),
            },
        )
        linked_count += 1

    return {"memories_retained": retained_count, "edges_linked": linked_count}


def run_pipeline(
    corpus_dir: Path,
    ontology_path: Path,
    mcp_url: str = "",
    out_path: str = "",
    llm_url: str = "",
    llm_model: str = "gpt-4o-mini",
    llm_api_key: str = "",
) -> dict[str, Any]:
    ontology = OntologyIndex(json.loads(ontology_path.read_text(encoding="utf-8")))
    nodes, tier1_triples, excerpts = extract_tier1(corpus_dir, ontology)

    triples_by_key = {(t["src"], t["relation"], t["dst"]): t for t in tier1_triples}
    tier2_accepted: list[dict[str, Any]] = []
    tier2_rejected: list[dict[str, Any]] = []
    mode = "tier1_deterministic_only"

    if llm_url:
        mode = "tier1_plus_tier2_llm_validated"
        tier2_accepted, tier2_rejected = extract_tier2_llm(
            excerpts, ontology, llm_url=llm_url, llm_model=llm_model, api_key=llm_api_key
        )
        for t in tier2_accepted:
            for endpoint_id, endpoint_type, endpoint_name in (
                (t["src"], t["src_type"], t.get("src_name") or t["src"]),
                (t["dst"], t["dst_type"], t.get("dst_name") or t["dst"]),
            ):
                entry = nodes.setdefault(
                    endpoint_id,
                    {
                        "canonical_id": endpoint_id,
                        "type": endpoint_type,
                        "canonical_name": endpoint_name,
                        "aliases_seen": [],
                        "source_files": [],
                    },
                )
                src_file = t.get("source_file", "")
                if src_file and src_file not in entry["source_files"]:
                    entry["source_files"].append(src_file)
            key = (t["src"], t["relation"], t["dst"])
            if key not in triples_by_key:
                triples_by_key[key] = t

    all_triples = sorted(triples_by_key.values(), key=lambda x: (x["src"], x["relation"], x["dst"]))

    mcp_stats = {}
    if mcp_url:
        mcp_stats = ingest_into_mcp(mcp_url, ontology.namespace, nodes, all_triples)

    report = {
        "ontology_version": ontology.version,
        "namespace": ontology.namespace,
        "mode": mode,
        "canonical_nodes_count": len(nodes),
        "triples_count": len(all_triples),
        "tier1_triples_count": len(tier1_triples),
        "tier2_accepted_count": len(tier2_accepted),
        "tier2_rejected_count": len(tier2_rejected),
        "tier2_rejected": tier2_rejected,
        "nodes": nodes,
        "triples": all_triples,
        "mcp_ingest": mcp_stats,
    }
    if out_path:
        Path(out_path).write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    return report


def main() -> None:
    parser = argparse.ArgumentParser(description="Two-tier Ontology-Grounded RAG ingestion pipeline.")
    parser.add_argument("--corpus", required=True, help="Path to generated sales tenant workspace")
    parser.add_argument("--ontology", required=True, help="Path to ontology.json schema")
    parser.add_argument("--mcp-url", default="", help="Optional TreeDB MCP Streamable HTTP URL to persist grounded graph")
    parser.add_argument("--out", default="", help="Optional output path for grounded_graph.json")
    parser.add_argument("--llm-url", default="", help="Optional OpenAI-compatible base URL for Tier-2 constrained-JSON-schema extraction")
    parser.add_argument("--llm-model", default="gpt-4o-mini", help="Model name for Tier-2 LLM endpoint (default: gpt-4o-mini)")
    parser.add_argument("--llm-api-key", default="", help="Optional API key for Tier-2 LLM endpoint (or LLM_API_KEY env; OPENAI_API_KEY only sent to api.openai.com)")
    args = parser.parse_args()

    api_key = args.llm_api_key or os.environ.get("LLM_API_KEY", "")
    if not api_key and args.llm_url:
        host = (urllib.parse.urlparse(args.llm_url).hostname or "").lower()
        if host == "api.openai.com":
            api_key = os.environ.get("OPENAI_API_KEY", "")

    report = run_pipeline(
        corpus_dir=Path(args.corpus).resolve(),
        ontology_path=Path(args.ontology).resolve(),
        mcp_url=args.mcp_url,
        out_path=args.out,
        llm_url=args.llm_url,
        llm_model=args.llm_model,
        llm_api_key=api_key,
    )
    print(
        f"Ontology grounding ({report['mode']}): "
        f"{report['canonical_nodes_count']} canonical nodes, "
        f"{report['triples_count']} validated typed edges "
        f"(tier1={report['tier1_triples_count']}, tier2_accepted={report['tier2_accepted_count']}, "
        f"tier2_rejected={report['tier2_rejected_count']})"
    )


if __name__ == "__main__":
    main()
