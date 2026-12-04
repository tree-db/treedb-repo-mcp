# Sales / Customer Ontology-Grounded RAG Demo Kit (1-Command Tenant MCP)

Self-contained, zero-external-service demonstration of compiling a private B2B sales tenant workspace — a PostgreSQL CRM dump plus unstructured Word, Excel, PDF, and Markdown collateral — into a single-binary TreeDB tenant MCP server with **Two-Tier Ontology-Grounded RAG** and a zero-server HTTP `Range` pack.

## Two-Tier Ontology-Grounded RAG Architecture

Instead of relying on ungrounded open-ended NER (which splits `"Acme Corp"`, `"ACME"`, and `"Acme Industries LLC"` into separate duplicate nodes and creates noisy untyped `CO_OCCURS_WITH` edges across unrelated accounts), this kit grounds every structured row and unstructured document excerpt against a closed schema ([`ontology.json`](./ontology.json)):

- **Closed Entity Types:** `Customer` (`cust:`), `Contract` (`contract:`), `Renewal` (`renewal:`), `ProductTier` (`tier:`), `SupportTicket` (`ticket:`), `ExecSponsor` (`sponsor:`).
- **Typed Relationships (Domain/Range Enforced):** `HAS_CONTRACT`, `HAS_RENEWAL`, `SUBSCRIBES_TO`, `OPENED_TICKET`, `SPONSORED_BY`.
- **Canonical Entity Alias Table:** Unifies surface mentions deterministically (e.g., `"Acme Corp"`, `"ACME"`, `"Acme Industries LLC"`, `"acct-acme"` → `cust:acme`; `"Enterprise Plus"`, `"Ent+"`, `"TIER-3"`, `"Enterprise Global"` → `tier:enterprise_plus`).
- **Tier-1 Deterministic Grounding ([`ground_ontology.py`](./ground_ontology.py), default, $0 LLM cost):** Parses SQL (`INSERT` + `COPY FROM stdin`) and `.md`/`.docx`/`.xlsx`/`.pdf` excerpts with pure Python 3 stdlib, resolves aliases, enforces domain/range constraints, attaches full provenance (`source_file`, `evidence_span`, `confidence`, `extraction_tier`), and persists canonical entities & typed `memory_edges` into TreeDB via `memory_retain` + `memory_link`.
- **Optional Tier-2 Constrained-JSON-Schema LLM Hook (`--llm-url`, `--llm-model`):** Prompts any OpenAI-compatible `/v1/chat/completions` endpoint with a strict JSON schema derived from `ontology.json`, validates every returned triple against the closed ontology (rejecting unknown entity/edge types, domain/range violations, and unresolved aliases), and falls back cleanly to Tier-1 when omitted or unreachable.

## What Gets Generated & Indexed

Running [`run_demo.sh`](./run_demo.sh) executes [`generate_demo_corpus.py`](./generate_demo_corpus.py) (pure Python 3 standard library, no third-party packages) to synthesize a realistic tenant workspace:

| File | Format | Contents |
| --- | --- | --- |
| `crm_accounts.sql` | PostgreSQL dump (`CREATE TABLE` + `INSERT` + `COPY FROM stdin`) | 11 enterprise/mid-market accounts (`arr_usd`, `seat_count`, `stage`, `primary_competitor`, `renewal_quarter`), including `acct-acme` (`Acme Industries LLC`) |
| `docs/battlecard_vs_rivaldb.docx` | OOXML Word (`.docx`) | Competitive battlecard with headings + comparison table (`ZERO-SAAS-EGRESS`) |
| `docs/q4_enterprise_pricing.xlsx` | OOXML Excel (`.xlsx`) | Two worksheets (`PricingTiers`, `DiscountRules`, including `TIER-4` Sovereign Air-Gap & `DISC-RIVAL-BUYOUT`) |
| `docs/rfp_security_compliance.pdf` | 3-page PDF 1.4 | Security & compliance RFP (`SEC-CMK-409`, `HIPAA BAA`, `ISO 27001`, `Figure 1`, `Table 1`) |
| `docs/call_transcript_globex.md` | Markdown | Executive call transcript cross-referencing the PDF, battlecard, pricing workbook, `CNT-GLOBEX-2026`, `TKT-4502`, and `Marcus Vance` |
| `docs/acme_renewal_brief.md` | Markdown | Renewal brief using mixed aliases (`Acme Corp`, `ACME`, `Acme Industries LLC`, `Enterprise Plus`, `Ent+`), `CNT-ACME-2026`, `REN-ACME-2026Q4`, `TKT-4419`, `Priya Nair`, plus a comparative `Globex` mention |

## Quickstart

From the repository root:

```sh
./examples/customer-rag-demo/run_demo.sh
```

Or pass an existing `treedb-repo-mcp` binary (or set `TREEDB_BIN=/path/to/treedb-repo-mcp`):

```sh
./examples/customer-rag-demo/run_demo.sh /path/to/treedb-repo-mcp
```

To enable the optional Tier-2 constrained-JSON-schema LLM hook:

```sh
LLM_URL=http://127.0.0.1:8080/v1 LLM_MODEL=gpt-4o-mini ./examples/customer-rag-demo/run_demo.sh
```

To run the Python unit tests (alias unification, closed-schema validation, Tier-1 grounding, and mocked Tier-2 LLM hallucination rejection):

```sh
python3 -m unittest discover -s examples/customer-rag-demo -p "test_*.py" -v
```

Set `KEEP_DEMO_DIR=1` to keep the generated workspace, `grounded_graph.json`, TreeDB data directory, and verified HTTP `Range` pack after the script exits.

## Measured Results (3-Way Bake-Off)

Captured on Apple Silicon (`darwin/arm64`, `CGO_ENABLED=0`, lexical-only `--embed-preset lexical --pdf-ocr=off`, Tier-1 deterministic grounding, zero external network calls):

- **Corpus ingest (`sync --dir ...`):** 6 files → 12 chunks, 3 doc outlines, 2 caption anchors, 9 cross-document citation edges in **~195 ms**.
- **PostgreSQL dump ingest (`--facts crm_accounts.sql`):** 11 rows (`INSERT` + `COPY FROM stdin`) → 110 typed facts in **~5 ms**.
- **Ontology grounding (`ground_ontology.py`):** 16 canonical nodes, 11 validated typed edges (`tier1=11`, `tier2_rejected=0`), 0 cross-account leaked edges.
- **Zero-server HTTP `Range` pack (`pack --emit-remote-layout=true` + `verify-pack`):** 27 verified files, `checksum_verified=true`, `remote_layout_verified=true`.

### 14-Query 3-Way Bake-Off (TreeDB Ontology-Grounded RAG vs. Naive NER GraphRAG vs. Raw SQLite FTS5)

| Query | MCP Tool | TreeDB Ontology | Latency | Naive NER GraphRAG | Raw SQLite FTS5 |
| --- | --- | --- | --- | --- | --- |
| Q01 DOCX BM25F (`ZERO-SAAS-EGRESS`) | `search` | **PASS** | 13.08 ms | MISS (no parser/SQL) | MISS |
| Q02 XLSX Sheet Search (`Sovereign Air-Gap`) | `search` | **PASS** | 0.83 ms | MISS (no parser/SQL) | MISS |
| Q03 PDF Compliance Phrase (`HIPAA BAA`) | `phrase_search` | **PASS** | 0.51 ms | MISS (no parser/SQL) | MISS |
| Q04 Markdown Transcript (`Globex CISO KMS`) | `search` | **PASS** | 0.70 ms | PASS | PASS |
| Q05 Facts Numeric (`arr_usd >= 450000`) | `query_facts` | **PASS** | 0.41 ms | MISS (no parser/SQL) | MISS |
| Q06 Facts Scalar (`stage = Procurement`) | `query_facts` | **PASS** | 0.30 ms | PASS | PASS |
| Q07 Facts `COPY` Row Lookup (`acct-aperture`) | `query_facts` | **PASS** | 0.35 ms | PASS | PASS |
| Q08 PDF O(1) Outline (`Table 1`) | `get_file_context(outline=true)` | **PASS** | 0.50 ms | MISS (no parser/SQL) | MISS |
| Q09 PDF Page Range Fetch (Page 2, `ISO 27001`) | `get_file_context(start_page=2, end_page=2)` | **PASS** | 0.25 ms | MISS (no parser/SQL) | MISS |
| Q10 Cross-Doc Citation Graph (`cites_path`) | `doc_graph` | **PASS** | 0.38 ms | MISS (no parser/SQL) | MISS |
| Q11 Ontology Alias Unification (`cust:acme`) | `memory_graph` | **PASS** | 0.48 ms | FAIL (3 split nodes) | MISS |
| Q12 Typed ProductTier (`SUBSCRIBES_TO` `Ent+`) | `memory_graph` | **PASS** | 0.32 ms | FAIL (untyped/split) | MISS |
| Q13 Clean Ticket + Sponsor Graph (0 Globex leak) | `memory_graph` | **PASS** | 0.30 ms | FAIL (leaks Globex) | MISS |
| Q14 Grounded Provenance Recall (`tier1_deterministic`) | `memory_recall` | **PASS** | 1.83 ms | MISS (no provenance) | MISS |

**Summary:**
- **TreeDB Ontology-Grounded RAG:** **14/14 PASS** (`p50 = 0.48 ms`, `p95 = 13.08 ms`), **1 canonical node** (`cust:acme` unifying `acct-acme`, `Acme Industries LLC`, `Acme Corp`, `ACME`), **0 cross-account leaked edges**.
- **Simulated Naive Ungrounded NER GraphRAG:** **3/14**, splits Acme into **3 fragmented nodes** (`ACME`, `Acme Corp`, `Acme Industries LLC`) and leaks cross-account `Globex` noise via untyped `CO_OCCURS_WITH` edges.
- **Raw SQLite FTS5:** **3/14** (misses binary DOCX/XLSX/PDF, numeric fact filters, alias unification, and typed graph traversal).

## Per-Tenant MCP Wiring

### Claude Code / Cursor (`.mcp.json`) — Local Tenant Directory

```json
{
  "mcpServers": {
    "acme-sales-tenant": {
      "command": "treedb-repo-mcp",
      "args": [
        "mcp",
        "--dir", "/path/to/tenant-workspace",
        "--data-dir", "/path/to/tenant-db",
        "--no-github"
      ]
    }
  }
}
```

### Zero-Server Static HTTP `Range` Tenant Pack (S3 / R2 / GitHub Release)

Upload the verified `tenant-pack/` directory (containing `treedb-index-manifest.json`, `treedb-index-meta-*.tar.zst`, and per-segment `.log` files) to any static object store supporting HTTP `Range` requests, then point any MCP client at its pack base URL:

```sh
treedb-repo-mcp mcp --pack https://storage.example.com/acme-sales-tenant
```
