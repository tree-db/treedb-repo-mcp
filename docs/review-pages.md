# Commit-pinned review pages

Omit `view` to retain the original `review_context` response. For clients with a small tool window, start with

```text
review_context(repo=repo, base_ref=baseSHA, ref=headSHA, view="outline")
```

Use full commit hashes. Each page has at most 16,384 UTF-8 bytes of MCP text, including the JSON envelope. The outline lists changed files and hunk ranges, symbol locations and flags, memory titles with stale warnings, then analysis notes. Counts describe the complete result after analysis limits. Check `impact.truncated` separately. Pagination cannot recover items excluded by `max_symbols` or `max_callers`.

Request details only where needed. Set `view` to `symbols` for signatures and callee deltas, `callers` or `tests` for untouched impact, `memories` for full memory entries, or `evidence` for ranked caller/wrapper relations paired with deduplicated, commit-verified exact source excerpts (`<= 16` coalesced source windows per fetch, strictly within 16,384 UTF-8 bytes). Each view starts independently at zero. When `next_offset` appears, repeat the same arguments with `offset=next_offset` and the returned `page_token`. For example,

```text
review_context(repo=repo, base_ref=baseSHA, ref=headSHA, view="symbols", offset=page.next_offset, page_token=page.page_token)
```

For `view="evidence"`, `evidence_status` (`complete` | `partial` | `unavailable`), `partial_reasons`, `frontier`, `work`, and `truncated`/`truncation_reason` report analysis and excerpt bounds separately from pagination (`next_offset`, `page_token`, `omitted_relations`). All `files` excerpts are verified against `head_ref` via the canonical exact-blob reader without mixing base and head commits; deleted paths include an explicit `base_ref` retrieval hint, and lines exceeding 16,384 bytes report a non-success `oversized` status with direct `get_file_context` retrieval coordinates.

Stop when the evidence is sufficient. No additional calls happen automatically. Each request recomputes the result. If the snapshot, query or evidence changes, including live memories, restart that view at zero. A single oversized record produces an explicit error for outline/detail views; for `view="evidence"`, an oversized single line instead returns `isError=false` with `files[].status="oversized"` (no source content) and a direct `get_file_context` retrieval hint (only overflowing page metadata returns a tool error). Retrieve the relevant source range or use an unrestricted client for the legacy response.
