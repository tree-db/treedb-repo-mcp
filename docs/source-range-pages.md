# Bounded source ranges

Set `max_bytes` to an integer from 4096 to 16384 when calling
`get_file_context` with a full commit SHA in `ref` and explicit, inclusive,
1-based `start_line` and `end_line`. Supply either a single `path` and its
range or up to 16 `paths` objects, each with its own range. This option is
for source text. Use canonical repository-relative paths with forward
slashes. Paths that normalization would change, including paths with outer
whitespace, are rejected to avoid returning a different file. Document outlines, document pages, images, chunk ordinals,
and full-file mode use the existing calls without `max_bytes`.

```json
{
  "ref": "4ef316e509c0d69f0180ead95d023ea437cefae9",
  "paths": [
    {"path": "internal/search/search.go", "start_line": 3334, "end_line": 3475},
    {"path": "internal/mcpserver/server.go", "start_line": 1967, "end_line": 1990}
  ],
  "max_bytes": 8192
}
```

Both input forms return the same JSON object with `ref`, `snapshot`, and
`files`. The response also includes `repo` when available.
`snapshot.verified_commit` identifies the commit read. The cap applies to
the UTF-8 JSON carried in the MCP text block, including escaped source,
metadata, and any continuation.

Pinned reads ignore local Git replacement objects. TreeDB checks indexed eligibility and batches original Git blob reads at the
verified commit (32 MiB aggregate cap). This preserves source lines omitted
or normalized by indexing, including Markdown frontmatter. Invalid UTF-8
and inaccessible blobs produce per-file errors without verified ranges.

The `files` entries follow the request order, including repeated paths.
Successful entries have `status: "indexed"`, inclusive actual
`start_line` and `end_line`, `total_lines`, and newline-separated
`content`. An entry covering a single blank line can omit `content`.
Unavailable entries include `status` and `error` and may also include
`skip_reason`. An error entry or a range reaching EOF is terminal for
that request item.

When `next` is present, its `path_index` is zero-based in the most
recent request and its `start_line` is the first unread line of that
item. Drop items before `path_index`, set the first remaining range's
`start_line` from `next`, and keep its original `end_line`. Use the same
commit SHA and byte cap. For a single `path`, update the top-level
`start_line`. A continuation may occur when the byte cap or the server's
512-line lookahead per path is reached, or before the next distinct Git
blob would exceed the 32 MiB aggregate read budget. A single blob larger
than this budget produces a terminal path error. Legacy requests without
`max_bytes` keep the 121-line range limit. No `next` means all requested items
were completed or reached a terminal status. If a line alone cannot fit,
the error gives its path index and line. Raise the cap up to 16384 or
request that line without `max_bytes`.
