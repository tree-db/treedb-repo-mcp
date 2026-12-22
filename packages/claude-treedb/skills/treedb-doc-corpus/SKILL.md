---
name: treedb-doc-corpus
description: "Navigate local PDF and rich-document corpora (DOCX, XLSX, PPTX, HTML, EPUB, Markdown) with TreeDB MCP in minimal tokens: O(1) TOC and figure/table captions via get_file_context(outline=true), targeted search/phrase_search with author/page_min/page_max filters, TreeDB-native citation graphs via doc_graph, bounded page slices via get_file_context(start_page, end_page), and selective include_image=true visual verification only when inspecting figures or tables."
---
<!-- treedb-managed-skill: treedb-doc-corpus v1 -->

# TreeDB Document Corpus & Citation-Graph Playbook

Use `treedb` MCP tools **first** whenever researching, auditing, or synthesizing local PDF, academic paper, specification, or rich-document corpora (`.pdf`, `.docx`, `.xlsx`, `.pptx`, `.html`, `.epub`, `.md`) instead of dumping full documents into context or running shell text extractors.

## 5-Step Token-Efficient Document Workflow

1. **Discover mounted corpora (`list_repos`):**
   - Call `list_repos` first to see mounted corpora (`source_kind="corpus"`, `index_pdfs`, `index_rich_docs`) and their canonical names.
   - Use `doc_graph(repo=..., mode="summary")` or `search(repo=..., query="...", response_mode="locations", ext="pdf")` (all available in `--profile=docs`) to discover candidate documents without shell `find`. (In `--profile=full`, `search_code(repo=..., path_glob="*.pdf")` also lists files directly.)
2. **Step 1 — O(1) Document Outline & Caption Anchors (`get_file_context(outline=true)`):**
   - Before reading any pages of a candidate PDF or rich document, call:
     ```json
     {"repo": "<corpus>", "path": "papers/example.pdf", "outline": true}
     ```
   - This performs an **O(1)** lookup in TreeDB's `doc_outlines` collection and returns the document title, authors, total pages, Table of Contents (headings with page ranges), and deterministic figure/table caption anchors (`captions`) with exact page numbers.
3. **Step 2 — Targeted Lexical/Hybrid Search (`search` / `phrase_search`):**
   - Narrow to relevant documents and pages using structured document filters:
     - `search(repo="<corpus>", query="...", response_mode="locations"|"passage", author="...", page_min=1, page_max=20, top_k=12)`
     - `phrase_search(repo="<corpus>", phrase="...", ext="pdf", response_mode="locations"|"passage", top_k=20)`
   - Start with `response_mode="locations"` when surveying many papers, then switch to `"passage"` or bounded page reads for finalists.
4. **Step 3 — Cross-Document Citation Graph (`doc_graph`):**
   - Trace citations across papers, RFCs, DOIs, arXiv IDs, OKF v0.3 bundle links, and internal document links in `<1 ms` using TreeDB's `doc_edges` index:
     - `doc_graph(repo="<corpus>", mode="summary")` — corpus-wide citation summary & top cited targets.
     - `doc_graph(repo="<corpus>", mode="okf")` — zero-FS OKF v0.3 bundle conformance, trust/status counts, broken links, orphans, and superseded redirects.
     - `doc_graph(repo="<corpus>", mode="citations", path="papers/example.pdf")` — outgoing references from a document.
     - `doc_graph(repo="<corpus>", mode="cited_by", target="arxiv:1706.03762")` (or `path="papers/base.pdf"`) — documents citing a target.
     - `doc_graph(repo="<corpus>", mode="path", path="papers/a.pdf", target_path="papers/b.pdf")` — shortest citation/OKF lineage chain between two documents.
   - For OKF v0.3 bundles (auto-detected on sync), filter `search` / `search_code` inline with collision-free qualifiers: `okf:type="Attested Computation"`, `okf:tag=<tag>`, `okf:trust=human|machine|unverified`, `okf:status=stable|draft|deprecated|any`, `okf:fresh`, and `okf:bundle=<prefix>` (deprecated concepts are automatically down-ranked `0.55x` unless `okf:status=deprecated|any` is requested).
5. **Step 4 — Bounded Page-Window Reads (`get_file_context(start_page, end_page)`):**
   - Fetch only the exact page range identified by `outline=true`, `search`, or `doc_graph`:
     ```json
     {"repo": "<corpus>", "path": "papers/example.pdf", "start_page": 4, "end_page": 6}
     ```
   - Avoid reading whole multi-page PDFs when 1–3 targeted pages answer the question.
6. **Step 5 — Visual Verification ONLY When Needed (`include_image=true`):**
   - Pass `include_image=true` on a single-page or small-range PDF read **only** when you need to visually inspect a figure, plot, diagram, equation, or complex table identified via `outline=true` captions or text excerpts:
     ```json
     {"repo": "<corpus>", "path": "papers/example.pdf", "start_page": 5, "end_page": 5, "include_image": true}
     ```
   - Never pass `include_image=true` speculatively on text-only pages; keep visual token budget focused on verified figure/table pages.

## Mounting Local Folders & Portable Document Packs

- **Mount a local folder (`--dir` + `--profile=docs`):**
  - Sync and serve a local folder of PDFs and rich documents directly:
    ```sh
    treedb-repo-mcp sync --dir ~/Papers --data-dir ~/.local/share/treedb-papers
    treedb-repo-mcp mcp --dir ~/Papers --data-dir ~/.local/share/treedb-papers --profile=docs
    ```
  - Or add it to a multi-repo registry:
    ```sh
    treedb-repo-mcp repo add ~/Papers
    ```
  - On a loopback-local multi-repo daemon, you can also mount local folders from `/dashboard` (`Mount Local Folder (--dir)`).
- **Query remote published document packs without full download (`--pack` + `--remote-range`):**
  - Attach read-only to a hosted HTTP/S3/R2 or GitHub Release document pack over HTTP Range requests:
    ```sh
    treedb-repo-mcp mcp --pack https://example.com/packs/corpus/ --remote-range --profile=docs
    ```
