# Sales / Customer RAG Demo Kit (1-Command Tenant MCP)

Self-contained, zero-external-service demonstration of compiling a private B2B sales tenant workspace — a PostgreSQL CRM dump plus unstructured Word, Excel, PDF, and Markdown collateral — into a single-binary TreeDB tenant MCP server and a zero-server HTTP `Range` pack.

## What Gets Generated & Indexed

Running [`run_demo.sh`](./run_demo.sh) executes [`generate_demo_corpus.py`](./generate_demo_corpus.py) (pure Python 3 standard library, no third-party packages) to synthesize a realistic tenant workspace:

| File | Format | Contents |
| --- | --- | --- |
| `crm_accounts.sql` | PostgreSQL dump (`CREATE TABLE` + `INSERT` + `COPY FROM stdin`) | 10 enterprise/mid-market accounts (`arr_usd`, `seat_count`, `stage`, `primary_competitor`, `renewal_quarter`) |
| `docs/battlecard_vs_rivaldb.docx` | OOXML Word (`.docx`) | Competitive battlecard with headings + comparison table (`ZERO-SAAS-EGRESS`) |
| `docs/q4_enterprise_pricing.xlsx` | OOXML Excel (`.xlsx`) | Two worksheets (`PricingTiers`, `DiscountRules`, including `TIER-4` Sovereign Air-Gap & `DISC-RIVAL-BUYOUT`) |
| `docs/rfp_security_compliance.pdf` | 3-page PDF 1.4 | Security & compliance RFP (`SEC-CMK-409`, `HIPAA BAA`, `ISO 27001`, `Figure 1`, `Table 1`) |
| `docs/call_transcript_globex.md` | Markdown | Executive call transcript cross-referencing the PDF, battlecard, and pricing workbook |

## Quickstart

From the repository root:

```sh
./examples/customer-rag-demo/run_demo.sh
```

Or pass an existing `treedb-repo-mcp` binary (or set `TREEDB_BIN=/path/to/treedb-repo-mcp`):

```sh
./examples/customer-rag-demo/run_demo.sh /path/to/treedb-repo-mcp
```

Set `KEEP_DEMO_DIR=1` to keep the generated workspace, TreeDB data directory, and verified HTTP `Range` pack after the script exits.

## Measured Results

Captured on Apple Silicon (`darwin/arm64`, `CGO_ENABLED=0`, lexical-only `--embed-preset lexical --pdf-ocr=off`, zero external network calls):

- **Corpus ingest (`sync --dir ...`):** 5 files → 11 chunks, 3 doc outlines, 2 caption anchors, 6 cross-document citation edges in **489 ms**.
- **PostgreSQL dump ingest (`--facts crm_accounts.sql --facts-namespace crm --facts-key account_id --facts-table accounts`):** 10 rows (both `INSERT` and `COPY FROM stdin`) → 100 typed facts in **10 ms**.
- **Zero-server HTTP `Range` pack (`pack --emit-remote-layout=true` + `verify-pack`):** 27 verified files, `treedb-index-snapshot.tar.zst` = **84,912 bytes (83 KiB)**, `checksum_verified=true`, `remote_layout_verified=true`.

### 10-Query Retrieval & Latency Bake-Off (TreeDB Tenant MCP vs. Raw-Text SQLite FTS5)

| Query | MCP Tool | TreeDB | Latency | SQLite FTS5 (raw text) |
| --- | --- | --- | --- | --- |
| Q01 DOCX BM25F (`ZERO-SAAS-EGRESS`) | `search` | **PASS** | 9.91 ms | MISS (needs ETL/parser) |
| Q02 XLSX Sheet Search (`Sovereign Air-Gap`) | `search` | **PASS** | 1.85 ms | MISS (needs ETL/parser) |
| Q03 PDF Compliance Phrase (`HIPAA BAA`) | `phrase_search` | **PASS** | 0.77 ms | MISS (needs ETL/parser) |
| Q04 Markdown Transcript (`Globex CISO KMS`) | `search` | **PASS** | 1.11 ms | PASS |
| Q05 Facts Numeric Filter (`arr_usd >= 450000`) | `query_facts` | **PASS** | 2.11 ms | MISS (needs ETL/parser) |
| Q06 Facts Scalar Filter (`stage = Procurement`) | `query_facts` | **PASS** | 1.32 ms | PASS |
| Q07 Facts `COPY` Row Lookup (`acct-aperture`) | `query_facts` | **PASS** | 1.96 ms | PASS |
| Q08 PDF O(1) Outline (`Table 1`) | `get_file_context(outline=true)` | **PASS** | 2.84 ms | MISS (needs ETL/parser) |
| Q09 PDF Page Range Fetch (Page 2, `ISO 27001`) | `get_file_context(start_page=2, end_page=2)` | **PASS** | 1.07 ms | MISS (needs ETL/parser) |
| Q10 Cross-Doc Citation Graph (`cites_path`) | `doc_graph` | **PASS** | 1.94 ms | MISS (needs ETL/parser) |

**Summary:** TreeDB **10/10 PASS** (`p50 = 1.94 ms`, `p95 = 9.91 ms`) vs. raw-text SQLite FTS5 **3/10**.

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
