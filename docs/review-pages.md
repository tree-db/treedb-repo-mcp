# Commit-pinned review pages

Omit `view` to retain the original `review_context` response. For clients with a small tool window, start with

```text
review_context(repo=repo, base_ref=baseSHA, ref=headSHA, view="outline")
```

Use full commit hashes. Each page has at most 16,384 UTF-8 bytes of MCP text, including the JSON envelope. The outline lists changed files and hunk ranges, symbol locations and flags, memory titles with stale warnings, then analysis notes. Counts describe the complete result after analysis limits. Check `impact.truncated` separately. Pagination cannot recover items excluded by `max_symbols` or `max_callers`.

Request details only where needed. Set `view` to `symbols` for signatures and callee deltas, `callers` or `tests` for untouched impact, or `memories` for full memory entries. Each view starts independently at zero. When `next_offset` appears, repeat the same arguments with `offset=next_offset` and the returned `page_token`. For example,

```text
review_context(repo=repo, base_ref=baseSHA, ref=headSHA, view="symbols", offset=page.next_offset, page_token=page.page_token)
```

Stop when the evidence is sufficient. No additional calls happen automatically. Each request recomputes the result. If the snapshot, query or evidence changes, including live memories, restart that view at zero. A single oversized record produces an explicit error. Retrieve the relevant source range or use an unrestricted client for the legacy response.
